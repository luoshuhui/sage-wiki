package compiler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/llm"
)

// TestEmptyContentError covers the shared guard used by all four compile
// content sites (single-chunk + image summarize, article writer, batch
// summarize): empty content → error carrying the EmptyContentDetails hint;
// non-empty → nil; nil response → error (defensive).
func TestEmptyContentError(t *testing.T) {
	err := emptyContentError(&llm.Response{FinishReason: "length", Reasoning: "thinking hard"}, "summary", "raw/x.md")
	if err == nil {
		t.Fatal("expected error for empty content")
	}
	if !strings.Contains(err.Error(), `empty summary for "raw/x.md"`) {
		t.Errorf("error missing unit/name label: %v", err)
	}
	if !strings.Contains(err.Error(), "finish_reason=length") {
		t.Errorf("error missing EmptyContentDetails hint: %v", err)
	}

	if err := emptyContentError(&llm.Response{Content: "hello"}, "summary", "raw/x.md"); err != nil {
		t.Errorf("expected nil for non-empty content, got %v", err)
	}
	if err := emptyContentError(&llm.Response{Content: "   \n\t"}, "summary", "raw/x.md"); err == nil {
		t.Error("expected error for whitespace-only content")
	}
	if err := emptyContentError(nil, "batch summary", "raw/y.md"); err == nil {
		t.Error("expected error for nil response")
	}
}

// buildSummaryFile writes a fake summary file with the given frontmatter hash and body.
func buildSummaryFile(t *testing.T, dir, name, hash, body string) {
	t.Helper()
	summaryDir := filepath.Join(dir, "summaries")
	if err := os.MkdirAll(summaryDir, 0755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("---\nsource: %s\nsource_type: article\nsource_hash: %s\ncompiled_at: 2024-01-01\nchunk_count: 1\n---\n\n%s", name, hash, body)
	if err := os.WriteFile(filepath.Join(summaryDir, name+".md"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSummarizeOneReusesExistingSummaryOnHashMatch(t *testing.T) {
	projectDir := t.TempDir()
	outputDir := "output"
	sourceHash := "sha256:abc123"
	longBody := strings.Repeat("x", 120)

	// SummaryFilename("sources/doc.md") is "sources-doc.md" with the
	// path-segment-joined naming (#51).
	buildSummaryFile(t, filepath.Join(projectDir, outputDir), "sources-doc", sourceHash, longBody)

	info := SourceInfo{Path: "sources/doc.md", Hash: sourceHash, Type: "article"}
	result := summarizeOne(context.Background(), projectDir, outputDir, info, nil, "", 0, nil, "", "", nil, nil, nil, false, "", 0)

	if result.Error != nil {
		t.Fatalf("expected no error, got: %v", result.Error)
	}
	if result.Summary != longBody {
		t.Errorf("expected reused summary body, got %q", result.Summary)
	}
	if result.SummaryPath != filepath.ToSlash(filepath.Join(outputDir, "summaries", "sources-doc.md")) {
		t.Errorf("unexpected SummaryPath: %q", result.SummaryPath)
	}
}

func TestSummarizeOneSkipsReusedWhenHashMismatch(t *testing.T) {
	projectDir := t.TempDir()
	outputDir := "output"
	longBody := strings.Repeat("x", 120)

	buildSummaryFile(t, filepath.Join(projectDir, outputDir), "doc", "sha256:old", longBody)

	// Hash differs → must not reuse; extraction of missing source returns an error
	info := SourceInfo{Path: "sources/doc.md", Hash: "sha256:new", Type: "article"}
	result := summarizeOne(context.Background(), projectDir, outputDir, info, nil, "", 0, nil, "", "", nil, nil, nil, false, "", 0)

	if result.Error == nil {
		t.Fatal("expected an error (extract should fail on missing source), got nil")
	}
	if result.Summary != "" {
		t.Errorf("expected no summary to be reused, got %q", result.Summary)
	}
}

func TestSummarizeOneSkipsReusedWhenSummaryTooShort(t *testing.T) {
	projectDir := t.TempDir()
	outputDir := "output"
	sourceHash := "sha256:abc123"

	buildSummaryFile(t, filepath.Join(projectDir, outputDir), "doc", sourceHash, "too short")

	// Body below 100 chars → must not reuse
	info := SourceInfo{Path: "sources/doc.md", Hash: sourceHash, Type: "article"}
	result := summarizeOne(context.Background(), projectDir, outputDir, info, nil, "", 0, nil, "", "", nil, nil, nil, false, "", 0)

	if result.Error == nil {
		t.Fatal("expected an error (extract should fail on missing source), got nil")
	}
	if result.Summary != "" {
		t.Errorf("expected no summary to be reused, got %q", result.Summary)
	}
}

func TestSummarizeOneSkipsReusedWhenNoSummaryFile(t *testing.T) {
	projectDir := t.TempDir()
	outputDir := "output"

	// No summary file exists → must not reuse
	info := SourceInfo{Path: "sources/doc.md", Hash: "sha256:abc123", Type: "article"}
	result := summarizeOne(context.Background(), projectDir, outputDir, info, nil, "", 0, nil, "", "", nil, nil, nil, false, "", 0)

	if result.Error == nil {
		t.Fatal("expected an error (extract should fail on missing source), got nil")
	}
	if result.Summary != "" {
		t.Errorf("expected no summary to be reused, got %q", result.Summary)
	}
}

func TestGroupChunksNoGroupingNeeded(t *testing.T) {
	chunks := make([]extract.Chunk, 5)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: "content"}
	}

	// 5000 / 5 = 1000 per chunk, >= minChunkTokenBudget (1000) → no grouping
	groups := groupChunks(chunks, 5000)
	if len(groups) != 5 {
		t.Errorf("expected 5 groups (no grouping), got %d", len(groups))
	}
	for i, g := range groups {
		if len(g) != 1 {
			t.Errorf("group %d: expected 1 chunk, got %d", i, len(g))
		}
	}
}

func TestGroupChunksNeedsGrouping(t *testing.T) {
	chunks := make([]extract.Chunk, 60)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: "content"}
	}

	// 2000 / 60 = 33 per chunk, below minChunkTokenBudget (1000)
	// maxGroups = 2000 / 1000 = 2
	// chunksPerGroup = ceil(60 / 2) = 30
	groups := groupChunks(chunks, 2000)
	if len(groups) > 4 {
		t.Errorf("expected <= 4 groups, got %d", len(groups))
	}
	if len(groups) < 2 {
		t.Errorf("expected >= 2 groups, got %d", len(groups))
	}

	// All chunks accounted for
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total != 60 {
		t.Errorf("expected 60 total chunks across groups, got %d", total)
	}
}

