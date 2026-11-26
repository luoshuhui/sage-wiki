# sage-wiki 本地定制修改记录

日期：2026-11-25（最后更新：2026-11-26）  
源码仓库：`/Users/luoshuhui/工程/sage-wiki`  
二进制安装路径：`/Users/luoshuhui/bin/sage-wiki`（带 `-tags webui` 构建，34,046,882 字节）

## 概述

本次基于 `sage-wiki` 本地仓库共修改 44 个已跟踪文件（`+1582 / -556` 行）、新增 10 个未跟踪源码/测试/脚本/锁文件（`cmd/sage-wiki/lint_pipeline.go`、`cmd/sage-wiki/lint_pipeline_test.go`、`internal/compiler/model_errors.go`、`internal/compiler/pipeline_lint.go`、`internal/compiler/pipeline_lint_test.go`、`internal/compiler/pipeline_serial.go`、`internal/compiler/pipeline_serial_test.go`、`internal/extract/epub_test.go`、`scripts/pipeline_lint.py`、`web/pnpm-lock.yaml`），并同步更新了个人知识库配置 `/Users/luoshuhui/Documents/sage-wiki/Science/config.yaml`。核心解决以下 9 个问题：

1. 修复真实 EPUB 电子书无法提取文本的 Bug。
2. 遍历与监听源目录时自动跳过 `.cache`、`.git` 等隐藏子目录。
3. 打通终端日志与 Web UI 侧边栏的实时编译进度条及当前文档/分块展示。
4. 在 `-vv`（DEBUG）级别下输出每次 Embedding 与 LLM HTTP 请求的耗时、状态码及用量日志。
5. 全编译模式（`compile`、`serve` 后台 Worker、`compile --re-extract`、`lint pipeline`）统一改为单文件端到端串行流水线，并实现 `<文件 + 阶段>` 即时落盘与跨模式断点续传。
6. 新增 `compiler.summary_group_max_bytes` 配置项，限制单次摘要分组输入字节数并保证 UTF-8 安全切分，适配低上下文协议上限。
7. 新增 `sage-wiki lint pipeline` 指令与独立巡检脚本 `scripts/pipeline_lint.py`，支持扫描处理节点异常/遗漏并由用户交互选择定点重置与重跑。
8. 使 `language` 配置同时作用于提取阶段生成的概念文件名（支持中文/Unicode 概念标识符及标点清洗）。
9. 新增 `compiler.max_consecutive_model_errors`（默认 `3`），连续模型调用失败达到阈值时立即熔断退出编译，避免在故障期间继续消耗后续文档配额。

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
- **`scripts/pipeline_lint.py`（新增）**
  - 保留早期独立 Python 巡检原型脚本，供按需独立排查参考。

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
  - 使用 `SAGE_CHARACTERIZATION_RECORD=1 SAGE_CHARACTERIZATION_FORCE=1` 重录单文件串行流水线顺序下的确定性快照基线（`TestCharacterization_CompileSnapshotDeterministic`）。

---

## 仓库外项目配置修改

- **`/Users/luoshuhui/Documents/sage-wiki/Science/config.yaml`**
  - 在 `compiler:` 下新增 `summary_group_max_bytes: 90000`（~90 KB，适配 `gemini-web2api` 128 KB 协议请求上限）。
  - 在 `serve:` 下新增 `worker: { claim_limit: 1 }`，开启严格单文档串行编译。

---

## 编译与验证记录

### 1. 前端与二进制编译命令

```fish
# 前端构建（使用 pnpm）
pnpm --dir web install && pnpm --dir web run build

# 编译带 Web UI 的纯 Go 二进制并安装到 ~/bin/sage-wiki
CGO_ENABLED=0 go build -tags webui -ldflags="-s -w" -o sage-wiki ./cmd/sage-wiki
and install -m 0755 ./sage-wiki /Users/luoshuhui/bin/sage-wiki
and rm -f ./sage-wiki
```

### 2. 测试与检查结果

- `CGO_ENABLED=0 go test -count=1 ./internal/config/... ./internal/compiler/... ./internal/serve/... ./cmd/sage-wiki/...`（2026-11-26 最新验证）：4 个包全量测试（含 `TestCharacterization_CompileSnapshotDeterministic`）全部通过，无跳过。
- 前期涉及包测试（`./internal/extract/...`、`./internal/embed/...`、`./internal/llm/...`、`./internal/web/...`、`./internal/pathsafe/...`、`./internal/prompts/...`）均在对应代码修改后验证通过。
- `bash scripts/check-determinism.sh`（2026-11-26 最新验证）：输出 `check-determinism: OK`。
- `/Users/luoshuhui/bin/sage-wiki --version`（2026-11-26 最新验证）：输出 `sage-wiki version dev`。
- 真实 EPUB 提取实测：`Concepts of Modern Mathematics.epub` 提取 518,848 字符，`Causality： models, reasoning, and inference.epub` 提取 1,301,499 字符。

### 3. 常用运行与排查命令

```fish
# 推荐启动方式（带 Web UI + 逐请求 DEBUG 日志 + 留存日志文件）
sage-wiki -vv serve --ui 2>&1 | tee -a sage-wiki.log

# 巡检并交互式修复异常流水线节点
sage-wiki lint pipeline --dry-run
sage-wiki lint pipeline

# 实时查看编译队列与阶段状态
curl -s http://127.0.0.1:3333/api/compile/status
curl -N http://127.0.0.1:3333/api/compile/progress

# 停掉服务后重置失败或残留租约的任务
sqlite3 .sage/wiki.db "UPDATE compile_items SET status='pending', error=NULL, error_count=0, attempts=0, lease_owner=NULL, lease_until=NULL WHERE status='failed' OR status='leased';"
```
