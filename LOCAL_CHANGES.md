# sage-wiki 本地定制修改记录

日期：2026-11-25（最后更新：2026-12-01）  
源码仓库：`/Users/luoshuhui/工程/sage-wiki`  
二进制安装路径：`/Users/luoshuhui/bin/sage-wiki`（带 `-tags webui` 构建，34,231,858 字节）

## 概述

第一阶段改动已合入本地提交 `4d8d42e`（共 44 个已跟踪文件 `+1582 / -556` 行及 10 个新增文件）；在此基础上于 2026-11-27 ~ 2026-11-29 新增修改 26 个已跟踪文件（含本记录文档，累计 `+826 / -79` 行），并同步规范了 `/Users/luoshuhui/Documents/sage-wiki/Science/.manifest.json` 历史清单路径及配置文件 `/Users/luoshuhui/Documents/sage-wiki/Science/config.yaml`。核心解决以下 18 个问题：

1. 修复真实 EPUB 电子书无法提取文本的 Bug。
2. 遍历与监听源目录时自动跳过 `.cache`、`.git` 等隐藏子目录。
3. 打通终端日志与 Web UI 侧边栏的实时编译进度条及当前文档/分块展示。
4. 在 `-vv`（DEBUG）级别下输出每次 Embedding 与 LLM HTTP 请求的耗时、状态码及用量日志。
5. 全编译模式（`compile`、`serve` 后台 Worker、`compile --re-extract`、`lint pipeline`）统一改为单文件端到端串行流水线，并实现 `<文件 + 阶段>` 即时落盘与跨模式断点续传。
6. 新增 `compiler.summary_group_max_bytes` 配置项，限制单次摘要分组输入字节数并保证 UTF-8 安全切分，适配低上下文协议上限。
7. 新增 `sage-wiki lint pipeline` 指令，支持扫描处理节点异常/遗漏并由用户交互选择定点重置与重跑（早期原型脚本 `scripts/pipeline_lint.py` 已移除）。
8. 使 `language` 配置同时作用于提取阶段生成的概念文件名（支持中文/Unicode 概念标识符及标点清洗）。
9. 新增 `compiler.max_consecutive_model_errors`（默认 `3`），连续模型调用失败达到阈值时立即熔断退出编译，避免在故障期间继续消耗后续文档配额。
10. 在 Pass 2 概念提取后将 LLM 擅自改写的 `sources` 路径（删前缀、改标点或翻译书名）统一规范化回批次真实 `SourcePath`，避免 `lint pipeline` 误判 `zero_concepts_extracted`。
11. 为 `CompletenessPass` 兼容 `[[目标|显示名]]` 别名双链语法并启用 `--fix` 自动脱链（同步更新 FTS）。
12. 修复 `sage-wiki compile --prune`（及非孤儿删除源场景）未清理 `compile_items` 队列行导致已删文件残留幽灵 `failed` 项的 Bug。
13. 修复 `DedupCache.Seed` 查询本地向量库时遗漏 `concept:` 前缀的问题，避免单文件串行模式下每本书 Pass 2 重复全量请求 Embedding API。
14. 修复 `sage-wiki lint pipeline` 误报合法 Pass 2 阶段断点，并新增已删除源文件残留队列行（`missing_source_file`）的检出与清理能力。
15. 对齐 `compile` 串行模式与 `serve` Worker 的 Tier 3 队列项处理（非 `diff` 来源只要磁盘文件存在直接构造 `SourceInfo` 执行）。
16. 为 `serve --ui` 接入工作区排他锁（`engine.AcquireWorkspaceLock`），防止同一工作区误启多实例冲突。
17. 补齐 `ModelErrorGuard` 对摘要/去重/文章 Embedding 与 LLM curation 的覆盖，并在 `serve --ui` 后台编译产出文章后自动运行断链清理。
18. 新增 `compiler.summary_chunk_min_tokens`（默认 `1000`）配置项，并打通 Pass 1 分组摘要/合成、Pass 2 与 Pass 3 的实时细粒度进度上报。

---

## 代码修改明细

### 一、修复 EPUB 文本提取（真实 XHTML 解析）

- **`internal/extract/epub.go`**
  - 新增 `extractHTMLText`、`isBlockTag`、`isSkipTag`，替换 `extractEpub` 中原先误用的 Office XML 提取函数 `extractXMLText`。
  - 使用 Go 标准库 `encoding/xml`（启用 `Strict = false`、`AutoClose = xml.HTMLAutoClose`、`Entity = xml.HTMLEntity`）提取标准 XHTML/HTML 章节正文，跳过 `<head>`、`<script>`、`<style>`，在块级标签处换行并保留行内标签完整。
- **`internal/extract/epub_test.go`（新增）**
  - 新增 `TestExtractEpub_XHTMLChapter` 与 `TestExtractEpub_ImageOnlyReturnsNoTextError`，验证标准 XHTML 提取、实体解码、跳过头脚本样式以及纯图片 EPUB 报错行为。

### 二、跳过隐藏子目录

- **`internal/compiler/walk.go`**
  - 在 `WalkSourceDir` 遍历回调中，当 `d.IsDir()` 为真且 `path != walkPath && strings.HasPrefix(d.Name(), ".")` 时返回 `filepath.SkipDir`，避免扫描 `.cache`、`.git` 等隐藏子目录（同时保留显式将隐藏目录设为源根目录的支持）。
- **`internal/compiler/watch.go`**
  - 在 `addRecursive` 中同样跳过非根隐藏子目录，不将其加入 `fsnotify` 监听列表。
- **`internal/compiler/walk_test.go`**
  - 新增 `TestWalkSourceDir_SkipsHiddenSubdirectories` 与 `TestAddRecursive_SkipsHiddenSubdirectories`。

### 三、终端与 Web UI 实时编译进度可视化

