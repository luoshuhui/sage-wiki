package compiler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/vectors"
)

type failAfterNEmbedder struct {
	failAt int32
	calls  atomic.Int32
}

func (e *failAfterNEmbedder) Embed(text string) ([]float32, error) {
	n := e.calls.Add(1)
	if e.failAt > 0 && n >= e.failAt {
		return nil, errors.New("injected embed error")
	}
	v := float32(n) / 10.0
	return []float32{v, 1.0 - v, 0.25, 0.75}, nil
}

func (e *failAfterNEmbedder) Dimensions() int { return 4 }
func (e *failAfterNEmbedder) Name() string    { return "mock-stage-embedder" }

func TestStageEmbedsLog_RoundTripTruncatedTailAndMismatch(t *testing.T) {
	dir := t.TempDir()
	meta := stageEmbedsMeta{
		SourceHash:   "hash-1",
		Model:        "mock-model",
		Dimensions:   4,
		ChunkSize:    100,
		ChunkOverlap: 0,
		TotalChunks:  4,
	}

	lg, cached, reused := openStageEmbeds(dir, "raw/book.md", meta)
	if lg == nil || cached != nil || reused != 0 {
		t.Fatalf("initial open: lg=%v cached=%v reused=%d", lg, cached, reused)
	}
	if err := lg.Append(0, []float32{1, 2, 3, 4}); err != nil {
		t.Fatalf("append 0: %v", err)
	}
	if err := lg.Append(1, []float32{5, 6, 7, 8}); err != nil {
		t.Fatalf("append 1: %v", err)
	}
	lg.Close()

	// Append partial/corrupt tail bytes to simulate mid-write crash.
	p := stageEmbedsPath(dir, "raw/book.md")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{0x02, 0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00, 0xAA, 0xBB})
	_ = f.Close()

	// Re-open: must recover chunks 0 and 1, discard truncated tail, and allow appending chunk 2.
	lg2, cached2, reused2 := openStageEmbeds(dir, "raw/book.md", meta)
	if lg2 == nil || reused2 != 2 {
		t.Fatalf("reopen after crash: lg=%v reused=%d, want 2", lg2, reused2)
	}
	if cached2[0][0] != 1 || cached2[1][3] != 8 || cached2[2] != nil {
		t.Fatalf("unexpected recovered vectors: %+v", cached2)
	}
	if err := lg2.Append(2, []float32{9, 10, 11, 12}); err != nil {
		t.Fatalf("append 2 after recovery: %v", err)
	}
	lg2.Close()

	lg3, cached3, reused3 := openStageEmbeds(dir, "raw/book.md", meta)
	if reused3 != 3 || cached3[2][0] != 9 {
		t.Fatalf("reopen after append 2: reused=%d cached2=%v", reused3, cached3[2])
	}
	lg3.Close()

	// Changing hash must reset the log cleanly.
	meta2 := meta
	meta2.SourceHash = "hash-2"
	lg4, cached4, reused4 := openStageEmbeds(dir, "raw/book.md", meta2)
	if lg4 == nil || cached4 != nil || reused4 != 0 {
		t.Fatalf("hash change must reset log: reused=%d", reused4)
	}
	lg4.Close()
}

func TestIndexAndEmbedSources_StageCheckpointResume(t *testing.T) {
	db, cleanup := setupTestDB(t)
	defer cleanup()

	memStore := memory.NewStore(db)
	vecStore := vectors.NewStore(db)
	chunkStore := memory.NewChunkStore(db)
	items := NewCompileItemStore(db, config.NowUTC)

	dir := t.TempDir()
	srcPath := "raw/longbook.md"
	if err := os.MkdirAll(filepath.Join(dir, "raw"), 0o755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for i := 0; i < 60; i++ {
		sb.WriteString(fmt.Sprintf("Paragraph %d: The quick brown fox jumps over the lazy dog repeatedly to create multiple distinct text chunks.\n\n", i))
	}
	if err := os.WriteFile(filepath.Join(dir, srcPath), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	item := CompileItem{
		SourcePath: srcPath,
		Hash:       "longbook-hash-v1",
		FileType:   "md",
		Tier:       1,
		SourceType: "compiler",
	}
	if err := items.Upsert(item); err != nil {
		t.Fatal(err)
	}

	// Run 1: embedder fails starting on call 3 (chunks 0 and 1 succeed, rest fail).
	emb1 := &failAfterNEmbedder{failAt: 3}
	guard1 := NewModelErrorGuard(1, nil)
	_, _, embedFailed := indexAndEmbedSourcesWithGuard(
		context.Background(),
		dir,
		[]CompileItem{item},
		memStore, vecStore, emb1, items, nil, chunkStore, 120, 0, db, nil, nil, guard1,
	)
	if !embedFailed {
		t.Fatal("expected run 1 to report embedFailed=true")
	}
	gotItem1, err := items.GetByPath(srcPath)
	if err != nil || gotItem1 == nil {
		t.Fatalf("GetByPath after run 1: %v", err)
	}
	if gotItem1.PassEmbedded {
		t.Fatal("pass_embedded must remain false after partial failure")
	}
	if _, err := os.Stat(stageEmbedsPath(dir, srcPath)); err != nil {
		t.Fatalf("expected stage-embeds checkpoint file on disk after partial failure: %v", err)
	}

	// Run 2: healthy embedder resumes; chunks 0 and 1 must be reused from stage-embeds.
	emb2 := &failAfterNEmbedder{failAt: 0}
	_, _, embedFailed2 := indexAndEmbedSourcesWithGuard(
		context.Background(),
		dir,
		[]CompileItem{*gotItem1},
		memStore, vecStore, emb2, items, nil, chunkStore, 120, 0, db, nil, nil, NewModelErrorGuard(3, nil),
	)
	if embedFailed2 {
		t.Fatal("expected run 2 to succeed")
	}
	gotItem2, err := items.GetByPath(srcPath)
	if err != nil || gotItem2 == nil || !gotItem2.PassEmbedded {
		t.Fatalf("expected pass_embedded=true after resume, got %+v err=%v", gotItem2, err)
	}
	if _, err := os.Stat(stageEmbedsPath(dir, srcPath)); !os.IsNotExist(err) {
		t.Fatalf("expected stage-embeds file cleaned up after completion, err=%v", err)
	}

	var totalChunks, totalVecs int
	if err := db.ReadDB().QueryRow("SELECT COUNT(*) FROM chunks_meta WHERE doc_id = ?", "src:"+srcPath).Scan(&totalChunks); err != nil {
		t.Fatal(err)
	}
	if err := db.ReadDB().QueryRow("SELECT COUNT(*) FROM vec_chunks WHERE doc_id = ?", "src:"+srcPath).Scan(&totalVecs); err != nil {
		t.Fatal(err)
	}
	if totalChunks < 4 || totalVecs != totalChunks {
		t.Fatalf("totalChunks=%d totalVecs=%d, want >=4 and equal", totalChunks, totalVecs)
	}
	if int(emb2.calls.Load()) != totalChunks-2 {
		t.Fatalf("resume embed calls = %d, want %d (2 chunks reused from checkpoint)", emb2.calls.Load(), totalChunks-2)
	}
}
