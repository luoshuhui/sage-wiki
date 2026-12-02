package compiler

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/store"
)

// BackfillResult reports what a chunk-index rebuild covered, per doc family.
// Callers surface it so "reindex said 12 articles" can be checked against
// what the wiki actually holds.
type BackfillResult struct {
	Articles int // concepts/, summaries/, outputs/ — files on disk
	Sources  int // src: docs, re-chunked from their source files
}

// Total returns the number of documents re-chunked.
func (r BackfillResult) Total() int { return r.Articles + r.Sources }

type reindexCheckpoint struct {
	ChunkSize     int      `json:"chunk_size"`
	ChunkOverlap  int      `json:"chunk_overlap"`
	WithVectors   bool     `json:"with_vectors"`
	EmbedModel    string   `json:"embed_model,omitempty"`
	CompletedDocs []string `json:"completed_docs,omitempty"`
}

func reindexCheckpointPath(projectDir string) string {
	return filepath.Join(projectDir, ".sage", "reindex-checkpoint.json")
}

func loadReindexCheckpoint(projectDir string, chunkSize, chunkOverlap int, withVectors bool, embedModel string) reindexCheckpoint {
	empty := reindexCheckpoint{
		ChunkSize:    chunkSize,
		ChunkOverlap: chunkOverlap,
		WithVectors:  withVectors,
		EmbedModel:   embedModel,
	}
	if projectDir == "" {
		return empty
	}
	data, err := os.ReadFile(reindexCheckpointPath(projectDir))
	if err != nil {
		return empty
	}
	var cp reindexCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return empty
	}
	if cp.ChunkSize != chunkSize || cp.ChunkOverlap != chunkOverlap || cp.WithVectors != withVectors || cp.EmbedModel != embedModel {
		return empty
	}
	return cp
}

func saveReindexCheckpoint(projectDir string, cp reindexCheckpoint) error {
	if projectDir == "" {
		return nil
	}
	p := reindexCheckpointPath(projectDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, data, 0o644)
}

func removeReindexCheckpoint(projectDir string) {
	if projectDir == "" {
		return
	}
	_ = os.Remove(reindexCheckpointPath(projectDir))
}

// BackfillChunks rebuilds the chunk index from the documents on disk, at the
// caller's chunkSize/chunkOverlap. It covers EVERY doc family that carries
// chunks — compiled articles (concepts/, summaries/, outputs/) and raw
// sources indexed as `src:<path>` — because a partial rebuild would leave the
// index mixing two chunkings, which is exactly what the chunk-overlap config
// contract forbids (spec §2.5).
//
// Each document is replaced in one transaction (delete-then-insert), so a
// crash mid-run leaves earlier documents rebuilt and later ones untouched,
// never a half-written document.
//
// A nil embedder rebuilds the text index only: DeleteDocChunks also drops the
// document's chunk vectors, and without an embedder there is nothing to put
// back. Callers must treat a nil embedder as "chunk vectors will be dropped"
// and say so — `sage-wiki reindex` refuses unless the user asked for it.
func BackfillChunks(projectDir string, outputDir string, chunkSize int, chunkOverlap int,
	chunkStore store.ChunkStore, vecStore store.VectorStore,
	embedder embed.Embedder, db store.DBHandle) (BackfillResult, error) {
	return BackfillChunksWithContext(context.Background(), projectDir, outputDir, chunkSize, chunkOverlap, chunkStore, vecStore, embedder, db, nil)
}

