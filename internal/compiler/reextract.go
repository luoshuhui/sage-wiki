package compiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/xoai/sage-wiki/internal/auth"
	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/fsutil"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/ontology"
	"github.com/xoai/sage-wiki/internal/prompts"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/trust"
	"github.com/xoai/sage-wiki/internal/vectors"
)

// ReExtractOption customizes a ReExtract run.
type ReExtractOption func(*reExtractOpts)

type reExtractOpts struct {
	ctx      context.Context
	prompts  *prompts.Registry
	progress *Progress
}

// WithPrompts runs the re-extract against a per-workspace template
// registry (SPEC-01) instead of the process-global prompts default.
func WithPrompts(r *prompts.Registry) ReExtractOption {
	return func(o *reExtractOpts) { o.prompts = r }
}

// WithContext binds a cancellable parent context to the re-extract run.
func WithContext(ctx context.Context) ReExtractOption {
	return func(o *reExtractOpts) { o.ctx = ctx }
}

// WithProgress attaches a Progress tracker to report per-document Pass 2/3 activity.
func WithProgress(p *Progress) ReExtractOption {
	return func(o *reExtractOpts) { o.progress = p }
}

type reExtractCheckpoint struct {
	Completed []string `json:"completed"`
}

func reExtractCheckpointPath(projectDir string) string {
	return filepath.Join(projectDir, ".sage", "reextract-checkpoint.json")
}

func loadReExtractCheckpoint(projectDir string) []string {
	data, err := os.ReadFile(reExtractCheckpointPath(projectDir))
	if err != nil {
		return nil
	}
	var ckpt reExtractCheckpoint
	if err := json.Unmarshal(data, &ckpt); err != nil {
		return nil
	}
	return ckpt.Completed
}

func saveReExtractCheckpoint(projectDir string, completed []string) error {
	p := reExtractCheckpointPath(projectDir)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	cp := append([]string(nil), completed...)
	sort.Strings(cp)
	data, err := json.Marshal(reExtractCheckpoint{Completed: cp})
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(p, data, 0o644)
}

func removeReExtractCheckpoint(projectDir string) {
	_ = os.Remove(reExtractCheckpointPath(projectDir))
}

func resolveSummarySourcePath(summaryData, summaryRel, fileName string, sources map[string]manifest.Source) string {
	_, frontSrc := resolveSourceDoc(SummaryResult{SourcePath: "", Summary: summaryData}, true)
	if frontSrc != "" {
		return filepath.ToSlash(frontSrc)
	}
	want := filepath.ToSlash(summaryRel)
	keys := make([]string, 0, len(sources))
	for k := range sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if filepath.ToSlash(sources[k].SummaryPath) == want {
			return k
		}
	}
	return fileName
}