- **`internal/compiler/progress.go`**
  - 新增 `Snapshot() ProgressEvent` 方法返回当前活跃阶段与处理项，供 HTTP 状态查询复用。
  - 在 `EndPhase()` 结束阶段时清空 `p.phase` 与 `p.current`，避免空闲期残留上一轮状态。
- **`internal/compiler/index.go`、`pipeline.go`、`worker_cycle.go`、`index_test.go`、`worker_cycle_test.go`**
  - 为 `indexRawSources` 和 `indexAndEmbedSources`（及带熔断器的 `indexAndEmbedSourcesWithGuard`）增加 `progress *Progress` 参数并在 `pipeline_serial.go`、`worker_cycle.go` 中透传。
  - Tier 0 逐篇触发 `ItemStart` / `ItemDone` / `ItemError`；Tier 1 向量化在单篇开始、每完成 20 个 chunk、以及整篇完成时打印 `INFO` 日志并更新 `Progress` 进度（`<书名> (<done>/<total> chunks)`）。
- **`internal/compiler/progress_events_test.go`**
  - 新增 `TestProgress_SnapshotAndEndPhaseReset` 验证快照读写与阶段结束重置行为。
- **`internal/web/server.go`、`internal/web/compile_progress_test.go`**
  - 在 `handleCompileStatus`（`GET /api/compile/status`）的 JSON 响应中追加 `phase`、`current_item`、`phase_done`、`phase_total`、`phase_errors` 字段，并补充对应接口断言测试。
- **`web/src/lib/api.ts`、`web/src/components/Sidebar.tsx`、`internal/web/dist/*`**
  - 在 `api.ts` 新增 `CompileStatus` 接口与 `fetchCompileStatus()`。
  - 在 `Sidebar.tsx` 底部新增实时编译进度面板：每 5 秒轮询 `/api/compile/status` 并订阅 `/api/compile/progress` SSE 事件流，展示队列总完成百分比（`done / total`）、进行中/待处理/失败计数、当前阶段与正在处理的文档/分块名。
  - 使用 `pnpm` 重新打包前端产出至 `internal/web/dist`（并生成 `web/pnpm-lock.yaml`）。

### 四、`-vv`（DEBUG）级别逐请求日志

- **`internal/embed/embed.go`、`internal/embed/embed_test.go`**
  - 在 `embedOpenAI` 与 `embedGemini` 发送 HTTP 请求前后输出 `embed request start`（含 `provider`、`model`、`chars`）与 `embed request done` / `embed request failed`（含 `status`、`duration`）。
  - 新增 `TestAPIEmbedder_DebugRequestLogs`，验证日志输出完整且不泄露 API Key。
- **`internal/compiler/index.go`**
  - 在 Tier 1 分块嵌入循环内新增逐块 `DEBUG` 日志 `tier 1 chunk embedded`（`path`、`chunk`、`total_chunks`）。
- **`internal/llm/structured.go`、`internal/llm/client.go`、`internal/llm/client_test.go`**
  - 在 `doWithRetry` 中为所有对话与结构化 LLM 请求输出 `llm request start` 与 `llm request done` / `llm request failed`（仅记录脱敏后的 `req.URL.Path`，含 `provider`、`attempt`、`status`、`bytes`、`duration`）。
  - 在 `trackUsage` 中增加 `llm usage` DEBUG 日志（使用 `c.providerName`，记录 `model`、`input_tokens`、`output_tokens`）。
  - 新增 `TestClient_DebugRequestLogs`，验证带查询参数鉴权（如 `?key=...`）时不会泄露密钥。

### 五、全编译模式单文档串行流水线与 `<文件 + 阶段>` 跨模式断点续传

- **`internal/compiler/pipeline_serial.go`（新增）与 `internal/compiler/pipeline.go`**
  - 新增 `runTiersSerial`，在 `pipeline.go` 的 `runTiers` 中统一走单文档串行流程：按优先级逐篇认领文档，完成 `Tier 0 (indexed) -> Tier 1 (embedded) -> Pass 1 (summarized) -> Pass 2 (extracted) -> Pass 3 (written)` 后再认领下一篇。
  - 每次阶段结束即时写入 `compile_items` 与 `.manifest.json`（含忽略自动 embedding 降级时的延迟释放处理），中断或取消时以非错误方式干净释放租约（`errored: false`），不误耗重试次数。
- **`internal/compiler/worker.go` 与 `internal/compiler/worker_cycle.go`**
  - 将 `ResolveWorkerConfig` 默认 `ClaimLimit` 及 `NewWorkerForServe` 强制设为 `1`，与 `compile` 统一为单文档端到端串行执行并开启阶段断点（`StageCheckpoint: true`）。
  - 在单文档执行期间取消时通过 `ReleaseDone` 干净释放已完结阶段，保证下次无论切回 `compile`、`serve` 还是 `lint pipeline` 都能从断点继续。
- **`internal/compiler/fullpipeline.go`**
  - 为 `FullPipelineOpts` 新增 `StageCheckpoint bool`、`OnStageCheckpoint func() error`、`ModelErrors *ModelErrorGuard`。
  - Pass 1 每篇摘要写盘后立即通过 `ItemStore.MarkPass(..., "summarized")`、`setItemSummaryPath` 与 `OnStageCheckpoint`（`manifest.MergeSave`）即时落盘；若阶段标志已命中且摘要文件存在则直接复用跳过 Pass 1。
  - Pass 2 提取并去重后，新增 `.sage/stage-concepts/<sha256[:8]>.json` 原子缓存（`stageConceptsRecord`、`saveStageConcepts`、`loadStageConcepts`、`removeStageConcepts`）并标记 `pass_extracted`，**不提前写入 `.manifest.json`**（防止 Pass 3 写入文章前产生孤儿概念）；Pass 3 完成并落盘后自动移除临时 stage-concepts 文件；恢复 Pass 3 时优先从 `stage-concepts`（回退至 `conceptsForSource`）重建内存概念集并跳过 Pass 2。
