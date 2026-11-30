package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/llm"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/ontology"
	"github.com/xoai/sage-wiki/internal/prompts"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/internal/wiki"
)

// TestReExtractOptionWithPrompts verifies the variadic option wires a
// per-workspace registry into the run (F-019 disposition).
func TestReExtractOptionWithPrompts(t *testing.T) {
	r := prompts.NewRegistry()
	var ro reExtractOpts
	WithPrompts(r)(&ro)
	if ro.prompts != r {
		t.Error("WithPrompts did not set the registry")
	}
	var ro2 reExtractOpts
	if ro2.prompts != nil {
		t.Error("default reExtractOpts must have nil prompts (package default)")
	}
}

func TestReExtract_CanonicalSourcePathAndResume(t *testing.T) {
	var extractCalls atomic.Int32
	var writeCalls atomic.Int32
	var failSecondWrite atomic.Bool
	failSecondWrite.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBody, _ := json.Marshal(body)
		prompt := string(rawBody)

		if strings.Contains(prompt, "concept extraction system") {
			extractCalls.Add(1)
			concept := "doc-one-concept"
			src := "wrong-llm-name.md"
			if strings.Contains(prompt, "raw/doc2.md") {
				concept = "doc-two-concept"
			}
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]string{
					"content": `[{"name":"` + concept + `","aliases":[],"sources":["` + src + `"],"type":"concept"}]`,
				}}},
				"model": "gpt-4o-mini",
				"usage": map[string]int{"total_tokens": 10},
			})
			return
		}

		// Article writing
		callNum := writeCalls.Add(1)
		if callNum >= 2 && failSecondWrite.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":{"message":"transient write failure"}}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{
				"content": "# Concept Article\n\nDetailed grounded explanation for re-extract test.",
			}}},
			"model": "gpt-4o-mini",
			"usage": map[string]int{"total_tokens": 10},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "test", "gpt-4o-mini"); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
project: test
sources:
  - path: raw
    type: auto
output: wiki
api:
  provider: openai
  api_key: sk-test
  base_url: ` + srv.URL + `