// ReExtract re-runs Pass 2 (concept extraction) and Pass 3 (article writing)
// using existing summaries from wiki/summaries/. Skips Pass 0 and Pass 1.
func ReExtract(projectDir string, options ...ReExtractOption) (*CompileResult, error) {
	result := &CompileResult{}
	var ro reExtractOpts
	for _, opt := range options {
		opt(&ro)
	}

	parentCtx := ro.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	progress := ro.progress
	if progress == nil {
		progress = NewProgress()
	}

	cfg, err := config.Load(filepath.Join(projectDir, "config.yaml"))
	if err != nil {
		return nil, fmt.Errorf("re-extract: load config: %w", err)
	}

	// Load user prompt overrides if prompts/ directory exists — into the
	// supplied registry, else the process-global default.
	if ro.prompts != nil {
		if err := ro.prompts.LoadFromDir(filepath.Join(projectDir, "prompts")); err != nil {
			log.Warn("failed to load custom prompts", "error", err)
		}
	} else if err := prompts.LoadFromDir(filepath.Join(projectDir, "prompts")); err != nil {
		log.Warn("failed to load custom prompts", "error", err)
	}

	mf, err := manifest.Load(filepath.Join(projectDir, ".manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("re-extract: load manifest: %w", err)
	}
	mf.SetNow(config.NowUTC)
	// Merge base (D3): snapshot before mutation so the Save reload-merges the
	// re-extract run's delta onto any writer that landed during it.
	base := mf.Clone()

	// Read existing summaries from disk
	summaryDir := filepath.Join(projectDir, cfg.Output, "summaries")
	entries, err := os.ReadDir(summaryDir)
	if err != nil {
		return nil, fmt.Errorf("re-extract: no summaries found at %s: %w", summaryDir, err)
	}

	var summaries []SummaryResult
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".md" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(summaryDir, e.Name()))
		if err != nil {
			continue
		}
		summaryRel := filepath.ToSlash(filepath.Join(cfg.Output, "summaries", e.Name()))
		summaryText := string(data)
		summaries = append(summaries, SummaryResult{
			SourcePath:  resolveSummarySourcePath(summaryText, summaryRel, e.Name(), mf.Sources),
			SummaryPath: summaryRel,
			Summary:     summaryText,
		})
	}

	log.Info("re-extract: loaded existing summaries", "count", len(summaries))

	if len(summaries) == 0 {
		return result, fmt.Errorf("re-extract: no summaries found — run sage-wiki compile first")
	}

	// Create LLM client
	client, err := auth.NewLLMClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("re-extract: create LLM client: %w", err)
	}

	// Open DB
	// P2-1 skip-list: import cycle (sqlitestore imports compiler) — backend
	// selection arrives in T9a via caller-injected interface.
	db, err := storage.Open(filepath.Join(projectDir, ".sage", "wiki.db"))
	if err != nil {
		return nil, fmt.Errorf("re-extract: open db: %w", err)
	}
	defer db.Close()

	memStore := memory.NewStore(db)
	vecStore := vectors.NewStore(db)
	itemStore := NewCompileItemStore(db, config.NowUTC)
	mergedRels := ontology.MergedRelations(cfg.Ontology.Relations)
	mergedTypes := ontology.MergedEntityTypes(cfg.Ontology.EntityTypes)
	ontStore := ontology.NewStore(db, ontology.ValidRelationNames(mergedRels), ontology.ValidEntityTypeNames(mergedTypes),
		ontology.WithTemporalEnabled(cfg.Ontology.Temporal.EnabledOrDefault()), ontology.WithNow(config.NowUTC))
	embedder := embed.NewFromConfig(cfg)
	chunkStore := memory.NewChunkStore(db)

	extractModel := cfg.Models.Extract
	if extractModel == "" {
		extractModel = cfg.Models.Summarize
	}
	writeModel := cfg.Models.Write
	if writeModel == "" {
		writeModel = extractModel
	}
	articleMaxTokens := cfg.Compiler.ArticleMaxTokens
	if articleMaxTokens <= 0 {
		articleMaxTokens = 4000
	}
	relPatterns := ontology.RelationPatterns(mergedRels)

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	guard := NewModelErrorGuard(cfg.Compiler.MaxConsecutiveModelErrorsOrDefault(), cancel)
	ctx = WithProgressContext(WithModelErrorGuard(ctx, guard), progress)

	completedList := loadReExtractCheckpoint(projectDir)
	completedSet := make(map[string]bool, len(completedList))
	for _, p := range completedList {
		completedSet[p] = true
	}

	log.Info("Pass 2: extracting concepts serially", "from_summaries", len(summaries), "resumed_completed", len(completedList))
	var touched []string
	var allSupersessions []FunctionalSupersession

	for _, sum := range summaries {
		if completedSet[sum.SummaryPath] {
			continue
		}
		if parentCtx.Err() != nil {
			return result, parentCtx.Err()
		}
		if guard.Tripped() {
			return result, guard.Err()
		}

		single := []SummaryResult{sum}
		docBase := mf.Clone()
		srcHash := mf.Sources[sum.SourcePath].Hash
		docErrors := 0

		concepts, reusedStage := loadStageConcepts(projectDir, sum.SourcePath, srcHash)
		if reusedStage {
			log.Info("re-extract: reusing staged concepts", "source", sum.SourcePath, "count", len(concepts))
			for _, c := range concepts {
				mf.AddConcept(c.Name, filepath.ToSlash(filepath.Join(cfg.Output, "concepts", c.Name+".md")), c.Sources, c.Aliases...)
			}
		} else {
			progress.StartPhase("Pass 2: Extract concepts", 1)
			progress.ItemStart(sum.SourcePath)

			var extErr error
			concepts, extErr = extractConceptsWithGuard(ctx, single, mf.Concepts, client, extractModel, cfg.Compiler.ExtractBatchSize, cfg.Compiler.ExtractMaxTokens, cfg.Compiler.MaxParallel, ro.prompts, cfg.Compiler.CompileTemperature(), cfg.Language, guard)
			if extErr != nil {
				var pfe *PartialFailureError
				if !errors.As(extErr, &pfe) {
					progress.ItemError(sum.SourcePath, extErr)
					progress.EndPhase()
					mf = docBase
					if parentCtx.Err() != nil {
						return result, parentCtx.Err()
					}
					if guard.Tripped() {
						return result, guard.Err()
					}
					return result, fmt.Errorf("re-extract: concept extraction (%s): %w", sum.SourcePath, extErr)
				}
				result.Errors++
				docErrors++
			}
			if parentCtx.Err() != nil {
				progress.EndPhase()
				mf = docBase
				return result, parentCtx.Err()
			}
			if guard.Tripped() {
				progress.EndPhase()
				mf = docBase
				return result, guard.Err()
			}

			// Embedding-based deduplication when strategy != "llm"
			if embedder != nil && cfg.Compiler.DedupStrategy != "llm" && len(concepts) > 0 {
				dc := NewDedupCache(embedder, vecStore, cfg.Compiler.DedupThreshold)
				dc.SetModelErrorGuard(cfg, guard)
				dc.SetProgress(progress)
				dc.SetContext(ctx)
				dc.Seed(sortedConceptNames(mf.Concepts))
				if guard.Tripped() {
					progress.EndPhase()
					mf = docBase
					return result, guard.Err()
				}
				var deduped []ExtractedConcept
				for _, c := range concepts {
					if guard.Tripped() {
						progress.EndPhase()
						mf = docBase
						return result, guard.Err()
					}
					match, score, vec := dc.CheckDuplicate(c.Name)
					if match != "" {
						log.Warn("concept dedup: merging", "new", c.Name, "existing", match, "score", score)
						mergeConceptIntoManifest(mf, match, c)
						continue
					}
					if vec != nil {
						dc.AddWithVec(c.Name, vec)
					} else {
						dc.Add(c.Name)
					}
					deduped = append(deduped, c)
				}
				concepts = deduped
			}

			// Evidence gate (#128): source-less concepts are suppressed entirely.
			concepts, _ = filterLowEvidence(concepts, cfg.Compiler.MinConceptSourcesOrDefault())

			// LLM curation pass (#167)
			if curated, cerr := maybeCurateConcepts(ctx, client, extractModel, ro.prompts, concepts, mf, cfg); cerr != nil {
				if !errors.Is(cerr, context.Canceled) {
					guard.RecordError(cerr)
				}
				result.Errors++
				docErrors++
				log.Warn("concept curation failed — proceeding uncurated", "error", cerr)
				if guard.Tripped() {
					progress.EndPhase()
					mf = docBase
					return result, guard.Err()
				}
			} else {
				if cfg.Compiler.DedupStrategy == "llm" && len(concepts) > 0 {
					guard.RecordSuccess()
				}
				concepts = curated
			}
			result.ConceptsExtracted += len(concepts)

			for _, c := range concepts {
				mf.AddConcept(c.Name, filepath.ToSlash(filepath.Join(cfg.Output, "concepts", c.Name+".md")), c.Sources, c.Aliases...)
			}

			if len(concepts) > 0 && docErrors == 0 {
				if serr := saveStageConcepts(projectDir, sum.SourcePath, srcHash, concepts); serr != nil {
					log.Warn("re-extract: save stage concepts failed", "source", sum.SourcePath, "error", serr)
				}
			}
			if docErrors == 0 && (len(concepts) > 0 || len(conceptsForSource(mf, sum.SourcePath)) > 0) {
				if merr := itemStore.MarkPass(sum.SourcePath, "extracted"); merr != nil {
					log.Warn("re-extract: mark extracted failed", "source", sum.SourcePath, "error", merr)
				}
			}
			progress.ItemDone(sum.SourcePath, fmt.Sprintf("%d concepts", len(concepts)))
			progress.EndPhase()
		}

		// Pass 2b: LLM triple extraction (P3-2, opt-in).
		docTouched, docSupersessions, _ := ExtractTriplesPass(ctx, ontStore, single, concepts, cfg, client, true, projectDir, mf, trust.NewStore(db), ro.prompts, nil, nil)
		touched = append(touched, docTouched...)
		allSupersessions = append(allSupersessions, docSupersessions...)
		if parentCtx.Err() != nil {
			mf = docBase
			return result, parentCtx.Err()
		}
		if guard.Tripped() {
			mf = docBase
			return result, guard.Err()
		}

		// Pass 3: Write articles for this document's extracted concepts.
		if len(concepts) > 0 {
			log.Info("Pass 3: writing articles", "source", sum.SourcePath, "concepts", len(concepts))
			progress.StartPhase("Pass 3: Write articles", len(concepts))
			toWrite, skipped, onArticleApplied := prepareStageWrittenResume(projectDir, cfg.Output, sum.SourcePath, srcHash, concepts, progress)
			touched = append(touched, skipped...)
			articles := WriteArticles(ArticleWriteOpts{
				Ctx:                    ctx,
				Temperature:            cfg.Compiler.CompileTemperature(),
				Prompts:                ro.prompts,
				ProjectDir:             projectDir,
				OutputDir:              cfg.Output,
				Client:                 client,
				Model:                  writeModel,
				MaxTokens:              articleMaxTokens,
				MaxParallel:            cfg.Compiler.MaxParallel,
				MemStore:               memStore,
				VecStore:               vecStore,
				OntStore:               ontStore,
				ChunkStore:             chunkStore,
				DB:                     db,
				Embedder:               embedder,
				UserTZ:                 cfg.Compiler.UserTimeLocation(),
				ArticleFields:          cfg.Compiler.ArticleFields,
				RelationPatterns:       relPatterns,
				ChunkSize:              cfg.Search.ChunkSizeOrDefault(),
				ChunkOverlap:           cfg.Search.ChunkOverlapOrDefault(),
				Language:               cfg.Language,
				AntiPatternPhrases:     cfg.Compiler.AntiPatternPhrasesOrDefault(),
				MaxSourceContextTokens: cfg.Compiler.MaxSourceContextTokensOrDefault(),
				AllConcepts:            manifestConceptRefs(mf.Concepts),
				Config:                 cfg,
				Progress:               progress,
				ModelErrors:            guard,
				OnArticleApplied:       onArticleApplied,
			}, toWrite)
			progress.EndPhase()

			for _, ar := range articles {
				if ar.ConceptName == "" {
					continue
				}
				if ar.Error != nil {
					result.Errors++
					docErrors++
				} else {
					result.ArticlesWritten++
					touched = append(touched, ar.ConceptName)
				}
			}
			if parentCtx.Err() != nil {
				mf = docBase
				return result, parentCtx.Err()
			}
			if guard.Tripped() {
				mf = docBase
				return result, guard.Err()
			}
		}

		if err := manifest.MergeSave(context.Background(), filepath.Join(projectDir, ".manifest.json"), base, mf); err != nil {
			return result, fmt.Errorf("re-extract: save manifest: %w", err)
		}
		base = mf.Clone()

		if docErrors == 0 {
			removeStageConcepts(projectDir, sum.SourcePath)
			if merr := itemStore.MarkPass(sum.SourcePath, "written"); merr != nil {
				log.Warn("re-extract: mark written failed", "source", sum.SourcePath, "error", merr)
			}
			completedSet[sum.SummaryPath] = true
			completedList = append(completedList, sum.SummaryPath)
			if cerr := saveReExtractCheckpoint(projectDir, completedList); cerr != nil {
				log.Warn("re-extract: save checkpoint failed", "error", cerr)
			}
		}
	}

	// Pass 4: entity resolution (P3-3, opt-in) & community detection (P3-5)
	ResolveEntitiesPass(ctx, ontStore, touched, cfg, client, embedder, ro.prompts)
	runSupersessionSweep(ontStore, allSupersessions)
	CommunitiesPass(ctx, projectDir, ontStore, ontStore, memStore, vecStore, embedder, cfg, client)
	MaybeStripBrokenWikilinks(projectDir, cfg.Output, cfg.Compiler.StripBrokenLinksEnabled(), memStore)

	if parentCtx.Err() != nil {
		return result, parentCtx.Err()
	}
	if guard.Tripped() {
		return result, guard.Err()
	}

	removeReExtractCheckpoint(projectDir)
	log.Info("re-extract complete", "concepts", result.ConceptsExtracted, "articles", result.ArticlesWritten, "errors", result.Errors)
	return result, nil
}