- **`internal/compiler/reextract.go`**
  - `ReExtract` 改为逐篇处理单个摘要文件（`Pass 2 -> Pass 3 -> manifest.MergeSave`），不再全量攒批完成后才整体落盘。
- **`internal/compiler/pipeline_serial_test.go`（新增）与既有测试适配**
  - 新增 `TestCompile_ClaimLimit1_StrictSingleDocPipeline`、`TestCompile_ClaimLimit1_StopsOnTier1ErrorAndContinuesNextDoc`、`TestCompile_StageCheckpointAndCrossModeResume` 验证单文档串行顺序、Tier 1 错停以及 `compile -> serve` 跨模式阶段级恢复与零孤儿概念。
  - 同步更新 `worker_test.go`、`worker_cycle_test.go`、`write_deferred_test.go`、`pipeline_curate_test.go` 以匹配默认 `ClaimLimit == 1` 与单文档串行执行语义。

### 六、摘要单组输入字节上限配置化（`compiler.summary_group_max_bytes`）

- **`internal/config/config.go`**
  - 在 `CompilerConfig` 新增 `SummaryGroupMaxBytes`（`yaml:"summary_group_max_bytes,omitempty"`）及 `Validate()` 非负校验。
- **`internal/compiler/compilekey.go`**
  - 将 `compiler.summary_group_max_bytes` 在策略表中标记为传输分批上限（`transport request-size chunking limit; preserves existing compile-key baseline`），不改变既有编译键基线。
- **`internal/compiler/summarize.go`、`internal/compiler/fullpipeline.go`**
  - 在 `SummarizeOpts` 增加 `SummaryGroupMaxBytes` 并由 `fullpipeline.go` 传入 `cfg.Compiler.SummaryGroupMaxBytes`。
  - 新增 `chunkByteSize`、`splitChunkByBytes`、`groupChunksWithMaxBytes`，在 `summarizeOne` 与 `synthesizeHierarchical` 中按字节上限控制每组输入大小；超出单块上限时按换行符及合法 UTF-8 边界拆分，不截断多字节字符；值为 `0` 时完全保持原有逻辑。
- **`internal/compiler/summarize_test.go`、`internal/compiler/summarize_force_test.go`**
  - 同步更新 `summarizeOne` / `synthesizeHierarchical` 调用签名，并新增 `TestGroupChunksWithMaxBytes_SplitsByByteCap`、`TestGroupChunksWithMaxBytes_SplitsOversizedUTF8Chunk`、`TestGroupChunksWithMaxBytes_ZeroMatchesLegacy`。

### 七、流水线节点巡检与交互式定点修复（`sage-wiki lint pipeline`）

- **`internal/compiler/pipeline_lint.go`（新增）**
  - 实现 `LintPipelineWithConfig`、`ParseSelection`、`RepairPipelineIssues`，扫描 `compile_items`、FTS/向量库、`.manifest.json`、摘要与文章产物中的状态断层、残缺或遗漏节点（`PipelineFinding` / `PipelineIssue`）。
  - 仅按最深未达标节点重设对应 stage flag 并在重置 `summarized` / `extracted` 时清理受损摘要与 `stage-concepts` 缓存；跳过持有效未过期租约的条目；支持单文档串行定点重跑（`Tier 0 -> Tier 1 -> Tier 3`）及 `--reset-only` 仅重置不执行模式。
- **`cmd/sage-wiki/lint_pipeline.go`（新增）**
  - 新增 `sage-wiki lint pipeline` 子命令，列出异常文档及受损节点供用户交互编号选择（支持 `1,3`、`1-3`、`all`），也支持 `--dry-run`、`--all`、`--reset-only` 与 `--format json`。
- **`internal/compiler/pipeline_lint_test.go`（新增）与 `cmd/sage-wiki/lint_pipeline_test.go`（新增）**
  - 覆盖异常扫描规则、编号解析、活跃租约保护、选择性修复恢复、CLI 交互与 JSON 输出测试。

### 八、`language` 配置作用于 Wiki 概念文件名

- **`internal/prompts/prompts.go`、`internal/prompts/prompts_test.go`**
  - 新增 `ConceptNameLanguageInstruction(language string) string`，在配置 `language` 时向概念提取提示词追加语言指令，要求 `name` 使用目标语言简洁标识符并将原语言术语写入 `aliases`。
- **`internal/compiler/concepts.go`、`fullpipeline.go`、`pipeline.go`、`reextract.go`、`concepts_test.go`**
  - 为 `ExtractConcepts` / `extractConceptsWithGuard` 增加 `language` 参数并在 `fullpipeline.go`、`pipeline.go`、`reextract.go` 中透传 `cfg.Language`。
  - 新增 `isConceptReplacePunct`，在 `sanitizeConceptName` 中保留合法非 ASCII 字母与数字（支持中文/CJK 概念文件名），仅规范化空白与不安全标点（含中英文冒号、括号、逗号、分号等）。
- **`internal/pathsafe/pathsafe.go`、`internal/pathsafe/pathsafe_test.go`、`internal/api/handlers_write.go`**
  - 将 `conceptIDRe` 放宽为 `^[\p{Ll}\p{Lo}\p{Nd}]+(-[\p{Ll}\p{Lo}\p{Nd}]+)*$`（`ValidConceptID` 同时保留长度与 `lookalikeRune` 安全检查），使中文概念名在写入与 API 校验路径均可合法通过。
  - `handlers_write.go` 中的 `handleWriteArticle` 移除重复正则 `conceptIDShape`，统一复用 `pathsafe.ValidConceptID`。

### 九、连续模型错误阈值熔断（`compiler.max_consecutive_model_errors`）

- **`internal/config/config.go`、`internal/compiler/compilekey.go`**
  - 在 `CompilerConfig` 新增 `MaxConsecutiveModelErrors int`（`yaml:"max_consecutive_model_errors,omitempty"`）、`MaxConsecutiveModelErrorsOrDefault() int`（默认 `3`）与 `Validate()` 非负校验。
  - 在 `compilekey.go` 的 `subsetPolicy` 中将 `compiler.max_consecutive_model_errors` 标记为运行时熔断阈值，不改变已有编译键。
