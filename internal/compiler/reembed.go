package compiler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/internal/vectors"
)

const reembedFlushBatch = 20

type reembedCheckpoint struct {
	Model            string   `json:"model"`
	Dimensions       int      `json:"dimensions"`
	CompletedEntries []string `json:"completed_entries,omitempty"`
	CompletedChunks  []string `json:"completed_chunks,omitempty"`
}

func reembedCheckpointPath(projectDir string) string {
	return filepath.Join(projectDir, ".sage", "reembed-checkpoint.json")
}

func loadReembedCheckpoint(projectDir, model string, dims int) reembedCheckpoint {
	if projectDir == "" {
		return reembedCheckpoint{Model: model, Dimensions: dims}
	}
	data, err := os.ReadFile(reembedCheckpointPath(projectDir))
	if err != nil {
		return reembedCheckpoint{Model: model, Dimensions: dims}
	}
	var cp reembedCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return reembedCheckpoint{Model: model, Dimensions: dims}
	}
	if cp.Model != model || cp.Dimensions != dims {
		return reembedCheckpoint{Model: model, Dimensions: dims}
	}
	return cp
}

func saveReembedCheckpoint(projectDir string, cp reembedCheckpoint) error {
	if projectDir == "" {
		return nil
	}
	p := reembedCheckpointPath(projectDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, data, 0o644)
}

func removeReembedCheckpoint(projectDir string) {
	if projectDir == "" {
		return
	}
	_ = os.Remove(reembedCheckpointPath(projectDir))
}

// ReEmbed regenerates vector embeddings for all FTS5 entries and chunks
// without re-summarizing or recompiling. backend may be nil (legacy sqlite
// open); when set, the caller retains ownership (P2-1 T16).
func ReEmbed(projectDir string, backend store.Backend) (int, error) {
	return ReEmbedWithOpts(context.Background(), projectDir, backend, nil)
}

// ReEmbedWithOpts behaves like ReEmbed with cancellation, batched chunk
// transactions, resumable checkpointing (.sage/reembed-checkpoint.json), and
// live progress reporting.
func ReEmbedWithOpts(ctx context.Context, projectDir string, backend store.Backend, progress *Progress) (int, error) {
	cfg, err := config.Load(filepath.Join(projectDir, "config.yaml"))
	if err != nil {
		return 0, fmt.Errorf("re-embed: load config: %w", err)
	}

	embedder := embed.NewFromConfig(cfg)
	if embedder == nil {
		return 0, fmt.Errorf("re-embed: no embedding provider available")
	}

	return reEmbedWithEmbedder(ctx, projectDir, backend, embedder, progress)
}

