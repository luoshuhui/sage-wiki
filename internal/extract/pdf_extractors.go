package extract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/log"
)

const (
	defaultDoclingTimeout        = 3600 * time.Second
	defaultMinerUTimeout         = 7200 * time.Second
	defaultMinerUPollPeriod      = 2 * time.Second
	defaultMinerUBaseURL         = "http://127.0.0.1:8000"
	doclingProgressLogEvery      = 30 * time.Second
	mineruProgressLogEvery       = 30 * time.Second
	mineruDebugProgressLogEvery  = 10 * time.Second
	mineruPollReqTimeout         = 30 * time.Second
	mineruCancelHookTimeout      = 10 * time.Second
	mineruPollMaxTransientErrors = 10
	mineruCancelTimeout          = 3 * time.Second
	extractCacheSubdir           = "extract-cache"
	maxStderrBufferBytes         = 8 * 1024
	maxStderrSnippetBytes        = 500
	maxDoclingLogLineBytes       = 4 * 1024
)

func extractPDFWithOpts(path, sourceType string, opt ExtractOpts) (*SourceContent, error) {
	ctx := opt.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	extractorName := "pdftotext"
	if opt.Config != nil {
		if configured := opt.Config.PDFExtractorForPath(opt.ProjectDir, path); configured != "" {
			extractorName = configured
		}
	}

	spec, ok := opt.Config.ResolvePDFExtractor(extractorName)
	if !ok {
		return nil, fmt.Errorf("extract pdf: unknown pdf_extractor %q for %s", extractorName, path)
	}

	if spec.Type == "" || spec.Type == "pdftotext" {
		return extractPDFBuiltin(ctx, path, sourceType, spec)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pdfHash, fileSize, err := hashFile(path)
	if err != nil {
		return nil, fmt.Errorf("extract pdf: hash %s: %w", path, err)
	}

	var cachePath string
	if opt.ProjectDir != "" {
		cachePath = filepath.Join(opt.ProjectDir, ".sage", extractCacheSubdir, pdfCacheKey(pdfHash, extractorName, spec)+".md")
		if cached, ok := readExtractCache(cachePath); ok {
			log.Info("extract pdf: cache hit", "file", filepath.Base(path), "extractor", extractorName)
			return &SourceContent{
				Path:          path,
				Type:          orDefaultType(sourceType, "paper"),
				Text:          cached,
				ExtractEngine: extractorName + ":cache",
			}, nil
		}
	}

	var sc *SourceContent
	switch spec.Type {
	case "docling":
		sc, err = extractPDFDocling(ctx, path, sourceType, extractorName, spec)
	case "mineru":
		sc, err = extractPDFMinerU(ctx, path, sourceType, extractorName, spec, pdfHash, fileSize)
	default:
		return nil, fmt.Errorf("extract pdf: unsupported pdf_extractor type %q for %s", spec.Type, path)
	}
	if err != nil {
		return nil, err
	}

	if cachePath != "" && sc.Text != "" {
		if mkErr := os.MkdirAll(filepath.Dir(cachePath), 0o755); mkErr != nil {
			log.Warn("extract pdf: failed to create cache dir", "dir", filepath.Dir(cachePath), "err", mkErr)
		} else if wErr := fsutil.WriteFileAtomic(cachePath, []byte(sc.Text), 0o644); wErr != nil {
			log.Warn("extract pdf: failed to write cache", "path", cachePath, "err", wErr)
		}
	}

	return sc, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

type pdfCacheFingerprint struct {
	Extractor       string   `json:"extractor"`
	Type            string   `json:"type"`
	Command         string   `json:"command,omitempty"`
	Args            []string `json:"args,omitempty"`
	ArtifactsPath   string   `json:"artifacts_path,omitempty"`
	Device          string   `json:"device,omitempty"`
	ImageExportMode string   `json:"image_export_mode,omitempty"`
	BaseURL         string   `json:"base_url,omitempty"`
	Tier            string   `json:"tier,omitempty"`
	OCRMode         string   `json:"ocr_mode,omitempty"`
	Env             []string `json:"env,omitempty"`
}

func pdfCacheKey(pdfSHA256, extractorName string, spec config.PDFExtractorConfig) string {
	var envPairs []string
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		envPairs = make([]string, 0, len(keys))
		for _, k := range keys {
			envPairs = append(envPairs, k+"="+spec.Env[k])
		}
	}
	fp := pdfCacheFingerprint{
		Extractor:       extractorName,
		Type:            spec.Type,
		Command:         spec.Command,
		Args:            spec.Args,
		ArtifactsPath:   spec.ArtifactsPath,
		Device:          spec.Device,
		ImageExportMode: spec.ImageExportMode,
		BaseURL:         strings.TrimRight(spec.BaseURL, "/"),
		Tier:            spec.Tier,
		OCRMode:         spec.OCRMode,
		Env:             envPairs,
	}
	raw, _ := json.Marshal(fp)
	sum := sha256.Sum256([]byte(pdfSHA256 + "\n" + string(raw)))
	return hex.EncodeToString(sum[:16])
}

func readExtractCache(cachePath string) (string, bool) {
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return "", false
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", false
	}
	return text, true
}