func TestGroupChunksExtreme(t *testing.T) {
	chunks := make([]extract.Chunk, 200)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: "content"}
	}

	// 2000 / 200 = 10 per chunk, way below minChunkTokenBudget (1000)
	// maxGroups = 2000 / 1000 = 2, chunksPerGroup = 100
	groups := groupChunks(chunks, 2000)
	if len(groups) > 4 {
		t.Errorf("expected <= 4 groups, got %d", len(groups))
	}

	total := 0
	for _, g := range groups {
		total += len(g)
	}
	if total != 200 {
		t.Errorf("expected 200 total chunks, got %d", total)
	}
}

func TestGroupChunksSingleChunk(t *testing.T) {
	chunks := []extract.Chunk{{Index: 0, Text: "content"}}
	groups := groupChunks(chunks, 2000)
	if len(groups) != 1 || len(groups[0]) != 1 {
		t.Errorf("expected 1 group with 1 chunk, got %d groups", len(groups))
	}
}

func TestGroupChunksEmptyInput(t *testing.T) {
	groups := groupChunks(nil, 2000)
	if groups != nil {
		t.Errorf("expected nil for empty input, got %v", groups)
	}
}

func TestGroupChunksMaxTokensBelowMinBudget(t *testing.T) {
	chunks := make([]extract.Chunk, 10)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: "content"}
	}

	// maxTokens=100 < minChunkTokenBudget=1000
	// maxGroups = 100/1000 = 0, clamped to 1 → all chunks in one group
	groups := groupChunks(chunks, 100)
	if len(groups) != 1 {
		t.Errorf("expected 1 group when maxTokens < minBudget, got %d", len(groups))
	}
	if len(groups[0]) != 10 {
		t.Errorf("expected all 10 chunks in single group, got %d", len(groups[0]))
	}
}

