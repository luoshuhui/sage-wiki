package compiler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/xoai/sage-wiki/internal/auth"
	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/ontology"
	"github.com/xoai/sage-wiki/internal/prompts"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/trust"
	"github.com/xoai/sage-wiki/internal/vectors"
)

// ReExtract re-runs Pass 2 (concept extraction) and Pass 3 (article writing)
// using existing summaries from wiki/summaries/. Skips Pass 0 and Pass 1.
// ReExtractOption customizes a ReExtract run.
type ReExtractOption func(*reExtractOpts)

type reExtractOpts struct {
	prompts *prompts.Registry
}

// WithPrompts runs the re-extract against a per-workspace template
// registry (SPEC-01) instead of the process-global prompts default.
func WithPrompts(r *prompts.Registry) ReExtractOption {
	return func(o *reExtractOpts) { o.prompts = r }
}

func ReExtract(projectDir string, options ...ReExtractOption) (*CompileResult, error) {
	result := &CompileResult{}
	var ro reExtractOpts
	for _, opt := range options {
		opt(&ro)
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
		summaries = append(summaries, SummaryResult{
			SourcePath:  e.Name(),
			SummaryPath: filepath.ToSlash(filepath.Join(cfg.Output, "summaries", e.Name())),
			Summary:     string(data),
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := NewModelErrorGuard(cfg.Compiler.MaxConsecutiveModelErrorsOrDefault(), cancel)

	log.Info("Pass 2: extracting concepts serially", "from_summaries", len(summaries))
	var touched []string
	var allSupersessions []FunctionalSupersession

	for _, sum := range summaries {
		if guard.Tripped() {
			return result, guard.Err()
		}

		single := []SummaryResult{sum}
		docBase := mf.Clone()
		concepts, err := extractConceptsWithGuard(ctx, single, mf.Concepts, client, extractModel, cfg.Compiler.ExtractBatchSize, cfg.Compiler.ExtractMaxTokens, cfg.Compiler.MaxParallel, ro.prompts, cfg.Compiler.CompileTemperature(), cfg.Language, guard)
		if err != nil {
			var pfe *PartialFailureError
			if !errors.As(err, &pfe) {
				if guard.Tripped() {
					mf = docBase
					return result, guard.Err()
				}
				return result, fmt.Errorf("re-extract: concept extraction (%s): %w", sum.SourcePath, err)
			}
			result.Errors++
		}
		if guard.Tripped() {
			mf = docBase
			return result, guard.Err()
		}

		// Evidence gate (#128): source-less concepts are suppressed entirely.
		concepts, _ = filterLowEvidence(concepts, cfg.Compiler.MinConceptSourcesOrDefault())

		// LLM curation pass (#167)
		if curated, cerr := maybeCurateConcepts(ctx, client, extractModel, ro.prompts, concepts, mf, cfg); cerr != nil {
			result.Errors++
			log.Warn("concept curation failed — proceeding uncurated", "error", cerr)
		} else {
			concepts = curated
		}
		result.ConceptsExtracted += len(concepts)

		for _, c := range concepts {
			mf.AddConcept(c.Name, filepath.ToSlash(filepath.Join(cfg.Output, "concepts", c.Name+".md")), c.Sources, c.Aliases...)
		}

		// Pass 2b: LLM triple extraction (P3-2, opt-in).
		docTouched, docSupersessions, _ := ExtractTriplesPass(ctx, ontStore, single, concepts, cfg, client, true, projectDir, mf, trust.NewStore(db), ro.prompts, nil, nil)
		touched = append(touched, docTouched...)
		allSupersessions = append(allSupersessions, docSupersessions...)

		// Pass 3: Write articles for this document's extracted concepts.
		if len(concepts) > 0 {
			log.Info("Pass 3: writing articles", "source", sum.SourcePath, "concepts", len(concepts))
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
				ModelErrors:            guard,
			}, concepts)

			for _, ar := range articles {
				if ar.Error != nil {
					result.Errors++
				} else {
					result.ArticlesWritten++
					touched = append(touched, ar.ConceptName)
				}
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
	}

	// Pass 4: entity resolution (P3-3, opt-in) & community detection (P3-5)
	ResolveEntitiesPass(context.Background(), ontStore, touched, cfg, client, embedder, ro.prompts)
	runSupersessionSweep(ontStore, allSupersessions)
	CommunitiesPass(context.Background(), projectDir, ontStore, ontStore, memStore, vecStore, embedder, cfg, client)
	MaybeStripBrokenWikilinks(projectDir, cfg.Output, cfg.Compiler.StripBrokenLinksEnabled(), memStore)

	log.Info("re-extract complete", "concepts", result.ConceptsExtracted, "articles", result.ArticlesWritten, "errors", result.Errors)
	return result, nil
}
