package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	sagelog "github.com/xoai/sage-wiki/internal/log"
)

func TestExtractPDF_DoclingCLIAndDiskCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake docling is unix-only")
	}

	projectDir := t.TempDir()
	doclingDir := filepath.Join(projectDir, "books")
	if err := os.MkdirAll(doclingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pdfPath := filepath.Join(doclingDir, "sample.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 sample content v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	countFile := filepath.Join(projectDir, "docling_calls.txt")
	argsFile := filepath.Join(projectDir, "docling_args.txt")
	envFile := filepath.Join(projectDir, "docling_env.txt")
	fakeBin := filepath.Join(projectDir, "fake-docling.sh")
	script := `#!/bin/sh
echo "1" >> "` + countFile + `"
printf "%s\n" "$@" > "` + argsFile + `"
echo "HF_HUB_OFFLINE=$HF_HUB_OFFLINE" > "` + envFile + `"
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--output" ]; then
    out="$a"
    prev=""
    continue
  fi
  prev="$a"
done
echo "# Extracted by fake docling" > "$out/sample.md"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Sources: []config.Source{
			{Path: doclingDir, Type: "paper", PDFExtractor: "docling"},
		},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"docling": {
				Command:         fakeBin,
				ArtifactsPath:   "/tmp/models/docling",
				Device:          "cpu",
				ImageExportMode: "placeholder",
				TimeoutSeconds:  30,
			},
		},
	}
	opts := ExtractOpts{ProjectDir: projectDir, Config: cfg}

	// First call runs fake docling and populates .sage/extract-cache/
	sc1, err := Extract(pdfPath, "paper", opts)
	if err != nil {
		t.Fatalf("first Extract failed: %v", err)
	}
	if sc1.Text != "# Extracted by fake docling" {
		t.Fatalf("unexpected text: %q", sc1.Text)
	}
	if sc1.ExtractEngine != "docling" {
		t.Fatalf("ExtractEngine = %q, want docling", sc1.ExtractEngine)
	}

	// Verify CLI arguments and HF_HUB_OFFLINE=1
	argsRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsRaw)
	for _, want := range []string{"convert", "--to", "md", "--image-export-mode", "placeholder", "--device", "cpu", "--artifacts-path", "/tmp/models/docling", pdfPath} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("missing arg %q in docling args:\n%s", want, argsStr)
		}
	}
	envRaw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(envRaw)) != "HF_HUB_OFFLINE=1" {
		t.Errorf("env = %q, want HF_HUB_OFFLINE=1", strings.TrimSpace(string(envRaw)))
	}

	// Second call hits disk cache without re-running fake docling
	sc2, err := Extract(pdfPath, "paper", opts)
	if err != nil {
		t.Fatalf("second Extract failed: %v", err)
	}
	if sc2.Text != sc1.Text {
		t.Fatalf("cached text mismatch: %q != %q", sc2.Text, sc1.Text)
	}
	if sc2.ExtractEngine != "docling:cache" {
		t.Fatalf("ExtractEngine = %q, want docling:cache", sc2.ExtractEngine)
	}
	callsRaw, _ := os.ReadFile(countFile)
	if got := len(strings.Fields(string(callsRaw))); got != 1 {
		t.Fatalf("docling invocation count = %d, want 1 (cache hit)", got)
	}

	// Modifying PDF bytes invalidates cache and runs docling again
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 sample content v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	sc3, err := Extract(pdfPath, "paper", opts)
	if err != nil {
		t.Fatalf("third Extract failed: %v", err)
	}
	if sc3.ExtractEngine != "docling" {
		t.Fatalf("ExtractEngine after file change = %q, want docling", sc3.ExtractEngine)
	}
	callsRaw, _ = os.ReadFile(countFile)
	if got := len(strings.Fields(string(callsRaw))); got != 2 {
		t.Fatalf("docling invocation count after modification = %d, want 2", got)
	}
}

func TestExtractPDF_DoclingCancelPromptly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake docling is unix-only")
	}

	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "slow.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 slow"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(projectDir, "slow-docling.sh")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, PDFExtractor: "docling"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"docling": {Command: fakeBin, TimeoutSeconds: 60},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg, Ctx: ctx})
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("docling cancellation took too long: %s", elapsed)
	}
}

func TestExtractPDF_MinerUV1FullFlowAndCache(t *testing.T) {
	projectDir := t.TempDir()
	researchDir := filepath.Join(projectDir, "research")
	if err := os.MkdirAll(researchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pdfBytes := []byte("%PDF-1.4 fake research paper")
	pdfPath := filepath.Join(researchDir, "paper.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var uploadCreateHits, putHits, completeHits, submitHits, pollHits, downloadHits atomic.Int32
	var receivedAuth string
	var receivedPutBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
			uploadCreateHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "up_1",
				"status":         "pending",
				"upload_url":     "/v1/uploads/up_1/content",
				"upload_headers": map[string]string{"Content-Type": "application/pdf"},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/uploads/up_1/content":
			putHits.Add(1)
			receivedPutBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads/up_1/complete":
			completeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "up_1",
				"status": "completed",
				"file":   map[string]any{"id": "file_in_1"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/parse/jobs":
			submitHits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["ocr_mode"] != "auto" || body["tier"] != "standard" {
				t.Errorf("unexpected job payload: %+v", body)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_1",
				"status": "queued",
				"files":  []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/parse/jobs/job_1":
			n := pollHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"job_id": "job_1",
					"status": "running",
					"files":  []any{},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_1",
				"status": "completed",
				"files": []map[string]any{{
					"status": "completed",
					"output_files": map[string]any{
						"markdown": map[string]any{"file_id": "file_md_1", "bytes": 32},
					},
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/files/file_md_1/content":
			downloadHits.Add(1)
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Paper Title\n\n$$E = mc^2$$\n"))
		default:
			http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Sources: []config.Source{
			{Path: researchDir, Type: "paper", PDFExtractor: "mineru"},
		},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"mineru": {
				BaseURL:             srv.URL,
				APIKey:              "secret-token",
				Tier:                "standard",
				OCRMode:             "auto",
				TimeoutSeconds:      30,
				PollIntervalSeconds: 1,
			},
		},
	}
	opts := ExtractOpts{ProjectDir: projectDir, Config: cfg}

	sc1, err := Extract(pdfPath, "paper", opts)
	if err != nil {
		t.Fatalf("mineru Extract failed: %v", err)
	}
	if sc1.Text != "# Paper Title\n\n$$E = mc^2$$" {
		t.Fatalf("unexpected markdown: %q", sc1.Text)
	}
	if sc1.ExtractEngine != "mineru" {
		t.Fatalf("ExtractEngine = %q, want mineru", sc1.ExtractEngine)
	}
	if string(receivedPutBody) != string(pdfBytes) {
		t.Fatalf("PUT body mismatch: got %q", string(receivedPutBody))
	}
	if receivedAuth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q, want Bearer secret-token", receivedAuth)
	}
	if uploadCreateHits.Load() != 1 || putHits.Load() != 1 || completeHits.Load() != 1 || submitHits.Load() != 1 || pollHits.Load() != 2 || downloadHits.Load() != 1 {
		t.Fatalf("unexpected request counts: create=%d put=%d complete=%d submit=%d poll=%d dl=%d",
			uploadCreateHits.Load(), putHits.Load(), completeHits.Load(), submitHits.Load(), pollHits.Load(), downloadHits.Load())
	}

	// Second call hits disk cache with zero HTTP traffic
	sc2, err := Extract(pdfPath, "paper", opts)
	if err != nil {
		t.Fatalf("second mineru Extract failed: %v", err)
	}
	if sc2.ExtractEngine != "mineru:cache" || sc2.Text != sc1.Text {
		t.Fatalf("expected cache hit with identical content, got engine=%q text=%q", sc2.ExtractEngine, sc2.Text)
	}
	if uploadCreateHits.Load() != 1 || submitHits.Load() != 1 {
		t.Fatalf("cache hit should not call MinerU API again")
	}
}

func TestExtractPDF_MinerUUploadDedupAndCancelDeletesJob(t *testing.T) {
	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "cancel.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 cancel test"), 0o644); err != nil {
		t.Fatal(err)
	}

	var putCalled, cancelCalled atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
			// Server-side sha256 dedup hit: status=completed directly returns file.id
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "up_dedup",
				"status": "completed",
				"file":   map[string]any{"id": "file_reused"},
			})
		case r.Method == http.MethodPut:
			putCalled.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/parse/jobs":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_cancel",
				"status": "running",
				"files":  []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/parse/jobs/job_cancel":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_cancel",
				"status": "running",
				"files":  []any{},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/parse/jobs/job_cancel":
			cancelCalled.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_cancel",
				"status": "canceled",
			})
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	markerPath := filepath.Join(projectDir, "cancel-hook.ran")
	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, PDFExtractor: "mineru"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"mineru": {
				BaseURL:             srv.URL,
				TimeoutSeconds:      30,
				PollIntervalSeconds: 1,
				CancelCommand:       "touch " + markerPath,
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	_, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg, Ctx: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if putCalled.Load() != 0 {
		t.Fatalf("PUT should be skipped on upload dedup hit, got %d calls", putCalled.Load())
	}
	if cancelCalled.Load() != 1 {
		t.Fatalf("expected DELETE /v1/parse/jobs/job_cancel to be called once, got %d", cancelCalled.Load())
	}
	if _, statErr := os.Stat(markerPath); statErr != nil {
		t.Fatalf("expected cancel_command marker %s to exist: %v", markerPath, statErr)
	}
}

func TestExtractPDF_DefaultDoesNotCreateExtractCache(t *testing.T) {
	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "empty.pdf")
	if err := os.WriteFile(pdfPath, []byte("not a valid pdf"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir}},
	}
	_, _ = Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg})

	if _, err := os.Stat(filepath.Join(projectDir, ".sage", extractCacheSubdir)); !os.IsNotExist(err) {
		t.Fatalf("default pdftotext path must not create .sage/%s", extractCacheSubdir)
	}
}

func TestTailBuffer_KeepsLastBytes(t *testing.T) {
	tb := &tailBuffer{limit: 8}
	_, _ = tb.Write([]byte("12345"))
	_, _ = tb.Write([]byte("67890"))
	if got := tb.String(); got != "34567890" {
		t.Fatalf("tailBuffer = %q, want %q", got, "34567890")
	}
	_, _ = tb.Write([]byte("abcdefghijklmnop"))
	if got := tb.String(); got != "ijklmnop" {
		t.Fatalf("tailBuffer after large write = %q, want %q", got, "ijklmnop")
	}
}

func TestExtractPDF_MinerUPollRetriesTransientErrors(t *testing.T) {
	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "retry.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 transient retry"), 0o644); err != nil {
		t.Fatal(err)
	}

	var pollCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "up_r",
				"status": "completed",
				"file":   map[string]any{"id": "file_r"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/parse/jobs":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_retry",
				"status": "running",
				"files":  []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/parse/jobs/job_retry":
			n := pollCalls.Add(1)
			if n <= 2 {
				http.Error(w, "temporary overload", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_retry",
				"status": "completed",
				"files": []map[string]any{{
					"status": "completed",
					"output_files": map[string]any{
						"markdown": map[string]any{"file_id": "file_md_retry", "bytes": 16},
					},
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/files/file_md_retry/content":
			_, _ = w.Write([]byte("# Recovered OK\n"))
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, PDFExtractor: "mineru"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"mineru": {
				BaseURL:             srv.URL,
				TimeoutSeconds:      30,
				PollIntervalSeconds: 1,
			},
		},
	}

	sc, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg})
	if err != nil {
		t.Fatalf("expected transient 503 poll errors to recover, got: %v", err)
	}
	if sc.Text != "# Recovered OK" {
		t.Fatalf("unexpected text: %q", sc.Text)
	}
	if pollCalls.Load() != 3 {
		t.Fatalf("pollCalls = %d, want 3", pollCalls.Load())
	}

	if !isMinerUPermanentPollError(&mineruHTTPError{Status: http.StatusNotFound}) {
		t.Fatalf("404 must be classified as permanent poll error")
	}
	if isMinerUPermanentPollError(&mineruHTTPError{Status: http.StatusServiceUnavailable}) {
		t.Fatalf("503 must be classified as transient poll error")
	}
	if isMinerUPermanentPollError(&mineruHTTPError{Status: http.StatusTooManyRequests}) {
		t.Fatalf("429 must be classified as transient poll error")
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestExtractPDF_DoclingDebugStreamsProgressAndErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake docling is unix-only")
	}

	var logBuf syncLogBuffer
	restore := sagelog.SetLoggerForTest(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})))
	defer restore()

	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "book.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 debug stream test"), 0o644); err != nil {
		t.Fatal(err)
	}

	argsFile := filepath.Join(projectDir, "docling_args.txt")
	envFile := filepath.Join(projectDir, "docling_env.txt")
	fakeBin := filepath.Join(projectDir, "fake-docling.sh")
	script := `#!/bin/sh
printf "%s\n" "$@" > "` + argsFile + `"
echo "PYTHONUNBUFFERED=$PYTHONUNBUFFERED" > "` + envFile + `"
printf "2026-12-05 01:00:00,100\tINFO\tdocling.document_converter: Going to convert document batch...\n" >&2
printf "2026-12-05 01:00:01,200\tDEBUG\tdocling.pipeline.standard_pdf_pipeline: PIPELINE_PROFILING Stage layout: run_id=1 pages=[1, 2] duration=1.200s\n" >&2
printf "2026-12-05 01:00:01,250\tDEBUG\tPIL.PngImagePlugin: STREAM b'IHDR' 16 13\n" >&2
printf "2026-12-05 01:00:01,300\tWARNING\tdocling.pipeline.base_pipeline: Slow OCR batch\n" >&2
printf "2026-12-05 01:00:01,400\tERROR\tdocling.pipeline.standard_pdf_pipeline: Stage table failed on page 2\n" >&2
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--output" ]; then
    out="$a"
    prev=""
    continue
  fi
  prev="$a"
done
echo "# Extracted OK" > "$out/book.md"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, Type: "paper", PDFExtractor: "docling"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"docling": {Command: fakeBin, TimeoutSeconds: 30},
		},
	}

	sc, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if sc.Text != "# Extracted OK" {
		t.Fatalf("unexpected text: %q", sc.Text)
	}

	argsRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argsRaw), "\n-vv\n") {
		t.Fatalf("expected -vv to be injected when debug logging is active, args:\n%s", string(argsRaw))
	}
	envRaw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(envRaw)) != "PYTHONUNBUFFERED=1" {
		t.Fatalf("expected PYTHONUNBUFFERED=1, got %q", strings.TrimSpace(string(envRaw)))
	}

	logs := logBuf.String()
	for _, want := range []string{
		"Going to convert document batch...",
		"PIPELINE_PROFILING Stage layout",
		"Slow OCR batch",
		"Stage table failed on page 2",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected log output to contain %q, got:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "PIL.PngImagePlugin") {
		t.Errorf("unexpected third-party DEBUG noise in logs:\n%s", logs)
	}

	// Respect explicit verbosity flags (-v / --quiet) without injecting duplicate -vv
	if !hasDoclingVerbosityArg([]string{"-v"}) || !hasDoclingVerbosityArg([]string{"--quiet"}) || !hasDoclingVerbosityArg([]string{"--verbose=1"}) {
		t.Fatalf("expected hasDoclingVerbosityArg to detect explicit verbosity flags")
	}
	if hasDoclingVerbosityArg([]string{"--ocr"}) {
		t.Fatalf("unexpected verbosity detection for unrelated flag")
	}
}

