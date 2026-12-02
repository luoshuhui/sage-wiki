package compiler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/llm"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/metrics"
	"github.com/xoai/sage-wiki/internal/prompts"
)

// SummaryResult holds the output of summarizing a source.
type SummaryResult struct {
	SourcePath  string
	SummaryPath string
	Summary     string
	Concepts    []string
	ChunkCount  int
	Error       error
	// Cancelled marks a source skipped because the compile was cancelled. It is
	// neither success nor failure: it stays unmarked in the manifest so the next
	// compile reprocesses it, and it is NOT recorded as a failure.
	Cancelled bool
}

// SummarizeOpts configures a summarization pass.
type SummarizeOpts struct {
	Ctx          context.Context // optional; checked between sources for cancellation
	ProjectDir   string
	OutputDir    string
	Sources      []SourceInfo
	Client       *llm.Client
	Model                 string
	MaxTokens             int
	SummaryGroupMaxBytes  int
	SummaryChunkMinTokens int
	MaxParallel           int
	Progress              *Progress
	UserTZ       *time.Location
	Language     string
	Backpressure *BackpressureController // optional; if nil, uses fixed semaphore
	ExtractOpts  []extract.ExtractOpts   // optional; passed to extract.Extract
	Prompts      *prompts.Registry       // optional; nil = prompts package default
	// Summary filename scheme + configured source roots for "relative" naming
	// (issue #107). SummaryNaming "" behaves as "full".
	SummaryNaming string
	SourceRoots   []string
	// Temperature (SPEC-04 D2): the compile sampling temperature — always
	// non-nil from cfg.Compiler.CompileTemperature() at construction sites.
	Temperature *float64
	// Budgets, when set, enforces the per-doc compile_doc_timeout
	// stopwatch (SPEC-08 D6): each source's summarize unit runs under a
	// deadline derived from its remaining budget. nil = no per-doc bound.
	Budgets *DocBudgets
	// ForceRegenerate disables the on-disk summary cache for this run (SPEC-04
	// `--force`). The cache exists to make *interrupted* compiles cheap to
	// resume; it must not silently override a deliberate recompile, or
	// `--force` is a no-op for the caller's actual goal — e.g. after editing
	// prompts/*.md the summary would be served from cache and stay
	// byte-identical (issue #219).
	ForceRegenerate bool
	ModelErrors     *ModelErrorGuard

	// ContextHash is the tier-3 compile context digest (compilekey
	// ContextDigest). When non-empty, summary reuse additionally requires
	// the stored context_hash stamp to be PRESENT AND MATCHING — absent ⇒
	// regenerate ⇒ restamp (self-healing per doc; closes the drift path
	// where a template/models/config change scheduled the doc via R5 and the
	// cache then served the stale body, issue #219). Empty (unthreaded or
	// test callers) keeps legacy source-hash-only semantics — a stated
	// decision, not an accident.
	ContextHash string
}

