package compiler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/internal/vectors"
)

const (
	// maxDedupCacheSize caps the cache to prevent unbounded memory growth.
	// At 384-dim embeddings, 50K entries ≈ 75MB. Beyond this, dedup
	// effectiveness plateaus — the most common duplicates are caught early.
	maxDedupCacheSize = 50000
)

// DedupCache uses embedding cosine similarity to detect duplicate concepts.
// Before creating a new concept, embed its name and check against existing
// concept embeddings. If similarity > threshold, merge as alias.
//
// DedupCache is safe for concurrent use.
type DedupCache struct {
	embedder  embed.Embedder
	vecStore  store.VectorStore // optional — load pre-stored embeddings
	threshold float64           // cosine similarity threshold (default 0.85)
	cfg       *config.Config
	guard     *ModelErrorGuard
	progress  *Progress
	ctx       context.Context

	mu    sync.RWMutex // protects cache
	cache map[string][]float32
}

// SetModelErrorGuard attaches a consecutive model error guard for API fallback calls.
func (dc *DedupCache) SetModelErrorGuard(cfg *config.Config, guard *ModelErrorGuard) {
	if dc == nil {
		return
	}
	dc.cfg = cfg
	dc.guard = guard
}

// SetProgress attaches a progress reporter for API-fallback seed calls.
func (dc *DedupCache) SetProgress(p *Progress) {
	if dc == nil {
		return
	}
	dc.progress = p
}

// SetContext attaches a cancellation context for embedding API calls.
func (dc *DedupCache) SetContext(ctx context.Context) {
	if dc == nil {
		return
	}
	dc.ctx = ctx
}

// NewDedupCache creates a dedup cache with the given embedder and threshold.
// If threshold <= 0, defaults to 0.85. vecStore is optional — if provided,
// Seed will load existing embeddings from the store instead of re-embedding.
func NewDedupCache(embedder embed.Embedder, vecStore store.VectorStore, threshold float64) *DedupCache {
	if threshold <= 0 {
		threshold = 0.85
	}
	return &DedupCache{
		embedder:  embedder,
		vecStore:  vecStore,
		threshold: threshold,
		cache:     make(map[string][]float32),
	}
}