func TestGroupChunksMaxTokensZero(t *testing.T) {
	chunks := make([]extract.Chunk, 5)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: "content"}
	}

	// maxTokens=0 → perChunkBudget=0, triggers grouping
	// maxGroups = 0/1000 = 0, clamped to 1
	groups := groupChunks(chunks, 0)
	if len(groups) != 1 {
		t.Errorf("expected 1 group when maxTokens=0, got %d", len(groups))
	}
}

func TestSynthesizeHierarchicalEmpty(t *testing.T) {
	_, err := synthesizeHierarchical(context.Background(), nil, "test.md", nil, "", 2000, 0, "", nil)
	if err == nil {
		t.Error("expected error for empty summaries")
	}
}

func TestSynthesizeHierarchicalSingleSummary(t *testing.T) {
	// Single summary should pass through without LLM call
	result, err := synthesizeHierarchical(context.Background(), []string{"already done"}, "test.md", nil, "", 2000, 0, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "already done" {
		t.Errorf("expected pass-through, got %q", result)
	}
}

func TestValidateSummary(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		wantErr bool
	}{
		{"empty", "", true},
		{"too short", "This is short.", true},
		{"exactly 100 chars", string(make([]rune, 100)), false},
		{"valid summary", "这是一个足够长的摘要文本，包含了足够多的内容来通过最低质量检查。" +
			"我们需要确保摘要有足够的信息量，不能太短。这段文字需要超过一百个字符的最低要求才能通过验证。" +
			"所以我们在这里添加更多的内容来确保它足够长。", false},
		{"whitespace padded but short content", "   short   ", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSummary(tt.text)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateSummary(%q): got err=%v, wantErr=%v", tt.name, err, tt.wantErr)
			}
		})
	}
}

// Issue #219 drift path: the reuse check was source-hash-only, so a
// template/models/config change scheduled docs via R5 drift and then the
// cache served the stale body on a PLAIN compile. The fix stamps a
// context_hash (tier-3 key minus source) into the frontmatter and requires
// it PRESENT AND MATCHING when the run computed one — absent ⇒ regenerate
// ⇒ restamp (self-healing per doc, closes the corpus-wide legacy hole).
func TestSummarizeReuseContextHash(t *testing.T) {
	longBody := strings.Repeat("fresh summary body ", 20) // ≥100 chars

	scenario := func(t *testing.T, name, storedCtx, runCtx string, wantReuse bool) {
		t.Helper()
		projectDir := t.TempDir()
		outputDir := "wiki"
		sourceHash := "sha256:src"
		info := SourceInfo{Path: "raw/doc.md", Hash: sourceHash, Type: "article"}

		// Fixture PRODUCED BY writeSummaryFile with the scenario's stamp —
		// the truest round-trip (the parser must read what the writer
		// emits; a hand-typed fixture would hide the field-order trap the
		// plan review flagged). storedCtx="" writes an empty-valued stamp;
		// the legacy scenario needs the LINE ABSENT, so strip it after.
		sc := &extract.SourceContent{Type: "article"}
		res := writeSummaryFile(projectDir, outputDir, info, "raw-doc.md", sc, longBody, SummaryResult{}, time.UTC, storedCtx)
		if res.Error != nil {
			t.Fatalf("fixture write: %v", res.Error)
		}
		if storedCtx == "" {
			// legacy shape: no context_hash line at all (pre-fix summaries)
			raw, _ := os.ReadFile(filepath.Join(projectDir, outputDir, "summaries", "raw-doc.md"))
			os.WriteFile(filepath.Join(projectDir, outputDir, "summaries", "raw-doc.md"),
				[]byte(strings.Replace(string(raw), "context_hash: \n", "", 1)), 0644)
		}

		// Source file must exist for the non-reuse regeneration path... no:
		// reuse path doesn't read the source. Only non-reuse needs it, and
		// it will fail on missing source — which still proves non-reuse.
		result := summarizeOne(context.Background(), projectDir, outputDir, info, nil, "", 0, nil, "", "", nil, nil, nil, false, runCtx, 0)
		if wantReuse {
			if result.Summary != strings.TrimSpace(longBody) {
				t.Errorf("%s: want reuse, got regeneration or error (err=%v len=%d)",
					name, result.Error, len(result.Summary))
			}
		} else {
			if result.Summary == longBody && result.Error == nil {
				t.Errorf("%s: stale body reused — drift bug (issue #219)", name)
			}
		}
	}

	t.Run("hashed run, matching stamp → reuse", func(t *testing.T) {
		scenario(t, "match", "abc123", "abc123", true)
	})
	t.Run("hashed run, mismatched stamp → regenerate", func(t *testing.T) {
		scenario(t, "mismatch", "abc123", "def456", false)
	})
	t.Run("hashed run, absent stamp (legacy) → regenerate (self-heal)", func(t *testing.T) {
		scenario(t, "legacy", "", "abc123", false)
	})
	t.Run("unthreaded caller (empty run hash) → legacy reuse", func(t *testing.T) {
		scenario(t, "empty-run-hash", "abc123", "", true)
	})
}

