package compiler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/embed"
	"github.com/xoai/sage-wiki/internal/llm"
	"github.com/xoai/sage-wiki/internal/log"
	"github.com/xoai/sage-wiki/internal/manifest"
	"github.com/xoai/sage-wiki/internal/memory"
	"github.com/xoai/sage-wiki/internal/ontology"
	"github.com/xoai/sage-wiki/internal/prompts"
	"github.com/xoai/sage-wiki/internal/storage"
	"github.com/xoai/sage-wiki/internal/store"
	"github.com/xoai/sage-wiki/internal/trust"
	"github.com/xoai/sage-wiki/internal/vectors"
	publicprovider "github.com/xoai/sage-wiki/pkg/provider"
)

// PipelineIssue describes a single node-level anomaly detected on a source item.
type PipelineIssue struct {
	Rule        string   `json:"rule"`
	Description string   `json:"description"`
	ResetPasses []string `json:"reset_passes"`
}

// PipelineFinding aggregates all pipeline anomalies for one source document.
type PipelineFinding struct {
	SourcePath           string          `json:"source_path"`
	Tier                 int             `json:"tier"`
	Status               string          `json:"status"`
	LeaseOwner           string          `json:"lease_owner,omitempty"`
	LeaseUntil           string          `json:"lease_until,omitempty"`
	ActiveLease          bool            `json:"active_lease,omitempty"`
	PassIndexed          bool            `json:"pass_indexed"`
	PassEmbedded         bool            `json:"pass_embedded"`
	PassSummarized       bool            `json:"pass_summarized"`
	PassExtracted        bool            `json:"pass_extracted"`
	PassWritten          bool            `json:"pass_written"`
	SummaryPath          string          `json:"summary_path,omitempty"`
	Issues               []PipelineIssue `json:"issues"`
	ResetPasses          []string        `json:"reset_passes"`
	RemoveManifestSource bool            `json:"remove_manifest_source,omitempty"`
	DeleteQueueItem      bool            `json:"delete_queue_item,omitempty"`
}

// PipelineLintReport summarizes pipeline health across all tracked sources.
type PipelineLintReport struct {
	ProjectDir string            `json:"project_dir"`
	TotalItems int               `json:"total_items"`
	Findings   []PipelineFinding `json:"findings"`
}

// RepairOpts configures selective repair of pipeline findings.
type RepairOpts struct {
	ConfigPath         string
	ResetOnly          bool
	Progress           *Progress
	CompletionProvider publicprovider.Provider
	Embedder           embed.Embedder
}

// PipelineRepairResult summarizes what was reset and re-executed for selected sources.
type PipelineRepairResult struct {
	SelectedCount      int      `json:"selected_count"`
	ResetCount         int      `json:"reset_count"`
	DeletedCount       int      `json:"deleted_count,omitempty"`
	Indexed            int      `json:"indexed"`
	Embedded           int      `json:"embedded"`
	Summarized         int      `json:"summarized"`
	ConceptsExtracted  int      `json:"concepts_extracted"`
	ArticlesWritten    int      `json:"articles_written"`
	Errors             int      `json:"errors"`
	UpdatedPaths       []string `json:"updated_paths,omitempty"`
	SkippedActiveLease []string `json:"skipped_active_lease,omitempty"`
}

var canonicalPassOrder = []string{"indexed", "embedded", "summarized", "extracted", "written"}

// LintPipeline inspects node-level consistency across compile_items, FTS/vector stores,
// .manifest.json, summaries, and concept articles for projectDir.
func LintPipeline(projectDir string) (*PipelineLintReport, error) {
	return LintPipelineWithConfig(projectDir, filepath.Join(projectDir, "config.yaml"))
}

