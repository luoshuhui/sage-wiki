package compiler

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/shopspring/decimal"
	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/limits"
	"github.com/xoai/sage-wiki/internal/llm"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/ontology"

	"github.com/xoai/sage-wiki/internal/prompts"
	"github.com/xoai/sage-wiki/internal/sourcedate"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/pkg/events"
)

// sourceRootPaths extracts the configured source root paths (sources[].path),
// used to strip the root prefix under relative summary naming (issue #107).
func sourceRootPaths(sources []config.Source) []string {
	roots := make([]string, 0, len(sources))
	for _, s := range sources {
		roots = append(roots, s.Path)
	}
	return roots
}

// sourceInfoPaths extracts the discovered file paths from a SourceInfo slice.
func sourceInfoPaths(sources []SourceInfo) []string {
	paths := make([]string, 0, len(sources))
	for _, s := range sources {
		paths = append(paths, s.Path)
	}
	return paths
}

// warnSummaryNameCollisions logs a warning when, under the given naming mode,
// two distinct source paths map to the same summary filename (issue #107).
// Best-effort: it needs the whole source set, so it runs at set-level sites
// (the full/on-demand pipeline and batch submission), not per file. Under the
// default "full" mode collisions cannot occur, so this is a no-op there.
func warnSummaryNameCollisions(paths, roots []string, mode string) {
	if mode != "relative" {
		return
	}
	seen := make(map[string]string, len(paths))
	for _, p := range paths {
		name := SummaryFilenameMode(p, resolveSourceRoot(p, roots), mode)
		if prev, ok := seen[name]; ok && prev != p {
			log.Warn("summary_naming: relative filename collision — one summary overwrites another",
				"filename", name, "source_a", prev, "source_b", p)
			continue
		}
		seen[name] = p
	}
}

// FullPipelineOpts bundles all parameters needed for the full compilation
// pipeline (Pass 1 → Pass 2 → Pass 3).
type FullPipelineOpts struct {
	Ctx        context.Context // cancellation context; nil = background
	ProjectDir string
	Config     *config.Config
	Client     *llm.Client
	Manifest   *manifest.Manifest
	DB         store.DBHandle
	MemStore   store.EntryStore
	VecStore   store.VectorStore
	ChunkStore store.ChunkStore
	OntStore   store.OntologyStore
	TrustStore store.TrustStore // optional — edge conflicts skipped when nil (P3-6)
	Embedder   embed.Embedder

	// Prompts is the per-workspace template registry (SPEC-01); nil = the
	// prompts package default (CLI behavior).
	Prompts *prompts.Registry

	// MaxCost + Tracker implement the budget guard (pkg/engine
	// CompileRequest.MaxCost): between passes, if accumulated cost exceeds
	// MaxCost the run stops with BudgetExhausted set. nil = no guard.
	MaxCost      *decimal.Decimal
	Tracker      *llm.CostTracker
	Backpressure *BackpressureController
	ItemStore    store.CompileItemStore // optional — for per-article quality scoring
	CacheEnabled bool

	// Sink, when set, receives the pipeline-interior events (SPEC-07):
	// entity_resolved from the resolution pass (edge events attach at the
	// ontology store, Task 6).
	Sink     events.Sink
	Progress *Progress

	// Budgets, when set, enforces the per-doc compile_doc_timeout
	// stopwatch over the doc's Pass-1 and Pass-2b units (SPEC-08 D6).
	Budgets *DocBudgets
	// JobID labels the compile_doc_finished emissions for timeout docs.
	JobID string
	// Force carries SPEC-04 `--force`: the summary on-disk cache is bypassed so a
	// deliberate recompile actually regenerates summaries (issue #219).
	Force             bool
	StageCheckpoint   bool
	OnStageCheckpoint func() error
	ModelErrors       *ModelErrorGuard
}

// FullPipelineResult summarizes what the full pipeline produced.
type FullPipelineResult struct {
	Summarized        int
	ConceptsExtracted int
	ArticlesWritten   int
	Errors            int
	EmbedErrors       int
	SucceededSources  []string // source paths that completed summarization successfully
	// Pass23Completed is true only when Pass 2 (extract) and Pass 3 (write) ran to
	// the end without a total-extraction failure and without cancellation. Callers
	// must not mark SucceededSources extracted/written unless this is true, or an
	// interrupted/failed run leaves them un-resumable. P1-1 / C1.
	Pass23Completed bool
	// BudgetExhausted is true when the run stopped early at MaxCost.
	BudgetExhausted bool
}

// runFullPipeline executes Pass 1 (summarize) → Pass 2 (extract) → Pass 3 (write)
// on the given sources. This is the existing LLM compilation pipeline, extracted
// from Compile() for reuse by both the tiered orchestrator and compile-on-demand.
// budgetExceeded reports whether accumulated tracked cost passed MaxCost.
// Unknown cost (nil) never trips the guard — an unknown spend cannot be
// compared to a budget (SPEC-05: unknown is not zero).
func budgetExceeded(tracker *llm.CostTracker, max *decimal.Decimal) bool {
	if max == nil || tracker == nil {
		return false
	}
	rep := tracker.Report()
	return rep.Cost != nil && rep.Cost.GreaterThan(*max)
}