// Config drift must also break reuse (the M3 closure): the context digest
// covers models + config, not just templates.
func TestSummarizeReuseBreaksOnConfigDrift(t *testing.T) {
	// Covered semantically by the mismatch scenario above (any context-hash
	// change → regenerate) — this test pins the DIGEST itself: same context,
	// same digest; any single component change, different digest.
	base := KeyContext{Templates: "t1", Models: "m1", Config: "c1", Embed: "e1"}
	d1 := base.ContextDigest()
	if d1 == "" {
		t.Fatal("ContextDigest empty")
	}
	if base.ContextDigest() != d1 {
		t.Fatal("ContextDigest not deterministic for identical context")
	}
	mutated := base
	mutated.Models = "m2"
	if mutated.ContextDigest() == d1 {
		t.Fatal("models change did not change ContextDigest — drift on models axis would reuse stale summary")
	}
	mutated = base
	mutated.Config = "c2"
	if mutated.ContextDigest() == d1 {
		t.Fatal("config change did not change ContextDigest — drift on config axis would reuse stale summary")
	}
	mutated = base
	mutated.Templates = "t2"
	if mutated.ContextDigest() == d1 {
		t.Fatal("template change did not change ContextDigest — drift on templates axis would reuse stale summary")
	}
}

func TestGroupChunksWithMaxBytes_SplitsByByteCap(t *testing.T) {
	chunks := make([]extract.Chunk, 25)
	var expected strings.Builder
	for i := range chunks {
		text := fmt.Sprintf("chunk-%02d-", i) + strings.Repeat("a", 10000)
		chunks[i] = extract.Chunk{Index: i, Text: text}
		expected.WriteString(text)
	}

	const maxBytes = 90000
	groups := groupChunksWithMaxBytes(chunks, 4000, maxBytes)
	if len(groups) < 3 {
		t.Fatalf("expected at least 3 groups for ~250KB input under 90KB cap, got %d", len(groups))
	}

	var got strings.Builder
	for gi, g := range groups {
		total := 0
		for _, c := range g {
			total += chunkByteSize(c)
			got.WriteString(c.Text)
		}
		if total > maxBytes {
			t.Errorf("group %d byte size %d exceeds cap %d", gi, total, maxBytes)
		}
	}
	if got.String() != expected.String() {
		t.Error("regrouped text did not preserve all original chunks in order")
	}
}

func TestGroupChunksWithMaxBytes_SplitsOversizedUTF8Chunk(t *testing.T) {
	// 120KB of 3-byte Chinese characters in a single chunk
	text := strings.Repeat("因果推断", 10000)
	chunks := []extract.Chunk{{Index: 0, Heading: "Intro", Text: text}}

	const maxBytes = 30000
	groups := groupChunksWithMaxBytes(chunks, 4000, maxBytes)
	if len(groups) < 4 {
		t.Fatalf("expected at least 4 groups for 120KB single chunk under 30KB cap, got %d", len(groups))
	}

	var rebuilt strings.Builder
	for gi, g := range groups {
		total := 0
		for _, c := range g {
			if !utf8.ValidString(c.Text) {
				t.Fatalf("group %d produced invalid UTF-8 chunk", gi)
			}
			total += chunkByteSize(c)
			rebuilt.WriteString(c.Text)
		}
		if total > maxBytes {
			t.Errorf("group %d byte size %d exceeds cap %d", gi, total, maxBytes)
		}
	}
	if rebuilt.String() != text {
		t.Error("split UTF-8 chunk did not reconstruct original text")
	}
}