// LintPipelineWithConfig behaves like LintPipeline using an explicit config path.
func LintPipelineWithConfig(projectDir, cfgPath string) (*PipelineLintReport, error) {
	if cfgPath == "" {
		cfgPath = filepath.Join(projectDir, "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: load config: %w", err)
	}

	dbPath := filepath.Join(projectDir, ".sage", "wiki.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("pipeline lint: wiki database not found at %s: %w", dbPath, err)
	}

	sdb, err := storage.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: open db: %w", err)
	}
	defer sdb.Close()

	mfPath := filepath.Join(projectDir, ".manifest.json")
	mf, err := manifest.Load(mfPath)
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: load manifest: %w", err)
	}

	readDB := sdb.ReadDB()
	rows, err := readDB.Query("SELECT " + compileItemCols + " FROM compile_items ORDER BY source_path")
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: query compile_items: %w", err)
	}
	items, err := scanCompileItems(rows)
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: scan compile_items: %w", err)
	}

	indexedIDs, err := loadSingleColSet(readDB, "entries", "SELECT id FROM entries")
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: query entries: %w", err)
	}
	vecDocIDs, err := loadSingleColSet(readDB, "vec_chunks", "SELECT DISTINCT doc_id FROM vec_chunks")
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: query vec_chunks: %w", err)
	}
	vecEntryIDs, err := loadSingleColSet(readDB, "vec_entries", "SELECT id FROM vec_entries")
	if err != nil {
		return nil, fmt.Errorf("pipeline lint: query vec_entries: %w", err)
	}

	conceptsBySource := make(map[string][]manifest.Concept)
	for _, cname := range sortedConceptNames(mf.Concepts) {
		c := mf.Concepts[cname]
		for _, src := range c.Sources {
			conceptsBySource[src] = append(conceptsBySource[src], c)
		}
	}

	hasEmbedder := embed.NewFromConfig(cfg) != nil
	roots := sourceRootPaths(cfg.Sources)
	namingMode := cfg.Compiler.SummaryNamingOrDefault()
	now := time.Now().UTC()

	report := &PipelineLintReport{
		ProjectDir: projectDir,
		TotalItems: len(items),
	}

	if priorities := ResolveSourcePriorities(projectDir, cfg.Sources); len(priorities) > 0 {
		sort.SliceStable(items, func(i, j int) bool {
			return store.PriorityForPath(priorities, items[i].SourcePath) > store.PriorityForPath(priorities, items[j].SourcePath)
		})
	}

	for _, it := range items {
		f := inspectCompileItem(projectDir, cfg.Output, namingMode, roots, now, &it, mf, indexedIDs, vecDocIDs, vecEntryIDs, conceptsBySource, hasEmbedder)
		if len(f.Issues) > 0 {
			report.Findings = append(report.Findings, f)
		}
	}

	return report, nil
}