// ---------------------------------------------------------------------------
// Docling local CLI extractor
// ---------------------------------------------------------------------------

func resolveDoclingCommand(configured string) (string, error) {
	if configured != "" {
		if strings.ContainsRune(configured, filepath.Separator) {
			if info, err := os.Stat(configured); err != nil || info.IsDir() {
				return "", fmt.Errorf("docling command not found at %s", configured)
			}
			return configured, nil
		}
		return exec.LookPath(configured)
	}
	if bin, err := exec.LookPath("docling"); err == nil {
		return bin, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".local", "bin", "docling")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("docling binary not found in PATH or ~/.local/bin/docling")
}

func extractPDFDocling(ctx context.Context, path, sourceType, extractorName string, spec config.PDFExtractorConfig) (*SourceContent, error) {
	bin, err := resolveDoclingCommand(spec.Command)
	if err != nil {
		return nil, fmt.Errorf("extract pdf (%s): %w", extractorName, err)
	}

	timeout := defaultDoclingTimeout
	if spec.TimeoutSeconds > 0 {
		timeout = time.Duration(spec.TimeoutSeconds) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "sage-docling-*")
	if err != nil {
		return nil, fmt.Errorf("extract pdf (%s): create temp dir: %w", extractorName, err)
	}
	defer os.RemoveAll(tmpDir)

	imgMode := spec.ImageExportMode
	if imgMode == "" {
		imgMode = "placeholder"
	}

	fileBase := filepath.Base(path)
	debugMode := log.IsDebug()

	args := []string{"convert", "--to", "md", "--image-export-mode", imgMode}
	if spec.Device != "" {
		args = append(args, "--device", spec.Device)
	}
	if spec.ArtifactsPath != "" {
		args = append(args, "--artifacts-path", spec.ArtifactsPath)
	}
	args = append(args, "--output", tmpDir)
	if debugMode && !hasDoclingVerbosityArg(spec.Args) {
		args = append(args, "-vv")
	}
	args = append(args, spec.Args...)
	args = append(args, path)

	cmd := exec.CommandContext(runCtx, bin, args...)
	configureCancelableCmd(cmd)
	cmd.Env = buildDoclingEnv(spec)

	outWriter := newDoclingOutputWriter(fileBase, extractorName, debugMode)
	cmd.Stdout = outWriter
	cmd.Stderr = outWriter

	start := time.Now()
	log.Info("extract pdf: running docling", "file", fileBase, "extractor", extractorName)

	doneHeartbeat := make(chan struct{})
	go func() {
		ticker := time.NewTicker(doclingProgressLogEvery)
		defer ticker.Stop()
		for {
			select {
			case <-doneHeartbeat:
				return
			case <-ticker.C:
				log.Info("extract pdf: docling in progress",
					"file", fileBase,
					"extractor", extractorName,
					"elapsed", time.Since(start).Round(time.Second).String(),
				)
			}
		}
	}()

	err = cmd.Run()
	close(doneHeartbeat)
	outWriter.Flush()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tail := outWriter.Tail()
		elapsed := time.Since(start).Round(time.Millisecond).String()
		if runCtx.Err() == context.DeadlineExceeded {
			log.Error("extract pdf: docling timed out",
				"file", fileBase,
				"extractor", extractorName,
				"timeout", timeout.String(),
				"elapsed", elapsed,
				"stderr_tail", strings.TrimPrefix(formatStderrTail(tail), ": "),
			)
			return nil, fmt.Errorf("extract pdf (%s): docling timed out after %s for %s", extractorName, timeout, fileBase)
		}
		log.Error("extract pdf: docling failed",
			"file", fileBase,
			"extractor", extractorName,
			"elapsed", elapsed,
			"err", err,
			"stderr_tail", strings.TrimPrefix(formatStderrTail(tail), ": "),
		)
		return nil, fmt.Errorf("extract pdf (%s): docling failed for %s: %w%s", extractorName, fileBase, err, formatStderrTail(tail))
	}

	text, err := readMarkdownDir(tmpDir)
	if err != nil {
		log.Error("extract pdf: read docling output failed",
			"file", fileBase,
			"extractor", extractorName,
			"err", err,
		)
		return nil, fmt.Errorf("extract pdf (%s): read docling output for %s: %w", extractorName, fileBase, err)
	}
	if text == "" {
		log.Error("extract pdf: docling produced empty markdown",
			"file", fileBase,
			"extractor", extractorName,
		)
		return nil, fmt.Errorf("extract pdf (%s): docling produced empty markdown for %s", extractorName, fileBase)
	}

	log.Info("extract pdf: docling done",
		"file", fileBase,
		"extractor", extractorName,
		"chars", len(text),
		"elapsed", time.Since(start).Round(time.Millisecond).String(),
	)

	return &SourceContent{
		Path:          path,
		Type:          orDefaultType(sourceType, "paper"),
		Text:          text,
		ExtractEngine: extractorName,
	}, nil
}

