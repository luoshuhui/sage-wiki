# 使用 Antigravity 通过 MCP 驱动 sage-wiki 知识编译操作指南

本文档基于 [Google Antigravity 附加服务条款](https://antigravity.google/terms/)（ToS）与 `sage-wiki` 当前源码实现编写，用于在不触发 ToS 禁令的前提下，由运行在 Antigravity 中的 Gemini 模型亲自完成阅读、摘要、概念提炼与文章撰写，再通过 `sage-wiki` 无外部 LLM 依赖的 MCP / CLI 工具完成持久化与索引构建。

---

## 1. 方案合理性与边界审计

### 1.1 合规边界

- **禁止行为**：将 Antigravity 的凭证（如 OAuth Token）导出到第三方工具，或将 Antigravity 包装为外部推理后端的原始模型代理（raw model proxy）。
- **合规方式**：以未修改的 Antigravity 作为主控 Agent，通过标准 MCP 协议（Stdio 或 Streamable HTTP）以及 Skill 规范调用 `sage-wiki` 暴露的工具。

### 1.2 工具调用边界（关键）

`sage-wiki` 的 MCP 服务共注册了 19 个工具，必须严格区分**零外部 LLM 依赖工具**与**内部调用 LLM 的工具**：

| 类别 | 工具名称 | 说明 |
| :--- | :--- | :--- |
| 允许使用（读/状态） | `wiki_compile_diff`、`wiki_status`、`wiki_list`、`wiki_read`、`wiki_ontology_query`、`wiki_provenance`、`wiki_lint` | 纯本地存储/文件系统/索引操作，不调用内部 LLM 客户端 |
| 允许使用（检索，需关闭 LLM 参数） | `wiki_search` | 必须保持 `expand=false`、`rerank=false`（默认即关闭），仅走 BM25 + 向量 + 图谱检索 |
| 允许使用（写/提交） | `wiki_add_source`、`wiki_write_summary`、`wiki_write_article`、`wiki_add_ontology`、`wiki_learn`、`wiki_commit` | 仅做原子写盘、FTS5 索引、可选向量嵌入与本体/Manifest 更新 |
| 禁止调用（内部依赖外部 LLM） | `wiki_compile`、`wiki_compile_topic`、`wiki_capture`、`wiki_query`、`wiki_graph_query` | 内部会调用 `auth.NewLLMClient(cfg)`，在无独立 API Key 时报错或触发非预期外部调用 |

### 1.3 源码级操作约束与注意事项

1. **必须先 `wiki_add_source` 再 `wiki_write_summary`**：
   - `wiki_write_summary` 在源文件尚未登记到 `.manifest.json` 时，会以空哈希（`""`）注册条目。下一次执行 `wiki_compile_diff` 时，`diff` 会因哈希不匹配（`"" != "sha256:..."`）而持续将该文件标记为 `Modified`。
   - 对每个待编译源文件，必须先调用 `wiki_add_source` 写入真实 `sha256` 哈希，再调用 `wiki_write_summary`。
2. **概念 ID 与 Frontmatter 规范**：
   - `wiki_write_article` 的 `concept` 参数仅允许小写字母（或无大小写 Unicode 字母）、数字与连字符 `-` 组合（例如 `attention-mechanism`）。
   - 文章内容顶部的 YAML Frontmatter 必须使用 `entity_type:` 键（而非 `type:`）声明实体类型，支持 `concept`、`technique`、`source`、`claim`、`artifact`（缺失或无效时回退为 `concept`）。
3. **溯源（Provenance）行为差异**：
   - 通过 `wiki_write_article` 写入概念文章时，`.manifest.json` 中 `concepts.<id>.sources` 会写入 `nil`。因此 `wiki_provenance(article=...)` 不会返回来源列表，但源文件到概念的映射仍保存在 `sources.<path>.concepts_produced` 中，且文章正文可通过 `[[wikilinks]]` 与来源引用保留可追溯性。
4. **向量嵌入（Embedding）与工作区锁**：
   - `wiki_write_summary` 与 `wiki_write_article` 会尝试调用本地配置好的 Embedder；若未配置独立 API Key 且本机未运行 Ollama（`nomic-embed-text`），向量索引会自动降级跳过，仅使用 FTS5 BM25 与本体图谱检索，不会阻断写入。
   - 若同时运行 `sage-wiki` Web UI 与 MCP，请勿同时开启两个占用工作区锁的进程；此时应采用下文 2.2 节的 Streamable HTTP 模式。

---

## 2. 环境与配置

### 2.1 安装或确认 `sage-wiki` 二进制

在项目根目录 `/Users/luoshuhui/工程/sage-wiki` 执行以下任一方式确认二进制可用：

```bash
# 检查现有二进制
which sage-wiki

# 如需从当前源码重新安装到 $GOPATH/bin
go install ./cmd/sage-wiki
```

### 2.2 配置知识库工作区 `config.yaml`

在目标知识库目录（以下记为 `/path/to/your/wiki`）的 `config.yaml` 中，建议关闭后台自动编译 worker，避免在无独立 API Key 时后台任务报错；如需本地向量检索，可显式指定 Ollama：

```yaml
project: my-wiki
output: wiki
sources:
  - path: raw

# 关闭后台编译 worker，由 Antigravity 控制增量编译节奏
serve:
  worker:
    enabled: false

# 可选：若本机运行了 Ollama，可启用本地向量嵌入；未配置时自动降级为纯 FTS5 + 图谱检索
embed:
  provider: ollama
  model: nomic-embed-text
```

### 2.3 配置 Antigravity 全局 MCP

Antigravity 的全局 MCP 配置文件路径为：

- `~/.gemini/config/mcp_config.json`

注意：不要写入 `~/.gemini/antigravity/mcp_config.json`（该文件用于存储 OAuth 权限 scope，不被 Antigravity 用作 `mcpServers` 配置）。

#### 方式 A：Stdio 模式（推荐，单会话/纯 MCP 使用）

编辑 `~/.gemini/config/mcp_config.json`，在 `mcpServers` 中加入：

```json
{
  "mcpServers": {
    "sage-wiki": {
      "command": "/Users/luoshuhui/bin/sage-wiki",
      "args": [
        "serve",
        "--transport",
        "stdio",
        "--project",
        "/path/to/your/wiki"
      ]
    }
  }
}
```

#### 方式 B：Streamable HTTP 模式（需同时使用 Web UI / REST API 时）

1. 先在终端启动 `sage-wiki` HTTP 服务（同时提供 REST、Web 界面与 `/mcp` 端点）：

```bash
sage-wiki serve --addr 127.0.0.1:8484 --project /path/to/your/wiki
```

2. 在 `~/.gemini/config/mcp_config.json` 中配置 Streamable HTTP 地址（Antigravity 不支持旧版 `/sse` 传输）：

```json
{
  "mcpServers": {
    "sage-wiki": {
      "url": "http://127.0.0.1:8484/mcp"
    }
  }
}
```

### 2.4 安装 `sage-wiki` Skill（可选，推荐）

将仓库内置的技能文档链接到 Antigravity 全局技能目录，使 Gemini 模型自动遵循命名与格式规范：

```bash
mkdir -p ~/.gemini/config/skills/sage-wiki
ln -sf /Users/luoshuhui/工程/sage-wiki/skills/sage-wiki/SKILL.md ~/.gemini/config/skills/sage-wiki/SKILL.md
```

---

## 3. 执行验证

配置保存后，在 Antigravity 中重启或刷新 MCP 连接（可在界面 `Additional Options (...) > MCP Servers` 中查看），确认 `sage-wiki` 状态为已连接，且工具列表中包含 `wiki_compile_diff`、`wiki_add_source`、`wiki_write_summary`、`wiki_write_article`、`wiki_add_ontology`、`wiki_status`、`wiki_commit`。

然后向 Gemini 模型发送一次只读探测：

```text
请调用 sage-wiki MCP 的 wiki_status 和 wiki_compile_diff 工具，检查当前知识库状态与待编译文件列表。
```

若能正常返回统计信息与待处理文件清单，即说明集成成功。

---

## 4. 标准编译执行流程与提示词模板

### 4.1 增量编译执行步骤

每次向 `/path/to/your/wiki/raw` 放入新文档或修改文档后，在 Antigravity（选择 Gemini 模型）中按以下顺序驱动编译：

1. **变更探测**：调用 `wiki_compile_diff` 获取新增（`New files`）与修改（`Modified files`）文件列表。
2. **读取原始文档**：使用 Antigravity 的 `read_file` 读取待编译源文件（注：若为二进制 PDF 等非纯文本格式，需先在本地提取为 Markdown/TXT 文本）。
3. **登记源文件哈希**：对每个待处理源文件调用 `wiki_add_source`，传入相对路径 `path` 与类型 `type`（`article` / `paper` / `code`）。
4. **撰写并写入摘要**：由 Gemini 模型提炼摘要与概念 ID 列表（`lowercase-hyphenated`），调用 `wiki_write_summary`（传入 `source`、`content`、`concepts`）。
5. **检索已有概念并更新文章**：调用 `wiki_list` 或 `wiki_search`（保持 `expand=false, rerank=false`）以及 `wiki_read` 查看已有文章，避免重复建页；对新增或需更新的概念调用 `wiki_write_article`，确保顶部包含 `entity_type:` frontmatter 且正文使用 `[[concept-id]]` 互链。
6. **补充本体关系**：调用 `wiki_add_ontology`（传入 `source_id`、`target_id`、`relation`，如 `implements`、`extends`、`optimizes`、`prerequisite_of`、`trades_off`、`derived_from`、`cites`、`contradicts`）写入概念间的有向关系。
7. **校验与提交**：调用 `wiki_lint`（可选）与 `wiki_status` 检查完整性，最后调用 `wiki_commit` 提交 Git 记录。

### 4.2 可直接复制的驱动提示词

```text
请使用 sage-wiki MCP 工具对当前知识库执行一次合规的增量知识编译。
严格约束：禁止调用 wiki_compile、wiki_compile_topic、wiki_capture、wiki_query、wiki_graph_query；调用 wiki_search 时必须保持 expand=false 且 rerank=false。全部阅读、总结、概念提炼与撰写均由你直接完成。

执行步骤：
1. 调用 wiki_compile_diff 获取新增或修改的源文件列表。若无待处理文件，直接汇报并结束。
2. 调用 wiki_list 获取现有概念文章清单，作为去重与互链参考。
3. 对每个待编译源文件：
   a. 使用 read_file 读取源文件全文；
   b. 先调用 wiki_add_source(path=<相对路径>, type=<article|paper|code>) 登记文件哈希；
   c. 提炼结构化摘要与概念 ID 列表（严格使用 lowercase-hyphenated 格式，如 my-concept），调用 wiki_write_summary 写入摘要；
   d. 针对需要新建或合并更新的概念，先用 wiki_read 检查已有内容，再编写带 YAML frontmatter（必须包含 entity_type: 字段，取值为 concept/technique/source/claim/artifact）和 [[wikilinks]] 的文章，调用 wiki_write_article 写入；
   e. 调用 wiki_add_ontology 为相关概念补充有向关系（如 implements、extends、optimizes、prerequisite_of 等）。
4. 全部完成后，调用 wiki_lint 检查链接与格式问题，调用 wiki_status 汇总统计，最后调用 wiki_commit 提交变更。
```

### 4.3 定时自动化（可选）

若需要定期自动增量编译，可在 Antigravity 中使用 `/schedule` 命令（或配置自动化任务），将 4.2 节的提示词设为定时执行的 Prompt。

---

## 5. 多知识库与 `sage-wiki hub` 场景用法

### 5.1 `hub` 命令的能力边界

`sage-wiki hub`（配置文件 `~/.sage-hub.yaml`）用于管理多个分散在不同路径下的知识库项目：

- **可用命令**：`sage-wiki hub list`、`sage-wiki hub status`、`sage-wiki hub search`（跨库联邦检索，不调用 LLM）。
- **禁止命令**：`sage-wiki hub compile`（内部调用 `compiler.Compile`，依赖独立 API Key）。
- **注意**：`sage-wiki hub` 本身不提供统一的多库 MCP Server 入口。在多知识库场景下，请根据目录布局选择以下两种方式之一。

### 5.2 方式 A：同一父目录下的多知识库（推荐，`--workspace-root`）

如果所有知识库位于同一个根目录（例如 `~/wikis/wiki-a`、`~/wikis/wiki-b`），只需启动一个多工作区 HTTP 服务：

```bash
sage-wiki serve --workspace-root ~/wikis --addr 127.0.0.1:8484
```

服务端会按目录名自动暴露独立的 Streamable HTTP MCP 端点 `/w/{name}/mcp`。在 `~/.gemini/config/mcp_config.json` 中为每个知识库配置对应的 `url` 即可：

```json
{
  "mcpServers": {
    "wiki-a": {
      "url": "http://127.0.0.1:8484/w/wiki-a/mcp"
    },
    "wiki-b": {
      "url": "http://127.0.0.1:8484/w/wiki-b/mcp"
    }
  }
}
```

### 5.3 方式 B：分散路径的 Hub 注册项目

如果通过 `sage-wiki hub add` 注册的项目分散在不同磁盘位置（无法归入同一个 `--workspace-root`），可采用以下任一方式：

1. **在 `mcp_config.json` 中配置多个 Stdio MCP 实例**：每个知识库的工作区锁相互独立，可按项目名分别注册（注意保持各项目 `config.yaml` 中 `serve.worker.enabled: false`）：

```json
{
  "mcpServers": {
    "sage-wiki-notes": {
      "command": "/Users/luoshuhui/bin/sage-wiki",
      "args": ["serve", "--transport", "stdio", "--project", "/path/to/notes-wiki"]
    },
    "sage-wiki-work": {
      "command": "/Users/luoshuhui/bin/sage-wiki",
      "args": ["serve", "--transport", "stdio", "--project", "/path/to/work-wiki"]
    }
  }
}
```

2. **由 Antigravity 通过 CLI 轮询 Hub 项目**：若注册项目较多、不想在 `mcp_config.json` 中逐一配置，可让 Antigravity 直接通过命令行编排：
   - 运行 `sage-wiki hub list --format json` 获取所有已注册项目名称与路径；
   - 对每个项目依次执行无 LLM 依赖的 CLI 命令完成增量编译：
     - `sage-wiki diff --project <path>`
     - `sage-wiki add-source <rel_path> --project <path>`
     - `sage-wiki write summary --project <path> --source <rel_path> --content "..." --concepts "..."`
     - `sage-wiki write article --project <path> --concept <id> --content "..."`
     - `sage-wiki ontology ... --project <path>`
   - 跨库查询可直接使用 `sage-wiki hub search "<query>"`。