func inspectCompileItem(
	projectDir, outputDir, namingMode string,
	roots []string,
	now time.Time,
	it *CompileItem,
	mf *manifest.Manifest,
	indexedIDs, vecDocIDs, vecEntryIDs map[string]bool,
	conceptsBySource map[string][]manifest.Concept,
	hasEmbedder bool,
) PipelineFinding {
	f := PipelineFinding{
		SourcePath:     it.SourcePath,
		Tier:           it.Tier,
		Status:         it.Status,
		LeaseOwner:     it.LeaseOwner,
		LeaseUntil:     it.LeaseUntil,
		PassIndexed:    it.PassIndexed,
		PassEmbedded:   it.PassEmbedded,
		PassSummarized: it.PassSummarized,
		PassExtracted:  it.PassExtracted,
		PassWritten:    it.PassWritten,
		SummaryPath:    it.SummaryPath,
	}

	var issues []PipelineIssue
	addIssue := func(rule, desc string, passes ...string) {
		issues = append(issues, PipelineIssue{
			Rule:        rule,
			Description: desc,
			ResetPasses: passes,
		})
	}

	if it.Status == "leased" {
		if isLeaseActive(it.LeaseUntil, now) {
			f.ActiveLease = true
		} else {
			addIssue("stale_lease", "status=leased 但租约已过期或缺少 lease_until", unfinishedTierPasses(it)...)
		}
	}

	if _, statErr := os.Stat(resolveSourcePath(projectDir, it.SourcePath)); os.IsNotExist(statErr) {
		addIssue("missing_source_file", "磁盘源文件已不存在，属于残留队列项")
		f.DeleteQueueItem = true
		f.Issues = issues
		return f
	}

	if it.Status == "failed" {
		passes := unfinishedTierPasses(it)
		if len(passes) == 0 {
			passes = leafTierPasses(it.Tier)
		}
		desc := "队列状态为 failed"
		if it.Error != "" {
			desc = fmt.Sprintf("队列状态为 failed: %s", truncateText(it.Error, 120))
		}
		addIssue("failed_status", desc, passes...)
		if it.Tier >= 3 {
			f.RemoveManifestSource = true
		}
	} else if it.Error != "" || it.ErrorCount > 0 {
		passes := unfinishedTierPasses(it)
		if len(passes) == 0 {
			passes = leafTierPasses(it.Tier)
		}
		desc := fmt.Sprintf("存在错误记录 (error_count=%d)", it.ErrorCount)
		if it.Error != "" {
			desc = fmt.Sprintf("存在错误记录 (error_count=%d): %s", it.ErrorCount, truncateText(it.Error, 120))
		}
		addIssue("error_recorded", desc, passes...)
		if it.Tier >= 3 && hasAnyPass(passes, "extracted", "written", "summarized") {
			f.RemoveManifestSource = true
		}
	}

	srcID := "src:" + it.SourcePath
	if it.PassIndexed || it.Status == "done" {
		if !indexedIDs[srcID] && !indexedIDs[it.SourcePath] {
			addIssue("missing_indexed_entry", "FTS 索引 entries 表中缺少文档记录", "indexed")
		}
	}

	if it.PassEmbedded || (it.Status == "done" && it.Tier >= 1 && hasEmbedder) {
		if !vecDocIDs[srcID] && !vecDocIDs[it.SourcePath] && !vecEntryIDs[srcID] && !vecEntryIDs[it.SourcePath] {
			addIssue("missing_vectors", "向量表 vec_chunks/vec_entries 中缺少向量数据", "embedded")
		}
	}

	if it.Tier >= 3 {
		srcEntry, inMF := mf.Sources[it.SourcePath]
		srcConcepts := conceptsBySource[it.SourcePath]

		if it.PassSummarized || it.Status == "done" {
			if !hasNonEmptySummary(projectDir, outputDir, namingMode, roots, it, srcEntry, inMF) {
				addIssue("missing_summary", "pass_summarized 已完成但摘要文件缺失或为空", "summarized", "extracted", "written")
				f.RemoveManifestSource = true
			}
		}

		if it.PassExtracted || it.Status == "done" {
			hasStage := false
			if !it.PassWritten && it.Status != "done" {
				_, hasStage = loadStageConcepts(projectDir, it.SourcePath, it.Hash)
			}
			if !hasStage && (!inMF || (len(srcEntry.ConceptsProduced) == 0 && len(srcConcepts) == 0)) {
				addIssue("zero_concepts_extracted", "Pass 2 未提取出任何概念 (0 concepts)", "extracted", "written")
				f.RemoveManifestSource = true
			}
		}

		if (it.PassWritten || it.Status == "done") && len(srcConcepts) > 0 {
			missingCount := 0
			var missingSample string
			for _, c := range srcConcepts {
				if c.ArticlePath == "" || !nonEmptyFile(filepath.Join(projectDir, filepath.FromSlash(c.ArticlePath))) {
					missingCount++
					if missingSample == "" {
						missingSample = c.ArticlePath
					}
				}
			}
			if missingCount > 0 {
				desc := fmt.Sprintf("缺少 %d/%d 篇概念文章 (如 %s)", missingCount, len(srcConcepts), missingSample)
				addIssue("missing_article_file", desc, "written")
				f.RemoveManifestSource = true
			}
		}

		if it.Status != "failed" && it.Error == "" && it.ErrorCount == 0 &&
			(it.PassSummarized || it.Status == "done") &&
			(!it.PassSummarized || !it.PassExtracted || !it.PassWritten) {
			var missing []string
			if !it.PassSummarized {
				missing = append(missing, "summarized")
			}
			if !it.PassExtracted {
				missing = append(missing, "extracted")
			}
			if !it.PassWritten {
				missing = append(missing, "written")
			}
			addIssue("incomplete_tier3", fmt.Sprintf("Tier 3 状态不完整，缺少节点: %s", strings.Join(missing, ",")), missing...)
			f.RemoveManifestSource = true
		}
	}

	f.Issues = issues
	f.ResetPasses = mergeCanonicalPasses(issues)
	return f
}