// Summarize processes sources through Pass 1, producing summaries.
func Summarize(opts SummarizeOpts) []SummaryResult {
	// P2-2: batch-mode compiles bypass this function (submit/resume returns
	// before runTiers) — no pass duration is recorded for batch pass 1 (spec
	// pinned caveat). Batch runs also emit no phase-end snapshots.
	defer metrics.ObserveDuration(metrics.HistogramNamed("compile_pass_duration_seconds", metrics.CompileBuckets(), "pass", "summarize"), time.Now())
	maxParallel := opts.MaxParallel
	if maxParallel <= 0 {
		maxParallel = 20
	}

	results := make([]SummaryResult, len(opts.Sources))
	var wg sync.WaitGroup
	var done atomic.Int32
	var consecutiveErrors atomic.Int32
	total := len(opts.Sources)
	var stopped atomic.Bool

	// Use BackpressureController if available, otherwise fixed semaphore
	var sem chan struct{}
	if opts.Backpressure == nil {
		sem = make(chan struct{}, maxParallel)
	}

	for i, src := range opts.Sources {
		// Check for context cancellation between sources
		if opts.Ctx != nil {
			select {
			case <-opts.Ctx.Done():
				// Cancelled != failed: leave it unprocessed so a resume retries it.
				results[i] = SummaryResult{SourcePath: src.Path, Cancelled: true}
				stopped.Store(true)
				continue
			default:
			}
		}

		if stopped.Load() || (opts.ModelErrors != nil && opts.ModelErrors.Tripped()) {
			results[i] = SummaryResult{SourcePath: src.Path, Error: fmt.Errorf("skipped: circuit breaker triggered")}
			continue
		}

		wg.Add(1)

		// Acquire concurrency slot
		var release func()
		if opts.Backpressure != nil {
			release = opts.Backpressure.Acquire()
		} else {
			sem <- struct{}{}
			release = func() { <-sem }
		}

		go func(idx int, info SourceInfo) {
			defer wg.Done()
			defer release()

			// SPEC-08 D6: the per-doc budget bounds this unit. Queueing
			// (sem wait above) never consumes budget — only unit runtime.
			unitCtx := opts.Ctx
			var budget *DocBudget
			var cancelUnit context.CancelFunc
			if opts.Budgets != nil {
				budget = opts.Budgets.For(info.Path)
				if budget.Expired() {
					results[idx] = SummaryResult{SourcePath: info.Path, Error: docTimeoutError(budget)}
					n := int(done.Add(1))
					log.Warn("summarize skipped: per-doc timeout budget exhausted", "progress", fmt.Sprintf("%d/%d", n, total), "source", info.Path)
					return
				}
				unitCtx, cancelUnit = budget.UnitContext(opts.Ctx)
			}
			start := time.Now()
			sumCtx := WithModelErrorGuard(unitCtx, opts.ModelErrors)
			result := summarizeOneWithProgress(sumCtx, opts.ProjectDir, opts.OutputDir, info, opts.Client, opts.Model, opts.MaxTokens, opts.SummaryChunkMinTokens, opts.UserTZ, opts.Language, opts.SummaryNaming, opts.SourceRoots, opts.Prompts, opts.Temperature, opts.ForceRegenerate, opts.ContextHash, opts.SummaryGroupMaxBytes, opts.Progress, opts.ExtractOpts...)
			if budget != nil {
				budgetTimedOut := budget.finishUnit(unitCtx, time.Since(start), result.Error)
				cancelUnit()
				if budgetTimedOut {
					result.Error = docTimeoutError(budget)
				}
			}
			results[idx] = result

			n := int(done.Add(1))
			if result.Error != nil {
				// Signal backpressure controller on rate limit errors
				if opts.Backpressure != nil && llm.IsRateLimitError(result.Error) {
					delay := opts.Backpressure.OnRateLimit()
					log.Warn("rate limited, backing off", "delay", delay, "new_limit", opts.Backpressure.CurrentLimit())
					sleepWithContext(opts.Ctx, delay)
				}
				if !result.Cancelled && !errors.Is(result.Error, context.Canceled) && opts.ModelErrors != nil {
					if opts.ModelErrors.RecordError(result.Error) {
						stopped.Store(true)
					}
				}
				errCount := consecutiveErrors.Add(1)
				log.Error("summarize failed", "progress", fmt.Sprintf("%d/%d", n, total), "source", info.Path, "error", result.Error)
				if errCount >= 5 {
					log.Error("circuit breaker: 5 consecutive failures, skipping remaining sources")
					stopped.Store(true)
				}
			} else {
				if opts.Backpressure != nil {
					opts.Backpressure.OnSuccess()
				}
				if opts.ModelErrors != nil {
					opts.ModelErrors.RecordSuccess()
				}
				consecutiveErrors.Store(0)
				log.Info("summarized", "progress", fmt.Sprintf("%d/%d", n, total), "source", info.Path)
			}
		}(i, src)
	}

	wg.Wait()
	return results
}