compiler:
  max_parallel: 1
  auto_commit: false
  auto_lint: false
  default_tier: 3
  max_consecutive_model_errors: 1
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "wiki", "summaries"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Summary 1 carries YAML frontmatter `source: raw/doc1.md`.
	sum1 := "---\nsource: raw/doc1.md\n---\n\n## Key claims\n\nFirst document summary content with sufficient detail for extraction.\n"
	// Summary 2 has no frontmatter — must fall back to manifest lookup by summary_path.
	sum2 := "## Key claims\n\nSecond document summary content referencing raw/doc2.md.\n"
	if err := os.WriteFile(filepath.Join(dir, "wiki", "summaries", "raw-doc1.md"), []byte(sum1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wiki", "summaries", "raw-doc2.md"), []byte(sum2), 0o644); err != nil {
		t.Fatal(err)
	}

	mf, err := manifest.Load(filepath.Join(dir, ".manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	mf.SetNow(config.NowUTC)
	mf.Sources["raw/doc1.md"] = manifest.Source{Hash: "h1", SummaryPath: "wiki/summaries/raw-doc1.md"}
	mf.Sources["raw/doc2.md"] = manifest.Source{Hash: "h2", SummaryPath: "wiki/summaries/raw-doc2.md"}
	if err := mf.Save(filepath.Join(dir, ".manifest.json")); err != nil {
		t.Fatal(err)
	}

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	items := NewCompileItemStore(db, config.NowUTC)
	_ = items.Upsert(store.CompileItem{SourcePath: "raw/doc1.md", Hash: "h1", Tier: 3, PassSummarized: true})
	_ = items.Upsert(store.CompileItem{SourcePath: "raw/doc2.md", Hash: "h2", Tier: 3, PassSummarized: true})
	db.Close()

	// Run 1: doc1 completes, doc2 extracts and trips guard on Pass 3 write failure.
	_, err = ReExtract(dir)
	if !errors.Is(err, ErrModelErrorThreshold) {
		t.Fatalf("first ReExtract err = %v, want ErrModelErrorThreshold", err)
	}
	if _, statErr := os.Stat(reExtractCheckpointPath(dir)); statErr != nil {
		t.Fatalf("expected checkpoint to persist after partial run: %v", statErr)
	}
	if extractCalls.Load() != 2 {
		t.Fatalf("extractCalls after run 1 = %d, want 2", extractCalls.Load())
	}

	// Run 2: write succeeds; doc1 skipped via checkpoint, doc2 reuses stage-concepts (zero new extract calls!).
	failSecondWrite.Store(false)
	res, err := ReExtract(dir)
	if err != nil {
		t.Fatalf("second ReExtract failed: %v", err)
	}
	if res.ArticlesWritten != 1 {
		t.Fatalf("second ReExtract ArticlesWritten = %d, want 1", res.ArticlesWritten)
	}
	if extractCalls.Load() != 2 {
		t.Fatalf("extractCalls after resume = %d, want 2 (doc1 skipped + doc2 reused stage)", extractCalls.Load())
	}
	if _, statErr := os.Stat(reExtractCheckpointPath(dir)); !os.IsNotExist(statErr) {
		t.Fatalf("checkpoint should be removed after completion, statErr=%v", statErr)
	}

	mfAfter, err := manifest.Load(filepath.Join(dir, ".manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	c1, ok1 := mfAfter.Concepts["doc-one-concept"]
	if !ok1 || len(c1.Sources) != 1 || c1.Sources[0] != "raw/doc1.md" {
		t.Fatalf("doc-one-concept sources = %+v, want [raw/doc1.md]", c1.Sources)
	}
	c2, ok2 := mfAfter.Concepts["doc-two-concept"]
	if !ok2 || len(c2.Sources) != 1 || c2.Sources[0] != "raw/doc2.md" {
		t.Fatalf("doc-two-concept sources = %+v, want [raw/doc2.md]", c2.Sources)
	}

	db, err = storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	itemsAfter := NewCompileItemStore(db, config.NowUTC)
	for _, p := range []string{"raw/doc1.md", "raw/doc2.md"} {
		it, err := itemsAfter.GetByPath(p)
		if err != nil {
			t.Fatalf("GetByPath(%s): %v", p, err)
		}
		if !it.PassExtracted || !it.PassWritten {
			t.Fatalf("item %s flags = extracted:%v written:%v, want both true", p, it.PassExtracted, it.PassWritten)
		}
	}
}

func TestReExtract_CancelledContextStopsCleanly(t *testing.T) {
	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "test", "gpt-4o-mini"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "wiki", "summaries"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wiki", "summaries", "a.md"), []byte("---\nsource: raw/a.md\n---\n\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
project: test
sources:
  - path: raw
    type: auto
output: wiki
api:
  provider: openai
  api_key: sk-test
  base_url: http://127.0.0.1:9
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReExtract(dir, WithContext(ctx))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestOptionalPasses_RespectModelErrorGuard(t *testing.T) {
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer failSrv.Close()

	client, err := llm.NewClient("openai", "sk-test", failSrv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("ExtractTriplesPass", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		guard := NewModelErrorGuard(1, cancel)
		cfg := &config.Config{
			Models: config.ModelsConfig{Extract: "gpt-4o-mini"},
			Ontology: config.OntologyConfig{
				Triples: config.TriplesConfig{Enabled: true},
			},
			Compiler: config.CompilerConfig{MaxParallel: 1},
		}
		db, err := storage.Open(filepath.Join(t.TempDir(), "wiki.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ont := ontology.NewStore(db, nil, nil)
		ExtractTriplesPass(WithModelErrorGuard(ctx, guard), ont, []SummaryResult{
			{SourcePath: "raw/a.md", Summary: "Alpha connects to Beta."},
		}, nil, cfg, client, false, t.TempDir(), nil, nil, nil, nil, nil)
		if !guard.Tripped() {
			t.Fatal("expected ExtractTriplesPass to trip ModelErrorGuard")
		}
	})

	t.Run("ResolveEntitiesPass", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		guard := NewModelErrorGuard(1, cancel)
		db, err := storage.Open(filepath.Join(t.TempDir(), "wiki.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ont := ontology.NewStore(db, nil, nil)
		_ = ont.AddEntity(store.Entity{ID: "kubernetes-engine", Type: "concept", Name: "Kubernetes Engine", Definition: "Container orchestration platform"})
		_ = ont.AddEntity(store.Entity{ID: "kubernetes-engine-v2", Type: "concept", Name: "Kubernetes Engine V2", Definition: "Container orchestration platform"})
		cfg := &config.Config{
			Models: config.ModelsConfig{Extract: "gpt-4o-mini"},
			Ontology: config.OntologyConfig{
				Resolve: config.ResolveConfig{
					Enabled:         true,
					MinTokenDFFloor: 100,
				},
			},
		}
		ResolveEntitiesPass(WithModelErrorGuard(ctx, guard), ont, []string{"kubernetes-engine"}, cfg, client, nil, nil)
		if !guard.Tripped() {
			t.Fatal("expected ResolveEntitiesPass to trip ModelErrorGuard")
		}
	})

	t.Run("CommunitiesPass", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		guard := NewModelErrorGuard(1, cancel)
		dir := t.TempDir()
		db, err := storage.Open(filepath.Join(dir, "wiki.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ont := ontology.NewStore(db, nil, nil)
		seedGraph(t, ont)
		cfg := &config.Config{
			Output: "wiki",
			Models: config.ModelsConfig{Extract: "gpt-4o-mini"},
			Ontology: config.OntologyConfig{
				Communities: config.CommunitiesConfig{Enabled: true, MinMembers: 2},
			},
		}
		CommunitiesPass(WithModelErrorGuard(ctx, guard), dir, ont, ont, nil, nil, nil, cfg, client)
		if !guard.Tripped() {
			t.Fatal("expected CommunitiesPass to trip ModelErrorGuard")
		}
	})
}
