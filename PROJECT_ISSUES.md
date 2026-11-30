# sage-wiki 项目现存问题排查与修复报告

排查日期：2026-11-29  
修复日期：2026-11-30  
检查基线：提交 `f651c8a`（分支 `main`）  
检查范围：全仓库 `go vet ./...`、`go test -count=1 ./...`、`scripts/check-determinism.sh`、前端 `tsc -b` + `vite build`、核心编译/服务代码审计以及 4 个本地知识库工作区数据校验。

## 总览

- 所有 **10 项代码/工程问题** 与 **1 项本地工作区数据待办**（合计 11 项）已全部修复并验证通过，同时新增了 Web UI 左侧边栏拖拽调宽与进度文件名不截断换行展示。
- 回归验证结果：`CGO_ENABLED=0 go vet ./...` 通过，`scripts/check-determinism.sh` 通过，`web` 目录 `npm run build`（`tsc -b && vite build`）零错误，全仓库所有 Go 测试包（含 `internal/parity` 全部黄金对拍与事件流用例）全部 PASS。

| 编号 | 级别 | 模块 | 问题摘要 | 状态 |
| --- | --- | --- | --- | --- |
| 1 | P0 | `internal/parity` | 6 个黄金对拍/回放测试失败（旧批量基线未适配单文件串行） | 已修复 |
| 2 | P1 | `reextract.go` | `--re-extract` 将摘要文件名当作 `SourcePath`，与来源规范化冲突 | 已修复 |
| 3 | P1 | `reextract.go` | `--re-extract` 缺少取消上下文、阶段断点续传、向量去重与完整熔断 | 已修复 |
| 4 | P1 | `cmd/sage-wiki/main.go` | `serve --transport stdio/sse` 启动 Worker 但未持有工作区排他锁 | 已修复 |
| 5 | P1 | `cmd/sage-wiki/lint_pipeline.go` | `lint pipeline` 执行写修复时未持有工作区排他锁 | 已修复 |
| 6 | P2 | `internal/serve/deps.go` / Web UI | 后台 Worker 触发连续模型错误熔断后静默退出，Web UI 无提示 | 已修复 |
| 7 | P2 | `fullpipeline.go` | Pass 2b/4 可选 LLM 阶段（三元组、实体消歧、社区摘要）未接入熔断器 | 已修复 |
| 8 | P3 | `docs/` / `internal/wiki/init.go` | 官方文档与 `init` 默认配置模板未同步新增配置项和 `lint pipeline` 指令 | 已修复 |
| 9 | P3 | `scripts/pipeline_lint.py` | 遗留原型脚本硬编码本机个人路径，且功能已被内置指令取代 | 已修复 |
| 10 | P3 | `web/` | `package-lock.json` 与 `pnpm-lock.yaml` 双锁文件并存 | 已修复 |
| 11 | 运营待办 | 本地工作区 | `HyperOS` 缺失 1 篇概念文章 `cnos网络操作系统确定性调度.md` | 已修复 |

---

## 修复明细

### 1. [已修复] `internal/parity` 全部 6 个黄金对拍测试
- 使用内建确定性 `NewOriginServer` 按单文件串行流水线重录 `testdata/fixtures/openai`（235 份回放夹具）、`testdata/golden/*` 与 `testdata/golden/events.jsonl`。
- 在 `internal/compiler/pipeline_serial.go` 仅针对测试注入缝 `ShuffleSourcesForTest != nil` 按打乱后的 `allSources` 顺序去重认领，并在 `internal/parity/sabotage_test.go` 中用 `NewOriginServer` 驱动乱序构建，使 `TestSabotage_MapOrderFailsByteParity` 真实验证乱序触发字节对拍差异。
- 验证：`CGO_ENABLED=0 go test -count=1 ./internal/parity/...` 全部 PASS。

### 2. [已修复] `ReExtract` 规范化真实 `SourcePath`
- 在 `internal/compiler/reextract.go` 新增 `resolveSummarySourcePath`：优先解析摘要 YAML frontmatter 的 `source:` 字段，缺失时按排序键反查 `.manifest.json` 中匹配的 `summary_path`，仅在均缺失时回退摘要文件名。

### 3. [已修复] `ReExtract` 取消上下文、断点续传、向量去重与完整熔断
- 为 `ReExtract` 新增 `WithContext`、`WithProgress` 选项，并在 `cmd/sage-wiki/main.go` 中为 `--re-extract` 接入工作区排他锁与 `SIGINT/SIGTERM` 信号取消。
- 补齐 `.sage/reextract-checkpoint.json` 文档级断点、`.sage/stage-concepts/` 阶段断点复用、`compile_items` 的 `extracted`/`written` 同步、`NewDedupCache` 向量去重、`maybeCurateConcepts` 熔断记录与 `WriteArticles` 的 `Config`/`Progress` 透传。
- 新增 `TestReExtract_CanonicalSourcePathAndResume` 与 `TestReExtract_CancelledContextStopsCleanly`。

