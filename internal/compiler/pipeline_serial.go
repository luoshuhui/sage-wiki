package compiler

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/xoai/sage-wiki/internal/extract"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/manifest"
)

type deferredRelease struct {
	item    CompileItem
	token   string
	errored bool
}

// runTiersSerial drains compile_items one document at a time (Tier 0 -> Tier 1 ->
// Tier 3), persisting every completed <file+stage> immediately so any mode can
// resume seamlessly, and aborting the run on consecutive model errors.
func runTiersSerial(projectDir string, run *compileRun, cliToken string, wc workerSettings, allSources []SourceInfo) {
	cfg := run.cfg
	opts := &run.opts

	diffSourcesByPath := make(map[string]SourceInfo, len(allSources))
	for _, s := range allSources {
		diffSourcesByPath[s.Path] = s
	}

	cacheEnabled := cfg.Compiler.PromptCacheEnabled() && !opts.NoCache
	if cacheEnabled && cfg.API.Auth == "subscription" && cfg.API.Provider == "gemini" {
		cacheEnabled = false
		log.Info("prompt caching unavailable with Gemini subscription auth")
		fmt.Fprintln(os.Stderr, "Prompt caching unavailable with Gemini subscription auth.")
	}

	var deferred []deferredRelease
	defer func() {
		for _, d := range deferred {
			var errMap map[string]bool
			if d.errored {
				errMap = map[string]bool{d.item.SourcePath: true}
			}
			releaseClaimed(run.itemStore, d.token, []CompileItem{d.item}, errMap, wc.MaxAttempts)
		}
	}()

	parentCtx := orBackground(opts.Ctx)
	serialCtx, serialCancel := context.WithCancel(parentCtx)
	defer serialCancel()

	guard := NewModelErrorGuard(cfg.Compiler.MaxConsecutiveModelErrorsOrDefault(), serialCancel)

	// Test-only sabotage seam (SPEC-09 AC-P2): ShuffleSourcesForTest is nil in
	// production. When set, claim the batch up front and drain it in the
	// shuffled allSources order instead of SQLite's canonical source_path order.
	var sabotagedQueue []CompileItem
	if ShuffleSourcesForTest != nil {
		orderByPath := make(map[string]int, len(allSources))
		for i, s := range allSources {
			orderByPath[s.Path] = i
		}
		seenClaimed := make(map[string]bool, len(allSources))
		for _, tier := range []int{3, 1, 0} {
			claimed, claimErr := run.itemStore.Claim(tier, cliToken, cliLeaseTTL, claimDrainLimit)
			if claimErr != nil {
				log.Error("serial queue claim failed", "tier", tier, "error", claimErr)
				run.result.Errors++
				return
			}
			for _, it := range claimed {
				if !seenClaimed[it.SourcePath] {
					seenClaimed[it.SourcePath] = true
					sabotagedQueue = append(sabotagedQueue, it)
				}
			}
		}
		sort.SliceStable(sabotagedQueue, func(i, j int) bool {
			oi, oki := orderByPath[sabotagedQueue[i].SourcePath]
			oj, okj := orderByPath[sabotagedQueue[j].SourcePath]
			if oki && okj {
				return oi < oj
			}
			return oki
		})
	}

	processedTier3 := 0
	for step := 1; parentCtx.Err() == nil && !run.budgetExhausted && !guard.Tripped(); step++ {
		var claimTiers []int
		switch {
		case opts.MaxDocs > 0 && processedTier3 >= opts.MaxDocs && run.embedder != nil:
			claimTiers = []int{1, 0}
		case opts.MaxDocs > 0 && processedTier3 >= opts.MaxDocs:
			claimTiers = []int{0}
		case run.embedder == nil:
			claimTiers = []int{3, 0}
		default:
			claimTiers = []int{3, 1, 0}
		}

		docToken := fmt.Sprintf("%s-%d", cliToken, step)
		var target CompileItem
		claimedAny := false
		if ShuffleSourcesForTest != nil {
			if len(sabotagedQueue) == 0 {
				break
			}
			target = sabotagedQueue[0]
			sabotagedQueue = sabotagedQueue[1:]
			docToken = cliToken
			claimedAny = true
		} else {
			for _, tier := range claimTiers {
				items, claimErr := run.itemStore.Claim(tier, docToken, cliLeaseTTL, 1)
				if claimErr != nil {
					log.Error("serial queue claim failed", "tier", tier, "error", claimErr)
					run.result.Errors++
					return
				}
				if len(items) == 0 {
					continue
				}
				target = items[0]
				claimedAny = true
				break
			}
		}
		if !claimedAny {
			break
		}

		need0 := !target.PassIndexed
		need1 := run.embedder != nil && target.Tier >= 1 && !target.PassEmbedded
		need3 := target.Tier >= 3 && (!target.PassSummarized || !target.PassExtracted || !target.PassWritten)
		if opts.MaxDocs > 0 && processedTier3 >= opts.MaxDocs {
			need3 = false
		}

		single := []CompileItem{target}
		stopHB := startItemHeartbeat(run.itemStore, docToken, single, cliHeartbeatInterval, cliLeaseTTL)
		docFailed := false

		if need0 {
			run.progress.StartPhase("Tier 0: Index sources", 1)
			indexed := indexRawSources(projectDir, single, run.memStore, run.itemStore, run.progress, extract.WithContext(serialCtx, run.exOpts...)...)
			run.progress.EndPhase()
			errored0 := erroredSinceClaim(run.itemStore, single)
			if errored0[target.SourcePath] || parentCtx.Err() != nil {
				docFailed = true
				stopHB()
				deferred = append(deferred, deferredRelease{
					item:    target,
					token:   docToken,
					errored: errored0[target.SourcePath] && parentCtx.Err() == nil,
				})
				if parentCtx.Err() != nil {
					break
				}
				continue
			}
			run.emitDocFinished(projectDir, target.SourcePath, 0)
			run.result.TierIndexed += indexed
			target.PassIndexed = true
			single[0].PassIndexed = true
		}

		if need1 && !docFailed && parentCtx.Err() == nil && !guard.Tripped() {
			run.progress.StartPhase("Tier 1: Index + embed sources", 1)
			indexed, embedded, embedFailed := indexAndEmbedSourcesWithGuard(
				serialCtx,
				projectDir,
				single,
				run.memStore,
				run.vecStore,
				run.embedder,
				run.itemStore,
				run.bp,
				run.chunkStore,
				cfg.Search.ChunkSizeOrDefault(),
				cfg.Search.ChunkOverlapOrDefault(),
				run.db,
				run.progress,
				cfg,
				guard,
				run.exOpts...,
			)
			run.progress.EndPhase()
			errored1 := erroredSinceClaim(run.itemStore, single)
			if guard.Tripped() {
				stopHB()
				run.modelAbortErr = guard.Err()
				deferred = append(deferred, deferredRelease{
					item:    target,
					token:   docToken,
					errored: parentCtx.Err() == nil,
				})
				break
			}
			if embedFailed || errored1[target.SourcePath] || parentCtx.Err() != nil {
				docFailed = true
				stopHB()
				deferred = append(deferred, deferredRelease{
					item:    target,
					token:   docToken,
					errored: (embedFailed || errored1[target.SourcePath]) && parentCtx.Err() == nil,
				})
				if parentCtx.Err() != nil {
					break
				}
				continue
			}
			run.emitDocFinished(projectDir, target.SourcePath, 1)
			run.result.TierIndexed += indexed
			run.result.TierEmbedded += embedded
		}

		if need3 && !docFailed && parentCtx.Err() == nil && !guard.Tripped() {
			src, inDiff := diffSourcesByPath[target.SourcePath]
			if !inDiff {
				if _, statErr := os.Stat(resolveSourcePath(projectDir, target.SourcePath)); statErr != nil {
					stopHB()
					deferred = append(deferred, deferredRelease{item: target, token: docToken, errored: false})
					continue
				}
				srcType := target.FileType
				if srcType == "" {
					srcType = TypeForFile(projectDir, target.SourcePath, cfg)
				}
				src = SourceInfo{
					Path: target.SourcePath,
					Hash: target.Hash,
					Type: srcType,
					Size: target.SizeBytes,
				}
			}

			run.toProcess = append(run.toProcess, src)
			processedTier3++

			checkpointManifest := func() error {
				if err := manifest.MergeSave(context.Background(), run.mfPath, run.base, run.mf); err != nil {
					return err
				}
				run.base = run.mf.Clone()
				return nil
			}

			pipelineResult := runFullPipeline([]SourceInfo{src}, FullPipelineOpts{
				Ctx:               serialCtx,
				ProjectDir:        projectDir,
				Config:            cfg,
				Client:            run.client,
				Manifest:          run.mf,
				DB:                run.db,
				MemStore:          run.memStore,
				VecStore:          run.vecStore,
				ChunkStore:        run.chunkStore,
				OntStore:          run.pipelineOntStore,
				TrustStore:        run.trustStore,
				Embedder:          run.embedder,
				Backpressure:      run.bp,
				MaxCost:           opts.MaxCost,
				Tracker:           run.tracker,
				ItemStore:         run.itemStore,
				CacheEnabled:      cacheEnabled,
				Progress:          run.progress,
				Sink:              opts.Sink,
				Budgets:           run.docBudgets,
				JobID:             opts.JobID,
				Prompts:           opts.Prompts,
				Force:             opts.Force,
				StageCheckpoint:   true,
				OnStageCheckpoint: checkpointManifest,
				ModelErrors:       guard,
			})
			stopHB()

			run.result.Summarized += pipelineResult.Summarized
			run.result.ConceptsExtracted += pipelineResult.ConceptsExtracted
			run.result.ArticlesWritten += pipelineResult.ArticlesWritten
			run.result.Errors += pipelineResult.Errors
			run.result.EmbedErrors += pipelineResult.EmbedErrors
			run.result.TierCompiled++

			if guard.Tripped() {
				run.modelAbortErr = guard.Err()
				run.mf = run.base.Clone()
				releaseClaimed(run.itemStore, docToken, single, map[string]bool{src.Path: true}, wc.MaxAttempts)
				break
			}

			if pipelineResult.BudgetExhausted {
				run.budgetExhausted = true
				run.mf = run.base.Clone()
				releaseClaimed(run.itemStore, docToken, single, nil, wc.MaxAttempts)
				break
			}

			srcSucceeded := false
			if pipelineResult.Pass23Completed {
				for _, p := range pipelineResult.SucceededSources {
					if p == src.Path {
						srcSucceeded = true
						break
					}
				}
			}

			if !srcSucceeded {
				run.mf = run.base.Clone()
				if parentCtx.Err() != nil {
					releaseClaimed(run.itemStore, docToken, single, nil, wc.MaxAttempts)
					break
				}
				deferred = append(deferred, deferredRelease{item: target, token: docToken, errored: true})
				continue
			}

			for _, pass := range []string{"summarized", "extracted", "written"} {
				if err := run.itemStore.MarkPass(src.Path, pass); err != nil {
					log.Warn("mark pass failed", "path", src.Path, "pass", pass, "error", err)
				}
			}
			run.emitDocFinished(projectDir, src.Path, 3)

			curAfter, _ := run.itemStore.GetByPath(src.Path)
			if run.embedder != nil && (curAfter == nil || !curAfter.PassEmbedded) {
				deferred = append(deferred, deferredRelease{item: target, token: docToken, errored: false})
			} else {
				releaseClaimed(run.itemStore, docToken, single, nil, wc.MaxAttempts)
			}
			if !opts.DryRun {
				if err := storeCompileKeysForCompletedForMode(cfg, opts.Prompts, run.itemStore, opts.CompletionProvider != nil); err != nil {
					log.Warn("compile-key storage failed", "error", err)
				}
			}
			if err := checkpointManifest(); err != nil {
				log.Warn("serial manifest checkpoint failed", "path", src.Path, "error", err)
			}
			continue
		}

		stopHB()
		if docFailed {
			deferred = append(deferred, deferredRelease{item: target, token: docToken, errored: false})
			continue
		}
		curTail, _ := run.itemStore.GetByPath(target.SourcePath)
		if run.embedder != nil && (curTail == nil || !curTail.PassEmbedded) {
			deferred = append(deferred, deferredRelease{item: target, token: docToken, errored: false})
		} else {
			releaseClaimed(run.itemStore, docToken, single, nil, wc.MaxAttempts)
		}
		if !opts.DryRun {
			if err := storeCompileKeysForCompletedForMode(cfg, opts.Prompts, run.itemStore, opts.CompletionProvider != nil); err != nil {
				log.Warn("compile-key storage failed", "error", err)
			}
		}
	}
}
