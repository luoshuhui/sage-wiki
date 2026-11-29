package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/wiki"
)

func setupSerialCompileProject(t *testing.T, failEmbedOn string) (string, *[]string) {
	t.Helper()

	var mu sync.Mutex
	var events []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			bodyStr := string(rawBody)
			if failEmbedOn != "" && strings.Contains(bodyStr, failEmbedOn) {
				mu.Lock()
				events = append(events, "embed-fail:"+failEmbedOn)
				mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			vec := []float32{0.1, 0.2, 0.3, 0.4}
			switch {
			case strings.Contains(bodyStr, "Alpha Content"):
				events = append(events, "embed:a")
				vec = []float32{1, 0, 0, 0}
			case strings.Contains(bodyStr, "Beta Content"):
				events = append(events, "embed:b")
				vec = []float32{0, 1, 0, 0}
			case strings.Contains(bodyStr, "concept-a") || strings.Contains(bodyStr, "Concept A") || strings.Contains(bodyStr, "First concept"):
				events = append(events, "embed:concept-a")
				vec = []float32{0, 0, 1, 0}
			case strings.Contains(bodyStr, "concept-b") || strings.Contains(bodyStr, "Concept B") || strings.Contains(bodyStr, "Second concept"):
				events = append(events, "embed:concept-b")
				vec = []float32{0, 0, 0, 1}
			default:
				events = append(events, "embed:other")
			}
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"embedding": vec}},
			})
			return
		}

		var body map[string]any
		json.Unmarshal(rawBody, &body)
		messages, _ := body["messages"].([]any)
		lastMsg := ""
		if len(messages) > 0 {
			if m, ok := messages[len(messages)-1].(map[string]any); ok {
				lastMsg, _ = m["content"].(string)
			}
		}

		var content string
		mu.Lock()
		switch {
		case strings.Contains(lastMsg, "concept extraction system"):
			if strings.Contains(lastMsg, "raw/a.md") {
				events = append(events, "extract:a")
				content = `[{"name": "concept-a", "aliases": [], "sources": ["raw/a.md"], "type": "concept"}]`
			} else {
				events = append(events, "extract:b")
				content = `[{"name": "concept-b", "aliases": [], "sources": ["raw/b.md"], "type": "concept"}]`
			}
		case strings.Contains(lastMsg, "wiki author writing a comprehensive article"):
			if strings.Contains(lastMsg, "Concept: Concept A") {
				events = append(events, "write:a")
				content = "# Concept A\n\nArticle A content."
			} else {
				events = append(events, "write:b")
				content = "# Concept B\n\nArticle B content."
			}
		default:
			if strings.Contains(lastMsg, "Alpha Content") {
				events = append(events, "summarize:a")
				content = "## Key claims\n\nAlpha summary for raw/a.md explaining detailed domain mechanisms, formal properties, experimental comparisons, and key concepts.\n\n## Concepts\n\nconcept-a: First concept."
			} else {
				events = append(events, "summarize:b")
				content = "## Key claims\n\nBeta summary for raw/b.md explaining detailed domain mechanisms, formal properties, experimental comparisons, and key concepts.\n\n## Concepts\n\nconcept-b: Second concept."
			}
		}
		mu.Unlock()

		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"model":   "gpt-4o-mini",
			"usage":   map[string]int{"total_tokens": 50},
		})
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "serial-test", "gpt-4o-mini"); err != nil {
		t.Fatalf("InitGreenfield: %v", err)
	}
	cfgYAML := `version: 1
project: serial-test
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
serve:
  worker:
    claim_limit: 1
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "raw"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "raw", "a.md"), []byte("# A\n\nAlpha Content unique body."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "raw", "b.md"), []byte("# B\n\nBeta Content unique body."), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, &events
}

func TestCompile_ClaimLimit1_StrictSingleDocPipeline(t *testing.T) {
	dir, events := setupSerialCompileProject(t, "")

	res, err := Compile(dir, CompileOpts{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if res.TierCompiled != 2 || res.ArticlesWritten != 2 {
		t.Fatalf("unexpected compile result: %+v", res)
	}

	idxWriteA := -1
	idxEmbedB := -1
	for i, ev := range *events {
		switch ev {
		case "write:a":
			idxWriteA = i
		case "embed:b":
			if idxEmbedB == -1 {
				idxEmbedB = i
			}
		}
	}
	if idxWriteA == -1 || idxEmbedB == -1 {
		t.Fatalf("missing expected events in trace: %v", *events)
	}
	if idxWriteA > idxEmbedB {
		t.Fatalf("expected raw/a.md Pass 3 write before raw/b.md Tier 1 embed; trace=%v", *events)
	}
}

func TestCompile_ClaimLimit1_StopsOnTier1ErrorAndContinuesNextDoc(t *testing.T) {
	dir, events := setupSerialCompileProject(t, "Alpha Content")

	res, err := Compile(dir, CompileOpts{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if res.ArticlesWritten != 1 {
		t.Fatalf("expected 1 article written for raw/b.md, got %+v", res)
	}
	for _, ev := range *events {
		if ev == "summarize:a" || ev == "extract:a" || ev == "write:a" {
			t.Fatalf("raw/a.md must not enter Tier 3 after Tier 1 embed error; trace=%v", *events)
		}
	}

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer db.Close()

	items := NewCompileItemStore(db, config.NowUTC)
	itemA, err := items.GetByPath("raw/a.md")
	if err != nil || itemA == nil {
		t.Fatalf("GetByPath raw/a.md: %v", err)
	}
	if itemA.Status != "pending" || itemA.Attempts != 1 || itemA.PassSummarized {
		t.Errorf("unexpected raw/a.md item state: %+v", itemA)
	}

	itemB, err := items.GetByPath("raw/b.md")
	if err != nil || itemB == nil {
		t.Fatalf("GetByPath raw/b.md: %v", err)
	}
	if itemB.Status != "done" || !itemB.PassWritten {
		t.Errorf("unexpected raw/b.md item state: %+v", itemB)
	}
}

func TestCompile_StageCheckpointAndCrossModeResume(t *testing.T) {
	var mu sync.Mutex
	var events []string
	var blockWrite atomic.Bool
	blockWrite.Store(true)
	writeReached := make(chan struct{})
	var once sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			bodyStr := string(rawBody)
			mu.Lock()
			vec := []float32{0.1, 0.2, 0.3, 0.4}
			switch {
			case strings.Contains(bodyStr, "Alpha Content"):
				events = append(events, "embed:a")
				vec = []float32{1, 0, 0, 0}
			case strings.Contains(bodyStr, "Beta Content"):
				events = append(events, "embed:b")
				vec = []float32{0, 1, 0, 0}
			case strings.Contains(bodyStr, "concept-a") || strings.Contains(bodyStr, "Concept A"):
				events = append(events, "embed:concept-a")
				vec = []float32{0, 0, 1, 0}
			case strings.Contains(bodyStr, "concept-b") || strings.Contains(bodyStr, "Concept B"):
				events = append(events, "embed:concept-b")
				vec = []float32{0, 0, 0, 1}
			default:
				events = append(events, "embed:other")
			}
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"embedding": vec}},
			})
			return
		}

		var body map[string]any
		json.Unmarshal(rawBody, &body)
		messages, _ := body["messages"].([]any)
		lastMsg := ""
		if len(messages) > 0 {
			if m, ok := messages[len(messages)-1].(map[string]any); ok {
				lastMsg, _ = m["content"].(string)
			}
		}

		if strings.Contains(lastMsg, "wiki author writing a comprehensive article") && strings.Contains(lastMsg, "Concept: Concept A") && blockWrite.Load() {
			once.Do(func() { close(writeReached) })
			<-r.Context().Done()
			return
		}

		var content string
		mu.Lock()
		switch {
		case strings.Contains(lastMsg, "concept extraction system"):
			if strings.Contains(lastMsg, "raw/a.md") {
				events = append(events, "extract:a")
				content = `[{"name": "concept-a", "aliases": [], "sources": ["raw/a.md"], "type": "concept"}]`
			} else {
				events = append(events, "extract:b")
				content = `[{"name": "concept-b", "aliases": [], "sources": ["raw/b.md"], "type": "concept"}]`
			}
		case strings.Contains(lastMsg, "wiki author writing a comprehensive article"):
			if strings.Contains(lastMsg, "Concept: Concept A") {
				events = append(events, "write:a")
				content = "# Concept A\n\nArticle A content."
			} else {
				events = append(events, "write:b")
				content = "# Concept B\n\nArticle B content."
			}
		default:
			if strings.Contains(lastMsg, "Alpha Content") {
				events = append(events, "summarize:a")
				content = "## Key claims\n\nAlpha summary for raw/a.md explaining detailed domain mechanisms, formal properties, experimental comparisons, and key concepts.\n\n## Concepts\n\nconcept-a: First concept."
			} else {
				events = append(events, "summarize:b")
				content = "## Key claims\n\nBeta summary for raw/b.md explaining detailed domain mechanisms, formal properties, experimental comparisons, and key concepts.\n\n## Concepts\n\nconcept-b: Second concept."
			}
		}
		mu.Unlock()

		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
			"model":   "gpt-4o-mini",
			"usage":   map[string]int{"total_tokens": 50},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "resume-test", "gpt-4o-mini"); err != nil {
		t.Fatalf("InitGreenfield: %v", err)
	}
	cfgYAML := `version: 1