func buildDoclingEnv(spec config.PDFExtractorConfig) []string {
	env := os.Environ()
	if spec.ArtifactsPath != "" && !hasEnvKey(spec.Env, "HF_HUB_OFFLINE") {
		env = append(env, "HF_HUB_OFFLINE=1")
	}
	if !hasEnvKey(spec.Env, "PYTHONUNBUFFERED") {
		env = append(env, "PYTHONUNBUFFERED=1")
	}
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+spec.Env[k])
		}
	}
	return env
}

func hasEnvKey(specEnv map[string]string, key string) bool {
	if _, ok := specEnv[key]; ok {
		return true
	}
	_, ok := os.LookupEnv(key)
	return ok
}

func hasDoclingVerbosityArg(args []string) bool {
	for _, a := range args {
		if a == "-q" || a == "--quiet" || a == "--verbose" || strings.HasPrefix(a, "--verbose=") {
			return true
		}
		if strings.HasPrefix(a, "-v") && strings.Trim(a[1:], "v") == "" {
			return true
		}
	}
	return false
}

type doclingOutputWriter struct {
	mu            sync.Mutex
	tail          tailBuffer
	lineBuf       []byte
	fileBase      string
	extractorName string
	debugMode     bool
}

func newDoclingOutputWriter(fileBase, extractorName string, debugMode bool) *doclingOutputWriter {
	return &doclingOutputWriter{
		tail:          tailBuffer{limit: maxStderrBufferBytes},
		fileBase:      fileBase,
		extractorName: extractorName,
		debugMode:     debugMode,
	}
}

func (w *doclingOutputWriter) Write(p []byte) (int, error) {
	var lines []string
	w.mu.Lock()
	_, _ = w.tail.Write(p)
	for _, b := range p {
		if b == '\n' || b == '\r' {
			if len(w.lineBuf) > 0 {
				lines = append(lines, string(w.lineBuf))
				w.lineBuf = w.lineBuf[:0]
			}
			continue
		}
		w.lineBuf = append(w.lineBuf, b)
		if len(w.lineBuf) >= maxDoclingLogLineBytes {
			lines = append(lines, string(w.lineBuf))
			w.lineBuf = w.lineBuf[:0]
		}
	}
	w.mu.Unlock()

	for _, line := range lines {
		emitDoclingLine(w.fileBase, w.extractorName, w.debugMode, line)
	}
	return len(p), nil
}

func (w *doclingOutputWriter) Flush() {
	w.mu.Lock()
	var rem string
	if len(w.lineBuf) > 0 {
		rem = string(w.lineBuf)
		w.lineBuf = w.lineBuf[:0]
	}
	w.mu.Unlock()

	if rem != "" {
		emitDoclingLine(w.fileBase, w.extractorName, w.debugMode, rem)
	}
}

func (w *doclingOutputWriter) Tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tail.String()
}