func sleepWithContext(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	if ctx == nil || ctx.Done() == nil {
		time.Sleep(d)
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func summarizeOne(
	ctx context.Context,
	projectDir string,
	outputDir string,
	info SourceInfo,
	client *llm.Client,
	model string,
	maxTokens int,
	userTZ *time.Location,
	language string,
	summaryNaming string,
	sourceRoots []string,
	pr *prompts.Registry,
	temp *float64,
	regenerate bool,
	contextHash string,
	maxGroupBytes int,
	extractOpts ...extract.ExtractOpts,
) SummaryResult {
	return summarizeOneWithProgress(ctx, projectDir, outputDir, info, client, model, maxTokens, minChunkTokenBudget, userTZ, language, summaryNaming, sourceRoots, pr, temp, regenerate, contextHash, maxGroupBytes, nil, extractOpts...)
}

func summarizeOneWithProgress(
	ctx context.Context,
	projectDir string,
	outputDir string,
	info SourceInfo,
	client *llm.Client,
	model string,
	maxTokens int,
	chunkMinTokens int,
	userTZ *time.Location,
	language string,
	summaryNaming string,
	sourceRoots []string,
	pr *prompts.Registry,
	temp *float64,
	regenerate bool,
	contextHash string,
	maxGroupBytes int,
	progress *Progress,
	extractOpts ...extract.ExtractOpts,
) SummaryResult {
	result := SummaryResult{SourcePath: info.Path}

	// Resolve the summary filename under the configured naming scheme (issue
	// #107). The SAME name is used for the reuse-lookup below and every write,
	// so a scheme change consistently reuses/writes one filename per source.
	// Root resolution is only needed for "relative"; skip it under the default.
	root := ""
	if summaryNaming == "relative" {
		root = resolveSourceRoot(info.Path, sourceRoots)
	}
	summaryName := SummaryFilenameMode(info.Path, root, summaryNaming)

	// Skip LLM call if a valid summary file already exists on disk with a matching
	// source hash. This is what makes an interrupted compile cheap to resume:
	// sources whose summaries survived are reused instead of re-billed. The
	// source_hash field in the frontmatter guards against serving stale summaries
	// for modified sources.
	//
	// NOT under --force (SPEC-04): the cache is a resume optimization, not an
	// override for a deliberate recompile. Without this guard, `compile --force`
	// after editing prompts/*.md reports the doc as recompiled while writing back
	// the cached summary unchanged (issue #219) — the new template never applies.
	summaryPath := filepath.ToSlash(filepath.Join(outputDir, "summaries", summaryName))
	absSummary := filepath.Join(projectDir, summaryPath)
	if existing, err := os.ReadFile(absSummary); err == nil && !regenerate {
		body := string(existing)
		// Parse source_hash AND context_hash from YAML frontmatter in ONE
		// pass — no break on first match: the writer emits context_hash
		// after source_hash, and a first-match break would never reach it
		// (the parser trap the #219 plan review flagged; the round-trip test
		// uses a fixture PRODUCED BY writeSummaryFile, not hand-typed).
		// source_hash guards against modified sources; context_hash guards
		// against context drift (template/models/config — issue #219).
		var storedHash, storedContext string
		if strings.HasPrefix(body, "---\n") {
			if end := strings.Index(body[4:], "\n---\n"); end >= 0 {
				frontmatter := body[4 : 4+end]
				for _, line := range strings.Split(frontmatter, "\n") {
					if v, ok := strings.CutPrefix(line, "source_hash: "); ok {
						storedHash = v
					} else if v, ok := strings.CutPrefix(line, "context_hash: "); ok {
						storedContext = v
					}
				}
				body = body[4+end+5:]
			}
		}
		body = strings.TrimSpace(body)
		// Context gate: when the run computed a context hash, the stamp must
		// be present AND matching. Absent ⇒ regenerate ⇒ restamp (self-heal
		// — every legacy summary crosses this exactly once). Mismatch ⇒ a
		// template/models/config change drifted the key; the cached body is
		// stale by construction. Empty run hash (unthreaded/test caller) ⇒
		// legacy semantics.
		contextOK := contextHash == "" || (storedContext != "" && storedContext == contextHash)
		if len(body) >= 100 && storedHash != "" && storedHash == info.Hash && contextOK {
			log.Info("reusing existing summary", "path", info.Path)
			result.Summary = body
			result.SummaryPath = summaryPath
			// Note: result.Concepts is left nil; concept extraction runs separately
			// in Pass 2 and does not depend on this field.
			return result
		}
	}

	// Extract source content
	absPath := resolveSourcePath(projectDir, info.Path)
	content, err := extract.Extract(absPath, info.Type, extract.WithContext(ctx, extractOpts...)...)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			result.Cancelled = true
		}
		result.Error = fmt.Errorf("extract: %w", err)
		return result
	}

	var summaryText string

	// Handle image sources — use vision if available
	if extract.IsImageSource(content) {
		text, err := summarizeImage(ctx, projectDir, info, client, model, maxTokens, temp)
		if err != nil {
			result.Error = err
			return result
		}
		summaryText = text
		return writeSummaryFile(projectDir, outputDir, info, summaryName, content, summaryText, result, userTZ, contextHash)
	}

	// Chunk if needed
	extract.ChunkIfNeeded(content, maxTokens*2) // Allow 2x for input
	result.ChunkCount = content.ChunkCount

	// Select prompt template — try type-specific first, fall back to article
	templateName := "summarize_" + content.Type
	if _, err := renderPrompt(pr, templateName, prompts.SummarizeData{}, ""); err != nil {
		templateName = "summarize_article" // fallback for unknown types
	}

	if content.ChunkCount <= 1 && (maxGroupBytes <= 0 || len(content.Text) <= maxGroupBytes) {
		// Single-chunk summarization
		prompt, err := renderPrompt(pr, templateName, prompts.SummarizeData{
			SourcePath: info.Path,
			SourceType: content.Type,
			MaxTokens:  maxTokens,
		}, language)
		if err != nil {
			result.Error = fmt.Errorf("render prompt: %w", err)
			return result
		}

		resp, err := client.ChatCompletionCtx(ctx, []llm.Message{
			{Role: "system", Content: "You are a research assistant creating structured summaries for a personal knowledge wiki."},
			{Role: "user", Content: prompt + "\n\n" + prompts.WrapUntrusted(content.Text)},
		}, llm.CallOpts{Model: model, MaxTokens: maxTokens, Temperature: temp})
		if err != nil {
			result.Error = fmt.Errorf("llm call: %w", err)
			return result
		}

		if gErr := emptyContentError(resp, "summary", info.Path); gErr != nil {
			result.Error = gErr
			return result
		}
		summaryText = resp.Content
	} else {
		// Multi-chunk: summarize each chunk, then synthesize hierarchically
		chunks := content.Chunks
		if len(chunks) == 0 {
			chunks = []extract.Chunk{{Index: 0, Text: content.Text}}
		}
		if regenerate {
			removeStageSummaries(projectDir, info.Path)
		}
		chunkSummaries, err := summarizeChunksWithCache(ctx, projectDir, contextHash, chunks, info, templateName, content.Type, client, model, maxTokens, chunkMinTokens, maxGroupBytes, language, pr, temp, progress)
		if err != nil {
			result.Error = err
			return result
		}

		// Hierarchical synthesis: reduce in groups until we have a single summary
		summaryText, err = synthesizeHierarchicalWithCache(ctx, projectDir, contextHash, info, chunkSummaries, client, model, maxTokens, chunkMinTokens, maxGroupBytes, language, temp, progress)
		if err != nil {
			result.Error = err
			return result
		}
	}

	if err := validateSummary(summaryText); err != nil {
		result.Error = fmt.Errorf("summary quality check failed for %s: %w", info.Path, err)
		return result
	}

	return writeSummaryFile(projectDir, outputDir, info, summaryName, content, summaryText, result, userTZ, contextHash)
}