func reEmbedWithEmbedder(ctx context.Context, projectDir string, backend store.Backend, embedder embed.Embedder, progress *Progress) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// compiler cannot import storedial (cycle) — the Backend is injected by
	// leaf callers; nil keeps the legacy sqlite open byte-identical.
	var db store.DBHandle
	if backend != nil {
		db = backend
	} else {
		sdb, err := storage.Open(filepath.Join(projectDir, ".sage", "wiki.db"))
		if err != nil {
			return 0, fmt.Errorf("re-embed: open db: %w", err)
		}
		defer sdb.Close()
		db = sdb
	}

	var memStore store.EntryStore
	var vecStore store.VectorStore
	var chunkStore store.ChunkStore
	if backend != nil {
		memStore = backend.Entries()
		vecStore = backend.Vectors()
		chunkStore = backend.Chunks()
	} else {
		memStore = memory.NewStore(db)
		vecStore = vectors.NewStore(db)
		chunkStore = memory.NewChunkStore(db)
	}

	cp := loadReembedCheckpoint(projectDir, embedder.Name(), embedder.Dimensions())
	doneEntries := make(map[string]bool, len(cp.CompletedEntries))
	for _, id := range cp.CompletedEntries {
		doneEntries[id] = true
	}
	doneChunks := make(map[string]bool, len(cp.CompletedChunks))
	for _, id := range cp.CompletedChunks {
		doneChunks[id] = true
	}

	// Phase 1: entry-level vectors
	storeEntries, err := memStore.ListAll()
	if err != nil {
		return 0, fmt.Errorf("re-embed: query entries: %w", err)
	}

	log.Info("re-embedding entries", "count", len(storeEntries), "resumed", len(doneEntries), "provider", embedder.Name())
	if progress != nil && len(storeEntries) > 0 {
		progress.StartPhase("Re-embed entries", len(storeEntries))
	}

	embedded := 0
	entryFailures := 0
	entryDirty := 0
	totalEntries := len(storeEntries)
	for i, e := range storeEntries {
		if ctx.Err() != nil {
			if entryDirty > 0 {
				_ = saveReembedCheckpoint(projectDir, cp)
			}
			if progress != nil && totalEntries > 0 {
				progress.EndPhase()
			}
			return embedded, ctx.Err()
		}
		if doneEntries[e.ID] {
			if progress != nil {
				progress.ItemDone(e.ID, "cached")
			}
			continue
		}
		if progress != nil {
			progress.ItemStart(e.ID)
		}
		vec, err := embed.EmbedWithContext(ctx, embedder, e.Content)
		if err != nil {
			if ctx.Err() != nil {
				if entryDirty > 0 {
					_ = saveReembedCheckpoint(projectDir, cp)
				}
				if progress != nil && totalEntries > 0 {
					progress.EndPhase()
				}
				return embedded, ctx.Err()
			}
			entryFailures++
			log.Warn("embedding failed", "progress", fmt.Sprintf("%d/%d", i+1, totalEntries), "id", e.ID, "error", err)
			if progress != nil {
				progress.ItemError(e.ID, err)
			}
			continue
		}
		if err := vecStore.Upsert(e.ID, vec); err != nil {
			entryFailures++
			log.Warn("vector upsert failed", "id", e.ID, "error", err)
			if progress != nil {
				progress.ItemError(e.ID, err)
			}
			continue
		}
		embedded++
		doneEntries[e.ID] = true
		cp.CompletedEntries = append(cp.CompletedEntries, e.ID)
		entryDirty++
		if entryDirty >= reembedFlushBatch {
			if serr := saveReembedCheckpoint(projectDir, cp); serr != nil {
				log.Warn("re-embed: save checkpoint failed", "error", serr)
			}
			entryDirty = 0
		}
		if progress != nil {
			progress.ItemDone(e.ID, "embedded")
		}
		log.Info("embedded", "progress", fmt.Sprintf("%d/%d", i+1, totalEntries), "id", e.ID)
	}
	if entryDirty > 0 {
		if serr := saveReembedCheckpoint(projectDir, cp); serr != nil {
			log.Warn("re-embed: save checkpoint failed", "error", serr)
		}
	}
	if progress != nil && totalEntries > 0 {
		progress.EndPhase()
	}

	log.Info("re-embedding entries complete", "embedded", embedded, "failed", entryFailures, "total", totalEntries)

	// Phase 2: re-embed chunk-level vectors in short batched transactions so
	// remote embedder calls never hold SQLite's write lock and completed batches
	// survive crashes or cancellation.
	storeChunks, err := chunkStore.ListAll()
	if err != nil {
		return embedded, fmt.Errorf("re-embed: query chunks: %w", err)
	}

	if len(storeChunks) == 0 {
		if entryFailures == 0 && ctx.Err() == nil {
			removeReembedCheckpoint(projectDir)
		}
		return embedded, nil
	}

	log.Info("re-embedding chunks", "count", len(storeChunks), "resumed", len(doneChunks), "provider", embedder.Name())
	if progress != nil {
		progress.StartPhase("Re-embed chunks", len(storeChunks))
	}

	type pendingChunkVec struct {
		chunkID string
		docID   string
		vec     []float32
	}
	pending := make([]pendingChunkVec, 0, reembedFlushBatch)
	chunkOK := 0
	chunkFailures := 0

	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		if err := db.WriteTx(func(tx *sql.Tx) error {
			for _, item := range pending {
				if err := vecStore.UpsertChunk(tx, item.chunkID, item.docID, item.vec); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("re-embed: commit chunk batch: %w", err)
		}
		vecStore.InvalidateChunkCache()
		for _, item := range pending {
			doneChunks[item.chunkID] = true
			cp.CompletedChunks = append(cp.CompletedChunks, item.chunkID)
		}
		chunkOK += len(pending)
		pending = pending[:0]
		if serr := saveReembedCheckpoint(projectDir, cp); serr != nil {
			log.Warn("re-embed: save checkpoint failed", "error", serr)
		}
		return nil
	}

	totalChunks := len(storeChunks)
	for i, c := range storeChunks {
		if ctx.Err() != nil {
			_ = flushPending()
			if progress != nil {
				progress.EndPhase()
			}
			return embedded + chunkOK, ctx.Err()
		}
		if doneChunks[c.ChunkID] {
			if progress != nil {
				progress.ItemDone(c.ChunkID, "cached")
			}
			continue
		}
		if progress != nil {
			progress.ItemStart(c.ChunkID)
		}
		vec, err := embed.EmbedWithContext(ctx, embedder, c.Content)
		if err != nil {
			if ctx.Err() != nil {
				_ = flushPending()
				if progress != nil {
					progress.EndPhase()
				}
				return embedded + chunkOK, ctx.Err()
			}
			chunkFailures++
			log.Warn("chunk embedding failed", "progress", fmt.Sprintf("%d/%d", i+1, totalChunks), "chunk", c.ChunkID, "error", err)
			if progress != nil {
				progress.ItemError(c.ChunkID, err)
			}
			continue
		}
		pending = append(pending, pendingChunkVec{chunkID: c.ChunkID, docID: c.DocID, vec: vec})
		if progress != nil {
			progress.ItemDone(c.ChunkID, "embedded")
		}
		if len(pending) >= reembedFlushBatch {
			if err := flushPending(); err != nil {
				if progress != nil {
					progress.EndPhase()
				}
				return embedded + chunkOK, err
			}
			log.Info("chunk re-embedding progress", "done", i+1, "total", totalChunks, "embedded", chunkOK)
		}
	}
	if err := flushPending(); err != nil {
		if progress != nil {
			progress.EndPhase()
		}
		return embedded + chunkOK, err
	}
	if progress != nil {
		progress.EndPhase()
	}

	if entryFailures == 0 && chunkFailures == 0 && ctx.Err() == nil {
		removeReembedCheckpoint(projectDir)
	}
	log.Info("chunk re-embedding complete", "embedded", chunkOK, "failed", chunkFailures, "total", totalChunks)
	return embedded + chunkOK, nil
}