func runFullPipeline(sources []SourceInfo, opts FullPipelineOpts) *FullPipelineResult {
	result := &FullPipelineResult{}
	cfg := opts.Config
	client := opts.Client
	mf := opts.Manifest
	progress := opts.Progress
	if progress == nil {
		progress = NewProgress()
	}

	// Pass 1: Summarize
	client.SetPass("summarize")
	var sumCacheID string
	if opts.CacheEnabled {
		sumCacheID, _ = client.SetupCache("You are a research assistant creating structured summaries for a personal knowledge wiki.", cfg.Models.Summarize)
	}
	progress.StartPhase("Pass 1: Summarize sources", len(sources))

	model := cfg.Models.Summarize
	if model == "" {
		model = "gpt-4o-mini"
	}
	maxTokens := cfg.Compiler.SummaryMaxTokens
	if maxTokens <= 0 {
		maxTokens = 2000
	}

	// Build extraction options (per-source pdf_extractor routing, cache, external parsers)
	sumExOpts := buildExtractOpts(opts.ProjectDir, cfg, opts.Ctx, false)

	summaryNaming := cfg.Compiler.SummaryNamingOrDefault()
	sourceRoots := sourceRootPaths(cfg.Sources)
	warnSummaryNameCollisions(sourceInfoPaths(sources), sourceRoots, summaryNaming)

	// Context digest for summary-reuse invalidation (#219): same key
	// material the classifier uses (NewKeyContextForMode with injected=
	// false — a self-consistency choice: stamp-write and stamp-check both
	// derive from this one call, so a forced restamp can never mismatch a
	// later plain compile's check). Computed ONCE per run; a computation
	// error fails the run — key material must never embed error text
	// (classifySkips' rule).
	contextHash := ""
	if kc, err := NewKeyContextForMode(cfg, opts.Prompts, false); err != nil {
		result.Errors++
		progress.ItemError("pass 1 setup", fmt.Errorf("context digest: %w", err))
		return result
	} else {
		contextHash = kc.ContextDigest()
	}

	forceSum := opts.Force
	if opts.StageCheckpoint && len(sources) == 1 && opts.ItemStore != nil {
		if cur, gerr := opts.ItemStore.GetByPath(sources[0].Path); gerr == nil && cur != nil && cur.PassSummarized {
			forceSum = false
		}
	}

	summaries := Summarize(SummarizeOpts{
		Temperature:          cfg.Compiler.CompileTemperature(),
		Prompts:              opts.Prompts,
		ForceRegenerate:      forceSum,
		ModelErrors:          opts.ModelErrors,
		ContextHash:          contextHash,
		Ctx:             opts.Ctx,
		ProjectDir:      opts.ProjectDir,
		OutputDir:       cfg.Output,
		Sources:         sources,
		Client:          client,
		Model:                 model,
		MaxTokens:             maxTokens,
		SummaryGroupMaxBytes:  cfg.Compiler.SummaryGroupMaxBytes,
		SummaryChunkMinTokens: cfg.Compiler.SummaryChunkMinTokensOrDefault(),
		MaxParallel:           cfg.Compiler.MaxParallel,
		Progress:              progress,
		UserTZ:          cfg.Compiler.UserTimeLocation(),
		Language:        cfg.Language,
		Backpressure:    opts.Backpressure,
		ExtractOpts:     sumExOpts,
		SummaryNaming:   summaryNaming,
		SourceRoots:     sourceRoots,
		Budgets:         opts.Budgets,
	})

	for _, sr := range summaries {
		// A cancelled source (compile interrupted, or its LLM call cancelled mid-
		// flight) is neither success nor failure. Skip it: don't count an error,
		// don't record a failure, and don't mark it compiled — so the next
		// compile reprocesses it cleanly.
		if sr.Cancelled || errors.Is(sr.Error, context.Canceled) || errors.Is(sr.Error, context.DeadlineExceeded) {
			continue
		}
		// SPEC-08 AC11: a per-doc budget expiry is a typed timeout — the doc
		// is left unprocessed (retryable next compile) and both events fire:
		// compile_doc_finished{Skipped:true} + limit_exceeded.
		if errors.Is(sr.Error, limits.ErrTimeout) {
			emitDocTimeout(opts.Sink, opts.ProjectDir, opts.JobID, sr.SourcePath, sr.Error)
			progress.ItemError(sr.SourcePath, sr.Error)
			continue
		}
		if sr.Error != nil {
			result.Errors++
			progress.ItemError(sr.SourcePath, sr.Error)
			continue
		}

		result.Summarized++
		result.SucceededSources = append(result.SucceededSources, sr.SourcePath)
		progress.ItemDone(sr.SourcePath, sr.SummaryPath)

		// Update manifest — refresh both Hash and Type so config-driven type
		// changes propagate on recompile of existing entries.
		for _, s := range sources {
			if s.Path == sr.SourcePath {
				if _, exists := mf.Sources[sr.SourcePath]; !exists {
					mf.AddSource(s.Path, s.Hash, s.Type, s.Size)
				} else {
					src := mf.Sources[sr.SourcePath]
					src.Hash = s.Hash
					src.Type = s.Type
					mf.Sources[sr.SourcePath] = src
				}
				break
			}
		}
		mf.MarkCompiled(sr.SourcePath, sr.SummaryPath, sr.Concepts)

		// Index in FTS5
		opts.MemStore.Add(memory.Entry{
			ID:          sr.SourcePath,
			Content:     sr.Summary,
			Tags:        []string{TypeForFile(opts.ProjectDir, sr.SourcePath, cfg)},
			ArticlePath: sr.SummaryPath,
		})
		sourcedate.RecordForSource(opts.MemStore, opts.ProjectDir, sr.SourcePath, mf.Sources[sr.SourcePath].AddedAt)

		// Generate embedding
		if opts.Embedder != nil && (opts.Ctx == nil || opts.Ctx.Err() == nil) && (opts.ModelErrors == nil || !opts.ModelErrors.Tripped()) {
			vec, err := embed.EmbedWithContext(opts.Ctx, opts.Embedder, sr.Summary)
			if err != nil {
				if !errors.Is(err, context.Canceled) && opts.ModelErrors != nil && !isIgnoredAutoEmbedError(cfg, err) {
					opts.ModelErrors.RecordError(err)
				}
				log.Warn("embedding failed", "source", sr.SourcePath, "error", err)
				result.EmbedErrors++
			} else {
				if opts.ModelErrors != nil {
					opts.ModelErrors.RecordSuccess()
				}
				opts.VecStore.Upsert(sr.SourcePath, vec)
			}
		}

		if opts.StageCheckpoint && opts.ItemStore != nil {
			if merr := opts.ItemStore.MarkPass(sr.SourcePath, "summarized"); merr != nil {
				log.Warn("stage checkpoint: mark summarized failed", "path", sr.SourcePath, "error", merr)
			}
			if serr := setItemSummaryPath(opts.DB, sr.SourcePath, sr.SummaryPath); serr != nil {
				log.Warn("stage checkpoint: set summary_path failed", "path", sr.SourcePath, "error", serr)
			}
			if opts.OnStageCheckpoint != nil {
				if cerr := opts.OnStageCheckpoint(); cerr != nil {
					log.Warn("stage checkpoint: save manifest failed", "path", sr.SourcePath, "error", cerr)
				}
			}
		}
	}

	client.TeardownCache(sumCacheID)
	if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
		return result
	}

	// Budget guard: stop between passes when MaxCost is exceeded.
	if budgetExceeded(opts.Tracker, opts.MaxCost) {
		log.Info("MaxCost guard: stopping after summarize pass")
		result.BudgetExhausted = true
		return result
	}

	// Pass 2: Concept extraction
	successfulSummaries := filterSuccessful(summaries)
	if len(successfulSummaries) == 0 {
		return result
	}

	extractModel := cfg.Models.Extract
	if extractModel == "" {
		extractModel = model
	}

	client.SetPass("extract")
	var extCacheID string
	if opts.CacheEnabled {
		extCacheID, _ = client.SetupCache("You are an expert knowledge organizer. Extract structured concepts from source summaries.", extractModel)
	}
	progress.StartPhase("Pass 2: Extract concepts", len(successfulSummaries))
	if len(successfulSummaries) == 1 {
		progress.ItemStart(filepath.Base(successfulSummaries[0].SourcePath))
	}
	var concepts []ExtractedConcept
	var err error
	reusedConcepts := false
	if opts.StageCheckpoint && len(successfulSummaries) == 1 && opts.ItemStore != nil {
		srcPath := successfulSummaries[0].SourcePath
		srcHash := sourceHashForPath(sources, srcPath)
		if cur, gerr := opts.ItemStore.GetByPath(srcPath); gerr == nil && cur != nil && cur.PassExtracted {
			if srcHash == "" {
				srcHash = cur.Hash
			}
			if cached, ok := loadStageConcepts(opts.ProjectDir, srcPath, srcHash); ok {
				concepts = cached
				reusedConcepts = true
			} else if existingList := conceptsForSource(mf, srcPath); len(existingList) > 0 {
				concepts = existingList
				reusedConcepts = true
			}
			if reusedConcepts {
				for _, c := range concepts {
					mf.AddConcept(c.Name, filepath.ToSlash(filepath.Join(cfg.Output, "concepts", c.Name+".md")), c.Sources, c.Aliases...)
				}
			}
		}
	}

	if !reusedConcepts {
		concepts, err = extractConceptsWithGuard(opts.Ctx, successfulSummaries, mf.Concepts, client, extractModel, cfg.Compiler.ExtractBatchSize, cfg.Compiler.ExtractMaxTokens, cfg.Compiler.MaxParallel, opts.Prompts, cfg.Compiler.CompileTemperature(), cfg.Language, opts.ModelErrors)
		if err != nil {
			var pfe *PartialFailureError
			if errors.As(err, &pfe) {
				// Partial failure (issue #166): count it and name the skipped
				// documents, but keep going with the surviving concepts.
				result.Errors++
				progress.ItemError("concept extraction (partial)", err)
			} else {
				progress.ItemError("concept extraction", err)
				result.Errors++
				progress.EndPhase()
				client.TeardownCache(extCacheID)
				return result
			}
		}
		if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
			progress.EndPhase()
			client.TeardownCache(extCacheID)
			return result
		}

		// Budget guard: stop between passes when MaxCost is exceeded.
		if budgetExceeded(opts.Tracker, opts.MaxCost) {
			log.Info("MaxCost guard: stopping after extract pass")
			progress.EndPhase()
			result.BudgetExhausted = true
			return result
		}

		// Embedding-based deduplication (if embedder available and strategy != "llm")
		if opts.Embedder != nil && cfg.Compiler.DedupStrategy != "llm" {
			dc := NewDedupCache(opts.Embedder, opts.VecStore, cfg.Compiler.DedupThreshold)
			dc.SetModelErrorGuard(cfg, opts.ModelErrors)
			dc.SetProgress(progress)
			dc.SetContext(opts.Ctx)

			// Seed with existing concepts (SPEC-04 D1: sorted — seed order must
			// not depend on map iteration)
			dc.Seed(sortedConceptNames(mf.Concepts))
			if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
				progress.EndPhase()
				client.TeardownCache(extCacheID)
				return result
			}

			// Check new concepts for duplicates
			var dedupedConcepts []ExtractedConcept
			merged := 0
			for _, c := range concepts {
				if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
					progress.EndPhase()
					client.TeardownCache(extCacheID)
					return result
				}
				match, score, vec := dc.CheckDuplicate(c.Name)
				if match != "" {
					// WARN, not INFO (issue #164): an auto-merge deletes a concept
					// as its own entity — that must be discoverable, not one INFO
					// line inside thousands.
					log.Warn("concept dedup: merging", "new", c.Name, "existing", match, "score", score)
					// Merge sources into existing concept (deduplicate source list)
					mergeConceptIntoManifest(mf, match, c)
					merged++
					continue
				}
				// Use pre-computed vec from CheckDuplicate to avoid double-embed
				if vec != nil {
					dc.AddWithVec(c.Name, vec)
				} else {
					dc.Add(c.Name)
				}
				dedupedConcepts = append(dedupedConcepts, c)
			}

			if merged > 0 {
				log.Warn("concept dedup complete", "original", len(concepts), "merged", merged, "remaining", len(dedupedConcepts))
			}
			concepts = dedupedConcepts
		}

		// Evidence gate (#128): source-less concepts are suppressed entirely —
		// no manifest entry, no article, no entity, no cites.
		concepts, _ = filterLowEvidence(concepts, cfg.Compiler.MinConceptSourcesOrDefault())

		// LLM curation pass (#167): when dedup_strategy is "llm", this REPLACES
		// the embedding dedup above. Runs at the same seam on all three write
		// paths. Failure is advisory: count it and proceed uncurated.
		if curated, cerr := maybeCurateConcepts(orBackground(opts.Ctx), client, extractModel, opts.Prompts, concepts, mf, cfg); cerr != nil {
			if opts.ModelErrors != nil && !errors.Is(cerr, context.Canceled) {
				opts.ModelErrors.RecordError(cerr)
			}
			result.Errors++
			log.Warn("concept curation failed — proceeding uncurated", "error", cerr)
			if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
				progress.EndPhase()
				client.TeardownCache(extCacheID)
				return result
			}
		} else {
			if cfg.Compiler.DedupStrategy == "llm" && len(concepts) > 0 && opts.ModelErrors != nil {
				opts.ModelErrors.RecordSuccess()
			}
			concepts = curated
		}
		for _, c := range concepts {
			mf.AddConcept(c.Name, filepath.ToSlash(filepath.Join(cfg.Output, "concepts", c.Name+".md")), c.Sources, c.Aliases...)
		}
		if opts.StageCheckpoint && len(successfulSummaries) == 1 && opts.ItemStore != nil && err == nil && (opts.Ctx == nil || opts.Ctx.Err() == nil) {
			srcPath := successfulSummaries[0].SourcePath
			srcHash := sourceHashForPath(sources, srcPath)
			if len(concepts) > 0 {
				if serr := saveStageConcepts(opts.ProjectDir, srcPath, srcHash, concepts); serr != nil {
					log.Warn("stage checkpoint: save extracted concepts failed", "path", srcPath, "error", serr)
				} else if merr := opts.ItemStore.MarkPass(srcPath, "extracted"); merr != nil {
					log.Warn("stage checkpoint: mark extracted failed", "path", srcPath, "error", merr)
				}
			} else if len(conceptsForSource(mf, srcPath)) > 0 {
				if merr := opts.ItemStore.MarkPass(srcPath, "extracted"); merr != nil {
					log.Warn("stage checkpoint: mark extracted failed", "path", srcPath, "error", merr)
				}
			}
		}
	}

	result.ConceptsExtracted = len(concepts)
	var conceptNames []string
	for _, c := range concepts {
		conceptNames = append(conceptNames, c.Name)
	}
	progress.ConceptsDiscovered(conceptNames)
	progress.EndPhase()
	client.TeardownCache(extCacheID)

	// Hoisted from below (was immediately before Pass 3) so the deferred
	// resolution pass can capture the store Pass 3 actually writes through.
	// Capturing opts.OntStore instead would hand resolution a nil store on
	// exactly the path where Pass 3 built its own — and the pass would silently
	// return. Moved as a unit: the fallback references merged/mergedTypes.
	merged := ontology.MergedRelations(cfg.Ontology.Relations)
	mergedTypes := ontology.MergedEntityTypes(cfg.Ontology.EntityTypes)
	writeOntStore := opts.OntStore
	if writeOntStore == nil {
		writeOntStore = ontology.NewStore(opts.DB, ontology.ValidRelationNames(merged), ontology.ValidEntityTypeNames(mergedTypes),
			ontology.WithTemporalEnabled(cfg.Ontology.Temporal.EnabledOrDefault()), ontology.WithNow(config.NowUTC))
		bindOntSink(writeOntStore, opts.Sink, opts.ProjectDir)
	}

	// Pass 2b: LLM triple extraction (P3-2, opt-in). Runs BEFORE the
	// zero-concept early return below — otherwise triples would silently never
	// persist on an incremental compile where every concept dedup-merged, which
	// is the ordinary case. Never fails the compile; see ExtractTriplesPass.
	passCtx := WithProgressContext(WithModelErrorGuard(opts.Ctx, opts.ModelErrors), progress)
	touched, supersessions, tripleTimeouts := ExtractTriplesPass(passCtx, writeOntStore, successfulSummaries, concepts, cfg, client, false, opts.ProjectDir, mf, opts.TrustStore, opts.Prompts, opts.Budgets, opts.Sink)
	// SPEC-08 AC11: a per-doc budget expiry in the triples leg is a typed
	// timeout — emit the event pair (compile_doc_finished{Skipped:true} +
	// limit_exceeded) and force the run incomplete so the doc re-enters the
	// next compile (its summary persisted, so only an incomplete run
	// reprocesses it). The pass lacks JobID, so the emission lands here.
	hadTripleTimeout := false
	for _, t := range tripleTimeouts {
		hadTripleTimeout = true
		emitDocTimeout(opts.Sink, opts.ProjectDir, opts.JobID, t.SourcePath, t.Err)
		progress.ItemError(t.SourcePath, t.Err)
	}
	if opts.ModelErrors != nil && opts.ModelErrors.Tripped() {
		return result
	}

	// Pass 4: entity resolution (P3-3, opt-in). Deferred rather than called
	// inline because it must run AFTER Pass 3 — WriteArticles is what creates
	// concept entity rows and their cites edges — while still covering the
	// zero-concept early return below, which skips Pass 3 entirely but has
	// triple entities to resolve. One registration, every exit path; the
	// alternative is duplicating the call at two returns, where the next edit
	// adds a third. The closure reads `touched` at return time, so Pass 3's
	// contribution is included.
	defer func() {
		ResolveEntitiesPass(passCtx, writeOntStore, touched, cfg, client, opts.Embedder, opts.Prompts,
			events.BindWorkspace(opts.Sink, filepath.Base(opts.ProjectDir)))
		// Second supersession trigger (P3-6): links applied above may have
		// created alias forms the write-time trigger could not see.
		runSupersessionSweep(writeOntStore, supersessions)
		// Community detection (P3-5): runs last, on the final graph. A nil
		// CommunityStore (a store that predates P3-5) disables the pass.
		cs, _ := writeOntStore.(store.CommunityStore)
		if cs != nil {
			CommunitiesPass(passCtx, opts.ProjectDir, writeOntStore, cs, opts.MemStore, opts.VecStore, opts.Embedder, cfg, client)
		}
	}()

	// Pass 3: Write articles
	if len(concepts) == 0 {
		// Extraction COMPLETED — it just produced no new concepts to write (e.g. an
		// incremental compile where every concept dedup-merged into an existing
		// one). Pass 2/3 are done for this run, so mark it completed (unless
		// cancelled). Leaving it false here would make callers roll these sources
		// out of the manifest and re-summarize them on every compile, forever. P1-1.
		result.Pass23Completed = (opts.Ctx == nil || opts.Ctx.Err() == nil) && !hadTripleTimeout
		return result
	}

	writeModel := cfg.Models.Write
	if writeModel == "" {
		writeModel = model
	}
	articleMaxTokens := cfg.Compiler.ArticleMaxTokens
	if articleMaxTokens <= 0 {
		articleMaxTokens = 4000
	}

	client.SetPass("write")
	var writeCacheID string
	if opts.CacheEnabled {
		writeCacheID, _ = client.SetupCache("You are a knowledge base article writer. Write comprehensive, well-structured wiki articles.", writeModel)
	}
	relPatterns := ontology.RelationPatterns(merged)
	progress.StartPhase("Pass 3: Write articles", len(concepts))

	toWrite := concepts
	var onArticleApplied func(string)
	if opts.StageCheckpoint && len(sources) == 1 && !opts.Force {
		var skipped []string
		toWrite, skipped, onArticleApplied = prepareStageWrittenResume(opts.ProjectDir, cfg.Output, sources[0].Path, sources[0].Hash, concepts, progress)
		touched = append(touched, skipped...)
	}

	writeOpts := ArticleWriteOpts{
		Temperature:            cfg.Compiler.CompileTemperature(),
		Prompts:                opts.Prompts,
		Ctx:                    opts.Ctx,
		ProjectDir:             opts.ProjectDir,
		OutputDir:              cfg.Output,
		Client:                 client,
		Model:                  writeModel,
		MaxTokens:              articleMaxTokens,
		MaxParallel:            cfg.Compiler.MaxParallel,
		MemStore:               opts.MemStore,
		VecStore:               opts.VecStore,
		OntStore:               writeOntStore,
		ChunkStore:             opts.ChunkStore,
		DB:                     opts.DB,
		Embedder:               opts.Embedder,
		UserTZ:                 cfg.Compiler.UserTimeLocation(),
		ArticleFields:          cfg.Compiler.ArticleFields,
		RelationPatterns:       relPatterns,
		ChunkSize:              cfg.Search.ChunkSizeOrDefault(),
		ChunkOverlap:           cfg.Search.ChunkOverlapOrDefault(),
		SplitThreshold:         cfg.Compiler.SplitThreshold,
		MaxSourceContextTokens: cfg.Compiler.MaxSourceContextTokensOrDefault(),
		Language:               cfg.Language,
		Backpressure:           opts.Backpressure,
		AntiPatternPhrases:     cfg.Compiler.AntiPatternPhrasesOrDefault(),
		AllConcepts:            manifestConceptRefs(mf.Concepts),
		Config:                 cfg,
		Progress:               progress,
		ModelErrors:            opts.ModelErrors,
		OnArticleApplied:       onArticleApplied,
	}
	articles := WriteArticles(writeOpts, toWrite)

	// Pass 3's contribution to the resolution set. concept.Name IS the entity id
	// WriteArticles wrote (write.go). ar.Error == nil does not strictly prove the
	// entity landed — writeOneArticle logs an AddEntity failure without failing
	// the article — so resolvableSeeds re-checks membership in the pool and drops
	// anything absent. The deferred pass reads `touched` at return time, so
	// appending here lands before it runs.
	for _, ar := range articles {
		// Skip unlaunched/cancelled slots (zero-value results — review F5):
		// an empty ConceptName means the article never ran, not that it
		// succeeded with an empty name.
		if ar.Error == nil && ar.ConceptName != "" {
			touched = append(touched, ar.ConceptName)
		}
	}

	// Quality scoring config (issue #97): weights + warning threshold.
	wf, wg, wc, ww, wa := cfg.Compiler.QualityWeights()
	qualityWeights := QualityWeights{Format: wf, Grounding: wg, Coverage: wc, Wikilink: ww, AntiPattern: wa}
	qualityThreshold := cfg.Compiler.QualityThreshold()
	belowThreshold := 0

	for _, ar := range articles {
		if ar.ConceptName == "" {
			continue // unlaunched/cancelled slot (review F5) — not an error, not written
		}
		if ar.Error != nil {
			result.Errors++
		} else {
			result.ArticlesWritten++

			// Per-article quality scoring
			if opts.ItemStore != nil {
				articlePath := filepath.Join(opts.ProjectDir, ar.ArticlePath)
				articleContent, readErr := os.ReadFile(articlePath)
				if readErr != nil {
					// Don't score an unreadable article — an empty read would
					// produce a spurious near-zero score and false low-quality
					// warning. Surface the error and skip scoring (no silent fail).
					log.Warn("quality scoring skipped: read article failed",
						"concept", ar.ConceptName, "path", ar.ArticlePath, "error", readErr)
					continue
				}

				// Read source content for coverage scoring (uses extract.Extract so
				// PDF/DOCX/EPUB sources score against clean extracted text and reuse
				// .sage/extract-cache/ instead of raw binary bytes).
				var sourceText string
				if concept, ok := mf.Concepts[ar.ConceptName]; ok {
					for _, srcPath := range concept.Sources {
						absSrc := resolveSourcePath(opts.ProjectDir, srcPath)
						if sc, err := extract.Extract(absSrc, "", sumExOpts...); err == nil && sc != nil {
							sourceText += sc.Text + "\n"
						}
					}
				}

				scores := ScoreArticle(string(articleContent), sourceText, ar.ConceptName, mf, qualityWeights)

				// Blocking quality retry (issue #144): one fresh rewrite for a
				// sub-threshold article. The on-disk file is removed FIRST so the
				// retry is a genuine fresh write, never seeded from the bad
				// content (#145 prepareArticle gotcha). Still-low after the retry
				// counts as a compile error — the article ships with its final
				// score recorded either way.
				if scores.Combined < qualityThreshold && cfg.Compiler.Quality.RetryOrDefault() {
					if concept, ok := mf.Concepts[ar.ConceptName]; ok {
						if rmErr := os.Remove(filepath.Join(opts.ProjectDir, ar.ArticlePath)); rmErr != nil && !os.IsNotExist(rmErr) {
							log.Warn("quality retry: remove article failed — keeping original",
								"concept", ar.ConceptName, "path", ar.ArticlePath, "error", rmErr)
						} else {
							retryRes := RetryArticle(writeOpts, ExtractedConcept{
								Name:    ar.ConceptName,
								Aliases: concept.Aliases,
								Sources: concept.Sources,
							})
							if retryRes.Error == nil && retryRes.ConceptName != "" {
								ar.ArticlePath = retryRes.ArticlePath
								articleContent, _ = os.ReadFile(filepath.Join(opts.ProjectDir, retryRes.ArticlePath))
								scores = ScoreArticle(string(articleContent), sourceText, ar.ConceptName, mf, qualityWeights)
								log.Warn("quality retry complete", "concept", ar.ConceptName,
									"score", scores.Combined)
								if scores.Combined < qualityThreshold {
									result.Errors++
									log.Warn("low quality article after retry — counted as compile error",
										"concept", ar.ConceptName, "score", scores.Combined)
								}
								// fall through to record the final score below
							} else {
								log.Warn("quality retry write failed — keeping original score",
									"concept", ar.ConceptName, "error", retryRes.Error)
								// the original file is gone; the failed retry is an error
								result.Errors++
								belowThreshold++
								continue
							}
						}
					}
				}

				for _, srcPath := range mf.Concepts[ar.ConceptName].Sources {
					if err := opts.ItemStore.SetQualityScore(srcPath, scores.Combined); err != nil {
						log.Warn("set quality score failed", "path", srcPath, "error", err)
					}
				}

				if scores.Combined < qualityThreshold {
					belowThreshold++
					if !cfg.Compiler.Quality.RetryOrDefault() {
						log.Warn("low quality article", "concept", ar.ConceptName,
							"score", scores.Combined, "format", scores.Format,
							"grounding", scores.Grounding, "coverage", scores.Coverage,
							"wikilink", scores.Wikilink, "antipattern", scores.AntiPattern)
					}
				}
			}
		}
	}

	// Compile-end summary: surface how many articles fell below the threshold.
	if belowThreshold > 0 {
		log.Warn("articles below quality threshold",
			"count", belowThreshold, "total", result.ArticlesWritten, "threshold", qualityThreshold)
	}

	progress.EndPhase()
	client.TeardownCache(writeCacheID)

	// Pass 2/3 ran to the end here. Only now — not on the extraction-failure early
	// returns above, and not if the run was cancelled — are the summarize-succeeded
	// sources safe to mark extracted/written in the checkpoints. Callers gate their
	// pass-marking on this so an interrupted/failed run stays resumable. P1-1.
	result.Pass23Completed = (opts.Ctx == nil || opts.Ctx.Err() == nil) && !hadTripleTimeout && (opts.ModelErrors == nil || !opts.ModelErrors.Tripped())
	if result.Pass23Completed && opts.StageCheckpoint && len(sources) == 1 {
		removeStageConcepts(opts.ProjectDir, sources[0].Path)
	}

	return result
}