func TestGroupChunksWithMaxBytes_ZeroMatchesLegacy(t *testing.T) {
	chunks := make([]extract.Chunk, 20)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: strings.Repeat("x", 1000)}
	}

	want := groupChunks(chunks, 4000)
	got := groupChunksWithMaxBytes(chunks, 4000, 0)
	if len(got) != len(want) {
		t.Fatalf("group count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if len(got[i]) != len(want[i]) {
			t.Errorf("group %d len = %d, want %d", i, len(got[i]), len(want[i]))
		}
	}
}

func TestSummarize_CustomChunkMinTokensAndProgress(t *testing.T) {
	chunks := make([]extract.Chunk, 6)
	for i := range chunks {
		chunks[i] = extract.Chunk{Index: i, Text: strings.Repeat("paragraph ", 20)}
	}
	groups := groupChunksWithMaxBytesAndMinBudget(chunks, 4000, 0, 2000)
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups with maxTokens=4000 and minBudget=2000, got %d", len(groups))
	}

	var mu sync.Mutex
	var maxTokensSeen []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if mt, ok := body["max_tokens"].(float64); ok {
			mu.Lock()
			maxTokensSeen = append(maxTokensSeen, int(mt))
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{
				"content": "## Summary\n\n" + strings.Repeat("Detailed summary content for test validation. ", 5),
			}}},
			"model": "gpt-4o-mini",
			"usage": map[string]int{"total_tokens": 50},
		})
	}))
	defer srv.Close()

	client, err := llm.NewClient("openai", "sk-test", srv.URL, -1)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	prog := NewProgress()
	ch, unsub := prog.Subscribe(16)

	var seenGroups []string
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for ev := range ch {
			if ev.Type == "item" && ev.Status == "start" {
				seenGroups = append(seenGroups, ev.Item)
			}
		}
	}()

	summaries, err := summarizeChunks(
		context.Background(),
		chunks,
		SourceInfo{Path: "raw/book.pdf"},
		"summarize_article",
		"pdf",
		client,
		"gpt-4o-mini",
		4000,
		2500,
		0,
		"",
		nil,
		nil,
		prog,
	)
	if err != nil {
		t.Fatalf("summarizeChunks: %v", err)
	}
	unsub()
	<-doneCh

	if len(summaries) != 1 {
		t.Fatalf("expected 1 group summary (4000/2500=1), got %d", len(summaries))
	}
	if len(maxTokensSeen) != 1 || maxTokensSeen[0] != 4000 {
		t.Fatalf("expected max_tokens=4000, got %v", maxTokensSeen)
	}
	if len(seenGroups) == 0 || !strings.Contains(seenGroups[0], "book.pdf (group 1/1)") {
		t.Fatalf("expected group progress item_start, got %v", seenGroups)
	}
}