### 4. [已修复] `serve --transport stdio|sse` 工作区排他锁
- 在 `cmd/sage-wiki/main.go` 中，非 HTTP 模式下除 `serve --ui` 外，当 `serve.worker.enabled` 为真（默认开启）时，在 `reconcileStartup` 与 `StartWorker` 之前同样获取 `engine.AcquireWorkspaceLock(dir)`；显式关闭 `serve.worker.enabled: false` 时仍保持无锁只读模式。
- 新增 `TestRunServe_MCPTransportAcquiresWorkspaceLockWhenWorkerEnabled`。

### 5. [已修复] `sage-wiki lint pipeline` 写修复模式工作区排他锁
- 在 `cmd/sage-wiki/lint_pipeline.go` 的非 `--dry-run` 写修复阶段前获取 `engine.AcquireWorkspaceLock(dir)`，存在冲突进程时直接报错提示。
- 新增 `TestRunLintPipeline_WriteRepairRequiresWorkspaceLock`。

### 6. [已修复] 后台 Worker 熔断停止观测与 Web UI 提示
- 在 `internal/compiler/progress.go` 新增 `SetWorkerError` / `ClearWorkerError` / `WorkerError` 并通过 SSE 推送 `worker_stopped` 事件。
- 在 `internal/serve/deps.go` 捕获 `d.worker.Run(ctx)` 非取消错误，记录至 `Deps.WorkerError()` 与 `Progress`，并通过 `internal/web/server.go` `/api/compile/status` 返回 `worker_stopped` 与 `worker_error`。
- 在 `web/src/lib/api.ts` 与 `web/src/components/Sidebar.tsx` 接入状态展示与 SSE 响应，后台异常停止时在进度面板醒目展示原因。
- 新增 `TestCompileStatusEndpoint_WorkerStoppedError`。

### 7. [已修复] Pass 2b / Pass 4 可选阶段接入 `ModelErrorGuard`
- 在 `internal/compiler/model_errors.go` 新增 `WithModelErrorGuard` / `modelErrorGuardFromContext`，无破坏性签名变更地将熔断器接入 `ExtractTriplesPass`、`ResolveEntitiesPass` 与 `CommunitiesPass`（含社区摘要 LLM 与 Embedding），并在 `fullpipeline.go` 和 `reextract.go` 透传。
- 新增 `TestOptionalPasses_RespectModelErrorGuard` 覆盖三项可选阶段。

### 8. [已修复] 文档与 `sage-wiki init` 模板同步
- 在 `docs/guides/configuration.md` 与 `internal/wiki/init.go`（Greenfield 与 Vault 模板）补充 `summary_group_max_bytes`、`summary_chunk_min_tokens`、`max_consecutive_model_errors` 说明，并在 `README.md` 补充 `sage-wiki lint pipeline` 命令说明。

### 9. [已修复] 清理遗留脚本 `scripts/pipeline_lint.py`
- 已删除硬编码个人路径的遗留原型脚本 `scripts/pipeline_lint.py` 及其 `__pycache__` 产物，统一使用内置命令 `sage-wiki lint pipeline`。

### 10. [已修复] 前端单锁文件收敛
- 已删除 `web/pnpm-lock.yaml`，与上游一致保留 `web/package-lock.json`，并验证 `cd web && npm run build` 正常产出至 `internal/web/dist`。

### 11. [已修复] `HyperOS` 工作区缺失文章修复
- 执行新版 `/Users/luoshuhui/bin/sage-wiki --project /Users/luoshuhui/Documents/sage-wiki/HyperOS lint pipeline --all` 补写 `确定性动画PPT.pptx` 对应的 5 篇概念文章（含缺失的 `cnos网络操作系统确定性调度.md`），错误数为 0。
- 复检 `lint pipeline --dry-run`：共扫描 899 个文档，异常数为 0。

---

## 附加需求完成情况：Web UI 左侧边栏可调节宽度
- 修改 `web/src/App.tsx` 与 `web/src/components/Sidebar.tsx`：
  - 为左侧边栏右边界增加可拖拽调节手柄（`cursor-col-resize`，范围 `220px ~ 720px` 且自适应不超过视口宽度的 60%，支持双击恢复默认宽度 `288px`，并将用户调节后的宽度持久化到 `localStorage`）。
  - 将编译进度栏的当前阶段与正在处理的文件名改为自然换行展示（`break-all whitespace-normal`，并保留 `title` 悬浮完整路径），避免长文件名被截断。
  - 重新打包前端资产至 `internal/web/dist` 并构建安装新版 `-tags webui` 二进制至 `/Users/luoshuhui/bin/sage-wiki`。