func emitDoclingLine(fileBase, extractorName string, debugMode bool, raw string) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return
	}
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) == 3 {
		level := strings.ToUpper(strings.TrimSpace(parts[1]))
		body := strings.TrimSpace(parts[2])
		switch level {
		case "ERROR", "CRITICAL":
			log.Error("extract pdf: docling", "file", fileBase, "extractor", extractorName, "msg", body)
		case "WARNING":
			if debugMode {
				log.Warn("extract pdf: docling", "file", fileBase, "extractor", extractorName, "msg", body)
			}
		case "INFO":
			log.Info("extract pdf: docling", "file", fileBase, "extractor", extractorName, "msg", body)
		case "DEBUG":
			if debugMode && strings.HasPrefix(body, "docling") {
				log.Debug("extract pdf: docling", "file", fileBase, "extractor", extractorName, "msg", body)
			}
		default:
			if debugMode {
				log.Debug("extract pdf: docling", "file", fileBase, "extractor", extractorName, "level", level, "msg", body)
			}
		}
		return
	}
	if isDoclingRawErrorLine(line) {
		log.Error("extract pdf: docling", "file", fileBase, "extractor", extractorName, "line", line)
		return
	}
	if debugMode {
		log.Debug("extract pdf: docling", "file", fileBase, "extractor", extractorName, "line", line)
	}
}

func isDoclingRawErrorLine(line string) bool {
	if strings.Contains(line, "Traceback (most recent call last):") {
		return true
	}
	for _, prefix := range []string{"Error:", "ERROR:", "RuntimeError:", "ValueError:", "OSError:", "MemoryError:", "Exception:"} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func readMarkdownDir(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", fmt.Errorf("no markdown file emitted in %s", dir)
	}
	var parts []string
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		if s := strings.TrimSpace(string(data)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n")), nil
}

type tailBuffer struct {
	limit int
	buf   []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	if len(p) >= b.limit {
		b.buf = append(b.buf[:0], p[len(p)-b.limit:]...)
		return len(p), nil
	}
	if overflow := len(b.buf) + len(p) - b.limit; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	return string(b.buf)
}

func formatStderrTail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > maxStderrSnippetBytes {
		s = "..." + s[len(s)-maxStderrSnippetBytes:]
	}
	return ": " + s
}

// ---------------------------------------------------------------------------
// MinerU V1 HTTP API extractor
// ---------------------------------------------------------------------------

type mineruErrorEnvelope struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type mineruUploadCreateReq struct {
	Filename  string `json:"filename"`
	Bytes     int64  `json:"bytes"`
	MimeType  string `json:"mime_type"`
	Purpose   string `json:"purpose"`
	SHA256Sum string `json:"sha256sum"`
}

type mineruUploadResp struct {
	ID            string            `json:"id"`
	Status        string            `json:"status"`
	UploadURL     string            `json:"upload_url"`
	UploadHeaders map[string]string `json:"upload_headers"`
	File          *struct {
		ID string `json:"id"`
	} `json:"file"`
}

type mineruJobCreateReq struct {
	Files         []mineruJobFileInput `json:"files"`
	OutputFormats []string             `json:"output_formats"`
	Tier          string               `json:"tier,omitempty"`
	OCRMode       string               `json:"ocr_mode,omitempty"`
}

type mineruJobFileInput struct {
	Source mineruFileSource `json:"source"`
}

type mineruFileSource struct {
	Type   string `json:"type"`
	FileID string `json:"file_id"`
}

type mineruJobProgress struct {
	Completed      int     `json:"completed"`
	Failed         int     `json:"failed"`
	Total          int     `json:"total"`
	ExtractedPages int     `json:"extracted_pages,omitempty"`
	TotalPages     int     `json:"total_pages,omitempty"`
	Stage          string  `json:"stage,omitempty"`
	Message        string  `json:"message,omitempty"`
	Percent        float64 `json:"percent,omitempty"`
}

type mineruFileParseInfo struct {
	ModelUsed     string `json:"model_used"`
	DurationMS    int64  `json:"duration_ms"`
	ParserVersion string `json:"parser_version"`
}

type mineruJobResp struct {
	JobID    string              `json:"job_id"`
	Status   string              `json:"status"`
	Tier     string              `json:"tier,omitempty"`
	Progress *mineruJobProgress  `json:"progress,omitempty"`
	Files    []mineruJobFileItem `json:"files"`
}