// emptyContentError returns a non-nil error when an LLM response carries no
// usable text content, embedding finish_reason/reasoning diagnostics (via
// EmptyContentDetails) so callers can tell reasoning-model truncation from
// other failures. Returns nil when content is present. Shared by every compile
// pass that turns an LLM response into a written file (single-chunk + image
// summarize, article writer, batch summarize) so an empty response fails the
// unit — and is retried next compile — instead of writing a hollow file.
func emptyContentError(resp *llm.Response, unit, name string) error {
	if resp != nil && strings.TrimSpace(resp.Content) != "" {
		return nil
	}
	return fmt.Errorf("empty %s for %q: %s", unit, name, resp.EmptyContentDetails())
}

// validateSummary checks minimum quality thresholds for a generated summary.
// Returns an error if the summary is too short or lacks basic structure,
// causing the source to be marked as failed and retried on next compile.
func validateSummary(text string) error {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) < 100 {
		return fmt.Errorf("summary too short (%d chars, minimum 100)", len(runes))
	}
	return nil
}

func writeSummaryFile(projectDir, outputDir string, info SourceInfo, summaryName string, content *extract.SourceContent, summaryText string, result SummaryResult, loc *time.Location, contextHash string) SummaryResult {
	summaryDir := filepath.Join(projectDir, outputDir, "summaries")
	os.MkdirAll(summaryDir, 0755)

	summaryPath := filepath.ToSlash(filepath.Join(outputDir, "summaries", summaryName))
	absOutputPath := filepath.Join(projectDir, summaryPath)

	frontmatter := fmt.Sprintf(`---
source: %s
source_type: %s
source_hash: %s
context_hash: %s
compiled_at: %s
chunk_count: %d
---

`, info.Path, content.Type, info.Hash, contextHash, timeNow(loc), content.ChunkCount)

	// Canonical write-then-index order (I2): write the summary atomically first;
	// the caller then indexes it into the DB and the compile marks the manifest.
	if err := fsutil.WriteFileAtomic(absOutputPath, []byte(frontmatter+summaryText), 0644); err != nil {
		result.Error = fmt.Errorf("write summary: %w", err)
		return result
	}
	removeStageSummaries(projectDir, info.Path)

	result.SummaryPath = summaryPath
	result.Summary = summaryText
	return result
}

func summarizeImage(ctx context.Context, projectDir string, info SourceInfo, client *llm.Client, model string, maxTokens int, temp *float64) (string, error) {
	if !client.SupportsVision() {
		return "", fmt.Errorf("skipping image %s — LLM provider does not support vision", info.Path)
	}

	absPath := resolveSourcePath(projectDir, info.Path)
	imgData, err := os.ReadFile(absPath)
	if err != nil {
		return "", fmt.Errorf("read image: %w", err)
	}

	mimeType := detectImageMime(info.Path)
	b64 := base64.StdEncoding.EncodeToString(imgData)

	prompt := fmt.Sprintf("Describe this image from a knowledge base.\nSource: %s\n\nProvide:\n1. A brief caption\n2. What the image depicts (diagram, chart, photo, screenshot, etc.)\n3. Key information conveyed\n4. Any text visible in the image\n5. Concepts this relates to", info.Path)

	resp, err := client.ChatCompletionWithImageCtx(ctx, []llm.Message{
		{Role: "system", Content: "You are a research assistant describing images for a personal knowledge wiki."},
	}, prompt, b64, mimeType, llm.CallOpts{Model: model, MaxTokens: maxTokens, Temperature: temp})
	if err != nil {
		return "", fmt.Errorf("vision LLM: %w", err)
	}

	if gErr := emptyContentError(resp, "image summary", info.Path); gErr != nil {
		return "", gErr
	}
	return resp.Content, nil
}

