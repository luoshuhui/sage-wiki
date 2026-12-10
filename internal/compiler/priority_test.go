package compiler

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/store"
)

func TestResolveSourcePriorities(t *testing.T) {
	projectDir := filepath.FromSlash("/workspace/wiki")
	sources := []config.Source{
		{Path: "raw", Priority: 0},
		{Path: filepath.FromSlash("/workspace/notes/ReadItLater_enriched"), Priority: 10},
		{Path: filepath.FromSlash("/workspace/notes"), Priority: 5},
		{Path: "archive", Priority: -1},
	}

	got := ResolveSourcePriorities(projectDir, sources)
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	// Longest prefix first: ../notes/ReadItLater_enriched > ../notes > archive
	if got[0].Prefix != "../notes/ReadItLater_enriched" || got[0].Priority != 10 {
		t.Errorf("got[0] = %+v, want ../notes/ReadItLater_enriched (10)", got[0])
	}
	if got[1].Prefix != "../notes" || got[1].Priority != 5 {
		t.Errorf("got[1] = %+v, want ../notes (5)", got[1])
	}
	if got[2].Prefix != "archive" || got[2].Priority != -1 {
		t.Errorf("got[2] = %+v, want archive (-1)", got[2])
	}
}

func TestCompileItemStore_ClaimPriority(t *testing.T) {
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	items := NewCompileItemStore(db, config.NowUTC)
	for _, p := range []string{
		"../../../工作/a.md",
		"../../../工程/ReadItLater/pdf/b.pdf",
		"../../../工程/ReadItLater_enriched/c.md",
		"../../../工程/ReadItLater_enriched/a.md",
		"raw/d.md",
	} {
		if err := items.Upsert(CompileItem{
			SourcePath: p,
			Hash:       "h",
			FileType:   "article",
			Tier:       3,
		}); err != nil {
			t.Fatal(err)
		}
	}

	items.SetSourcePriorities([]store.SourcePriority{
		{Prefix: "../../../工程/ReadItLater_enriched", Priority: 10},
		{Prefix: "../../../工作", Priority: -1},
	})

	claimed, err := items.Claim(3, "w1", time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"../../../工程/ReadItLater_enriched/a.md",
		"../../../工程/ReadItLater_enriched/c.md",
		"../../../工程/ReadItLater/pdf/b.pdf",
		"raw/d.md",
		"../../../工作/a.md",
	}
	if len(claimed) != len(want) {
		t.Fatalf("len(claimed) = %d, want %d", len(claimed), len(want))
	}
	for i, w := range want {
		if claimed[i].SourcePath != w {
			t.Errorf("claimed[%d] = %q, want %q", i, claimed[i].SourcePath, w)
		}
	}
}