// BackfillChunksWithContext behaves like BackfillChunks with cancellation,
// per-document checkpoint resume (.sage/reindex-checkpoint.json), live
// progress reporting, and optional extraction options (pdf_extractor + cache).
func BackfillChunksWithContext(ctx context.Context, projectDir string, outputDir string, chunkSize int, chunkOverlap int,
	chunkStore store.ChunkStore, vecStore store.VectorStore,
	embedder embed.Embedder, db store.DBHandle, progress *Progress, extractOpts ...extract.ExtractOpts) (BackfillResult, error) {

	if ctx == nil {
		ctx = context.Background()
	}
	exOpts := extract.WithContext(ctx, extractOpts...)
	if chunkSize <= 0 {
		chunkSize = 800
	}

	var res BackfillResult

	// Pass 1: compiled articles, keyed the way the INDEX keys them — which is
	// not uniform across the three directories, and guessing from the filename
	// mints phantom documents that shadow the real ones:
	//   concepts/x.md   -> "concept:x"      (basename)
	//   outputs/x.md    -> "output:x.md"    (basename WITH the extension)
	//   summaries/x.md  -> the SOURCE PATH  (not derivable from the filename;
	//                      read from the summary's own `source:` frontmatter)
	type doc struct {
		id   string
		path string
	}
	var docs []doc

	scan := func(dir string, id func(name, path string) string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			full := filepath.Join(dir, e.Name())
			docID := id(e.Name(), full)
			if docID == "" {
				continue
			}
			docs = append(docs, doc{id: docID, path: full})
		}
	}

	scan(filepath.Join(projectDir, outputDir, "concepts"), func(name, _ string) string {
		return "concept:" + strings.TrimSuffix(name, ".md")
	})
	scan(filepath.Join(projectDir, outputDir, "outputs"), func(name, _ string) string {
		return "output:" + name
	})
	scan(filepath.Join(projectDir, outputDir, "summaries"), func(name, path string) string {
		src := summarySourcePath(path)
		if src == "" {
			log.Warn("reindex: summary has no source frontmatter — skipped, its chunks keep the old chunking",
				"summary", name)
			return ""
		}
		return src
	})
	res.Articles = len(docs)

	// Pass 2: raw sources already chunk-indexed as `src:<path>` (tier 1).
	// They have no article file, so they are re-chunked from the source
	// itself — the chunk index is the only record that they were indexed.
	srcIDs, err := chunkStore.ListDocIDs()
	if err != nil {
		// The command's whole contract is "the index now matches the config".
		// Continuing here would exit 0 having left every src: document at the
		// old chunking — the mixed index this exists to prevent.
		return res, fmt.Errorf("listing chunked documents: %w", err)
	}
	for _, id := range srcIDs {
		if !strings.HasPrefix(id, "src:") {
			continue
		}
		docs = append(docs, doc{id: id, path: resolveSourcePath(projectDir, strings.TrimPrefix(id, "src:"))})
		res.Sources++
	}

	if len(docs) == 0 {
		removeReindexCheckpoint(projectDir)
		return res, nil
	}

	embedModel := ""
	if embedder != nil {
		embedModel = embedder.Name()
	}
	cp := loadReindexCheckpoint(projectDir, chunkSize, chunkOverlap, embedder != nil, embedModel)
	completedSet := make(map[string]bool, len(cp.CompletedDocs))
	for _, id := range cp.CompletedDocs {
		completedSet[id] = true
	}

	log.Info("rebuilding chunk index", "articles", res.Articles, "sources", res.Sources,
		"resumed", len(completedSet), "chunk_size", chunkSize, "chunk_overlap", chunkOverlap, "vectors", embedder != nil)
	if progress != nil {
		progress.StartPhase("Reindex chunks", len(docs))
		defer progress.EndPhase()
	}

	count := 0
	failedDocs := 0
	for _, d := range docs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if completedSet[d.id] {
			count++
			if progress != nil {
				progress.ItemDone(d.id, "cached")
			}
			continue
		}
		if progress != nil {
			progress.ItemStart(d.id)
		}

		text, err := docText(d.id, d.path, exOpts...)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			failedDocs++
			log.Warn("backfill: read failed", "doc", d.id, "path", d.path, "error", err)
			if progress != nil {
				progress.ItemError(d.id, err)
			}
			continue
		}
		if strings.TrimSpace(text) == "" {
			completedSet[d.id] = true
			cp.CompletedDocs = append(cp.CompletedDocs, d.id)
			_ = saveReindexCheckpoint(projectDir, cp)
			count++
			if progress != nil {
				progress.ItemDone(d.id, "empty")
			}
			continue
		}

		chunks := extract.ChunkText(text, chunkSize, chunkOverlap)

		// Embed chunks outside transaction
		var chunkEmbeddings [][]float32
		chunkErrs := 0
		if embedder != nil {
			chunkEmbeddings = make([][]float32, len(chunks))
			for i, c := range chunks {
				if ctx.Err() != nil {
					return res, ctx.Err()
				}
				vec, err := embed.EmbedWithContext(ctx, embedder, c.Text)
				if err != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					chunkErrs++
					log.Warn("backfill: chunk embed failed — that chunk loses its vector",
						"doc", d.id, "chunk", i, "error", err)
					continue
				}
				chunkEmbeddings[i] = vec
				if len(chunks) > 1 && ((i+1)%20 == 0 || (len(chunks) <= 20 && i+1 < len(chunks))) {
					if progress != nil {
						progress.ItemStart(fmt.Sprintf("%s (%d/%d chunks)", d.id, i+1, len(chunks)))
					}
					if (i+1)%20 == 0 {
						log.Info("backfill chunk progress", "doc", d.id, "chunk", i+1, "total_chunks", len(chunks))
					}
				}
			}
		}

		// Single WriteTx per document (delete first for idempotency)
		if err := db.WriteTx(func(tx *sql.Tx) error {
			if err := chunkStore.DeleteDocChunks(tx, d.id); err != nil {
				return err
			}
			chunkEntries := make([]memory.ChunkEntry, len(chunks))
			for i, c := range chunks {
				chunkEntries[i] = memory.ChunkEntry{
					ChunkID:    fmt.Sprintf("%s:c%d", d.id, i),
					ChunkIndex: c.Index,
					Heading:    c.Heading,
					Content:    c.Text,
				}
			}

			if err := chunkStore.IndexChunks(tx, d.id, chunkEntries); err != nil {
				return err
			}

			if chunkEmbeddings != nil {
				for i, emb := range chunkEmbeddings {
					if emb != nil {
						if err := vecStore.UpsertChunk(tx, chunkEntries[i].ChunkID, d.id, emb); err != nil {
							log.Warn("backfill: chunk vector upsert failed", "chunk", chunkEntries[i].ChunkID, "error", err)
						}
					}
				}
			}
			return nil
		}); err != nil {
			failedDocs++
			log.Warn("backfill: chunk indexing failed", "doc", d.id, "error", err)
			if progress != nil {
				progress.ItemError(d.id, err)
			}
			continue
		}
		vecStore.InvalidateChunkCache() // chunk cache invalidation (P1-5): caller-tx writes are invisible to vectors.Store until post-commit

		if chunkErrs == 0 {
			completedSet[d.id] = true
			cp.CompletedDocs = append(cp.CompletedDocs, d.id)
			if serr := saveReindexCheckpoint(projectDir, cp); serr != nil {
				log.Warn("backfill: save checkpoint failed", "doc", d.id, "error", serr)
			}
			if progress != nil {
				progress.ItemDone(d.id, fmt.Sprintf("%d chunks", len(chunks)))
			}
		} else {
			failedDocs++
			if progress != nil {
				progress.ItemError(d.id, fmt.Errorf("%d/%d chunks failed embedding", chunkErrs, len(chunks)))
			}
		}

		count++
		if count%50 == 0 {
			log.Info("backfill progress", "done", count, "total", len(docs))
		}
	}

	if failedDocs == 0 && ctx.Err() == nil {
		removeReindexCheckpoint(projectDir)
	}
	log.Info("chunk index rebuild complete", "indexed", count, "failed", failedDocs, "documents", len(docs))
	return res, nil
}

// summarySourcePath reads a summary's `source:` frontmatter — the source path
// IS the summary's document ID in the index (internal/wiki/reconcile.go:86).
func summarySourcePath(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if first {
			first = false
			if strings.TrimSpace(line) != "---" {
				return "" // no frontmatter block at all
			}
			continue
		}
		if strings.TrimSpace(line) == "---" {
			return "" // block closed without a source key
		}
		if rest, ok := strings.CutPrefix(line, "source:"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// docText reads a document's text. Articles are markdown read verbatim (the
// historical behavior — frontmatter included, so chunk text matches what the
// article file holds); sources go through the extractor, the same way tier-1
// indexing produced their chunks in the first place.
func docText(docID, path string, extractOpts ...extract.ExtractOpts) (string, error) {
	if strings.HasPrefix(docID, "src:") {
		content, err := extract.Extract(path, "", extractOpts...)
		if err != nil {
			return "", err
		}
		return content.Text, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