- **`internal/compiler/model_errors.go`（新增）**
  - 实现 `ErrModelErrorThreshold`、`ModelErrorGuard`（线程安全计数、成功归零、达到阈值触发 `cancel()` 并记录首错）以及 `isIgnoredAutoEmbedError`（当 `cfg.Embed == nil || cfg.Embed.Model == ""` 且自动 embedding 返回 400/404/空向量时保持原有降级忽略行为，不误触发熔断）。
- **全流水线接入与测试**
  - 接入 [index.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/index.go)、[summarize.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/summarize.go)、[concepts.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/concepts.go)、[write.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/write.go)、[fullpipeline.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/fullpipeline.go)、[pipeline.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/pipeline.go)、[pipeline_serial.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/pipeline_serial.go)、[worker.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/worker.go)、[worker_cycle.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/worker_cycle.go)、[reextract.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/reextract.go)、[pipeline_lint.go](file:///Users/luoshuhui/工程/sage-wiki/internal/compiler/pipeline_lint.go)。
  - 在 `internal/compiler/pipeline_serial_test.go` 新增 `TestCompile_ModelErrorThresholdAbortsWithoutNextFile` 与 `TestWorker_ModelErrorThresholdHaltsRun`，验证到达阈值后立即停止且绝不处理下一篇文档。

### 十、确定性检查白名单与快照基线同步

- **`scripts/determinism-allowlist.txt`**
  - 同步更新 `internal/compiler/worker_cycle.go`、`write.go`、`concepts.go`、`pipeline.go`、`fullpipeline.go` 因代码演进产生的行号偏移。
- **`internal/compiler/testdata/compile_snapshot_golden.json`**
  - 使用 `SAGE_CHARACTERIZATION_RECORD=1 SAGE_CHARACTERIZATION_FORCE=1` 重录单文件串行流水线及 Pass 2 来源路径规范化下的确定性快照基线（`TestCharacterization_CompileSnapshotDeterministic`）。

### 十一、Pass 2 概念来源路径规范化（2026-11-27 新增）

- **`internal/compiler/concepts.go`**
  - 新增 `normalizeExtractedSources` 与 `looseSourceKey`，在 `extractConceptsWithGuard` 解析每个批次的 JSON 输出后，通过精确路径 -> 文件名 -> 宽松标点与空白归一化键 -> 单文档批次唯一路径四级回溯，将 LLM 截断前缀、改写全半角标点或翻译书名导致的 `c.Sources` 偏差还原为真实的 `item.SourcePath` 并去重。
  - 若原始 `c.Sources` 为空切片则保持为空，确保 `filterLowEvidence` 证据门控继续拦截无来源概念。
- **`internal/compiler/concepts_test.go`**
  - 新增 `TestExtractConcepts_NormalizesRewrittenSources`，覆盖相对路径截断、`./` 前缀篡改、冒号转换、中文翻译书名及空来源保留行为。

### 十二、断链自动修复与别名双链兼容（2026-11-27 新增）

- **`internal/compiler/write.go`、`internal/compiler/strip_links_test.go`**
  - 更新 `StripBrokenWikilinks` 以 `strings.Cut(inner, "|")` 解析 `[[目标|显示名]]` 语法：目标文章存在时原样保留整条双链；目标不存在时脱链并优先保留非空 `显示名`（无别名时退回 `目标`）。
  - 新增 `TestStripBrokenWikilinks_AliasSyntax`。
- **`internal/linter/passes.go`、`internal/linter/linter_test.go`**
  - 更新 `CompletenessPass.Run` 按 `[[目标|显示名]]` 中的目标概念校验是否存在对应文章，避免合法别名双链误报。
  - 将 `CompletenessPass.CanAutoFix()` 设为 `true` 并实现 `Fix`，在 `findings` 非空时调用 `compiler.StripBrokenWikilinks` 脱链并同步更新 FTS（当 `ctx.DB != nil` 时传入 `memory.NewStore(ctx.DB)`）。
  - 新增 `TestCompletenessPass_AliasAndAutoFix`。

### 十三、已删除源文件的 `compile_items` 队列清理修复（2026-11-28 新增）

- **`internal/compiler/pipeline.go`、`internal/compiler/pipeline_serial_test.go`**
  - 在 `Compile()` 调用 `handleRemovedSources(...)` 之后，检查已从 `run.mf.Sources` 移除的路径：同步调用 `removeStageConcepts` 并收集至 `deletable`，再通过 `run.itemStore.DeleteByPaths(deletable)` 彻底删除 `compile_items` 中对应的队列记录（与 `worker_cycle.go` 行为对齐），防止后续 `serve` 启动时反复认领已删文件直至标为 `failed`。
  - 对因 `prune=false` 且触发 sole-source orphan 保护而仍保留在 `run.mf.Sources` 的文档，维持原有 `ClearCompileKey` + `InvalidatePasses` 不删行逻辑。
  - 在 `internal/compiler/pipeline_serial_test.go` 新增 `TestCompile_PruneDeletesRemovedCompileItemRow` 验证 `--prune` 后队列行被清理且 Worker 周期无幽灵认领或失败项。
  - 同步更新 `scripts/determinism-allowlist.txt` 中 `pipeline.go` 偏移行号并重录 `internal/compiler/testdata/compile_snapshot_golden.json`。

### 十四、`DedupCache.Seed` 概念向量缓存前缀修复（2026-11-29 新增）

- **`internal/compiler/dedup.go`、`internal/compiler/dedup_test.go`**
  - `DedupCache.Seed` 读取 `dc.vecStore` 时优先查询 `"concept:" + name`（与 `vec_entries` 实际存储键对齐），仅在未命中（`err == nil && vec == nil`）时回退裸键 `name`，保留既有 DB 报错有界告警与 API 降级逻辑。
  - 在 `internal/compiler/dedup_test.go` 新增 `TestDedupCache_Seed_PrefersConceptPrefixedVector` 验证带 `concept:` 前缀与裸键的缓存均可零 API 调用命中。

### 十五、全面体检修复：巡检补强、工作区锁、全链路熔断与细粒度进度（2026-11-29 新增）

- **巡检逻辑修复（`internal/compiler/pipeline_lint.go`、`pipeline_lint_test.go`、`cmd/sage-wiki/lint_pipeline.go`）**
  - 在 `inspectCompileItem` 中校验磁盘源文件是否存在：对已删除源文件的残留队列行标记 `missing_source_file` 与 `DeleteQueueItem: true`，在 `RepairPipelineIssues` 中通过 `itemStore.DeleteByPaths` 直接清理并统计 `DeletedCount`。
  - 检查 `pass_extracted=1` 且 `pass_written=0` 时先核查 `loadStageConcepts`，不再将合法的 Pass 2 阶段断点误判为 `zero_concepts_extracted`。
  - 新增 `TestLintPipeline_RespectsStageConceptsAndDeletesGhostRows`。
- **串行回退对齐（`internal/compiler/pipeline_serial.go`）**
  - Tier 3 认领到的队列项若不在 `diffSourcesByPath` 中但磁盘文件仍存在，直接基于 `CompileItem` 构造 `SourceInfo` 执行（与 `worker_cycle.go` 对齐）。
- **`serve --ui` 工作区排他锁（`pkg/engine/lock.go`、`pkg/engine/lock_test.go`、`cmd/sage-wiki/main.go`）**
  - 导出 `engine.AcquireWorkspaceLock(dir)`；`serve --ui` 在启动 `reconcileStartup` 前获取 `.sage/engine.lock`，与 `compile`、`serve --addr` 及其他 `serve --ui` 实例严格互斥，并新增 `TestAcquireWorkspaceLock_BlocksConcurrentWriter`。
- **全链路熔断补齐与后台自动脱链（`internal/compiler/dedup.go`、`fullpipeline.go`、`write.go`、`worker_cycle.go`）**
  - 为 `DedupCache` 增加 `SetModelErrorGuard`，并将 `ModelErrorGuard` 补齐接入 Pass 1 摘要 Embedding、Pass 2 去重 Embedding 与 `maybeCurateConcepts`、以及 Pass 3 文章正文与分块 Embedding（保留 `isIgnoredAutoEmbedError` 忽略策略）。
  - 在 `worker_cycle.go` 完成产出文章的 Tier 3 周期后自动调用 `MaybeStripBrokenWikilinks`，消除 `serve --ui` 留下的断链。
- **分组摘要预算配置化与 Pass 1/2/3 实时进度（`internal/config/config.go`、`compilekey.go`、`summarize.go`、`summarize_test.go`、`fullpipeline.go`、`write.go`）**
  - 新增 `compiler.summary_chunk_min_tokens`（`SummaryChunkMinTokensOrDefault()` 默认 `1000`，同步登记于 `compilekey.go` 白名单），使分组摘要最小输出预算可配置。
  - 透传 `Progress` 至 `summarizeChunks`、`synthesizeHierarchicalWithProgress`、`fullpipeline.go` Pass 2 及 `write.go` Pass 3，实时上报 `<书名> (group x/y)`、`<书名> (synthesizing N summaries)`、Pass 2 文档名与 Pass 3 概念名。
  - 新增 `TestSummarize_CustomChunkMinTokensAndProgress` 并同步更新 `scripts/determinism-allowlist.txt` 中偏移行号。

### 十六、全量问题收口与 Web UI 可调宽侧边栏（2026-11-30 新增）

- **`internal/compiler/reextract.go`、`reextract_test.go`、`cmd/sage-wiki/main.go`**
  - 修复 `ReExtract` 将摘要文件名当作 `SourcePath` 的问题：优先解析 YAML frontmatter `source:` 并回退 `.manifest.json` 映射。
  - 为 `ReExtract` 补齐 `WithContext`、`WithProgress`、`.sage/reextract-checkpoint.json` 与 `.sage/stage-concepts/` 断点续传、`compile_items` 状态同步、`DedupCache` 向量去重、`maybeCurateConcepts` 熔断记录以及 `--re-extract` 工作区排他锁与信号取消。
- **`cmd/sage-wiki/main.go`、`cmd/sage-wiki/lint_pipeline.go`、`lint_pipeline_test.go`、`serve_deps_test.go`**
  - 为启用后台 Worker 的 `serve --transport stdio|sse` 以及非 `--dry-run` 的 `sage-wiki lint pipeline` 补齐 `engine.AcquireWorkspaceLock` 工作区排他锁保护。
- **`internal/compiler/progress.go`、`internal/serve/deps.go`、`internal/web/server.go`、`compile_progress_test.go`**
  - 捕获后台 Worker 非取消退出错误并记录于 `Deps.WorkerError()` / `Progress.WorkerError()`，通过 `/api/compile/status` 返回 `worker_stopped`/`worker_error` 并推送 SSE `worker_stopped` 事件。
- **`internal/compiler/model_errors.go`、`extract_triples.go`、`resolve_entities.go`、`communities.go`、`fullpipeline.go`**
  - 通过上下文注入 `WithModelErrorGuard` 将 Pass 2b（三元组提取）与 Pass 4（实体消歧、社区摘要）统一接入连续模型错误熔断器。
- **`web/src/App.tsx`、`web/src/components/Sidebar.tsx`、`web/src/lib/api.ts`、`internal/web/dist/*`**
  - Web UI 左侧边栏支持拖拽右边框自由调节宽度（`220px ~ 720px`，双击重置默认 `288px`，持久化至 `localStorage`），进度栏当前文件名改为自然换行完整展示不再截断，并展示后台编译异常停止提示。
  - 移除冗余锁文件 `web/pnpm-lock.yaml`，统一使用 `npm` 与 `web/package-lock.json` 构建。
- **`internal/parity/*`、`internal/compiler/pipeline_serial.go`、`testdata/fixtures/openai/*`、`testdata/golden/*`**
  - 按单文件串行流水线重录 235 份回放夹具与黄金产物/事件基线，补齐 `ShuffleSourcesForTest` 在串行流水线的测试缝，使 `internal/parity` 全部测试恢复通过。
- **`docs/guides/configuration.md`、`README.md`、`internal/wiki/init.go`、删除 `scripts/pipeline_lint.py`**
  - 同步补充新配置项与 `sage-wiki lint pipeline` 文档及 `init` 模板注释，删除硬编码个人路径的遗留脚本 `scripts/pipeline_lint.py`。

### 十七、LLM 传输层 EOF 重试与 Pass 1 多组摘要组级断点续传（2026-11-30 新增）

- **`internal/llm/structured.go`、`internal/llm/transport_retry_test.go`（新增）**
  - 新增 `isRetryableTransportErr`，在 `doWithRetry` 中将 `http.Client.Do` 阶段的瞬态断连错误（`io.EOF`、`io.ErrUnexpectedEOF`、`ECONNRESET`、`EPIPE`、`ECONNABORTED`、`server closed idle connection`）纳入 4 次指数退避重试循环，同时对 `context.Canceled`、单次超时 `callTimeout` 与 `ECONNREFUSED` 保持快速失败。
  - 新增 `TestDoWithRetry_RetriesTransportEOFAndRecovers` 与 `TestDoWithRetry_PreservesEOFWhenAllAttemptsDrop`。
- **`internal/compiler/summarize.go`、`batch_state.go`、`pipeline_lint.go`、`pipeline.go`、`summarize_test.go`**
  - 新增 `.sage/stage-summaries/<sha256[:8]>.json` 组级断点缓存（校验 `source_hash`、`context_hash`、`model`、`max_group_bytes`、`chunk_min_tokens`、`total_groups`），多组大书摘要每完成一组即时原子落盘，中断重跑直接从断点组续传；整书摘要写盘、`--force`、`--fresh`、删除源或 `lint pipeline` 重置 `summarized` 时自动清理对应缓存。
  - 将 `ModelErrorGuard` 经上下文透传进 `summarizeChunksWithCache` 与 `synthesizeHierarchicalWithProgress`，单组/单层合成成功即调用 `RecordSuccess()` 清零连续失败计数，避免长文档偶发网络抖动误触发连续错误熔断。
  - 新增 `TestSummarizeChunksWithCache_ResumesFromFailedGroupAndResetsGuard`，并同步更新 `scripts/determinism-allowlist.txt`。
  - 扩展 `stageSummariesRecord` 与 `synthesizeHierarchicalWithCache`：分层合成阶段逐批上报实时进度（`<书名> (synthesizing tier N: i/M, K summaries)`），并在 `.sage/stage-summaries/` 内同步落盘合成层与已完成批次，支持中断后从断点批次续跑；新增 `TestSynthesizeHierarchicalWithCache_BatchProgressAndResume`。
- **`internal/compiler/write.go`、`strip_links_test.go`、`internal/linter/passes.go`**
  - 将全部 3 处双链正则由 `\[\[([^\]]+)\]\]` 收紧为 `\[\[([^\[\]\r\n]+)\]\]`（并在 `StripBrokenWikilinks` 复用包级 `wikilinkRe`），修复未闭合 `[[` 跨行连锁吞噬后续合法双链的问题，新增 `TestStripBrokenWikilinks_UnclosedBracketDoesNotCascade`。

### 十八、全流水线及时落盘、断点续编与实时进度补齐（2026-11-30 新增）

- **Pass 3 写文章有序流式落盘与概念级断点（`internal/compiler/write.go`、`fullpipeline.go`、`reextract.go`、`write_deferred_test.go`）**
  - `WriteArticles` 改为严格按输入顺序的有序头部流式应用（ordered-head streaming apply）：保留 SPEC-04 D3 SQLite rowid 确定性顺序，同时每完成一篇即落盘文件/DB、调用 `OnArticleApplied` 更新 `.sage/stage-concepts/` 的 `written_concepts`，并实时触发 `Progress.ItemDone`/`ItemError`。
  - 恢复编译及 `ReExtract` 时自动跳过已落盘且磁盘文件非空的概念文章，新增 `TestDeferredWrite_StreamingApplyAndResume`。
- **Tier 1 分块向量化追加式二进制断点（`internal/compiler/stage_embeds.go`、`stage_embeds_test.go`、`index.go`、`batch_state.go`、`pipeline.go`、`pipeline_lint.go`）**
  - 为多块大文档新增 `.sage/stage-embeds/<sha256[:8]>.bin` 追加式二进制日志（校验文件哈希、模型、维度、切块参数），每嵌入 1 个分块即追加落盘，崩溃尾部半截记录自动截断恢复，重跑零重复 API 请求；SQLite 提交完成后与 `--fresh`/删源/`lint pipeline` 重置时自动清理。
- **启动对账进度与 Pass 2 去重缓存向量写回（`internal/wiki/reconcile.go`、`cmd/sage-wiki/main.go`、`internal/compiler/dedup.go`、`dedup_test.go`）**
  - 新增 `wiki.ReconcileBackendWithProgress`，启动对账输出 `INFO` 日志及实际重建时的 stderr 进度并响应 `ctx.Err()` 取消。
  - `DedupCache.Seed` 将 API 回退生成的概念向量写回 `vecStore.Upsert("concept:"+name, vec)` 并上报进度，二次 `Seed` 零重复请求。
- **`compile --re-embed` 与 `sage-wiki reindex` 分批短事务、断点续编与工作区锁（`internal/compiler/reembed.go`、`backfill.go`、`reembed_backfill_test.go`、`cmd/sage-wiki/main.go`、`cmd/sage-wiki/reindex_cmd.go`）**
  - 新增 `ReEmbedWithOpts`：Phase 2 移除跨网络长事务，改为每 20 个 chunk 短事务落盘并维护 `.sage/reembed-checkpoint.json` 与实时进度；CLI 接入工作区排他锁与信号取消。
  - 新增 `BackfillChunksWithContext`：新增 `.sage/reindex-checkpoint.json` 文档级断点、文档/分块级进度上报及中断保护；`reindex` CLI 接入工作区排他锁与信号取消。
- **Pass 2b / Pass 4 进度透传（`internal/compiler/progress.go`、`extract_triples.go`、`resolve_entities.go`、`communities.go`、`fullpipeline.go`、`reextract.go`）**
  - 新增 `WithProgressContext`，在不改变导出签名的前提下为三元组抽取、实体消歧与社区摘要补充阶段与逐项实时进度上报，并同步更新 `scripts/determinism-allowlist.txt`。

### 十九、修复 Ctrl-C 无法中断与停机卡死问题（2026-11-30 新增）

- **后台 Worker 取消死循环修复（`internal/compiler/worker.go`、`worker_cycle.go`、`worker_test.go`）**
  - `Worker.Run` 在循环头及每轮 `cycle` 结束后立即检查 `ctx.Err() != nil` 退出，避免 `worked == true` 触发无限空转。
  - `processCycle` 入口及返回前均检查 `ctx.Err()`，取消时不认领新任务且返回 `(false, nil)`；新增 `TestWorker_ExitsImmediatelyWhenCancelledWhileWorking`。
- **Web UI SSE/WebSocket 秒级优雅停机与全命令双按强退（`internal/web/server.go`、`compile_progress_test.go`、`cmd/sage-wiki/main.go`、`reindex_cmd.go`、`lint_pipeline.go`）**
  - `WebServer.Serve` 关闭前通过 `beginShutdown()` 立即关闭 `shutdownCh` 与活跃 WebSocket 连接，`/api/compile/progress` SSE 处理器同步监听 `shutdownCh` 毫秒级退出，不再卡住 10 秒超时；新增 `TestGracefulShutdown_WithActiveSSEClient`。
  - 统一 `interruptContext()` 替换分散的 `signal.NotifyContext`（覆盖 `serve --ui`、HTTP/multi/MCP `serve`、`compile`、`--re-embed`、`--re-extract`、`reindex`、`lint pipeline`）：首次 Ctrl-C 取消上下文并优雅收尾，再次 Ctrl-C 立即以退出码 130 强制退出，且在 `runServe` 中早于 `reconcileStartup` 与 `defer deps.Close()` 注册以确保收尾期间依然可强退。
- **消除 LLM 限速、退避休眠与 Embedding 请求的不可中断阻塞（`internal/llm/client.go`、`structured.go`、`client_ctx_test.go`、`internal/embed/embed.go`、`embed_test.go`、`internal/compiler/summarize.go`、`write.go`、`index.go`、`dedup.go`、`fullpipeline.go`、`reextract.go`、`reembed.go`、`backfill.go`、`internal/wiki/reconcile.go`）**
  - LLM `rateLimiter.waitCtx(ctx)` 与 Pass 1/3 限流退避 `sleepWithContext(ctx, delay)` 全部改为响应 `ctx.Done()`；新增 `TestRateLimiter_WaitCtxAbortsOnCancel`。
  - `internal/embed` 新增可选接口 `ContextEmbedder` 与 `EmbedWithContext(ctx, e, text)`，为 `APIEmbedder` / `OllamaEmbedder` 的 HTTP 请求、重试退避及限速器全面接入 `ctx` 取消并接入全部编译/对账/重建路径；新增 `TestAPIEmbedder_EmbedContextCancelsPromptly`。

### 二十、按 `sources[].path` 配置多 PDF 提取器与 `.sage/extract-cache/` 磁盘缓存（2026-12-01 新增）

- **配置模型与校验（`internal/config/config.go`、`pdf_extractor_test.go`、`internal/compiler/compilekey.go`）**
  - 为 `Source` 新增 `pdf_extractor` 字段，为顶层 `Config` 新增 `pdf_extractors` 映射（`PDFExtractorConfig`，支持内置 `pdftotext`、本地 `docling` CLI、本地/远程 `mineru` V1 HTTP API 及自定义命名条目）。
  - 提取公共路径边界最长前缀匹配辅助方法 `sourceForPath`，新增 `PDFExtractorForPath`、`ResolvePDFExtractor` 与 `validatePDFExtractors`（校验提取器存在性、类型、`mineru` 的 `tier`/`ocr_mode` 及非负超时/轮询参数）。
  - 在 `compilekey.go` 策略表注册 `pdf_extractors`，不改变既有编译键基线。
- **多后端 PDF 提取器、进程组中断与磁盘缓存（`internal/extract/extract.go`、`pdf.go`、`pdf_extractors.go`、`pdf_proc_unix.go`、`pdf_proc_other.go`、`pdf_extractors_test.go`）**
  - 为 `ExtractOpts` 新增 `ProjectDir`、`Config`、`Ctx` 及辅助函数 `WithContext`，支持全链路透传取消信号。
  - 升级内置 `pdftotext` 默认超时至 60s（可配置）、补齐 `"--"` 参数分隔符与 Unix 进程组级取消（`Setpgid` + `cmd.Cancel` 杀 `-pid`），取消时不回退纯 Go 解析；纯 Go 回退路径逐页检查 `ctx.Err()`。
  - 实现本地 `docling` CLI 后端（`convert --to md --image-export-mode placeholder`、`--device`、`--artifacts-path`、默认超时 3600s、配置 `artifacts_path` 时自动注入 `HF_HUB_OFFLINE=1`、8 KiB 固定上限尾部 `stderr` 缓冲、30s 运行心跳日志与进程组取消）。
  - 实现 `mineru` V1 HTTP API 后端（对 `localhost`/`127.0.0.1`/`::1` 自动绕过系统代理、默认总超时 7200s，完整支持 `/v1/uploads` sha256 去重与流式 `PUT` 上传、`/complete`、`/v1/parse/jobs` 提交、单次 30s 请求超时且容忍最多连续 10 次 5xx/网络瞬时抖动的可中断轮询、30s 进度日志、取消时自动 `DELETE /v1/parse/jobs/{id}`、`/v1/files/{id}/content` 下载 Markdown）。
  - 对 `docling`/`mineru` 启用 `.sage/extract-cache/<key>.md` 原子磁盘缓存（键由 `pdf_sha256` 与脱敏后的提取器配置指纹生成，不含 `api_key`），同一 PDF 在 Tier 0 / Tier 1 / Pass 1 / 质量打分 / `lint pipeline` / `reindex` 之间仅解析一次；默认 `pdftotext` 不生成缓存目录以保持 parity 黄金基线一致。
- **全编译与重建路径透传（`internal/compiler/pipeline.go`、`pipeline_serial.go`、`index.go`、`fullpipeline.go`、`summarize.go`、`pipeline_lint.go`、`worker_cycle.go`、`backfill.go`、`cmd/sage-wiki/reindex_cmd.go`）**
  - 新增 `buildExtractOpts` / `BuildExtractOpts` 统一构造提取选项，覆盖 CLI `compile`、`serve` 后台 Worker、batch 模式、`lint pipeline`、`BackfillChunksWithContext` 与 `sage-wiki reindex`。
  - 在 Tier 0 / Tier 1 / Pass 1 / `reindex` 提取失败时识别 `ctx.Err()`，Ctrl-C 中断时直接退出且不误记 `MarkError`。

---

## 仓库外项目配置与清单修复

- **`/Users/luoshuhui/Documents/sage-wiki/STEM/config.yaml`（2026-12-01 更新）**
  - 按目录配置 `pdf_extractor`：`ReadItLater/pdf` 使用 `pdftotext`，`Research.资料` 使用 `mineru`，`计算机科学/llmwiki` 使用 `docling`，其余 5 个源保持默认不变。
  - 新增 `pdf_extractors` 区块，指向本机 `/Users/luoshuhui/.local/bin/docling`（`device: cpu`、`artifacts_path: /Users/luoshuhui/models/docling-models`、`image_export_mode: placeholder`、`timeout_seconds: 3600`）与本地 MinerU API `http://127.0.0.1:8000`（`ocr_mode: auto`、`timeout_seconds: 7200`），并设置 `limits.compile_doc_timeout: 2h`。

- **`/Users/luoshuhui/Documents/sage-wiki/Science/config.yaml`**
  - 在 `compiler:` 下新增 `summary_group_max_bytes: 90000`（~90 KB，适配 `gemini-web2api` 128 KB 协议请求上限）。
  - 在 `serve:` 下新增 `worker: { claim_limit: 1 }`，开启严格单文档串行编译。
- **`/Users/luoshuhui/Documents/sage-wiki/Science/.manifest.json`（2026-11-27 修正）**
  - 无损规范化 30 个由历史 Pass 2 写入的非标准 `concepts[*].sources` 字符串（共涉及 283 个概念条目），映射后非规范来源引用降为 0；并执行 `sage-wiki lint --pass completeness --fix` 清理全部 31 处断链（同时完整保留 `贝叶斯方法.md` 中的 `[[共轭性质|共轭先验]]`）。

---

## 编译与验证记录

### 1. 前端与二进制编译命令

```fish
# 前端构建（使用 npm，与上游 package-lock.json 一致）
cd web && npm install && npm run build && cd ..

# 编译带 Web UI 的纯 Go 二进制并原子替换安装到 ~/bin/sage-wiki
CGO_ENABLED=0 go build -tags webui -ldflags="-s -w" -o /Users/luoshuhui/bin/sage-wiki.new ./cmd/sage-wiki
and chmod 0755 /Users/luoshuhui/bin/sage-wiki.new
and mv -f /Users/luoshuhui/bin/sage-wiki.new /Users/luoshuhui/bin/sage-wiki
```

### 2. 测试与检查结果

- `CGO_ENABLED=0 go test -count=1 ./...`（2026-11-30 最新验证）：全仓库全部 Go 包测试均通过，含 `internal/parity` 全部黄金对拍/回放/事件/sabotage 测试。
- `cd web && npm run build`（2026-11-30 最新验证）：`tsc -b` 与 `vite build` 零错误。
- `CGO_ENABLED=0 go vet ./...` 与 `bash scripts/check-determinism.sh`（2026-11-30 最新验证）：全部通过（`check-determinism: OK`）。
- `/Users/luoshuhui/bin/sage-wiki --version`（2026-11-30 最新验证）：输出 `sage-wiki version dev`。
- 本地工作区复检（2026-11-30）：`HyperOS` 缺失的 1 篇概念文章已通过 `lint pipeline --all` 补齐（899 篇零异常）。
- 真实 EPUB 提取实测：`Concepts of Modern Mathematics.epub` 提取 518,848 字符，`Causality： models, reasoning, and inference.epub` 提取 1,301,499 字符。

### 3. 常用运行与排查命令

```fish
# 推荐启动方式（带 Web UI + 逐请求 DEBUG 日志 + 留存日志文件）
sage-wiki -vv serve --ui 2>&1 | tee -a sage-wiki.log

# 巡检并交互式修复异常流水线节点 / 清理文章断链
sage-wiki lint pipeline --dry-run
sage-wiki lint pipeline
sage-wiki lint --pass completeness --fix

# 实时查看编译队列与阶段状态
curl -s http://127.0.0.1:3333/api/compile/status
curl -N http://127.0.0.1:3333/api/compile/progress

# 停掉服务后重置失败或残留租约的任务
sqlite3 .sage/wiki.db "UPDATE compile_items SET status='pending', error=NULL, error_count=0, attempts=0, lease_owner=NULL, lease_until=NULL WHERE status='failed' OR status='leased';"
```
