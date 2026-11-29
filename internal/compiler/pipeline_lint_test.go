package compiler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/vectors"
	"github.com/xoai/sage-wiki/internal/wiki"
)

func setupPipelineLintProject(t *testing.T) (string, *storage.DB, *httptest.Server) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"embedding": []float32{0.1, 0.2, 0.3, 0.4}}},
			})
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		messages, _ := body["messages"].([]any)
		lastMsg := ""
		if len(messages) > 0 {
			if m, ok := messages[len(messages)-1].(map[string]any); ok {
				lastMsg, _ = m["content"].(string)
			}
		}
		var content string
		switch {
		case strings.Contains(lastMsg, "concept extraction system"):
			content = `[{"name": "repaired-concept", "aliases": [], "sources": ["raw/zero.md"], "type": "concept"}]`
		case strings.Contains(lastMsg, "wiki author writing a comprehensive article"):
			content = "---\nconcept: repaired-concept\n---\n\n# Repaired Concept\n\nArticle generated during repair."
		default:
			content = "## Key claims\n\nRepaired summary content for test source document.\n\n## Concepts\n\nrepaired-concept: A concept restored by repair."
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"model":   "gpt-4o-mini",
			"usage":   map[string]int{"total_tokens": 50},
		})
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "lint-test", "gpt-4o-mini"); err != nil {
		t.Fatalf("InitGreenfield: %v", err)
	}
	cfgYAML := `version: 1
project: lint-test
sources:
  - path: raw
    type: auto
    watch: true
output: wiki
api:
  provider: openai
  api_key: sk-test
  base_url: ` + srv.URL + `
models:
  summarize: gpt-4o-mini
  extract: gpt-4o-mini
  write: gpt-4o-mini
compiler:
  max_parallel: 1
  auto_commit: false
  summary_max_tokens: 500
  default_tier: 3
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"raw", "wiki/summaries", "wiki/concepts"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	return dir, db, srv
}

func TestLintPipeline_DetectsAnomalies(t *testing.T) {
	dir, db, _ := setupPipelineLintProject(t)

	for _, name := range []string{"ok.md", "zero.md", "missing_sum.md", "failed.md", "pending_untouched.md"} {
		if err := os.WriteFile(filepath.Join(dir, "raw", name), []byte("# "+name+"\n\nBody text for "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sumOK := filepath.Join(dir, "wiki/summaries/raw-ok.md")
	sumZero := filepath.Join(dir, "wiki/summaries/raw-zero.md")
	artOK := filepath.Join(dir, "wiki/concepts/ok-concept.md")
	if err := os.WriteFile(sumOK, []byte("summary ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sumZero, []byte("summary zero"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artOK, []byte("# Ok Concept"), 0o644); err != nil {
		t.Fatal(err)
	}

	memStore := memory.NewStore(db)
	vecStore := vectors.NewStore(db)
	for _, p := range []string{"raw/ok.md", "raw/zero.md", "raw/missing_sum.md"} {
		if err := memStore.Add(memory.Entry{ID: "src:" + p, Content: "indexed body"}); err != nil {
			t.Fatal(err)
		}
		if err := vecStore.Upsert("src:"+p, []float32{0.1, 0.2, 0.3, 0.4}); err != nil {
			t.Fatal(err)
		}
	}

	mfPath := filepath.Join(dir, ".manifest.json")
	mf, err := manifest.Load(mfPath)
	if err != nil {
		t.Fatal(err)
	}
	mf.SetNow(config.NowUTC)
	mf.AddSource("raw/ok.md", "h-ok", "markdown", 20)
	mf.MarkCompiled("raw/ok.md", "wiki/summaries/raw-ok.md", []string{"ok-concept"})
	mf.AddConcept("ok-concept", "wiki/concepts/ok-concept.md", []string{"raw/ok.md"})
	mf.AddSource("raw/zero.md", "h-zero", "markdown", 20)
	mf.MarkCompiled("raw/zero.md", "wiki/summaries/raw-zero.md", nil)
	if err := mf.Save(mfPath); err != nil {
		t.Fatal(err)
	}

	items := NewCompileItemStore(db, config.NowUTC)
	seedItems := []CompileItem{
		{
			SourcePath: "raw/ok.md", Hash: "h-ok", FileType: "markdown", SizeBytes: 20, Tier: 3,
			PassIndexed: true, PassEmbedded: true, PassSummarized: true, PassExtracted: true, PassWritten: true,
			SummaryPath: "wiki/summaries/raw-ok.md", Status: "done",
		},
		{
			SourcePath: "raw/zero.md", Hash: "h-zero", FileType: "markdown", SizeBytes: 20, Tier: 3,
			PassIndexed: true, PassEmbedded: true, PassSummarized: true, PassExtracted: true, PassWritten: true,
			SummaryPath: "wiki/summaries/raw-zero.md", Status: "done",
		},
		{
			SourcePath: "raw/missing_sum.md", Hash: "h-ms", FileType: "markdown", SizeBytes: 20, Tier: 3,
			PassIndexed: true, PassEmbedded: true, PassSummarized: true, PassExtracted: false, PassWritten: false,
			SummaryPath: "wiki/summaries/raw-missing_sum.md", Status: "done",
		},
		{
			SourcePath: "raw/failed.md", Hash: "h-fail", FileType: "markdown", SizeBytes: 20, Tier: 3,
			Error: "upstream 429", ErrorCount: 3, Status: "failed",
		},
		{
			SourcePath: "raw/pending_untouched.md", Hash: "h-pend", FileType: "markdown", SizeBytes: 20, Tier: 3,
			Status: "pending",
		},
	}
	for _, it := range seedItems {
		if err := items.Upsert(it); err != nil {
			t.Fatalf("Upsert %s: %v", it.SourcePath, err)
		}
		if it.Status == "done" || it.Status == "failed" {
			if _, err := db.WriteDB().Exec("UPDATE compile_items SET status = ? WHERE source_path = ?", it.Status, it.SourcePath); err != nil {
				t.Fatal(err)
			}
		}
	}

	report, err := LintPipeline(dir)
	if err != nil {
		t.Fatalf("LintPipeline: %v", err)
	}

	if report.TotalItems != 5 {
		t.Fatalf("TotalItems = %d, want 5", report.TotalItems)
	}
	if len(report.Findings) != 3 {
		t.Fatalf("len(Findings) = %d, want 3; got %+v", len(report.Findings), report.Findings)
	}

	byPath := make(map[string]PipelineFinding, len(report.Findings))
	for _, f := range report.Findings {
		byPath[f.SourcePath] = f
	}
	if _, ok := byPath["raw/ok.md"]; ok {
		t.Error("healthy item raw/ok.md should not be flagged")
	}
	if _, ok := byPath["raw/pending_untouched.md"]; ok {
		t.Error("untouched pending item raw/pending_untouched.md should not be flagged")
	}
	if z, ok := byPath["raw/zero.md"]; !ok || z.Issues[0].Rule != "zero_concepts_extracted" {
		t.Errorf("expected zero_concepts_extracted for raw/zero.md, got %+v", z)
	}
	if ms, ok := byPath["raw/missing_sum.md"]; !ok || !hasAnyPass(ms.ResetPasses, "summarized") {
		t.Errorf("expected missing_summary reset for raw/missing_sum.md, got %+v", ms)
	}
	if fl, ok := byPath["raw/failed.md"]; !ok || fl.Issues[0].Rule != "failed_status" {
		t.Errorf("expected failed_status for raw/failed.md, got %+v", fl)
	}
}

func TestRepairPipelineIssues_OnlyTouchesSelected(t *testing.T) {
	dir, db, _ := setupPipelineLintProject(t)

	for _, name := range []string{"zero.md", "failed.md", "pending.md"} {
		if err := os.WriteFile(filepath.Join(dir, "raw", name), []byte("# "+name+"\n\nRepaired body text."), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "wiki/summaries/raw-zero.md"), []byte("existing zero summary"), 0o644); err != nil {
		t.Fatal(err)
	}

	memStore := memory.NewStore(db)
	vecStore := vectors.NewStore(db)
	if err := memStore.Add(memory.Entry{ID: "src:raw/zero.md", Content: "indexed body"}); err != nil {
		t.Fatal(err)
	}
	if err := vecStore.Upsert("src:raw/zero.md", []float32{0.1, 0.2, 0.3, 0.4}); err != nil {
		t.Fatal(err)
	}

	mfPath := filepath.Join(dir, ".manifest.json")
	mf, err := manifest.Load(mfPath)
	if err != nil {
		t.Fatal(err)
	}
	mf.SetNow(config.NowUTC)
	mf.AddSource("raw/zero.md", "h-zero", "markdown", 20)
	mf.MarkCompiled("raw/zero.md", "wiki/summaries/raw-zero.md", nil)
	if err := mf.Save(mfPath); err != nil {
		t.Fatal(err)
	}

	items := NewCompileItemStore(db, config.NowUTC)
	for _, it := range []CompileItem{
		{
			SourcePath: "raw/zero.md", Hash: "h-zero", FileType: "markdown", SizeBytes: 20, Tier: 3,
			PassIndexed: true, PassEmbedded: true, PassSummarized: true, PassExtracted: true, PassWritten: true,
			SummaryPath: "wiki/summaries/raw-zero.md", Status: "done",
		},
		{
			SourcePath: "raw/failed.md", Hash: "h-fail", FileType: "markdown", SizeBytes: 20, Tier: 3,
			Error: "network error", ErrorCount: 2, Status: "failed",
		},
		{
			SourcePath: "raw/pending.md", Hash: "h-pend", FileType: "markdown", SizeBytes: 20, Tier: 3,
			Status: "pending",
		},
	} {
		if err := items.Upsert(it); err != nil {
			t.Fatal(err)
		}
		if _, err := db.WriteDB().Exec("UPDATE compile_items SET status = ? WHERE source_path = ?", it.Status, it.SourcePath); err != nil {
			t.Fatal(err)
		}
	}

	report, err := LintPipeline(dir)
	if err != nil {
		t.Fatalf("LintPipeline: %v", err)
	}

	var zeroFinding PipelineFinding
	foundZero := false
	for _, f := range report.Findings {
		if f.SourcePath == "raw/zero.md" {
			zeroFinding = f
			foundZero = true
		}
	}
	if !foundZero {
		t.Fatalf("raw/zero.md not detected in findings: %+v", report.Findings)
	}

	repairRes, err := RepairPipelineIssues(context.Background(), dir, []PipelineFinding{zeroFinding}, RepairOpts{})
	if err != nil {
		t.Fatalf("RepairPipelineIssues: %v", err)
	}
	if repairRes.ResetCount != 1 || len(repairRes.UpdatedPaths) != 1 || repairRes.UpdatedPaths[0] != "raw/zero.md" {
		t.Fatalf("unexpected repair result: %+v", repairRes)
	}
	if repairRes.ArticlesWritten == 0 {
		t.Errorf("expected ArticlesWritten > 0, got %+v", repairRes)
	}

	// Unselected failed item must remain failed.
	failedItem, err := items.GetByPath("raw/failed.md")
	if err != nil || failedItem == nil {
		t.Fatalf("GetByPath failed.md: %v", err)
	}
	if failedItem.Status != "failed" || failedItem.ErrorCount != 2 {
		t.Errorf("unselected raw/failed.md was modified: %+v", failedItem)
	}

	// Unselected pending item must remain pending and untouched.
	pendingItem, err := items.GetByPath("raw/pending.md")
	if err != nil || pendingItem == nil {
		t.Fatalf("GetByPath pending.md: %v", err)
	}
	if pendingItem.Status != "pending" || pendingItem.PassSummarized || pendingItem.PassWritten {
		t.Errorf("unselected raw/pending.md was modified: %+v", pendingItem)
	}

	// Repaired item must have concepts & article on disk, and no longer fail LintPipeline.
	mfAfter, err := manifest.Load(mfPath)
	if err != nil {
		t.Fatal(err)
	}
	conceptMeta, ok := mfAfter.Concepts["repaired-concept"]
	if !ok {
		t.Fatalf("expected repaired-concept in manifest concepts, got %+v", mfAfter.Concepts)
	}
	if !nonEmptyFile(filepath.Join(dir, filepath.FromSlash(conceptMeta.ArticlePath))) {
		t.Errorf("expected concept article on disk at %q", conceptMeta.ArticlePath)
	}
	afterReport, err := LintPipeline(dir)
	if err != nil {
		t.Fatalf("LintPipeline after repair: %v", err)
	}
	for _, f := range afterReport.Findings {
		if f.SourcePath == "raw/zero.md" {
			t.Errorf("raw/zero.md still flagged after repair: %+v", f)
		}
	}
}

func TestRepairPipelineIssues_SkipsActiveLease(t *testing.T) {
	dir, db, _ := setupPipelineLintProject(t)

	if err := os.WriteFile(filepath.Join(dir, "raw", "leased.md"), []byte("# leased\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	items := NewCompileItemStore(db, config.NowUTC)
	if err := items.Upsert(CompileItem{
		SourcePath: "raw/leased.md", Hash: "h-l", FileType: "markdown", SizeBytes: 12, Tier: 3,
		Error: "transient", ErrorCount: 1, Status: "pending",
	}); err != nil {
		t.Fatal(err)
	}
	futureLease := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	if _, err := db.WriteDB().Exec(
		"UPDATE compile_items SET status = 'leased', lease_owner = 'worker-1', lease_until = ? WHERE source_path = ?",
		futureLease, "raw/leased.md",
	); err != nil {
		t.Fatal(err)
	}

	report, err := LintPipeline(dir)
	if err != nil {
		t.Fatalf("LintPipeline: %v", err)
	}
	if len(report.Findings) != 1 || !report.Findings[0].ActiveLease {
		t.Fatalf("expected 1 finding with ActiveLease=true, got %+v", report.Findings)
	}

	res, err := RepairPipelineIssues(context.Background(), dir, report.Findings, RepairOpts{})
	if err != nil {
		t.Fatalf("RepairPipelineIssues: %v", err)
	}
	if res.ResetCount != 0 || len(res.SkippedActiveLease) != 1 || res.SkippedActiveLease[0] != "raw/leased.md" {
		t.Fatalf("expected active-lease item skipped, got %+v", res)
	}
}

func TestLintPipeline_RespectsStageConceptsAndDeletesGhostRows(t *testing.T) {
	dir, db, _ := setupPipelineLintProject(t)

	if err := os.WriteFile(filepath.Join(dir, "raw", "staged.md"), []byte("# staged\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wiki/summaries/raw-staged.md"), []byte("valid staged summary content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveStageConcepts(dir, "raw/staged.md", "h-staged", []ExtractedConcept{{Name: "c1", Sources: []string{"raw/staged.md"}}}); err != nil {
		t.Fatal(err)
	}

	memStore := memory.NewStore(db)
	vecStore := vectors.NewStore(db)
	_ = memStore.Add(memory.Entry{ID: "src:raw/staged.md", Content: "staged"})
	_ = vecStore.Upsert("src:raw/staged.md", []float32{0.1, 0.2, 0.3, 0.4})

	mfPath := filepath.Join(dir, ".manifest.json")
	mf, _ := manifest.Load(mfPath)
	mf.AddSource("raw/staged.md", "h-staged", "markdown", 12)
	mf.MarkCompiled("raw/staged.md", "wiki/summaries/raw-staged.md", nil)
	_ = mf.Save(mfPath)

	items := NewCompileItemStore(db, config.NowUTC)
	if err := items.Upsert(CompileItem{
		SourcePath: "raw/staged.md", Hash: "h-staged", FileType: "markdown", SizeBytes: 12, Tier: 3,
		PassIndexed: true, PassEmbedded: true, PassSummarized: true, PassExtracted: true, PassWritten: false,
		Status: "pending", SummaryPath: "wiki/summaries/raw-staged.md",
	}); err != nil {
		t.Fatal(err)
	}
	// Ghost item whose file does not exist on disk.
	if err := items.Upsert(CompileItem{
		SourcePath: "raw/deleted_ghost.md", Hash: "h-ghost", FileType: "markdown", SizeBytes: 12, Tier: 3,
		Status: "failed", Error: "no such file", ErrorCount: 5,
	}); err != nil {
		t.Fatal(err)
	}

	report, err := LintPipeline(dir)
	if err != nil {
		t.Fatalf("LintPipeline: %v", err)
	}
	var ghostFinding *PipelineFinding
	for i := range report.Findings {
		f := &report.Findings[i]
		if f.SourcePath == "raw/staged.md" {
			for _, iss := range f.Issues {
				if iss.Rule == "zero_concepts_extracted" {
					t.Fatalf("valid stage-concepts checkpoint must not trigger zero_concepts_extracted: %+v", f)
				}
			}
		}
		if f.SourcePath == "raw/deleted_ghost.md" {
			ghostFinding = f
		}
	}
	if ghostFinding == nil || !ghostFinding.DeleteQueueItem || len(ghostFinding.Issues) != 1 || ghostFinding.Issues[0].Rule != "missing_source_file" {
		t.Fatalf("expected missing_source_file DeleteQueueItem finding for ghost, got %+v", ghostFinding)
	}

	res, err := RepairPipelineIssues(context.Background(), dir, []PipelineFinding{*ghostFinding}, RepairOpts{})
	if err != nil {
		t.Fatalf("RepairPipelineIssues ghost: %v", err)
	}
	if res.DeletedCount != 1 {
		t.Fatalf("DeletedCount = %d, want 1", res.DeletedCount)
	}
	if got, _ := items.GetByPath("raw/deleted_ghost.md"); got != nil {
		t.Fatalf("expected ghost row deleted, got %+v", got)
	}
}