// Seed populates the cache with existing concept names.
// Tries to load embeddings from the vector store first (O(1) per concept,
// no API calls). Falls back to embedding via API for concepts not in store.
// Caps at maxDedupCacheSize to prevent unbounded memory growth.
func (dc *DedupCache) Seed(names []string) {
	if dc.embedder == nil {
		return
	}

	if len(names) > maxDedupCacheSize {
		log.Warn("dedup cache: capping seed to max size",
			"requested", len(names), "max", maxDedupCacheSize)
		names = names[:maxDedupCacheSize]
	}

	loaded, embedded, failed := 0, 0, 0
	cacheReadFailures := 0
	cacheWarned := false
	cacheWriteWarned := false

	dc.mu.Lock()
	for idx, name := range names {
		// Try vector store first (no API call needed). Concept vectors are
		// stored under "concept:"+name; fall back to bare name for legacy keys.
		storeReadErr := false
		if dc.vecStore != nil {
			vec, err := dc.vecStore.Get("concept:" + name)
			if err == nil && vec == nil {
				vec, err = dc.vecStore.Get(name)
			}
			if err == nil && vec != nil {
				dc.cache[name] = vec
				loaded++
				continue
			}
			if err != nil {
				storeReadErr = true
				// REL-04: a real DB error is not a cache miss. Count it and
				// fall through to embed (embedding still produces the correct
				// vector) — degrade, never silently swallow. Log the FIRST
				// failure immediately (a 10K-name Seed with a dead store gets
				// feedback now, not at the end) and a summary at the end —
				// never per name: a broken store fails EVERY Get.
				cacheReadFailures++
				if !cacheWarned {
					cacheWarned = true
					log.Warn("vector cache read failed — embedding via API instead (cache retried per concept)",
						"error", err)
				}
			}
		}

		// Fall back to embedding API
		if (dc.ctx != nil && dc.ctx.Err() != nil) || (dc.guard != nil && dc.guard.Tripped()) {
			break
		}
		vec, err := embed.EmbedWithContext(dc.ctx, dc.embedder, name)
		if err != nil {
			if dc.ctx != nil && dc.ctx.Err() != nil {
				break
			}
			if dc.guard != nil && !isIgnoredAutoEmbedError(dc.cfg, err) {
				dc.guard.RecordError(err)
			}
			failed++
			continue
		}
		if dc.guard != nil {
			dc.guard.RecordSuccess()
		}
		dc.cache[name] = vec
		embedded++

		// Persist API-fallback concept vector back to vecStore so subsequent
		// compiles / resumes reuse it without repeating API calls.
		if dc.vecStore != nil && !storeReadErr {
			if uerr := dc.vecStore.Upsert("concept:"+name, vec); uerr != nil && !cacheWriteWarned {
				cacheWriteWarned = true
				log.Warn("dedup cache: persist concept vector failed", "concept", name, "error", uerr)
			}
		}
		if embedded == 1 || embedded%10 == 0 {
			if dc.progress != nil {
				dc.progress.ItemStart(fmt.Sprintf("dedup seed (%d/%d checked, %d embedded)", idx+1, len(names), embedded))
			}
			if embedded%20 == 0 {
				log.Info("dedup cache seed progress", "checked", idx+1, "total", len(names), "from_store", loaded, "embedded", embedded)
			}
		}
	}
	cacheSize := len(dc.cache)
	dc.mu.Unlock()

	if cacheSize > 0 {
		log.Info("dedup cache seeded",
			"total", cacheSize, "from_store", loaded,
			"embedded", embedded, "failed", failed)
	}
	if failed > 0 {
		log.Warn("dedup cache: some concepts could not be seeded", "failed", failed)
	}
	if cacheReadFailures > 1 {
		log.Warn("vector cache unreadable during seed — concepts embedded via API instead",
			"cache_read_failures", cacheReadFailures)
	}
}

// CheckDuplicate checks if a concept name is a duplicate of an existing concept.
// Returns the existing concept name, similarity score, and the embedding vector.
// The embedding is returned so callers can pass it to AddWithVec to avoid
// double-embedding.
func (dc *DedupCache) CheckDuplicate(name string) (match string, score float64, vec []float32) {
	dc.mu.RLock()
	cacheEmpty := len(dc.cache) == 0
	dc.mu.RUnlock()

	if dc.embedder == nil || cacheEmpty || (dc.ctx != nil && dc.ctx.Err() != nil) || (dc.guard != nil && dc.guard.Tripped()) {
		return "", 0, nil
	}

	var err error
	vec, err = embed.EmbedWithContext(dc.ctx, dc.embedder, name)
	if err != nil {
		if dc.ctx == nil || dc.ctx.Err() == nil {
			if dc.guard != nil && !isIgnoredAutoEmbedError(dc.cfg, err) {
				dc.guard.RecordError(err)
			}
		}
		return "", 0, nil
	}
	if dc.guard != nil {
		dc.guard.RecordSuccess()
	}

	bestMatch := ""
	bestScore := 0.0

	dc.mu.RLock()
	for existing, existingVec := range dc.cache {
		if existing == name {
			continue
		}
		// Guard against dimension mismatch (e.g., provider changed)
		if len(vec) != len(existingVec) {
			continue
		}
		s := vectors.CosineSimilarity(vec, existingVec)
		// SPEC-04 D1: on exact score ties the canonically-first name wins —
		// the merge target must never depend on Go map iteration order.
		if s > bestScore || (s == bestScore && bestMatch != "" && existing < bestMatch) {
			bestScore = s
			bestMatch = existing
		}
	}
	dc.mu.RUnlock()

	if bestScore >= dc.threshold && !neverMergeNames(name, bestMatch) {
		return bestMatch, bestScore, vec
	}

	return "", 0, vec
}