func TestExtractPDF_DoclingFailureLogsErrorAndTail(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake docling is unix-only")
	}

	var logBuf syncLogBuffer
	restore := sagelog.SetLoggerForTest(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))
	defer restore()

	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "broken.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 broken"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(projectDir, "fail-docling.sh")
	script := `#!/bin/sh
echo "Traceback (most recent call last):" >&2
echo "RuntimeError: PDF backend crashed on page 5" >&2
exit 1
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, Type: "paper", PDFExtractor: "docling"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"docling": {Command: fakeBin, TimeoutSeconds: 30},
		},
	}

	_, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg})
	if err == nil {
		t.Fatalf("expected Extract to fail")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "PDF backend crashed on page 5") {
		t.Fatalf("expected ERROR log with failure detail, got:\n%s", logs)
	}
}

func TestExtractPDF_MinerUProgressAndErrorLogging(t *testing.T) {
	var logBuf syncLogBuffer
	restore := sagelog.SetLoggerForTest(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	})))
	defer restore()

	projectDir := t.TempDir()
	pdfPath := filepath.Join(projectDir, "progress.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 mineru progress"), 0o644); err != nil {
		t.Fatal(err)
	}

	var pollCalls atomic.Int32
	var failMode atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/uploads":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "up_p",
				"status": "completed",
				"file":   map[string]any{"id": "file_p"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/parse/jobs":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job_prog",
				"status": "queued",
				"tier":   "standard",
				"files":  []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/parse/jobs/job_prog":
			if failMode.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"job_id": "job_prog",
					"status": "failed",
					"files": []map[string]any{{
						"status": "failed",
						"error":  map[string]any{"code": "OCR_OOM", "message": "out of memory"},
					}},
				})
				return
			}
			switch pollCalls.Add(1) {
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"job_id": "job_prog",
					"status": "running",
					"progress": map[string]any{
						"completed":       0,
						"total":           1,
						"extracted_pages": 3,
						"total_pages":     10,
						"stage":           "ocr",
					},
					"files": []map[string]any{{"status": "running"}},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"job_id": "job_prog",
					"status": "running",
					"progress": map[string]any{
						"completed":       0,
						"total":           1,
						"extracted_pages": 8,
						"total_pages":     10,
						"stage":           "layout",
					},
					"files": []map[string]any{{"status": "running"}},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"job_id": "job_prog",
					"status": "completed",
					"progress": map[string]any{
						"completed":       1,
						"total":           1,
						"extracted_pages": 10,
						"total_pages":     10,
					},
					"files": []map[string]any{{
						"status": "completed",
						"parse":  map[string]any{"model_used": "vlm", "duration_ms": 1234},
						"output_files": map[string]any{
							"markdown": map[string]any{"file_id": "file_md_prog", "bytes": 24},
						},
					}},
				})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/files/file_md_prog/content":
			_, _ = w.Write([]byte("# Progress OK\n"))
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Sources: []config.Source{{Path: projectDir, PDFExtractor: "mineru"}},
		PDFExtractors: map[string]config.PDFExtractorConfig{
			"mineru": {
				BaseURL:             srv.URL,
				TimeoutSeconds:      30,
				PollIntervalSeconds: 1,
			},
		},
	}

	sc, err := Extract(pdfPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg})
	if err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	if sc.Text != "# Progress OK" {
		t.Fatalf("unexpected text: %q", sc.Text)
	}

	logs := logBuf.String()
	for _, want := range []string{
		"mineru upload ready",
		"mineru job submitted",
		"pages=3/10",
		"stage=ocr",
		"pages=8/10",
		"stage=layout",
		"mineru downloading markdown",
		"model_used=vlm",
		"parse_duration_ms=1234",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected MinerU log to contain %q, got:\n%s", want, logs)
		}
	}

	// Verify failure case logs level=ERROR with API error detail
	failMode.Store(true)
	pdfFailPath := filepath.Join(projectDir, "fail.pdf")
	if err := os.WriteFile(pdfFailPath, []byte("%PDF-1.4 mineru fail"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Extract(pdfFailPath, "paper", ExtractOpts{ProjectDir: projectDir, Config: cfg}); err == nil {
		t.Fatalf("expected failure when MinerU job returns failed status")
	}
	logs = logBuf.String()
	if !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "OCR_OOM") || !strings.Contains(logs, "out of memory") {
		t.Fatalf("expected ERROR log with OCR_OOM detail, got:\n%s", logs)
	}
}
