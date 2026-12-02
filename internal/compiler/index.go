package compiler

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/extract/parsers"
	"github.com/xoai/sage-wiki/internal/llm"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/sourcedate"
	"github.com/xoai/sage-wiki/internal/store"
)

// parserRegistry is the shared parser registry for code file parsing.
var parserRegistry = parsers.NewRegistry()

// indexRawSources indexes source files into FTS5 at Tier 0 (no embedding).
// Uses "src:" prefix on entry IDs to distinguish from compiled article entries.
// Skips sources that already have a compiled entry (non-prefixed) in FTS5.
func indexRawSources(projectDir string, sources []CompileItem, memStore store.EntryStore, items store.CompileItemStore, progress *Progress, extractOpts ...extract.ExtractOpts) int {
	var ctx context.Context
	if len(extractOpts) > 0 {
		ctx = extractOpts[0].Ctx
	}
	indexed := 0
	for _, src := range sources {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if progress != nil {
			progress.ItemStart(src.SourcePath)
		}
		// Skip if a compiled entry already exists (higher quality)
		if existing, _ := memStore.Get(src.SourcePath); existing != nil {
			if err := items.MarkPass(src.SourcePath, "indexed"); err != nil {
				log.Warn("mark pass failed", "path", src.SourcePath, "pass", "indexed", "error", err)
			}
			if progress != nil {
				progress.ItemDone(src.SourcePath, "indexed")
			}
			indexed++
			continue
		}

		absPath := resolveSourcePath(projectDir, src.SourcePath)
		content, err := extract.Extract(absPath, src.FileType, extractOpts...)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				break
			}
			log.Warn("tier 0 index: extract failed", "path", src.SourcePath, "error", err)
			if merr := items.MarkError(src.SourcePath, err); merr != nil {
				log.Warn("mark error failed", "path", src.SourcePath, "error", merr)
			}
			if progress != nil {
				progress.ItemError(src.SourcePath, err)
			}
			continue
		}

		// Parse code structure if supported
		entryContent := content.Text
		tags := []string{src.FileType, "tier:0"}
		ext := strings.TrimPrefix(filepath.Ext(src.SourcePath), ".")
		if parserRegistry.Supports(ext) {
			if pr, perr := parserRegistry.Parse(src.SourcePath, []byte(content.Text)); perr == nil && pr != nil {
				entryContent = content.Text + "\n\n---\nStructure:\n" + pr.Structure
				tags = append(tags, "parsed")
			}
		}

		memStore.Add(memory.Entry{
			ID:      "src:" + src.SourcePath,
			Content: entryContent,
			Tags:    tags,
		})
		sourcedate.RecordForSource(memStore, projectDir, src.SourcePath, "")

		if err := items.MarkPass(src.SourcePath, "indexed"); err != nil {
			log.Warn("mark pass failed", "path", src.SourcePath, "pass", "indexed", "error", err)
		}
		if progress != nil {
			progress.ItemDone(src.SourcePath, "indexed")
		}
		indexed++
	}
	return indexed
}

// indexApplyHookForTest is the fault-injection seam for the embed-pass
// cancel-during-apply witness (SPEC-04 D3, spec test 6). Called with each
// item's input index immediately BEFORE that item's apply step. Nil in
// production; same precedent as writeApplyHookForTest.
var indexApplyHookForTest func(idx int)

// embedPayload is everything the embed-pass apply phase needs, computed in
// the concurrent phase without touching any store (SPEC-04 D3).
type embedPayload struct {
	src             CompileItem
	extractErr      error // → MarkError in apply
	embedErr        error // non-nil when model error guard aborted embedding
	realEmbedErr    bool  // true when a non-ignored embedding failure occurred
	empty           bool  // content.Text == "" → skip entirely (today's behavior)
	chunks          []extract.Chunk
	chunkEmbeddings [][]float32
	allChunksOK     bool
}

// indexAndEmbedSources indexes + embeds sources at Tier 1.
// FTS5 indexing is synchronous; embedding uses BackpressureController for
// API rate limiting. Sources already indexed skip the FTS5 step.
//
// SPEC-04 D3 (deferred application): the fan-out only extracts + embeds
// (file reads, network calls). Every store mutation — chunk rows, vectors,
// cache invalidation, pass marks — happens in a sequential post-join apply
// loop in INPUT order, so rowid order never depends on completion order.
func indexAndEmbedSources(
	ctx context.Context,
	projectDir string,
	sources []CompileItem,
	memStore store.EntryStore,
	vecStore store.VectorStore,
	embedder embed.Embedder,
	items store.CompileItemStore,
	bp *BackpressureController,
	chunkStore store.ChunkStore,
	chunkSize int,
	chunkOverlap int,
	db store.DBHandle,
	progress *Progress,
	extractOpts ...extract.ExtractOpts,
) (indexed, embedded int) {
	indexed, embedded, _ = indexAndEmbedSourcesWithGuard(
		ctx,
		projectDir,
		sources,
		memStore,
		vecStore,
		embedder,
		items,
		bp,
		chunkStore,
		chunkSize,
		chunkOverlap,
		db,
		progress,
		nil,
		nil,
		extractOpts...,
	)
	return indexed, embedded
}

