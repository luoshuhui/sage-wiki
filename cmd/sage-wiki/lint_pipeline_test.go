package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/spf13/cobra"
	"github.com/xoai/sage-wiki/internal/compiler"
	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/internal/wiki"
	"github.com/xoai/sage-wiki/pkg/engine"
)

func TestParseSelection(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		max     int
		want    []int
		wantErr bool
	}{
		{name: "empty cancels", input: "", max: 5, want: nil},
		{name: "quit cancels", input: "q", max: 5, want: nil},
		{name: "all lowercase", input: "all", max: 3, want: []int{0, 1, 2}},
		{name: "all uppercase", input: "ALL", max: 2, want: []int{0, 1}},
		{name: "single item", input: "2", max: 4, want: []int{1}},
		{name: "comma list unsorted dedup", input: "3, 1, 3", max: 4, want: []int{0, 2}},
		{name: "range", input: "2-4", max: 5, want: []int{1, 2, 3}},
		{name: "mixed range and single", input: "1,3-4", max: 5, want: []int{0, 2, 3}},
		{name: "out of range zero", input: "0", max: 3, wantErr: true},
		{name: "out of range high", input: "6", max: 5, wantErr: true},
		{name: "reversed range", input: "4-2", max: 5, wantErr: true},
		{name: "invalid token", input: "abc", max: 5, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compiler.ParseSelection(tc.input, tc.max)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseSelection(%q, %d) = %v, want %v", tc.input, tc.max, got, tc.want)
			}
		})
	}
}

func TestRunLintPipeline_WriteRepairRequiresWorkspaceLock(t *testing.T) {
	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "test", "gpt-4o-mini"); err != nil {
		t.Fatal(err)
	}
	// Seed a ghost compile_item so lint pipeline finds 1 repairable anomaly.
	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	items := compiler.NewCompileItemStore(db, config.NowUTC)
	if err := items.Upsert(store.CompileItem{SourcePath: "raw/missing.md", Hash: "h", Tier: 3}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	unlock, err := engine.AcquireWorkspaceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	prevDir := projectDir
	projectDir = dir
	t.Cleanup(func() { projectDir = prevDir })

	makeCmd := func(dryRun, all bool) *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().Bool("dry-run", dryRun, "")
		cmd.Flags().Bool("all", all, "")
		cmd.Flags().Bool("reset-only", true, "")
		cmd.SetOut(&bytes.Buffer{})
		return cmd
	}

	// Dry-run stays read-only and succeeds even while locked.
	if err := runLintPipeline(makeCmd(true, false), nil); err != nil {
		t.Fatalf("dry-run should not require workspace lock, got: %v", err)
	}
	// Write repair (--all) must fail with ErrLocked when another process holds the lock.
	err = runLintPipeline(makeCmd(false, true), nil)
	if !errors.Is(err, engine.ErrLocked) {
		t.Fatalf("write repair under active lock = %v, want engine.ErrLocked", err)
	}
	// Ensure config dir exists so no unused import warning on os.
	if _, statErr := os.Stat(filepath.Join(dir, "config.yaml")); statErr != nil {
		t.Fatal(statErr)
	}
}
