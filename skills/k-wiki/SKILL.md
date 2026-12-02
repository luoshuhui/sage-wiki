---
name: k-wiki
description: >
  Zero-LLM local search and Q&A across all registered sage-wiki workspaces via sage-wiki hub,
  using the AI agent's own model for synthesis and reasoning without invoking workspace-configured LLMs.
  Use when the user asks to search, query, or ask questions across their sage-wiki
  knowledge bases (e.g., HyperOS, LiberalArts, STEM, Science) or check hub status.
---

# k-wiki 统一知识库零外部模型检索与问答技能

通过 `sage-wiki` CLI（优先借助 `sage-wiki hub`）在**无需用户指定具体工作区/知识库**的前提下，跨所有已注册的知识库执行本地检索，并由 **AI Agent 自身当前模型**完成阅读与综合推理作答，完全不触发工作区 `config.yaml` 中配置的外部 LLM。

默认 CLI 路径：`/Users/luoshuhui/bin/sage-wiki`（或直接调用 `sage-wiki`）。
已规划的默认知识库根目录：`/Users/luoshuhui/Documents/sage-wiki`（包含 `HyperOS`、`LiberalArts`、`STEM`、`Science` 等工作区，由 `~/.sage-hub.yaml` 统一管理）。

---

## 检索与问答原则（零工作区模型调用）

- **严禁调用** `sage-wiki query`、`sage-wiki compile`、`sage-wiki hub compile`（以及任何带 `--expand` 或 `--rerank` 的检索命令），避免触发工作区 `config.yaml` 中配置的 `api.*` / `models.*`。
- 若环境同时接入了 MCP，同样**严禁调用** `wiki_query`、`wiki_graph_query`、`wiki_compile`、`wiki_compile_topic`、`wiki_capture`，且调用 `wiki_search` 时必须保持 `expand=false`、`rerank=false`。
- 所有语义理解、跨文档综合推理与最终回答均由 **当前 AI Agent 自身模型** 完成；`sage-wiki` 仅作为本地检索、图谱遍历与原文定位工具。

---

## 标准工作流（先检索定位，再直读作答）

### 1. 跨库统一检索

先提取问题中的核心概念词或关键词，执行本地混合检索（BM25 + 独立配置的向量嵌入 + 图谱近邻融合）：

```bash
sage-wiki hub search "<关键词>" --format json --limit 10
```

* 若提示 `~/.sage-hub.yaml` 不存在，先检查并引导确认：
  ```bash
  sage-wiki hub list --format json
  ```
* 如果单次搜索结果过少或为空，拆分或替换同义概念词再次 `hub search`，或提高 `--limit`（如 `--limit 20`），也可针对命中的工作区执行单库精搜：
  ```bash
  sage-wiki search "<关键词>" --project "<命中的工作区绝对路径>" --limit 20 --format json
  ```

### 2. 获取完整上下文（替代 `query`）

* **信息检索 / 概念定位类问题**：如果 `hub search` 返回的片段和文档信息已足够充分，直接由当前 Agent 模型整理回答，并标注每条信息所属的工作区名称与文档路径。
* **深度问答 / 跨文档综合推理类问题**：
  1. **读取原文**：根据 `hub search` / `search` 命中的文件路径，使用 Agent 自身的文件读取工具直接读取对应工作区 `wiki/concepts/`、`wiki/summaries/` 下的 Markdown 文件全文。
  2. **扩展图谱与溯源上下文（可选）**：如需追溯上下游概念关系或来源，使用纯本地查询命令：
     ```bash
     sage-wiki ontology query --entity "<concept-id>" --project "<路径>" --direction both --depth 2 --format json
     sage-wiki provenance --article "<concept-id>" --project "<路径>" --format json
     ```
  3. **Agent 综合推理**：由当前 Agent 模型基于读取到的原文与图谱关系直接组织答案。

### 3. 输出规范

* **明确标注来源**：回答中注明引用的工作区名称（如 `Science`、`STEM`、`HyperOS`、`LiberalArts`）及对应文档路径或标题。
* **如实反馈未命中**：若所有已注册工作区均未检索到相关内容，明确告知用户知识库中暂无相关记录，切勿编造内容。

---

## 常用只读检索与状态命令速查

| 场景 | 命令 |
|---|---|
| 查看 Hub 下所有工作区状态 | `sage-wiki hub status --format json` |
| 列出 Hub 已注册工作区 | `sage-wiki hub list --format json` |
| 单库精搜（带标签过滤） | `sage-wiki search "<关键词>" --project "<路径>" --tags "<tag>" --format json` |
| 遍历本体图谱关系 | `sage-wiki ontology query --entity "<id>" --project "<路径>" --direction both --depth 2 --format json` |
| 列出本体实体或关系 | `sage-wiki ontology list --type entities --project "<路径>" --format json` |
| 查看文章/源文件溯源 | `sage-wiki provenance --article "<concept-id>" --project "<路径>" --format json` |
| 单库健康检查（只读） | `sage-wiki lint --project "<路径>"` |