type stageConceptsRecord struct {
	SourceHash      string             `json:"source_hash"`
	Concepts        []ExtractedConcept `json:"concepts"`
	WrittenConcepts []string           `json:"written_concepts,omitempty"`
}

func stageConceptsPath(projectDir, sourcePath string) string {
	h := sha256.Sum256([]byte(sourcePath))
	return filepath.Join(projectDir, ".sage", "stage-concepts", hex.EncodeToString(h[:8])+".json")
}

func sourceHashForPath(sources []SourceInfo, sourcePath string) string {
	for _, s := range sources {
		if s.Path == sourcePath {
			return s.Hash
		}
	}
	return ""
}

func saveStageConcepts(projectDir, sourcePath, sourceHash string, concepts []ExtractedConcept) error {
	return saveStageConceptsRecord(projectDir, sourcePath, stageConceptsRecord{
		SourceHash: sourceHash,
		Concepts:   concepts,
	})
}

func saveStageConceptsRecord(projectDir, sourcePath string, rec stageConceptsRecord) error {
	p := stageConceptsPath(projectDir, sourcePath)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, data, 0o644)
}

func loadStageConceptsRecord(projectDir, sourcePath, sourceHash string) (stageConceptsRecord, bool) {
	data, err := os.ReadFile(stageConceptsPath(projectDir, sourcePath))
	if err != nil {
		return stageConceptsRecord{}, false
	}
	var rec stageConceptsRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return stageConceptsRecord{}, false
	}
	if sourceHash != "" && rec.SourceHash != "" && rec.SourceHash != sourceHash {
		return stageConceptsRecord{}, false
	}
	if len(rec.Concepts) == 0 {
		return stageConceptsRecord{}, false
	}
	return rec, true
}

