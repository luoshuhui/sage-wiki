package compiler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/vectors"
)

type cancelAtNEmbedder struct {
	cancelAt int32
	cancel   context.CancelFunc
	calls    atomic.Int32
}

func (e *cancelAtNEmbedder) Embed(text string) ([]float32, error) {
	n := e.calls.Add(1)
	if e.cancelAt > 0 && n == e.cancelAt && e.cancel != nil {
		e.cancel()
		return nil, context.Canceled
	}
	return []float32{float32(n) * 0.01, 0.5, 0.25, 0.75}, nil
}

func (e *cancelAtNEmbedder) Dimensions() int { return 4 }
func (e *cancelAtNEmbedder) Name() string    { return "mock-reembed" }

func TestReEmbed_BatchedFlushCheckpointAndResume(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, ".sage", "wiki.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	memStore := memory.NewStore(db)
	chunkStore := memory.NewChunkStore(db)

	// Seed 2 entries and 25 chunks (> reembedFlushBatch=20) so Phase 2 flushes at least once before cancel.
	for i := 0; i < 2; i++ {
		if err := memStore.Add(memory.Entry{
			ID:      fmt.Sprintf("concept:c%d", i),
			Content: fmt.Sprintf("Entry content %d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WriteTx(func(tx *sql.Tx) error {
		chunks := make([]memory.ChunkEntry, 25)
		for i := 0; i < 25; i++ {
			chunks[i] = memory.ChunkEntry{
				ChunkID:    fmt.Sprintf("doc:c%d", i),
				ChunkIndex: i,
				Content:    fmt.Sprintf("Chunk body %d", i),
			}
		}
		return chunkStore.IndexChunks(tx, "doc", chunks)
	}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Run 1: cancel on embed call 25 (after 2 entries + 22 chunks -> first batch of 20 flushed + 2 flushed on cancel).
	ctx1, cancel1 := context.WithCancel(context.Background())
	emb1 := &cancelAtNEmbedder{cancelAt: 25, cancel: cancel1}
	prog1 := NewProgress()
	evCh, unsub := prog1.Subscribe(128)
	defer unsub()

	n1, err1 := reEmbedWithEmbedder(ctx1, dir, nil, emb1, prog1)
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("run 1 err = %v, want context.Canceled", err1)
	}
	if n1 != 24 {
		t.Fatalf("run 1 embedded = %d, want 24 (2 entries + 22 chunks)", n1)
	}
	if _, err := os.Stat(reembedCheckpointPath(dir)); err != nil {
		t.Fatalf("expected reembed checkpoint on disk after cancel: %v", err)
	}

	var sawEntryPhase, sawChunkPhase bool
drain:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "phase" && ev.Phase == "Re-embed entries" {
				sawEntryPhase = true
			}
			if ev.Type == "phase" && ev.Phase == "Re-embed chunks" {
				sawChunkPhase = true
			}
		default:
			break drain
		}
	}
	if !sawEntryPhase || !sawChunkPhase {
		t.Fatalf("expected progress events for both phases: entries=%v chunks=%v", sawEntryPhase, sawChunkPhase)
	}

	// Verify the 22 chunks were actually persisted to SQLite before cancel returned.
	dbCheck, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var vecCountBefore int
	if err := dbCheck.ReadDB().QueryRow("SELECT COUNT(*) FROM vec_chunks").Scan(&vecCountBefore); err != nil {
		t.Fatal(err)
	}
	dbCheck.Close()
	if vecCountBefore != 22 {
		t.Fatalf("persisted vec_chunks after cancel = %d, want 22", vecCountBefore)
	}

	// Run 2: resume must embed ONLY the remaining 3 chunks (0 entries, 3 chunks).
	emb2 := &cancelAtNEmbedder{}
	n2, err2 := reEmbedWithEmbedder(context.Background(), dir, nil, emb2, nil)
	if err2 != nil {
		t.Fatalf("run 2 err = %v", err2)
	}
	if n2 != 3 || emb2.calls.Load() != 3 {
		t.Fatalf("run 2 embedded=%d calls=%d, want 3", n2, emb2.calls.Load())
	}
	if _, err := os.Stat(reembedCheckpointPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("expected reembed checkpoint deleted after completion, err=%v", err)
	}

	dbCheck2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck2.Close()
	var vecCountAfter int
	if err := dbCheck2.ReadDB().QueryRow("SELECT COUNT(*) FROM vec_chunks").Scan(&vecCountAfter); err != nil {
		t.Fatal(err)
	}
	if vecCountAfter != 25 {
		t.Fatalf("persisted vec_chunks after resume = %d, want 25", vecCountAfter)
	}
}

func TestBackfillChunks_CheckpointResumeAndProgress(t *testing.T) {
	db, cleanup := setupTestDB(t)
	defer cleanup()

	projectDir := t.TempDir()
	const outputDir = "wiki"
	for _, name := range []string{"doc-a", "doc-b", "doc-c"} {
		dir := filepath.Join(projectDir, outputDir, "concepts")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".md"), []byte("# "+name+"\n\nShort content for "+name+"."), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	chunkStore := memory.NewChunkStore(db)
	vecStore := vectors.NewStore(db)

	// Run 1: cancel on doc-b (embed call 2); doc-a is committed and checkpointed.
	ctx1, cancel1 := context.WithCancel(context.Background())
	emb1 := &cancelAtNEmbedder{cancelAt: 2, cancel: cancel1}
	prog1 := NewProgress()
	evCh, unsub := prog1.Subscribe(32)
	defer unsub()

	_, err1 := BackfillChunksWithContext(ctx1, projectDir, outputDir, 200, 0, chunkStore, vecStore, emb1, db, prog1)
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("run 1 err = %v, want context.Canceled", err1)
	}
	if _, err := os.Stat(reindexCheckpointPath(projectDir)); err != nil {
		t.Fatalf("expected reindex checkpoint after cancel: %v", err)
	}

	var sawDocADone bool
drain:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "item" && ev.Status == "done" && ev.Item == "concept:doc-a" {
				sawDocADone = true
			}
		default:
			break drain
		}
	}
	if !sawDocADone {
		t.Fatal("expected live ItemDone event for concept:doc-a before cancel")
	}

	// Run 2: resume must skip doc-a and embed only doc-b and doc-c (2 embed calls).
	emb2 := &cancelAtNEmbedder{}
	res2, err2 := BackfillChunksWithContext(context.Background(), projectDir, outputDir, 200, 0, chunkStore, vecStore, emb2, db, nil)
	if err2 != nil {
		t.Fatalf("run 2 err = %v", err2)
	}
	if res2.Articles != 3 {
		t.Fatalf("run 2 articles = %d, want 3", res2.Articles)
	}
	if emb2.calls.Load() != 2 {
		t.Fatalf("run 2 embed calls = %d, want 2 (doc-a skipped via checkpoint)", emb2.calls.Load())
	}
	if _, err := os.Stat(reindexCheckpointPath(projectDir)); !os.IsNotExist(err) {
		t.Fatalf("expected reindex checkpoint removed after completion, err=%v", err)
	}
}