func indexAndEmbedSourcesWithGuard(
	ctx context.Context,
	projectDir string,
	sources []CompileItem,
	memStore store.EntryStore,
	vecStore store.VectorStore,
	embedder embed.Embedder,
	items store.CompileItemStore,
	bp *BackpressureController,
	chunkStore store.ChunkStore,
	chunkSize int,
	chunkOverlap int,
	db store.DBHandle,
	progress *Progress,
	cfg *config.Config,
	guard *ModelErrorGuard,
	extractOpts ...extract.ExtractOpts,
) (indexed, embedded int, embedFailed bool) {
	exOpts := extract.WithContext(ctx, extractOpts...)

	// Step 1: FTS5 index any sources not yet indexed
	for _, src := range sources {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if src.PassIndexed {
			continue
		}

		// Skip if a compiled entry already exists
		if existing, _ := memStore.Get(src.SourcePath); existing != nil {
			if err := items.MarkPass(src.SourcePath, "indexed"); err != nil {
				log.Warn("mark pass failed", "path", src.SourcePath, "pass", "indexed", "error", err)
			}
			indexed++
			continue
		}

		absPath := resolveSourcePath(projectDir, src.SourcePath)
		content, err := extract.Extract(absPath, src.FileType, exOpts...)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				break
			}
			log.Warn("tier 1 index: extract failed", "path", src.SourcePath, "error", err)
			if merr := items.MarkError(src.SourcePath, err); merr != nil {
				log.Warn("mark error failed", "path", src.SourcePath, "error", merr)
			}
			continue
		}

		// Parse code structure if supported
		entryContent := content.Text
		tags := []string{src.FileType, "tier:1"}
		ext := strings.TrimPrefix(filepath.Ext(src.SourcePath), ".")
		if parserRegistry.Supports(ext) {
			if pr, perr := parserRegistry.Parse(src.SourcePath, []byte(content.Text)); perr == nil && pr != nil {
				entryContent = content.Text + "\n\n---\nStructure:\n" + pr.Structure
				tags = append(tags, "parsed")
				if err := items.MarkPass(src.SourcePath, "parsed"); err != nil {
					log.Warn("mark pass failed", "path", src.SourcePath, "pass", "parsed", "error", err)
				}
			}
		}

		memStore.Add(memory.Entry{
			ID:      "src:" + src.SourcePath,
			Content: entryContent,
			Tags:    tags,
		})
		sourcedate.RecordForSource(memStore, projectDir, src.SourcePath, "")

		if err := items.MarkPass(src.SourcePath, "indexed"); err != nil {
			log.Warn("mark pass failed", "path", src.SourcePath, "pass", "indexed", "error", err)
		}
		indexed++
	}

	// Step 2: Embed (parallel via BackpressureController or fixed semaphore)
	//
	// Issue #218: with no embedder (BM25-only — an officially supported
	// configuration) the embedding pass has NO WORK, not FAILED work. Mark
	// the pass done for every claimed-and-indexed source so pendingWhere(1)
	// stops re-claiming them every compile ("N items → Done: 0/N" churn
	// forever). Two honest limits, NOT a backfill:
	//   - This is churn-stop, not vector generation: reconcile never
	//     backfills summary or src: vectors (only articles), so docs
	//     compiled BM25-only keep no source vectors until an explicit
	//     `--re-embed`.
	//   - Items errored in Step 1 (MarkError'd above) are excluded — they
	//     must stay pending for retry, mirroring the real path's treatment.
	if embedder == nil {
		for _, src := range sources {
			// Mirror the real embed loop's guards: already-done, and the
			// Step-1 extract-errored (MarkError'd) items stay pending for
			// retry — vacuous-but-sticky flags would hide real failures.
			if src.PassEmbedded || src.Error != "" {
				continue
			}
			if err := items.MarkPass(src.SourcePath, "embedded"); err != nil {
				log.Warn("mark pass failed (no embedder)", "path", src.SourcePath, "pass", "embedded", "error", err)
			}
			if progress != nil {
				progress.ItemDone(src.SourcePath, "no embedder")
			}
		}
		return indexed, 0, false
	}

	if chunkSize <= 0 {
		chunkSize = 800
	}

	var wg sync.WaitGroup

	var applyList []*embedPayload

	for _, src := range sources {
		if src.PassEmbedded {
			continue
		}
		applyList = append(applyList, &embedPayload{src: src})
	}

	// Same bounded fallback as the write pass (Gate-2 review): a nil
	// backpressure controller must not mean unbounded goroutines.
	var sem chan struct{}
	if bp == nil {
		maxParallel := 20
		sem = make(chan struct{}, maxParallel)
	}

	for _, payload := range applyList {
		wg.Add(1)

		var release func()
		if bp != nil {
			release = bp.Acquire()
		} else {
			sem <- struct{}{}
			release = func() { <-sem }
		}

		go func(p *embedPayload) {
			defer wg.Done()
			defer release()

			if ctx != nil && ctx.Err() != nil {
				return
			}
			s := p.src
			absPath := resolveSourcePath(projectDir, s.SourcePath)
			content, err := extract.Extract(absPath, s.FileType, exOpts...)
			if err != nil {
				if ctx != nil && ctx.Err() != nil {
					return
				}
				log.Warn("tier 1 embed: extract failed", "path", s.SourcePath, "error", err)
				p.extractErr = err
				if progress != nil {
					progress.ItemError(s.SourcePath, err)
				}
				return
			}

			if content.Text == "" {
				p.empty = true
				if progress != nil {
					progress.ItemDone(s.SourcePath, "empty")
				}
				return
			}

			p.chunks = extract.ChunkText(content.Text, chunkSize, chunkOverlap)
			stageLog, cachedVecs, reused := openStageEmbeds(projectDir, s.SourcePath, stageEmbedsMeta{
				SourceHash:   s.Hash,
				Model:        embedder.Name(),
				Dimensions:   embedder.Dimensions(),
				ChunkSize:    chunkSize,
				ChunkOverlap: chunkOverlap,
				TotalChunks:  len(p.chunks),
			})
			if stageLog != nil {
				defer stageLog.Close()
			}
			if reused > 0 {
				log.Info("tier 1 embed resume", "path", s.SourcePath, "reused", reused, "total_chunks", len(p.chunks))
			} else {
				log.Info("tier 1 embed start", "path", s.SourcePath, "chunks", len(p.chunks))
			}
			if progress != nil {
				progress.ItemStart(fmt.Sprintf("%s (%d/%d chunks)", filepath.Base(s.SourcePath), reused, len(p.chunks)))
			}

			// Embed each chunk sequentially (same pattern as write.go:250-260)
			p.chunkEmbeddings = make([][]float32, len(p.chunks))
			if cachedVecs != nil {
				copy(p.chunkEmbeddings, cachedVecs)
			}
			p.allChunksOK = true
			doneChunks := reused
			for i, c := range p.chunks {
				if p.chunkEmbeddings[i] != nil {
					continue
				}
				if (ctx != nil && ctx.Err() != nil) || (guard != nil && guard.Tripped()) {
					p.allChunksOK = false
					break
				}
				vec, err := embed.EmbedWithContext(ctx, embedder, c.Text)
				if err != nil {
					p.allChunksOK = false
					if ctx != nil && ctx.Err() != nil {
						break
					}
					if bp != nil && llm.IsRateLimitError(err) {
						delay := bp.OnRateLimit()
						log.Warn("embedding rate limited", "delay", delay)
					}
					log.Warn("tier 1 chunk embed failed", "path", s.SourcePath, "chunk", i, "error", err)
					if !isIgnoredAutoEmbedError(cfg, err) {
						p.realEmbedErr = true
						if guard != nil && guard.RecordError(err) {
							p.embedErr = guard.Err()
							break
						}
					}
					continue
				}
				if guard != nil {
					guard.RecordSuccess()
				}
				p.chunkEmbeddings[i] = vec
				if stageLog != nil {
					if aerr := stageLog.Append(i, vec); aerr != nil {
						log.Warn("stage embeds: append failed", "path", s.SourcePath, "chunk", i, "error", aerr)
					}
				}
				if bp != nil {
					bp.OnSuccess()
				}
				doneChunks++
				log.Debug("tier 1 chunk embedded", "path", s.SourcePath, "chunk", doneChunks, "total_chunks", len(p.chunks))
				if doneChunks < len(p.chunks) && (len(p.chunks) <= 20 || doneChunks%10 == 0) {
					if doneChunks%20 == 0 {
						log.Info("tier 1 embed progress", "path", s.SourcePath, "chunk", doneChunks, "total_chunks", len(p.chunks))
					}
					if progress != nil {
						progress.ItemStart(fmt.Sprintf("%s (%d/%d chunks)", filepath.Base(s.SourcePath), doneChunks, len(p.chunks)))
					}
				}
			}

			if p.allChunksOK {
				log.Info("tier 1 embed done", "path", s.SourcePath, "chunks", len(p.chunks))
				if progress != nil {
					progress.ItemDone(s.SourcePath, fmt.Sprintf("%d chunks", len(p.chunks)))
				}
			} else if progress != nil {
				progress.ItemError(s.SourcePath, fmt.Errorf("chunk embedding incomplete (%d chunks)", len(p.chunks)))
			}
		}(payload)
	}

	wg.Wait()

	// Apply phase: sequential, input order (SPEC-04 D3). A cancel observed
	// here stops the loop — remaining sources keep pass_embedded=0, so the
	// next compile's claim resumes them (P1-1).
	for i, p := range applyList {
		if indexApplyHookForTest != nil {
			indexApplyHookForTest(i)
		}
		if (ctx != nil && ctx.Err() != nil) || (guard != nil && guard.Tripped()) {
			log.Warn("tier 1 embed: cancel observed during apply — remaining sources deferred to next compile", "applied", i, "total", len(applyList))
			if guard != nil && guard.Tripped() {
				embedFailed = true
			}
			break
		}
		s := p.src

		if p.extractErr != nil {
			embedFailed = true
			if merr := items.MarkError(s.SourcePath, p.extractErr); merr != nil {
				log.Warn("mark error failed", "path", s.SourcePath, "error", merr)
			}
			continue
		}
		if p.realEmbedErr || p.embedErr != nil {
			embedFailed = true
		}
		if p.empty {
			removeStageEmbeds(projectDir, s.SourcePath)
			continue
		}

		docID := "src:" + s.SourcePath
		allChunksOK := p.allChunksOK

		if chunkStore != nil && db != nil {
			// Clean up legacy whole-document vector
			if err := vecStore.Delete(docID); err != nil {
				log.Warn("tier 1 legacy vector delete failed", "doc", docID, "error", err)
			}

			if err := db.WriteTx(func(tx *sql.Tx) error {
				if err := chunkStore.DeleteDocChunks(tx, docID); err != nil {
					return err
				}

				entries := make([]memory.ChunkEntry, len(p.chunks))
				for i, c := range p.chunks {
					entries[i] = memory.ChunkEntry{
						ChunkID:    fmt.Sprintf("%s:c%d", docID, i),
						ChunkIndex: c.Index,
						Heading:    c.Heading,
						Content:    c.Text,
					}
				}

				if err := chunkStore.IndexChunks(tx, docID, entries); err != nil {
					return err
				}

				for i, emb := range p.chunkEmbeddings {
					if emb != nil {
						if err := vecStore.UpsertChunk(tx, entries[i].ChunkID, docID, emb); err != nil {
							log.Warn("tier 1 chunk vector upsert failed", "chunk", entries[i].ChunkID, "error", err)
						}
					}
				}

				return nil
			}); err != nil {
				log.Error("tier 1 chunk indexing failed", "path", s.SourcePath, "error", err)
				embedFailed = true
				if merr := items.MarkError(s.SourcePath, err); merr != nil {
					log.Warn("mark error failed", "path", s.SourcePath, "error", merr)
				}
				continue
			}
			vecStore.InvalidateChunkCache() // chunk cache invalidation (P1-5): caller-tx writes are invisible to vectors.Store until post-commit
		} else {
			// Fallback: single-vector embed (legacy path when chunk infra unavailable)
			if len(p.chunkEmbeddings) > 0 && p.chunkEmbeddings[0] != nil {
				if err := vecStore.Upsert(docID, p.chunkEmbeddings[0]); err != nil {
					log.Warn("tier 1 single-vector upsert failed", "doc", docID, "error", err)
				}
			} else {
				allChunksOK = false
			}
		}

		if allChunksOK {
			if err := items.MarkPass(s.SourcePath, "embedded"); err != nil {
				log.Warn("mark pass failed", "path", s.SourcePath, "pass", "embedded", "error", err)
			}
			removeStageEmbeds(projectDir, s.SourcePath)
		}
		embedded++
	}
	return indexed, embedded, embedFailed
}