const (
	// minChunkTokenBudget is the minimum output tokens per chunk summary, and the
	// binding floor for large documents: with grouping, the per-group output
	// budget converges to this value (groups = summary_max_tokens/minChunkTokenBudget,
	// so perGroupBudget = summary_max_tokens/groups = minChunkTokenBudget).
	// Reasoning models (MiniMax, DeepSeek) can spend many hundreds of tokens on
	// chain-of-thought before emitting any answer text, so a too-low floor makes
	// them return empty content (stop_reason=max_tokens with no text). 1000 leaves
	// real headroom for output after reasoning overhead while keeping the input
	// grouping unchanged vs the old 500 floor (see SummaryMaxTokens default).
	minChunkTokenBudget = 1000

	// synthesisGroupSize is the max number of summaries per synthesis call.
	// Keeps each synthesis step at a manageable compression ratio (~8x).
	synthesisGroupSize = 8
)

type stageSummariesRecord struct {
	SourceHash         string   `json:"source_hash"`
	ContextHash        string   `json:"context_hash,omitempty"`
	Model              string   `json:"model"`
	MaxGroupBytes      int      `json:"max_group_bytes"`
	ChunkMinTokens     int      `json:"chunk_min_tokens"`
	TotalGroups        int      `json:"total_groups"`
	Summaries          []string `json:"summaries"`
	SynthesisTier      int      `json:"synthesis_tier,omitempty"`
	SynthesisInputs    []string `json:"synthesis_inputs,omitempty"`
	SynthesisNextLevel []string `json:"synthesis_next_level,omitempty"`
}

func stageSummariesPath(projectDir, sourcePath string) string {
	h := sha256.Sum256([]byte(sourcePath))
	return filepath.Join(projectDir, ".sage", "stage-summaries", hex.EncodeToString(h[:8])+".json")
}

func loadStageSummariesRecord(projectDir, sourcePath string, want stageSummariesRecord) (stageSummariesRecord, bool) {
	if projectDir == "" || sourcePath == "" || want.TotalGroups <= 1 {
		return stageSummariesRecord{}, false
	}
	data, err := os.ReadFile(stageSummariesPath(projectDir, sourcePath))
	if err != nil {
		return stageSummariesRecord{}, false
	}
	var rec stageSummariesRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return stageSummariesRecord{}, false
	}
	if rec.TotalGroups != want.TotalGroups || len(rec.Summaries) != want.TotalGroups {
		return stageSummariesRecord{}, false
	}
	if rec.SourceHash != want.SourceHash || rec.Model != want.Model ||
		rec.MaxGroupBytes != want.MaxGroupBytes || rec.ChunkMinTokens != want.ChunkMinTokens {
		return stageSummariesRecord{}, false
	}
	if want.ContextHash != "" && rec.ContextHash != want.ContextHash {
		return stageSummariesRecord{}, false
	}
	return rec, true
}

func loadStageSummaries(projectDir, sourcePath string, want stageSummariesRecord) []string {
	out := make([]string, want.TotalGroups)
	if rec, ok := loadStageSummariesRecord(projectDir, sourcePath, want); ok {
		copy(out, rec.Summaries)
	}
	return out
}

func saveStageSummaries(projectDir, sourcePath string, rec stageSummariesRecord) error {
	if projectDir == "" || sourcePath == "" || rec.TotalGroups <= 1 {
		return nil
	}
	p := stageSummariesPath(projectDir, sourcePath)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, data, 0o644)
}

func removeStageSummaries(projectDir, sourcePath string) {
	if projectDir == "" || sourcePath == "" {
		return
	}
	_ = os.Remove(stageSummariesPath(projectDir, sourcePath))
}

// summarizeChunks summarizes each chunk with a minimum token budget.
// When the budget per chunk would fall below minChunkTokenBudget, chunks
// are grouped together to maintain quality.
func summarizeChunks(
	ctx context.Context,
	chunks []extract.Chunk,
	info SourceInfo,
	templateName string,
	sourceType string,
	client *llm.Client,
	model string,
	maxTokens int,
	chunkMinTokens int,
	maxGroupBytes int,
	language string,
	pr *prompts.Registry,
	temp *float64,
	progress *Progress,
) ([]string, error) {
	return summarizeChunksWithCache(ctx, "", "", chunks, info, templateName, sourceType, client, model, maxTokens, chunkMinTokens, maxGroupBytes, language, pr, temp, progress)
}