// neverMergeAntonymPairs are qualifier antonyms where presence asymmetry
// between two names blocks merging: one name carrying the left token while
// either carries the right means different entities (a draft and its final
// are different documents; primary and secondary standards are different
// regulations).
var neverMergeAntonymPairs = [][2]string{
	{"draft", "final"},
	{"primary", "secondary"},
}

// neverMergeNames reports whether two concept names must never auto-merge,
// regardless of embedding similarity (issue #164). In enumerated corpora the
// token carrying the meaning — a digit, a draft/final qualifier — is the
// least semantically weighted part of the string, so distinct entities embed
// almost identically and no cosine threshold separates them from true
// duplicates. These deterministic guards sit UNDER any similarity decision.
func neverMergeNames(a, b string) bool {
	if numericTokenSetsDiffer(a, b) {
		return true
	}
	ta, tb := nameTokenSet(a), nameTokenSet(b)
	for _, pair := range neverMergeAntonymPairs {
		x, y := pair[0], pair[1]
		if ta[x] != tb[x] && (ta[y] || tb[y]) {
			return true
		}
		if ta[y] != tb[y] && (ta[x] || tb[x]) {
			return true
		}
	}
	return false
}

// nameTokenSet lowercases and splits a concept slug on non-alphanumeric
// boundaries: "a-17-084" → {a, 17, 084}.
func nameTokenSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		out[tok] = true
	}
	return out
}

// numericTokenSetsDiffer: the sets of digit-containing tokens must be equal
// for a merge — {3} ≠ {2} (mw-3/mw-2), {17,084} ≠ {17,086} (a-17-084/a-17-086),
// {2023,2024} ≠ {2022,2023} (fiscal-year estimates). Leading zeros are
// significant: "084" and "84" are different identifiers.
func numericTokenSetsDiffer(a, b string) bool {
	na, nb := numericTokens(a), numericTokens(b)
	if len(na) != len(nb) {
		return true
	}
	for t := range na {
		if !nb[t] {
			return true
		}
	}
	return false
}

func numericTokens(s string) map[string]bool {
	out := map[string]bool{}
	for tok := range nameTokenSet(s) {
		if strings.ContainsAny(tok, "0123456789") {
			out[tok] = true
		}
	}
	return out
}

// AddWithVec registers a new concept with a pre-computed embedding.
// Use the vec returned from CheckDuplicate to avoid double-embedding.
func (dc *DedupCache) AddWithVec(name string, vec []float32) {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	if len(dc.cache) >= maxDedupCacheSize {
		return // at capacity
	}
	if _, exists := dc.cache[name]; exists {
		return
	}
	dc.cache[name] = vec
}

// Add registers a new concept in the cache by embedding its name.
// Prefer AddWithVec when the embedding is already available.
func (dc *DedupCache) Add(name string) {
	if dc.embedder == nil {
		return
	}
	dc.mu.RLock()
	atCap := len(dc.cache) >= maxDedupCacheSize
	_, exists := dc.cache[name]
	dc.mu.RUnlock()
	if atCap || exists {
		return
	}
	vec, err := embed.EmbedWithContext(dc.ctx, dc.embedder, name)
	if err != nil {
		return
	}
	dc.mu.Lock()
	// Re-check under write lock
	if len(dc.cache) < maxDedupCacheSize {
		if _, exists := dc.cache[name]; !exists {
			dc.cache[name] = vec
		}
	}
	dc.mu.Unlock()
}

// Size returns the number of concepts in the cache.
func (dc *DedupCache) Size() int {
	dc.mu.RLock()
	defer dc.mu.RUnlock()
	return len(dc.cache)
}