project: resume-test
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
	os.MkdirAll(filepath.Join(dir, "raw"), 0o755)
	os.WriteFile(filepath.Join(dir, "raw", "a.md"), []byte("# A\n\nAlpha Content unique body."), 0o644)
	os.WriteFile(filepath.Join(dir, "raw", "b.md"), []byte("# B\n\nBeta Content unique body."), 0o644)

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		_, err := Compile(dir, CompileOpts{Ctx: ctx})
		doneCh <- err
	}()

	select {
	case <-writeReached:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for Pass 3 write:a")
	}
	cancel()
	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancelled Compile to exit")
	}

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	items := NewCompileItemStore(db, config.NowUTC)
	itemA, err := items.GetByPath("raw/a.md")
	if err != nil || itemA == nil {
		t.Fatalf("GetByPath raw/a.md: %v", err)
	}
	if !itemA.PassIndexed || !itemA.PassEmbedded || !itemA.PassSummarized || !itemA.PassExtracted || itemA.PassWritten {
		t.Fatalf("expected raw/a.md stage flags [T,T,T,T,F], got %+v", itemA)
	}
	if itemA.Status != "pending" || itemA.LeaseOwner != "" || itemA.Attempts != 0 {
		t.Fatalf("expected clean pending release after cancel, got status=%q owner=%q attempts=%d", itemA.Status, itemA.LeaseOwner, itemA.Attempts)
	}

	mfMid, err := manifest.Load(filepath.Join(dir, ".manifest.json"))
	if err != nil {
		t.Fatalf("load mid manifest: %v", err)
	}
	if _, ok := mfMid.Sources["raw/a.md"]; !ok {
		t.Fatalf("expected raw/a.md checkpointed to manifest after Pass 1")
	}
	if _, ok := mfMid.Concepts["concept-a"]; ok {
		t.Fatalf("expected no orphan concept-a in manifest before Pass 3 article write")
	}
	cached, ok := loadStageConcepts(dir, "raw/a.md", itemA.Hash)
	if !ok || len(cached) != 1 || cached[0].Name != "concept-a" {
		t.Fatalf("expected concept-a persisted in stage-concepts checkpoint, got ok=%v cached=%+v", ok, cached)
	}
	db.Close()

	// Clear event log and resume from serve Worker mode.
	mu.Lock()
	events = nil
	mu.Unlock()
	blockWrite.Store(false)

	db2, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open 2: %v", err)
	}
	defer db2.Close()
	tb := newTestBackend(db2)
	w := NewWorkerForServe(dir, tb, NewCompileCoordinator(), NewProgress(), config.WorkerConfig{})
	for i := 0; i < 4; i++ {
		worked, err := w.cycle(context.Background())
		if err != nil {
			t.Fatalf("worker cycle %d: %v", i, err)
		}
		if !worked {
			break
		}
	}

	mu.Lock()
	resumedEvents := append([]string(nil), events...)
	mu.Unlock()
	for _, ev := range resumedEvents {
		if ev == "embed:a" || ev == "summarize:a" || ev == "extract:a" {
			t.Fatalf("worker resume re-ran already checkpointed stage %q; events=%v", ev, resumedEvents)
		}
	}

	items2 := NewCompileItemStore(db2, config.NowUTC)
	for _, p := range []string{"raw/a.md", "raw/b.md"} {
		it, _ := items2.GetByPath(p)
		if it == nil || it.Status != "done" || !it.PassWritten {
			t.Fatalf("expected %s done after cross-mode resume, got %+v", p, it)
		}
	}
	for _, art := range []string{"wiki/concepts/concept-a.md", "wiki/concepts/concept-b.md"} {
		if !nonEmptyFile(filepath.Join(dir, art)) {
			t.Errorf("missing article %s after cross-mode resume", art)
		}
	}
}