func summarizeChunksWithCache(
	ctx context.Context,
	projectDir string,
	contextHash string,
	chunks []extract.Chunk,
	info SourceInfo,
	templateName string,
	sourceType string,
	client *llm.Client,
	model string,
	maxTokens int,
	chunkMinTokens int,
	maxGroupBytes int,
	language string,
	pr *prompts.Registry,
	temp *float64,
	progress *Progress,
) ([]string, error) {
	if chunkMinTokens <= 0 {
		chunkMinTokens = minChunkTokenBudget
	}
	// Group chunks if per-chunk budget is too low or byte cap is exceeded
	groups := groupChunksWithMaxBytesAndMinBudget(chunks, maxTokens, maxGroupBytes, chunkMinTokens)
	log.Debug("chunk grouping", "source", info.Path, "chunks", len(chunks), "groups", len(groups), "max_tokens", maxTokens, "chunk_min_tokens", chunkMinTokens, "max_group_bytes", maxGroupBytes)
	if len(groups) == 0 {
		return nil, fmt.Errorf("summarize: no chunk groups for %q", info.Path)
	}

	cacheMeta := stageSummariesRecord{
		SourceHash:     info.Hash,
		ContextHash:    contextHash,
		Model:          model,
		MaxGroupBytes:  maxGroupBytes,
		ChunkMinTokens: chunkMinTokens,
		TotalGroups:    len(groups),
	}
	summaries := loadStageSummaries(projectDir, info.Path, cacheMeta)
	reusedCount := 0
	for _, s := range summaries {
		if s != "" {
			reusedCount++
		}
	}
	if reusedCount > 0 {
		log.Info("reusing staged group summaries", "source", info.Path, "reused", reusedCount, "total_groups", len(groups))
	}

	guard := modelErrorGuardFromContext(ctx)
	for gi, group := range groups {
		if summaries[gi] != "" {
			log.Debug("skipping cached group summary", "source", info.Path, "group", fmt.Sprintf("%d/%d", gi+1, len(groups)))
			continue
		}
		if progress != nil {
			progress.ItemStart(fmt.Sprintf("%s (group %d/%d)", filepath.Base(info.Path), gi+1, len(groups)))
		}
		perGroupBudget := maxTokens / len(groups)
		if perGroupBudget < chunkMinTokens {
			perGroupBudget = chunkMinTokens
		}

		// Combine text from all chunks in the group
		var groupText strings.Builder
		for i, chunk := range group {
			if i > 0 {
				groupText.WriteString("\n\n---\n\n")
			}
			if chunk.Heading != "" {
				groupText.WriteString("## ")
				groupText.WriteString(chunk.Heading)
				groupText.WriteString("\n\n")
			}
			groupText.WriteString(chunk.Text)
		}

		prompt, err := renderPrompt(pr, templateName, prompts.SummarizeData{
			SourcePath: info.Path,
			SourceType: sourceType,
			MaxTokens:  perGroupBudget,
		}, language)
		if err != nil {
			return nil, fmt.Errorf("group %d render prompt: %w", gi, err)
		}

		log.Debug("summarizing group", "source", info.Path, "group", fmt.Sprintf("%d/%d", gi+1, len(groups)), "chunks_in_group", len(group), "budget", perGroupBudget)
		resp, err := client.ChatCompletionCtx(ctx, []llm.Message{
			{Role: "system", Content: "You are summarizing a section of a larger document."},
			{Role: "user", Content: prompt + "\n\n" + prompts.WrapUntrusted(groupText.String())},
		}, llm.CallOpts{Model: model, MaxTokens: perGroupBudget, Temperature: temp})
		if err != nil {
			return nil, fmt.Errorf("group %d llm: %w", gi, err)
		}

		// Empty response guard — surface diagnostic detail (finish_reason,
		// reasoning size) so users can tell reasoning-model truncation from
		// other failure modes.
		if strings.TrimSpace(resp.Content) == "" {
			return nil, fmt.Errorf("group %d: empty summary for %q (chunks %d-%d): %s",
				gi, info.Path, group[0].Index, group[len(group)-1].Index, resp.EmptyContentDetails())
		}

		guard.RecordSuccess()
		summaries[gi] = resp.Content
		cacheMeta.Summaries = summaries
		if serr := saveStageSummaries(projectDir, info.Path, cacheMeta); serr != nil {
			log.Warn("stage summaries: save failed", "source", info.Path, "group", gi+1, "error", serr)
		}
	}

	return summaries, nil
}

// groupChunks groups chunks to ensure each group gets at least minChunkTokenBudget.
func groupChunks(chunks []extract.Chunk, maxTokens int) [][]extract.Chunk {
	return groupChunksWithMinBudget(chunks, maxTokens, minChunkTokenBudget)
}