type mineruJobFileItem struct {
	Status      string               `json:"status"`
	PageRange   string               `json:"page_range,omitempty"`
	Parse       *mineruFileParseInfo `json:"parse,omitempty"`
	OutputFiles *struct {
		Markdown *struct {
			FileID string `json:"file_id"`
			Bytes  int64  `json:"bytes"`
		} `json:"markdown"`
	} `json:"output_files"`
	Error *struct {
		Type    string `json:"type,omitempty"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func newMinerUHTTPClient(baseURL string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if isLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		return http.ProxyFromEnvironment(req)
	}
	return &http.Client{Transport: tr}
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func extractPDFMinerU(ctx context.Context, path, sourceType, extractorName string, spec config.PDFExtractorConfig, pdfHash string, fileSize int64) (*SourceContent, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultMinerUBaseURL
	}
	timeout := defaultMinerUTimeout
	if spec.TimeoutSeconds > 0 {
		timeout = time.Duration(spec.TimeoutSeconds) * time.Second
	}
	pollInterval := defaultMinerUPollPeriod
	if spec.PollIntervalSeconds > 0 {
		pollInterval = time.Duration(spec.PollIntervalSeconds) * time.Second
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := newMinerUHTTPClient(baseURL)
	start := time.Now()
	fileBase := filepath.Base(path)
	log.Info("extract pdf: submitting to mineru", "file", fileBase, "extractor", extractorName, "base_url", baseURL)

	fileID, dedup, err := mineruUploadFile(runCtx, client, baseURL, spec.APIKey, path, pdfHash, fileSize)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Error("extract pdf: mineru upload failed",
			"file", fileBase,
			"extractor", extractorName,
			"err", err,
		)
		return nil, fmt.Errorf("extract pdf (%s): mineru upload %s: %w", extractorName, fileBase, err)
	}
	log.Debug("extract pdf: mineru upload ready",
		"file", fileBase,
		"extractor", extractorName,
		"file_id", fileID,
		"bytes", fileSize,
		"dedup", dedup,
		"elapsed", time.Since(start).Round(time.Millisecond).String(),
	)

	jobReq := mineruJobCreateReq{
		Files: []mineruJobFileInput{{
			Source: mineruFileSource{Type: "file_id", FileID: fileID},
		}},
		OutputFormats: []string{"markdown"},
		Tier:          spec.Tier,
		OCRMode:       spec.OCRMode,
	}

	var job mineruJobResp
	if err := mineruDoJSON(runCtx, client, http.MethodPost, baseURL+"/v1/parse/jobs", spec.APIKey, jobReq, &job); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Error("extract pdf: mineru submit failed",
			"file", fileBase,
			"extractor", extractorName,
			"err", err,
		)
		return nil, fmt.Errorf("extract pdf (%s): mineru submit job for %s: %w", extractorName, fileBase, err)
	}
	if job.JobID == "" {
		log.Error("extract pdf: mineru empty job_id", "file", fileBase, "extractor", extractorName)
		return nil, fmt.Errorf("extract pdf (%s): mineru returned empty job_id for %s", extractorName, fileBase)
	}

	log.Info("extract pdf: mineru job submitted", mineruProgressAttrs(fileBase, extractorName, job.JobID, job, time.Since(start))...)

	if !isMinerUTerminalStatus(job.Status) {
		job, err = mineruPollJob(runCtx, ctx, client, baseURL, spec.APIKey, job.JobID, fileBase, extractorName, job, pollInterval, timeout, start, spec.CancelCommand)
		if err != nil {
			return nil, err
		}
	}

	mdFileID, err := mineruExtractMarkdownFileID(job)
	if err != nil {
		log.Error("extract pdf: mineru job failed",
			"file", fileBase,
			"extractor", extractorName,
			"job_id", job.JobID,
			"status", job.Status,
			"err", err,
		)
		return nil, fmt.Errorf("extract pdf (%s): mineru job %s for %s: %w", extractorName, job.JobID, fileBase, err)
	}

	log.Debug("extract pdf: mineru downloading markdown",
		"file", fileBase,
		"extractor", extractorName,
		"job_id", job.JobID,
		"file_id", mdFileID,
	)

	mdBytes, err := mineruDownloadFile(runCtx, client, baseURL, spec.APIKey, mdFileID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Error("extract pdf: mineru download failed",
			"file", fileBase,
			"extractor", extractorName,
			"job_id", job.JobID,
			"file_id", mdFileID,
			"err", err,
		)
		return nil, fmt.Errorf("extract pdf (%s): mineru download markdown for %s: %w", extractorName, fileBase, err)
	}

	text := strings.TrimSpace(string(mdBytes))
	if text == "" {
		log.Error("extract pdf: mineru produced empty markdown",
			"file", fileBase,
			"extractor", extractorName,
			"job_id", job.JobID,
		)
		return nil, fmt.Errorf("extract pdf (%s): mineru produced empty markdown for %s", extractorName, fileBase)
	}

	doneAttrs := []any{
		"file", fileBase,
		"extractor", extractorName,
		"job_id", job.JobID,
		"chars", len(text),
		"elapsed", time.Since(start).Round(time.Millisecond).String(),
	}
	if len(job.Files) > 0 && job.Files[0].Parse != nil {
		if job.Files[0].Parse.ModelUsed != "" {
			doneAttrs = append(doneAttrs, "model_used", job.Files[0].Parse.ModelUsed)
		}
		if job.Files[0].Parse.DurationMS > 0 {
			doneAttrs = append(doneAttrs, "parse_duration_ms", job.Files[0].Parse.DurationMS)
		}
	}
	log.Info("extract pdf: mineru done", doneAttrs...)

	return &SourceContent{
		Path:          path,
		Type:          orDefaultType(sourceType, "paper"),
		Text:          text,
		ExtractEngine: extractorName,
	}, nil
}

func mineruUploadFile(ctx context.Context, client *http.Client, baseURL, apiKey, path, pdfHash string, fileSize int64) (string, bool, error) {
	createReq := mineruUploadCreateReq{
		Filename:  filepath.Base(path),
		Bytes:     fileSize,
		MimeType:  "application/pdf",
		Purpose:   "parse",
		SHA256Sum: pdfHash,
	}
	var up mineruUploadResp
	if err := mineruDoJSON(ctx, client, http.MethodPost, baseURL+"/v1/uploads", apiKey, createReq, &up); err != nil {
		return "", false, err
	}
	if up.Status == "completed" && up.File != nil && up.File.ID != "" {
		return up.File.ID, true, nil
	}
	if up.ID == "" || up.UploadURL == "" {
		return "", false, fmt.Errorf("invalid upload response: status=%q id=%q", up.Status, up.ID)
	}

	uploadURL := up.UploadURL
	if strings.HasPrefix(uploadURL, "/") {
		uploadURL = baseURL + uploadURL
	}

	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, f)
	if err != nil {
		return "", false, err
	}
	putReq.ContentLength = fileSize
	if apiKey != "" && sameOrigin(baseURL, uploadURL) {
		putReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range up.UploadHeaders {
		putReq.Header.Set(k, v)
	}
	if putReq.Header.Get("Content-Type") == "" {
		putReq.Header.Set("Content-Type", "application/pdf")
	}

	putResp, err := client.Do(putReq)
	if err != nil {
		return "", false, err
	}
	putBody, _ := io.ReadAll(putResp.Body)
	putResp.Body.Close()
	if putResp.StatusCode >= 400 {
		return "", false, parseMinerUHTTPError(putResp.StatusCode, putBody)
	}

	var done mineruUploadResp
	if err := mineruDoJSON(ctx, client, http.MethodPost, baseURL+"/v1/uploads/"+url.PathEscape(up.ID)+"/complete", apiKey, nil, &done); err != nil {
		return "", false, err
	}
	if done.File == nil || done.File.ID == "" {
		return "", false, fmt.Errorf("upload complete response missing file.id")
	}
	return done.File.ID, false, nil
}

func mineruPollJob(
	runCtx, parentCtx context.Context,
	client *http.Client,
	baseURL, apiKey, jobID, fileBase, extractorName string,
	initialJob mineruJobResp,
	pollInterval, timeout time.Duration,
	start time.Time,
	cancelCommand string,
) (mineruJobResp, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	lastSig := mineruProgressSignature(initialJob)
	lastInfoLog := start
	lastDebugLog := start
	pollURL := baseURL + "/v1/parse/jobs/" + url.PathEscape(jobID)
	consecutiveErrs := 0

	for {
		select {
		case <-runCtx.Done():
			mineruCancelJob(client, baseURL, apiKey, jobID, cancelCommand)
			if parentCtx.Err() != nil {
				return mineruJobResp{}, parentCtx.Err()
			}
			log.Error("extract pdf: mineru job timed out",
				"file", fileBase,
				"extractor", extractorName,
				"job_id", jobID,
				"timeout", timeout.String(),
			)
			return mineruJobResp{}, fmt.Errorf("extract pdf (%s): mineru job %s timed out after %s for %s", extractorName, jobID, timeout, fileBase)
		case <-ticker.C:
			pollCtx, pollCancel := context.WithTimeout(runCtx, mineruPollReqTimeout)
			var job mineruJobResp
			err := mineruDoJSON(pollCtx, client, http.MethodGet, pollURL, apiKey, nil, &job)
			pollCancel()
			if err != nil {
				if runCtx.Err() != nil {
					mineruCancelJob(client, baseURL, apiKey, jobID, cancelCommand)
					if parentCtx.Err() != nil {
						return mineruJobResp{}, parentCtx.Err()
					}
					log.Error("extract pdf: mineru job timed out",
						"file", fileBase,
						"extractor", extractorName,
						"job_id", jobID,
						"timeout", timeout.String(),
					)
					return mineruJobResp{}, fmt.Errorf("extract pdf (%s): mineru job %s timed out after %s for %s", extractorName, jobID, timeout, fileBase)
				}
				if isMinerUPermanentPollError(err) {
					log.Error("extract pdf: mineru poll failed",
						"file", fileBase,
						"extractor", extractorName,
						"job_id", jobID,
						"err", err,
					)
					return mineruJobResp{}, fmt.Errorf("extract pdf (%s): poll mineru job %s: %w", extractorName, jobID, err)
				}
				consecutiveErrs++
				log.Warn("extract pdf: mineru poll transient error, retrying",
					"file", fileBase,
					"extractor", extractorName,
					"job_id", jobID,
					"attempt", consecutiveErrs,
					"max_attempts", mineruPollMaxTransientErrors,
					"err", err,
				)
				if consecutiveErrs >= mineruPollMaxTransientErrors {
					log.Error("extract pdf: mineru poll aborted",
						"file", fileBase,
						"extractor", extractorName,
						"job_id", jobID,
						"attempts", consecutiveErrs,
						"err", err,
					)
					return mineruJobResp{}, fmt.Errorf("extract pdf (%s): poll mineru job %s failed after %d consecutive errors: %w", extractorName, jobID, consecutiveErrs, err)
				}
				continue
			}
			consecutiveErrs = 0
			sig := mineruProgressSignature(job)
			elapsed := time.Since(start)
			if isMinerUTerminalStatus(job.Status) {
				if sig != lastSig {
					log.Info("extract pdf: mineru progress", mineruProgressAttrs(fileBase, extractorName, jobID, job, elapsed)...)
				}
				return job, nil
			}
			if sig != lastSig {
				log.Info("extract pdf: mineru progress", mineruProgressAttrs(fileBase, extractorName, jobID, job, elapsed)...)
				lastSig = sig
				now := time.Now()
				lastInfoLog = now
				lastDebugLog = now
				continue
			}
			if time.Since(lastInfoLog) >= mineruProgressLogEvery {
				log.Info("extract pdf: mineru job in progress", mineruProgressAttrs(fileBase, extractorName, jobID, job, elapsed)...)
				now := time.Now()
				lastInfoLog = now
				lastDebugLog = now
			} else if log.IsDebug() && time.Since(lastDebugLog) >= mineruDebugProgressLogEvery {
				log.Debug("extract pdf: mineru job in progress", mineruProgressAttrs(fileBase, extractorName, jobID, job, elapsed)...)
				lastDebugLog = time.Now()
			}
		}
	}
}

func mineruProgressSignature(job mineruJobResp) string {
	fileStatus := ""
	if len(job.Files) > 0 {
		fileStatus = job.Files[0].Status
	}
	if job.Progress == nil {
		return job.Status + "|" + fileStatus
	}
	p := job.Progress
	return fmt.Sprintf("%s|%s|%d/%d/%d|%d/%d|%.2f|%s|%s",
		job.Status, fileStatus,
		p.Completed, p.Failed, p.Total,
		p.ExtractedPages, p.TotalPages,
		p.Percent, p.Stage, p.Message,
	)
}

func mineruProgressAttrs(fileBase, extractorName, jobID string, job mineruJobResp, elapsed time.Duration) []any {
	attrs := []any{
		"file", fileBase,
		"extractor", extractorName,
		"job_id", jobID,
		"status", job.Status,
	}
	if len(job.Files) > 0 && job.Files[0].Status != "" {
		attrs = append(attrs, "file_status", job.Files[0].Status)
	}
	if job.Tier != "" {
		attrs = append(attrs, "tier", job.Tier)
	}
	if job.Progress != nil {
		p := job.Progress
		if p.Total > 0 {
			attrs = append(attrs, "progress", fmt.Sprintf("%d/%d", p.Completed, p.Total))
		}
		if p.Failed > 0 {
			attrs = append(attrs, "failed", p.Failed)
		}
		if p.TotalPages > 0 {
			attrs = append(attrs, "pages", fmt.Sprintf("%d/%d", p.ExtractedPages, p.TotalPages))
		}
		if p.Percent > 0 {
			attrs = append(attrs, "percent", p.Percent)
		}
		if p.Stage != "" {
			attrs = append(attrs, "stage", p.Stage)
		}
		if p.Message != "" {
			attrs = append(attrs, "message", p.Message)
		}
	}
	attrs = append(attrs, "elapsed", elapsed.Round(time.Second).String())
	return attrs
}

func mineruCancelJob(client *http.Client, baseURL, apiKey, jobID, cancelCommand string) {
	defer runMinerUCancelCommand(cancelCommand)

	cancelCtx, cancel := context.WithTimeout(context.Background(), mineruCancelTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cancelCtx, http.MethodDelete, baseURL+"/v1/parse/jobs/"+url.PathEscape(jobID), nil)
	if err != nil {
		return
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func runMinerUCancelCommand(cancelCommand string) {
	cmdText := strings.TrimSpace(cancelCommand)
	if cmdText == "" {
		return
	}
	hookCtx, cancel := context.WithTimeout(context.Background(), mineruCancelHookTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(hookCtx, "cmd", "/C", cmdText)
	} else {
		cmd = exec.CommandContext(hookCtx, "sh", "-c", cmdText)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Warn("extract pdf: mineru cancel_command failed", "command", cmdText, "err", err, "output", strings.TrimSpace(string(out)))
		return
	}
	log.Info("extract pdf: mineru cancel_command completed", "command", cmdText)
}

func mineruExtractMarkdownFileID(job mineruJobResp) (string, error) {
	if job.Status == "canceled" {
		return "", fmt.Errorf("job was canceled")
	}
	if len(job.Files) == 0 {
		return "", fmt.Errorf("status=%s with no file results", job.Status)
	}
	f0 := job.Files[0]
	if f0.Status != "completed" {
		if f0.Error != nil && (f0.Error.Code != "" || f0.Error.Message != "") {
			return "", fmt.Errorf("file status=%s (%s: %s)", f0.Status, f0.Error.Code, f0.Error.Message)
		}
		return "", fmt.Errorf("job status=%s, file status=%s", job.Status, f0.Status)
	}
	if f0.OutputFiles == nil || f0.OutputFiles.Markdown == nil || f0.OutputFiles.Markdown.FileID == "" {
		return "", fmt.Errorf("completed file result missing markdown output file_id")
	}
	return f0.OutputFiles.Markdown.FileID, nil
}

func mineruDownloadFile(ctx context.Context, client *http.Client, baseURL, apiKey, fileID string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/files/"+url.PathEscape(fileID)+"/content", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, parseMinerUHTTPError(resp.StatusCode, body)
	}
	return body, nil
}

func mineruDoJSON(ctx context.Context, client *http.Client, method, endpoint, apiKey string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return parseMinerUHTTPError(resp.StatusCode, respBytes)
	}
	if len(bytes.TrimSpace(respBytes)) == 0 {
		return nil
	}
	var env mineruErrorEnvelope
	if json.Unmarshal(respBytes, &env) == nil && env.Error != nil && (env.Error.Code != "" || env.Error.Message != "") {
		return fmt.Errorf("mineru api error (%s): %s", env.Error.Code, env.Error.Message)
	}
	if out != nil {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("decode mineru response: %w", err)
		}
	}
	return nil
}

type mineruHTTPError struct {
	Status  int
	Code    string
	Message string
}

func (e *mineruHTTPError) Error() string {
	if e.Code != "" || e.Message != "" {
		if e.Code != "" {
			return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, e.Message)
		}
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func isMinerUPermanentPollError(err error) bool {
	var he *mineruHTTPError
	if !errors.As(err, &he) {
		return false
	}
	return he.Status >= 400 && he.Status < 500 && he.Status != http.StatusTooManyRequests && he.Status != http.StatusRequestTimeout
}

func parseMinerUHTTPError(status int, body []byte) error {
	var env mineruErrorEnvelope
	if json.Unmarshal(body, &env) == nil && env.Error != nil && (env.Error.Code != "" || env.Error.Message != "") {
		return &mineruHTTPError{Status: status, Code: env.Error.Code, Message: env.Error.Message}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > maxStderrSnippetBytes {
		msg = msg[:maxStderrSnippetBytes] + "..."
	}
	return &mineruHTTPError{Status: status, Message: msg}
}

func isMinerUTerminalStatus(status string) bool {
	switch status {
	case "completed", "partial", "failed", "canceled":
		return true
	default:
		return false
	}
}

func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}