// RepairPipelineIssues resets minimal failed/missing node flags for only the selected
// findings and re-runs only the affected processing nodes on those selected documents.
func RepairPipelineIssues(ctx context.Context, projectDir string, selected []PipelineFinding, opts RepairOpts) (*PipelineRepairResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := &PipelineRepairResult{SelectedCount: len(selected)}
	if len(selected) == 0 {
		return res, nil
	}

	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(projectDir, "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("pipeline repair: load config: %w", err)
	}

	dbPath := filepath.Join(projectDir, ".sage", "wiki.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("pipeline repair: wiki database not found at %s: %w", dbPath, err)
	}

	sdb, err := storage.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("pipeline repair: open db: %w", err)
	}
	defer sdb.Close()

	itemStore := NewCompileItemStore(sdb, config.NowUTC)
	now := time.Now().UTC()

	var targets []PipelineFinding
	var deletePaths []string
	var manifestCleanPaths []string
	var targetPaths []string
	seenTarget := make(map[string]bool, len(selected))

	for _, f := range selected {
		if seenTarget[f.SourcePath] {
			continue
		}
		cur, err := itemStore.GetByPath(f.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("pipeline repair: read item %s: %w", f.SourcePath, err)
		}
		if cur == nil {
			continue
		}
		if cur.Status == "leased" && isLeaseActive(cur.LeaseUntil, now) {
			res.SkippedActiveLease = append(res.SkippedActiveLease, f.SourcePath)
			continue
		}
		seenTarget[f.SourcePath] = true
		if f.DeleteQueueItem {
			deletePaths = append(deletePaths, f.SourcePath)
			continue
		}
		targets = append(targets, f)
		targetPaths = append(targetPaths, f.SourcePath)
		if f.RemoveManifestSource {
			manifestCleanPaths = append(manifestCleanPaths, f.SourcePath)
		}
	}

	if len(deletePaths) > 0 {
		for _, p := range deletePaths {
			removeStageConcepts(projectDir, p)
			removeStageSummaries(projectDir, p)
			removeStageEmbeds(projectDir, p)
		}
		if err := itemStore.DeleteByPaths(deletePaths); err != nil {
			return nil, fmt.Errorf("pipeline repair: delete missing source items: %w", err)
		}
		res.DeletedCount = len(deletePaths)
		res.UpdatedPaths = append(res.UpdatedPaths, deletePaths...)
	}

	if len(targets) == 0 {
		return res, nil
	}

	nowStr := itemStore.dbNow()
	if err := sdb.WriteTx(func(tx *sql.Tx) error {
		for _, f := range targets {
			if err := resetItemSQL(tx, f.SourcePath, f.ResetPasses, nowStr); err != nil {
				return err
			}
			if hasAnyPass(f.ResetPasses, "summarized") {
				removeStageSummaries(projectDir, f.SourcePath)
				if f.SummaryPath != "" {
					sumAbs := filepath.Join(projectDir, filepath.FromSlash(f.SummaryPath))
					if rmErr := os.Remove(sumAbs); rmErr != nil && !os.IsNotExist(rmErr) {
						log.Warn("pipeline repair: remove broken summary failed", "path", sumAbs, "error", rmErr)
					}
				}
			}
			if hasAnyPass(f.ResetPasses, "embedded") {
				removeStageEmbeds(projectDir, f.SourcePath)
			}
			if hasAnyPass(f.ResetPasses, "extracted") {
				removeStageConcepts(projectDir, f.SourcePath)
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("pipeline repair: reset queue items: %w", err)
	}
	res.ResetCount = len(targets)

	mfPath := filepath.Join(projectDir, ".manifest.json")
	if len(manifestCleanPaths) > 0 {
		mf, err := manifest.Load(mfPath)
		if err != nil {
			return nil, fmt.Errorf("pipeline repair: load manifest: %w", err)
		}
		mf.SetNow(config.NowUTC)
		base := mf.Clone()
		for _, p := range manifestCleanPaths {
			mf.RemoveSource(p)
		}
		if err := manifest.MergeSave(ctx, mfPath, base, mf); err != nil {
			return nil, fmt.Errorf("pipeline repair: save cleaned manifest: %w", err)
		}
	}

	if opts.ResetOnly {
		res.UpdatedPaths = append(res.UpdatedPaths, targetPaths...)
		return res, nil
	}

	memStore := memory.NewStore(sdb)
	vecStore := vectors.NewStore(sdb)
	chunkStore := memory.NewChunkStore(sdb)
	trustStore := trust.NewStore(sdb)
	mergedRels := ontology.MergedRelations(cfg.Ontology.Relations)
	mergedTypes := ontology.MergedEntityTypes(cfg.Ontology.EntityTypes)
	ontStore := ontology.NewStore(
		sdb,
		ontology.ValidRelationNames(mergedRels),
		ontology.ValidEntityTypeNames(mergedTypes),
		ontology.WithTemporalEnabled(cfg.Ontology.Temporal.EnabledOrDefault()),
		ontology.WithNow(config.NowUTC),
	)
	bp := NewBackpressureController(providerConcurrency(cfg))
	progress := opts.Progress
	if progress == nil {
		progress = NewProgress()
	}

	promptsReg := prompts.NewRegistry()
	if pErr := promptsReg.LoadFromDir(filepath.Join(projectDir, "prompts")); pErr != nil {
		log.Warn("pipeline repair: load custom prompts failed", "error", pErr)
	}
	kc, kcErr := NewKeyContextForMode(cfg, promptsReg, opts.CompletionProvider != nil)
	if kcErr != nil {
		log.Warn("pipeline repair: build key context failed", "error", kcErr)
	}

	embedder := opts.Embedder
	if embedder == nil {
		embedder = embed.NewFromConfig(cfg)
	}

	serialCtx, serialCancel := context.WithCancel(ctx)
	defer serialCancel()
	guard := NewModelErrorGuard(cfg.Compiler.MaxConsecutiveModelErrorsOrDefault(), serialCancel)
	exOpts := buildExtractOpts(projectDir, cfg, serialCtx, false)

	var client *llm.Client
	for _, p := range targetPaths {
		if ctx.Err() != nil {
			break
		}
		if guard.Tripped() {
			return res, guard.Err()
		}
		cur, err := itemStore.GetByPath(p)
		if err != nil {
			return res, fmt.Errorf("pipeline repair: reload item %s: %w", p, err)
		}
		if cur == nil {
			continue
		}

		docFailed := false
		if !cur.PassIndexed && (cur.Tier == 0 || cur.PassEmbedded || embedder == nil) {
			progress.StartPhase("Repair Tier 0: Index sources", 1)
			res.Indexed += indexRawSources(projectDir, []CompileItem{*cur}, memStore, itemStore, progress, exOpts...)
			progress.EndPhase()
			curAfter0, readErr0 := itemStore.GetByPath(p)
			if readErr0 != nil || curAfter0 == nil || curAfter0.ErrorCount > cur.ErrorCount {
				docFailed = true
				res.Errors++
			} else {
				cur = curAfter0
			}
		}

		if !docFailed && ctx.Err() == nil && cur.Tier >= 1 && !cur.PassEmbedded && embedder != nil {
			progress.StartPhase("Repair Tier 1: Index + embed sources", 1)
			idxCount, embCount, embedFailed := indexAndEmbedSourcesWithGuard(
				serialCtx,
				projectDir,
				[]CompileItem{*cur},
				memStore,
				vecStore,
				embedder,
				itemStore,
				bp,
				chunkStore,
				cfg.Search.ChunkSizeOrDefault(),
				cfg.Search.ChunkOverlapOrDefault(),
				sdb,
				progress,
				cfg,
				guard,
				exOpts...,
			)
			progress.EndPhase()
			res.Indexed += idxCount
			res.Embedded += embCount
			if guard.Tripped() {
				res.Errors++
				return res, guard.Err()
			}
			curAfter1, readErr1 := itemStore.GetByPath(p)
			if embedFailed || readErr1 != nil || curAfter1 == nil || curAfter1.ErrorCount > cur.ErrorCount {
				docFailed = true
				res.Errors++
			} else {
				cur = curAfter1
			}
		}

		if !docFailed && ctx.Err() == nil && cur.Tier >= 3 && (!cur.PassSummarized || !cur.PassExtracted || !cur.PassWritten) {
			if client == nil {
				var clientErr error
				client, _, clientErr = newTrackedClient(projectDir, cfg, &CompileOpts{
					CompletionProvider: opts.CompletionProvider,
					Prompts:            promptsReg,
				})
				if clientErr != nil {
					return res, fmt.Errorf("pipeline repair: create LLM client: %w", clientErr)
				}
			}

			mf, err := manifest.Load(mfPath)
			if err != nil {
				return res, fmt.Errorf("pipeline repair: load manifest for tier3: %w", err)
			}
			mf.SetNow(config.NowUTC)
			base := mf.Clone()

			onCheckpoint := func() error {
				if cerr := manifest.MergeSave(context.Background(), mfPath, base, mf); cerr != nil {
					return cerr
				}
				base = mf.Clone()
				return nil
			}

			progress.StartPhase("Repair Tier 3: Full compile", 1)
			pResult := runFullPipeline([]SourceInfo{{
				Path: cur.SourcePath,
				Hash: cur.Hash,
				Type: cur.FileType,
				Size: cur.SizeBytes,
			}}, FullPipelineOpts{
				Ctx:               serialCtx,
				ProjectDir:        projectDir,
				Config:            cfg,
				Client:            client,
				Manifest:          mf,
				DB:                sdb,
				MemStore:          memStore,
				VecStore:          vecStore,
				ChunkStore:        chunkStore,
				OntStore:          ontStore,
				TrustStore:        trustStore,
				Embedder:          embedder,
				Prompts:           promptsReg,
				Backpressure:      bp,
				ItemStore:         itemStore,
				CacheEnabled:      cfg.Compiler.PromptCacheEnabled(),
				Progress:          progress,
				StageCheckpoint:   true,
				OnStageCheckpoint: onCheckpoint,
				ModelErrors:       guard,
			})
			progress.EndPhase()

			res.Summarized += pResult.Summarized
			res.ConceptsExtracted += pResult.ConceptsExtracted
			res.ArticlesWritten += pResult.ArticlesWritten
			res.Errors += pResult.Errors

			if guard.Tripped() {
				return res, guard.Err()
			}
			if pResult.Pass23Completed {
				succeeded := false
				for _, s := range pResult.SucceededSources {
					if s == cur.SourcePath {
						succeeded = true
						break
					}
				}
				if succeeded {
					for _, pass := range []string{"summarized", "extracted", "written"} {
						if mErr := itemStore.MarkPass(cur.SourcePath, pass); mErr != nil {
							log.Warn("pipeline repair: mark pass failed", "path", cur.SourcePath, "pass", pass, "error", mErr)
						}
					}
					if err := onCheckpoint(); err != nil {
						return res, fmt.Errorf("pipeline repair: save manifest: %w", err)
					}
				} else {
					res.Errors++
				}
			} else {
				res.Errors++
			}
		}

		curFinal, err := itemStore.GetByPath(p)
		if err != nil || curFinal == nil {
			continue
		}
		if tierComplete(curFinal) {
			if err := sdb.WriteTx(func(tx *sql.Tx) error {
				_, execErr := tx.Exec(
					`UPDATE compile_items
					 SET status = 'done', error = NULL, error_count = 0, attempts = 0,
					     lease_owner = NULL, lease_until = NULL, heartbeat_at = NULL, updated_at = ?
					 WHERE source_path = ?`,
					itemStore.dbNow(), p,
				)
				return execErr
			}); err != nil {
				return res, fmt.Errorf("pipeline repair: finalize item %s: %w", p, err)
			}
			if kc != nil {
				parts := kc.Parts(curFinal.Hash, curFinal.Tier)
				if skErr := itemStore.SetCompileKey(p, parts.Key(curFinal.Tier), parts.JSON()); skErr != nil {
					log.Warn("pipeline repair: set compile key failed", "path", p, "error", skErr)
				}
			}
			res.UpdatedPaths = append(res.UpdatedPaths, p)
		} else if !docFailed && curFinal.ErrorCount > 0 {
			res.Errors++
		}
	}

	return res, nil
}

func resetItemSQL(tx *sql.Tx, sourcePath string, passes []string, nowStr string) error {
	setClauses := []string{
		"status = 'pending'",
		"error = NULL",
		"error_count = 0",
		"attempts = 0",
		"lease_owner = NULL",
		"lease_until = NULL",
		"heartbeat_at = NULL",
		"compile_key = ''",
		"compile_key_parts = ''",
		"updated_at = ?",
	}
	for _, p := range passes {
		col, ok := passColumn(p)
		if !ok {
			continue
		}
		setClauses = append(setClauses, col+" = 0")
		if p == "summarized" {
			setClauses = append(setClauses, "summary_path = NULL")
		}
	}
	query := "UPDATE compile_items SET " + strings.Join(setClauses, ", ") + " WHERE source_path = ?"
	_, err := tx.Exec(query, nowStr, sourcePath)
	return err
}

func loadSingleColSet(db *sql.DB, tableName, query string) (map[string]bool, error) {
	result := make(map[string]bool)
	var exists int
	err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", tableName).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var val string
		if err := rows.Scan(&val); err != nil {
			return nil, err
		}
		result[val] = true
	}
	return result, rows.Err()
}

func hasNonEmptySummary(
	projectDir, outputDir, namingMode string,
	roots []string,
	it *CompileItem,
	srcEntry manifest.Source,
	inMF bool,
) bool {
	if it.SummaryPath != "" && nonEmptyFile(filepath.Join(projectDir, filepath.FromSlash(it.SummaryPath))) {
		return true
	}
	if inMF && srcEntry.SummaryPath != "" && nonEmptyFile(filepath.Join(projectDir, filepath.FromSlash(srcEntry.SummaryPath))) {
		return true
	}
	expected := filepath.Join(
		projectDir,
		outputDir,
		"summaries",
		SummaryFilenameMode(it.SourcePath, resolveSourceRoot(it.SourcePath, roots), namingMode),
	)
	return nonEmptyFile(expected)
}

func nonEmptyFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func isLeaseActive(leaseUntil string, now time.Time) bool {
	if leaseUntil == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, leaseUntil)
	if err != nil {
		return false
	}
	return t.After(now)
}