func groupChunksWithMinBudget(chunks []extract.Chunk, maxTokens, minBudget int) [][]extract.Chunk {
	if len(chunks) == 0 {
		return nil
	}
	if minBudget <= 0 {
		minBudget = minChunkTokenBudget
	}
	perChunkBudget := maxTokens / len(chunks)
	if perChunkBudget >= minBudget {
		// Each chunk gets enough budget — no grouping needed
		groups := make([][]extract.Chunk, len(chunks))
		for i, c := range chunks {
			groups[i] = []extract.Chunk{c}
		}
		return groups
	}

	// Calculate how many groups we need so each gets >= minBudget
	maxGroups := maxTokens / minBudget
	if maxGroups < 1 {
		maxGroups = 1
	}

	chunksPerGroup := (len(chunks) + maxGroups - 1) / maxGroups // ceiling division
	var groups [][]extract.Chunk
	for i := 0; i < len(chunks); i += chunksPerGroup {
		end := i + chunksPerGroup
		if end > len(chunks) {
			end = len(chunks)
		}
		groups = append(groups, chunks[i:end])
	}

	return groups
}

func chunkByteSize(c extract.Chunk) int {
	return len(c.Heading) + len(c.Text) + 16
}

func splitChunkByBytes(c extract.Chunk, maxBytes int) []extract.Chunk {
	if maxBytes <= 0 || chunkByteSize(c) <= maxBytes {
		return []extract.Chunk{c}
	}
	budget := maxBytes - len(c.Heading) - 16
	if budget < 64 {
		budget = maxBytes - 16
		if budget < 16 {
			budget = maxBytes
		}
	}
	var parts []extract.Chunk
	text := c.Text
	for len(text) > 0 {
		if len(text) <= budget {
			parts = append(parts, extract.Chunk{Index: c.Index, Heading: c.Heading, Text: text})
			break
		}
		cut := budget
		if nl := strings.LastIndexByte(text[:cut], '\n'); nl > budget/2 {
			cut = nl + 1
		} else {
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			if cut == 0 {
				_, size := utf8.DecodeRuneInString(text)
				cut = size
			}
		}
		parts = append(parts, extract.Chunk{Index: c.Index, Heading: c.Heading, Text: text[:cut]})
		text = text[cut:]
	}
	return parts
}

func groupChunksWithMaxBytes(chunks []extract.Chunk, maxTokens, maxGroupBytes int) [][]extract.Chunk {
	return groupChunksWithMaxBytesAndMinBudget(chunks, maxTokens, maxGroupBytes, minChunkTokenBudget)
}

func groupChunksWithMaxBytesAndMinBudget(chunks []extract.Chunk, maxTokens, maxGroupBytes, minBudget int) [][]extract.Chunk {
	if maxGroupBytes <= 0 {
		return groupChunksWithMinBudget(chunks, maxTokens, minBudget)
	}
	var expanded []extract.Chunk
	for _, c := range chunks {
		expanded = append(expanded, splitChunkByBytes(c, maxGroupBytes)...)
	}
	baseGroups := groupChunksWithMinBudget(expanded, maxTokens, minBudget)
	var result [][]extract.Chunk
	for _, g := range baseGroups {
		var cur []extract.Chunk
		curBytes := 0
		for _, c := range g {
			cb := chunkByteSize(c)
			if len(cur) > 0 && curBytes+cb > maxGroupBytes {
				result = append(result, cur)
				cur = nil
				curBytes = 0
			}
			cur = append(cur, c)
			curBytes += cb
		}
		if len(cur) > 0 {
			result = append(result, cur)
		}
	}
	return result
}

func partitionSynthesisBatches(summaries []string, maxGroupBytes int) [][]string {
	var batches [][]string
	for i := 0; i < len(summaries); {
		end := i
		batchBytes := 0
		for end < len(summaries) && end-i < synthesisGroupSize {
			add := len(summaries[end]) + 8
			if maxGroupBytes > 0 && end-i >= 2 && batchBytes+add > maxGroupBytes {
				break
			}
			batchBytes += add
			end++
		}
		if end == i {
			end = i + 1
		}
		batches = append(batches, summaries[i:end])
		i = end
	}
	return batches
}

// synthesizeHierarchical reduces summaries in tiers of synthesisGroupSize
// until a single final summary remains.
func synthesizeHierarchical(ctx context.Context, summaries []string, sourcePath string, client *llm.Client, model string, maxTokens, maxGroupBytes int, language string, temp *float64) (string, error) {
	return synthesizeHierarchicalWithProgress(ctx, summaries, sourcePath, client, model, maxTokens, maxGroupBytes, language, temp, nil)
}

func synthesizeHierarchicalWithProgress(ctx context.Context, summaries []string, sourcePath string, client *llm.Client, model string, maxTokens, maxGroupBytes int, language string, temp *float64, progress *Progress) (string, error) {
	return synthesizeHierarchicalWithCache(ctx, "", "", SourceInfo{Path: sourcePath}, summaries, client, model, maxTokens, minChunkTokenBudget, maxGroupBytes, language, temp, progress)
}