func TestSummarizeChunksWithCache_ResumesFromFailedGroupAndResetsGuard(t *testing.T) {
	restore := llm.SetBackoffDelayForTest(func(int) time.Duration { return time.Millisecond })
	defer restore()

	var calls int
	failGroup2 := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 2 && failGroup2 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"synthetic group 2 failure"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"Summary content for call %d with enough detail to pass validation cleanly and thoroughly."}}],"model":"gpt-4o-mini","usage":{"total_tokens":20}}`, calls)
	}))
	defer srv.Close()

	client, err := llm.NewClient("openai-compatible", "sk-test", srv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	chunks := []extract.Chunk{
		{Index: 0, Heading: "Part 1", Text: strings.Repeat("alpha ", 60)},
		{Index: 1, Heading: "Part 2", Text: strings.Repeat("beta ", 60)},
		{Index: 2, Heading: "Part 3", Text: strings.Repeat("gamma ", 60)},
	}
	info := SourceInfo{Path: "raw/long.epub", Hash: "hash-1"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := NewModelErrorGuard(2, cancel)
	// Seed 1 prior error: group 1 success must reset consecutive errors back to 0,
	// so group 2 failing does NOT trip limit=2.
	guard.RecordError(fmt.Errorf("prior transient error"))
	gCtx := WithModelErrorGuard(ctx, guard)

	// Run 1: group 1 succeeds & caches; group 2 fails.
	_, err = summarizeChunksWithCache(gCtx, dir, "ctx-1", chunks, info, "summarize_article", "epub", client, "gpt-4o-mini", 4000, 1000, 400, "", nil, nil, nil)
	if err == nil {
		t.Fatal("expected run 1 to fail on group 2")
	}
	if calls != 2 {
		t.Fatalf("run 1 calls = %d, want 2", calls)
	}
	// Simulate outer Summarize recording the document failure after group 1 had reset guard.
	if guard.RecordError(err) {
		t.Fatal("guard should not trip after group 1 success reset consecutive count")
	}
	if _, statErr := os.Stat(stageSummariesPath(dir, info.Path)); statErr != nil {
		t.Fatalf("expected stage summary cache on disk: %v", statErr)
	}

	// Run 2: group 1 is reused from cache (0 LLM call), groups 2 & 3 run -> total calls = 4.
	failGroup2 = false
	sums, err := summarizeChunksWithCache(gCtx, dir, "ctx-1", chunks, info, "summarize_article", "epub", client, "gpt-4o-mini", 4000, 1000, 400, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("run 2 failed: %v", err)
	}
	if len(sums) != 3 {
		t.Fatalf("len(sums) = %d, want 3", len(sums))
	}
	if calls != 4 {
		t.Fatalf("total calls after resume = %d, want 4 (group 1 reused from cache)", calls)
	}
	if !strings.Contains(sums[0], "call 1") {
		t.Fatalf("group 1 summary should come from run 1 cache, got %q", sums[0])
	}
}

func TestSynthesizeHierarchicalWithCache_BatchProgressAndResume(t *testing.T) {
	restore := llm.SetBackoffDelayForTest(func(int) time.Duration { return time.Millisecond })
	defer restore()

	var calls int
	failBatch2 := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 2 && failBatch2 {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"synthetic synthesis batch 2 failure"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"Synthesized summary #%d with grounded key claims and concepts."}}],"model":"gpt-4o-mini","usage":{"total_tokens":15}}`, calls)
	}))
	defer srv.Close()

	client, err := llm.NewClient("openai-compatible", "sk-test", srv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	info := SourceInfo{Path: "raw/history.epub", Hash: "hist-hash"}
	// 10 summaries => tier 1 has 2 batches (8 + 2), tier 2 has 1 batch (2).
	inputs := make([]string, 10)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("Section %d detailed summary text.", i+1)
	}

	prog := NewProgress()
	ch, unsub := prog.Subscribe(32)
	var items []string
	done := make(chan struct{})
	go func() {
		for ev := range ch {
			if ev.Type == "item" && ev.Status == "start" {
				items = append(items, ev.Item)
			}
		}
		close(done)
	}()

	// Run 1: tier 1 batch 1 succeeds and caches; batch 2 fails.
	_, err = synthesizeHierarchicalWithCache(context.Background(), dir, "ctx-h", info, inputs, client, "gpt-4o-mini", 4000, 1000, 0, "", nil, prog)
	if err == nil {
		t.Fatal("expected run 1 synthesis to fail on batch 2")
	}
	if calls != 2 {
		t.Fatalf("run 1 calls = %d, want 2", calls)
	}

	// Run 2: tier 1 batch 1 reused (0 call), tier 1 batch 2 + tier 2 batch 1 execute -> total 4 calls.
	failBatch2 = false
	final, err := synthesizeHierarchicalWithCache(context.Background(), dir, "ctx-h", info, inputs, client, "gpt-4o-mini", 4000, 1000, 0, "", nil, prog)
	if err != nil {
		t.Fatalf("run 2 synthesis failed: %v", err)
	}
	unsub()
	<-done

	if !strings.Contains(final, "Synthesized summary #4") {
		t.Fatalf("unexpected final synthesis: %q", final)
	}
	if calls != 4 {
		t.Fatalf("total calls after resume = %d, want 4 (batch 1 reused)", calls)
	}
	wantLabels := []string{
		"history.epub (synthesizing tier 1: 1/2, 10 summaries)",
		"history.epub (synthesizing tier 1: 2/2, 10 summaries)",
		"history.epub (synthesizing tier 2: 1/1, 2 summaries)",
	}
	for _, want := range wantLabels {
		found := false
		for _, got := range items {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing progress label %q in %v", want, items)
		}
	}
}