func unfinishedTierPasses(it *CompileItem) []string {
	var passes []string
	if !it.PassIndexed {
		passes = append(passes, "indexed")
	}
	if it.Tier >= 1 && !it.PassEmbedded {
		passes = append(passes, "embedded")
	}
	if it.Tier >= 3 {
		if !it.PassSummarized {
			passes = append(passes, "summarized")
		}
		if !it.PassExtracted {
			passes = append(passes, "extracted")
		}
		if !it.PassWritten {
			passes = append(passes, "written")
		}
	}
	return passes
}

func leafTierPasses(tier int) []string {
	switch {
	case tier >= 3:
		return []string{"summarized", "extracted", "written"}
	case tier >= 1:
		return []string{"embedded"}
	default:
		return []string{"indexed"}
	}
}

func mergeCanonicalPasses(issues []PipelineIssue) []string {
	present := make(map[string]bool)
	for _, iss := range issues {
		for _, p := range iss.ResetPasses {
			present[p] = true
		}
	}
	var merged []string
	for _, p := range canonicalPassOrder {
		if present[p] {
			merged = append(merged, p)
		}
	}
	return merged
}

func hasAnyPass(passes []string, candidates ...string) bool {
	for _, p := range passes {
		for _, c := range candidates {
			if p == c {
				return true
			}
		}
	}
	return false
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

// ParseSelection parses interactive selection syntax ("all", "1,3", "1-3") into 0-based indices.
func ParseSelection(input string, max int) ([]int, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" || strings.EqualFold(trimmed, "q") || strings.EqualFold(trimmed, "quit") || strings.EqualFold(trimmed, "cancel") {
		return nil, nil
	}
	if strings.EqualFold(trimmed, "all") || trimmed == "*" {
		out := make([]int, max)
		for i := 0; i < max; i++ {
			out[i] = i
		}
		return out, nil
	}

	picked := make(map[int]bool)
	parts := strings.Split(trimmed, ",")
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if strings.Contains(token, "-") {
			bounds := strings.Split(token, "-")
			if len(bounds) != 2 {
				return nil, fmt.Errorf("无效的范围表达式: %q", token)
			}
			start, err := strconv.Atoi(strings.TrimSpace(bounds[0]))
			if err != nil {
				return nil, fmt.Errorf("无效的起始编号: %q", bounds[0])
			}
			end, err := strconv.Atoi(strings.TrimSpace(bounds[1]))
			if err != nil {
				return nil, fmt.Errorf("无效的结束编号: %q", bounds[1])
			}
			if start < 1 || end > max || start > end {
				return nil, fmt.Errorf("编号范围 %d-%d 超出有效区间 1-%d", start, end, max)
			}
			for idx := start; idx <= end; idx++ {
				picked[idx-1] = true
			}
			continue
		}
		num, err := strconv.Atoi(token)
		if err != nil {
			return nil, fmt.Errorf("无效的编号: %q", token)
		}
		if num < 1 || num > max {
			return nil, fmt.Errorf("编号 %d 超出有效区间 1-%d", num, max)
		}
		picked[num-1] = true
	}

	var out []int
	for i := 0; i < max; i++ {
		if picked[i] {
			out = append(out, i)
		}
	}
	return out, nil
}