func loadStageConcepts(projectDir, sourcePath, sourceHash string) ([]ExtractedConcept, bool) {
	rec, ok := loadStageConceptsRecord(projectDir, sourcePath, sourceHash)
	if !ok {
		return nil, false
	}
	return rec.Concepts, true
}

func removeStageConcepts(projectDir, sourcePath string) {
	if projectDir == "" || sourcePath == "" {
		return
	}
	_ = os.Remove(stageConceptsPath(projectDir, sourcePath))
}

func prepareStageWrittenResume(projectDir, outputDir, srcPath, srcHash string, concepts []ExtractedConcept, progress *Progress) ([]ExtractedConcept, []string, func(string)) {
	if projectDir == "" || srcPath == "" {
		return concepts, nil, nil
	}
	toWrite := concepts
	var skipped []string
	var stageWritten []string
	stageWrittenSet := make(map[string]bool, len(concepts))
	if rec, ok := loadStageConceptsRecord(projectDir, srcPath, srcHash); ok && len(rec.WrittenConcepts) > 0 {
		recorded := make(map[string]bool, len(rec.WrittenConcepts))
		for _, name := range rec.WrittenConcepts {
			recorded[name] = true
		}
		var remaining []ExtractedConcept
		for _, c := range concepts {
			artRel := filepath.ToSlash(filepath.Join(outputDir, "concepts", c.Name+".md"))
			if recorded[c.Name] {
				if st, serr := os.Stat(filepath.Join(projectDir, artRel)); serr == nil && st.Size() > 0 {
					stageWrittenSet[c.Name] = true
					stageWritten = append(stageWritten, c.Name)
					skipped = append(skipped, c.Name)
					if progress != nil {
						progress.ItemDone(c.Name, artRel)
					}
					continue
				}
			}
			remaining = append(remaining, c)
		}
		if len(skipped) > 0 {
			log.Info("Pass 3: skipping already-written staged concepts", "source", srcPath, "skipped", len(skipped), "remaining", len(remaining))
		}
		toWrite = remaining
	}
	onApplied := func(conceptName string) {
		if stageWrittenSet[conceptName] {
			return
		}
		stageWrittenSet[conceptName] = true
		stageWritten = append(stageWritten, conceptName)
		if serr := saveStageConceptsRecord(projectDir, srcPath, stageConceptsRecord{
			SourceHash:      srcHash,
			Concepts:        concepts,
			WrittenConcepts: stageWritten,
		}); serr != nil {
			log.Warn("stage checkpoint: update written concepts failed", "path", srcPath, "concept", conceptName, "error", serr)
		}
	}
	return toWrite, skipped, onApplied
}

func setItemSummaryPath(db store.DBHandle, sourcePath, summaryPath string) error {
	if db == nil || summaryPath == "" {
		return nil
	}
	return db.WriteTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(
			"UPDATE compile_items SET summary_path = ?, updated_at = ? WHERE source_path = ?",
			summaryPath, config.NowUTC().UTC().Format("2006-01-02 15:04:05"), sourcePath,
		)
		return err
	})
}

func conceptsForSource(mf *manifest.Manifest, sourcePath string) []ExtractedConcept {
	if mf == nil {
		return nil
	}
	var out []ExtractedConcept
	for _, name := range sortedConceptNames(mf.Concepts) {
		c := mf.Concepts[name]
		for _, s := range c.Sources {
			if s == sourcePath {
				out = append(out, ExtractedConcept{
					Name:    name,
					Aliases: c.Aliases,
					Sources: c.Sources,
				})
				break
			}
		}
	}
	return out
}