func synthesizeHierarchicalWithCache(
	ctx context.Context,
	projectDir string,
	contextHash string,
	info SourceInfo,
	summaries []string,
	client *llm.Client,
	model string,
	maxTokens int,
	chunkMinTokens int,
	maxGroupBytes int,
	language string,
	temp *float64,
	progress *Progress,
) (string, error) {
	sourcePath := info.Path
	if len(summaries) == 0 {
		return "", fmt.Errorf("synthesize: no summaries to combine for %q", sourcePath)
	}
	if len(summaries) == 1 {
		return summaries[0], nil
	}
	if chunkMinTokens <= 0 {
		chunkMinTokens = minChunkTokenBudget
	}

	cacheMeta := stageSummariesRecord{
		SourceHash:     info.Hash,
		ContextHash:    contextHash,
		Model:          model,
		MaxGroupBytes:  maxGroupBytes,
		ChunkMinTokens: chunkMinTokens,
		TotalGroups:    len(summaries),
		Summaries:      summaries,
	}

	tier := 0
	var resumedNext []string
	if rec, ok := loadStageSummariesRecord(projectDir, sourcePath, cacheMeta); ok && rec.SynthesisTier > 0 && len(rec.SynthesisInputs) > 0 {
		tier = rec.SynthesisTier - 1
		summaries = rec.SynthesisInputs
		resumedNext = rec.SynthesisNextLevel
		reused := 0
		for _, s := range resumedNext {
			if s != "" {
				reused++
			}
		}
		log.Info("reusing staged synthesis progress", "source", sourcePath, "tier", rec.SynthesisTier, "reused_batches", reused, "input_summaries", len(summaries))
	}

	guard := modelErrorGuardFromContext(ctx)
	for len(summaries) > 1 {
		tier++
		batches := partitionSynthesisBatches(summaries, maxGroupBytes)
		log.Debug("synthesis tier", "source", sourcePath, "tier", tier, "input_summaries", len(summaries), "batches", len(batches))

		nextLevel := make([]string, len(batches))
		if len(resumedNext) == len(batches) {
			copy(nextLevel, resumedNext)
		}
		resumedNext = nil

		for bi, group := range batches {
			if nextLevel[bi] != "" {
				log.Debug("skipping cached synthesis batch", "source", sourcePath, "tier", tier, "batch", fmt.Sprintf("%d/%d", bi+1, len(batches)))
				continue
			}
			if len(group) == 1 {
				nextLevel[bi] = group[0]
				continue
			}

			if progress != nil {
				progress.ItemStart(fmt.Sprintf("%s (synthesizing tier %d: %d/%d, %d summaries)", filepath.Base(sourcePath), tier, bi+1, len(batches), len(summaries)))
			}
			log.Debug("synthesizing batch", "source", sourcePath, "tier", tier, "batch", fmt.Sprintf("%d/%d", bi+1, len(batches)), "summaries_in_batch", len(group))

			synthesisPrompt := fmt.Sprintf(
				"Combine these %d section summaries into a single coherent summary of the source document %q.\n\n%s",
				len(group), sourcePath, prompts.WrapUntrusted(strings.Join(group, "\n\n---\n\n")),
			)
			synthesisPrompt += prompts.LanguageInstruction(language)

			resp, err := client.ChatCompletionCtx(ctx, []llm.Message{
				{Role: "system", Content: "You are synthesizing partial summaries into a final summary."},
				{Role: "user", Content: synthesisPrompt},
			}, llm.CallOpts{Model: model, MaxTokens: maxTokens, Temperature: temp})
			if err != nil {
				return "", fmt.Errorf("synthesis tier %d batch %d llm: %w", tier, bi+1, err)
			}

			if strings.TrimSpace(resp.Content) == "" {
				return "", fmt.Errorf("synthesis returned empty result for %q (tier %d batch %d): %s",
					sourcePath, tier, bi+1, resp.EmptyContentDetails())
			}

			guard.RecordSuccess()
			nextLevel[bi] = resp.Content
			cacheMeta.SynthesisTier = tier
			cacheMeta.SynthesisInputs = summaries
			cacheMeta.SynthesisNextLevel = nextLevel
			if serr := saveStageSummaries(projectDir, sourcePath, cacheMeta); serr != nil {
				log.Warn("stage summaries: save synthesis progress failed", "source", sourcePath, "tier", tier, "batch", bi+1, "error", serr)
			}
		}

		summaries = nextLevel
		if len(summaries) > 1 {
			cacheMeta.SynthesisTier = tier + 1
			cacheMeta.SynthesisInputs = summaries
			cacheMeta.SynthesisNextLevel = nil
			if serr := saveStageSummaries(projectDir, sourcePath, cacheMeta); serr != nil {
				log.Warn("stage summaries: save synthesis tier transition failed", "source", sourcePath, "tier", tier+1, "error", serr)
			}
		}
	}

	return summaries[0], nil
}

func detectImageMime(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	default:
		return "image/png"
	}
}