func setupModelErrorProject(t *testing.T, limit int) (string, *[]string) {
	t.Helper()

	var mu sync.Mutex
	var events []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)
		mu.Lock()
		switch {
		case strings.Contains(bodyStr, "Alpha"):
			events = append(events, "call:a")
		case strings.Contains(bodyStr, "Beta"):
			events = append(events, "call:b")
		default:
			events = append(events, "call:other")
		}
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	if err := wiki.InitGreenfield(dir, "err-test", "gpt-4o-mini"); err != nil {
		t.Fatalf("InitGreenfield: %v", err)
	}
	cfgYAML := `version: 1
project: err-test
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
embed:
  model: text-embedding-3-small
compiler:
  max_parallel: 1
  auto_commit: false
  summary_max_tokens: 500
  default_tier: 3
  max_consecutive_model_errors: ` + itoa(limit) + `
search:
  chunk_size: 120
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "raw"), 0o755)

	longAlpha := "# Alpha\n\n" + strings.Repeat("Alpha paragraph explaining cellular respiration mechanisms.\n\n", 40)
	os.WriteFile(filepath.Join(dir, "raw", "a.md"), []byte(longAlpha), 0o644)
	os.WriteFile(filepath.Join(dir, "raw", "b.md"), []byte("# Beta\n\nBeta unique content."), 0o644)

	return dir, &events
}

func TestCompile_ModelErrorThresholdAbortsWithoutNextFile(t *testing.T) {
	dir, events := setupModelErrorProject(t, 3)

	_, err := Compile(dir, CompileOpts{})
	if !errors.Is(err, ErrModelErrorThreshold) {
		t.Fatalf("expected ErrModelErrorThreshold, got %v", err)
	}
	for _, ev := range *events {
		if ev == "call:b" {
			t.Fatalf("second file raw/b.md must not be called after model error threshold; events=%v", *events)
		}
	}
}

func TestWorker_ModelErrorThresholdHaltsRun(t *testing.T) {
	dir, events := setupModelErrorProject(t, 3)

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer db.Close()

	tb := newTestBackend(db)
	w := NewWorkerForServe(dir, tb, NewCompileCoordinator(), NewProgress(), config.WorkerConfig{PollIntervalSeconds: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runErr := w.Run(ctx)
	if !errors.Is(runErr, ErrModelErrorThreshold) {
		t.Fatalf("expected Worker.Run to halt with ErrModelErrorThreshold, got %v", runErr)
	}
	for _, ev := range *events {
		if ev == "call:b" {
			t.Fatalf("second file raw/b.md must not be called by worker after threshold; events=%v", *events)
		}
	}
}

func TestCompile_PruneDeletesRemovedCompileItemRow(t *testing.T) {
	dir, _ := setupSerialCompileProject(t, "")
	if _, err := Compile(dir, CompileOpts{}); err != nil {
		t.Fatalf("initial Compile: %v", err)
	}

	if err := os.Remove(filepath.Join(dir, "raw", "b.md")); err != nil {
		t.Fatalf("remove raw/b.md: %v", err)
	}
	res, err := Compile(dir, CompileOpts{Prune: true})
	if err != nil {
		t.Fatalf("Compile --prune: %v", err)
	}
	if res.Removed != 1 {
		t.Fatalf("Removed = %d, want 1", res.Removed)
	}

	mf, err := manifest.Load(filepath.Join(dir, ".manifest.json"))
	if err != nil {
		t.Fatalf("manifest.Load: %v", err)
	}
	if _, ok := mf.Sources["raw/b.md"]; ok {
		t.Fatal("raw/b.md should be removed from manifest after --prune")
	}

	db, err := storage.Open(filepath.Join(dir, ".sage", "wiki.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer db.Close()

	items := NewCompileItemStore(db, config.NowUTC)
	if got, err := items.GetByPath("raw/b.md"); err != nil {
		t.Fatalf("GetByPath: %v", err)
	} else if got != nil {
		t.Fatalf("expected raw/b.md row deleted from compile_items after --prune, got %+v", got)
	}

	tb := newTestBackend(db)
	w := NewWorkerForServe(dir, tb, NewCompileCoordinator(), NewProgress(), config.WorkerConfig{})
	worked, err := w.cycle(context.Background())
	if err != nil {
		t.Fatalf("worker cycle after prune: %v", err)
	}
	if worked {
		t.Fatal("expected idle worker cycle with no ghost work after --prune")
	}
	st, err := items.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.ByStatus["failed"] != 0 || st.ByStatus["done"] != 1 {
		t.Fatalf("unexpected status counts after prune: %v", st.ByStatus)
	}
}
