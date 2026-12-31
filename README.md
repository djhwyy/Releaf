# Releaf

**原文留存，按需翻页。**

Releaf 是一个用 Go 编写的轻量级本地 Agent Harness（仅 3 个直接第三方依赖）。在集成主流 Agent Harness 能力（双协议 LLM、并行工具、多模态看图、Skills、MCP、嵌套与可续聊子 Agent、任务计划板、后台任务、跨会话记忆、独立验收）的基础上，它把**“让模型自己管理工作上下文”**做成了一等公民：原始记录永久不可变归档，模型随时可以编辑下一轮的工作视图，把已证伪的方向或噪声移出视野，需要时仍能按稳定引用 `rN` 精准回读或导出原文。

例如，模型刚查完一份旧配置，你告诉它“以发布版本为准”。它可以记下旧配置为什么失效，将旧正文移出视图，再用新版本继续核查。如果后来需要解释两个版本的差异，旧记录仍在。是否整理、保留哪些证据，由模型按任务判断。

## 为什么选择 Releaf

| 维度 | 常见覆盖式压缩 / 滑动窗口 | Releaf（不可变归档 + 自主视图） |
|---|---|---|
| **整理时机** | 只能等撞到 token 阈值被动触发 | 模型可在换方向、假设被证伪或切换阶段时**主动 `context_edit`**，也保留两级自动压缩兜底 |
| **超大回执展示** | 粗暴截断或一超阈值立刻压成小卡片 | **新/旧结果双策略**：首次展示按冻结批预算注水分配保留首尾正文 + Markdown/JSON 大纲；旧结果交 `MicroCompact` 折回首尾 256 字 |
| **原文留存与分析** | 被压缩掉的旧消息和报错细节永久丢失 | 全部记录按 `r1..rN` 不可变留存；可 `context_read` 分页、`context_recovery` 隔离检索，或 `context_export` 落盘用脚本精确分析 |
| **安全与可逆** | 切错位置容易拆散工具调用与回执，无法撤销 | 工具调用与全部回执成组不可拆；用户原话受保护；支持 `preview` 预演与 `restore="vN"` 随时回退 |
| **KV Cache 友好** | 动态状态混入头部或频繁全量重写前缀 | 系统提示词严格静态，动态观测与计划板放独立尾部瞬时消息，提交后的 `context_edit` 摘要投影自动去重，单轮 `cached_tokens` 落盘可观测 |

```mermaid
flowchart LR
    Loop["Agent 主循环<br/>Chat/Responses · 并行工具 · update_plan · 强制 finish"] <--> View["工作视图 active view<br/>双策略投影 · 大纲 · Pins/Folded · 版本栈 v1..vN"]
    View --> Archive["不可变归档 records (r1..rN)<br/>工具组原子成对 · 超 256KiB 外置 .blobs"]
    Loop --> Tools["内置与扩展能力<br/>文件/搜索/看图/bash · Skills · MCP · 跨会话记忆"]
    Loop --> Sub["多 Agent 编排<br/>2 层有界嵌套 · 分层并发 · resume_agent_id 续聊"]
    Archive --> Recovery["只读回查与落盘<br/>context_read · context_export · context_recovery"]
    View --> Store["持久化、验收与可视化<br/>.state.json · .blobs · .jsonl · Releaf-UI · independent_review"]
```

## 运行效果示意

```text
[轮次 3]
[工具调用] context_edit {"base":"fresh","include":["r3"],"summary":"绕过缓存仍复现 missing field: price，放弃缓存假设，转查 CSV 导出路径。"}
[工具结果] context_edit (1ms) 已编辑；恢复本次编辑前的视图：restore="v1"。
移出（2）：r2 · 工具组(1)：bash ...；r4 · 助手消息 初步怀疑缓存刷新时序...
保留（2）：r3 · 工具组(1)：bash ...；r1 · 用户原话 排查订单导出漏记录...
工作消息估算 token 16420 → 2890（不含本回执）。
[上下文] edit：工作消息 12 → 5，估算 token 16420 → 2890（可恢复版本 1）

[轮次 4]
[工具调用] grep {"pattern":"price","path":"export","glob":"*.go"}
...
[完成] 共 5 轮，tokens prompt=21840 (cached=16384) completion=740 total=22580
```

## 快速开始

需要 Go 1.24 或更高版本，以及任意 OpenAI 兼容模型服务（支持 OpenAI、DeepSeek、OpenRouter、本地 Ollama / vLLM 等，详见 [连接模型](docs/cli.md#连接模型)）。

### 1. 构建或安装

```bash
# 方式 A：源码构建
go build -o ./releaf ./cmd/releaf
./releaf -h

# 方式 B：直接安装到 GOPATH/bin
go install github.com/djhwyy/Releaf/cmd/releaf@latest
```

### 2. 配置并试运行

在环境中设置 `OPENAI_API_KEY` 后，直接用示例配置试跑（无需修改已有配置）：

```bash
export OPENAI_API_KEY="sk-..."
./releaf -config ./config.example.toml "你好"
```

要设为默认配置（后续无需传 `-config`）：

```bash
mkdir -p ~/.releaf
cp -n config.example.toml ~/.releaf/config.toml  # 不覆盖已有文件
```

### 3. 五分钟体验核心卖点（方向切换 + 自主整理）

用一个命名会话连续执行两轮，亲眼观察模型主动移出旧方向、保留关键证据并跨轮恢复视图：

```bash
# 第 1 轮：先在会话工作目录生成两份方案并分析
./releaf -session pivot-demo "在工作目录创建 plan_a.md（Redis 缓存方案）和 plan_b.md（SQLite 本地索引方案），分别列出实现步骤和风险。"

# 第 2 轮：突然改变方向，要求把已放弃的方案移出工作视图后再细化新方案
./releaf -session pivot-demo "放弃 plan_a，只保留 plan_b 的关键结论；先把不需要的旧探索从工作视图整理出去，再为 plan_b 写一份可执行的目录结构。"
```

运行后可查看 `~/.releaf/sessions/pivot-demo.jsonl` 中的 `context_changed` 事件与每轮 token / `cached_tokens` 轨迹（[查看观测命令](docs/cli.md#查看上下文变更与缓存命中轨迹)）。直接运行 `./releaf` 可在终端进入交互模式；省略 `-session` 时每次启动都会创建随机 ID 和独立工作目录。

## 上下文如何工作

| 模型要做什么 | Releaf 提供的能力 |
|---|---|
| **换方向或清理干扰内容** | `context_edit` 原子编辑下一轮工作视图，支持 `base="fresh"`、`include` 固定、`exclude` 移出、`unpin` 解除固定、`preview` 预览、`restore="vN"` 回退。用户原话自动保护跳过，`load_skill` 规范记录在 `base="fresh"` 与自动压缩中默认保留（仅显式 `exclude` 时卸载）；拒绝仅写 `summary` 的空编辑；已提交摘要在投影层自动去重不占双份 token。 |
| **处理超大工具回执** | **新/旧双策略投影**：首次展示在工具组闭合瞬间按剩余预算冻结配额（普通单条上限 24,000 字 / 同批 36,000 字；`delegate_task` 汇报在总上下文不超过自动压缩阈值 90% 时全量透出，超限时按体积从小到大优先保全量、剩余汇报共享余量并保底 4,000 字，关闭自动压缩时兜底 96,000 字；`load_skill` 豁免 64,000 字；超出配额不足 2,000 字时免于碎截断），按 80%/20% 保留首尾正文并在省略区附 **Markdown 标题大纲（含精确 `offset`）或 JSON 顶层结构索引**；进入历史后由 `MicroCompact` 将非 `load_skill` 大回执折回首尾各 256 字，`load_skill` 默认不折叠。 |
| **精准查证或脚本分析归档** | `context_inspect` 按关键词与 `status`（`visible`/`archived`/`pinned`）检索，自动解码 JSON 工具参数并列出同组多处命中（返回 `rN`、`result` 与 `offset`）；`context_read` 按页读取原文（单次最多 16,000 字，指定 `result` 时头部附带调用参数摘要）；遇到超大 JSON/日志需用 `python3`/`jq` 统计时，用 `context_export` 安全落盘到工作目录内再分析。 |
| **跨多条归档记录找证据** | 派遣只读 `context_recovery` 子 Agent 查询父会话归档，只返回 `rN` 引用和短摘录，把繁杂搜索过程隔绝在父视图之外。 |
| **工作视图接近预算** | **两级自动压缩**：一级零模型调用微压缩（`micro_compact`）先将较早未固定的大回执与旧图片折为轻量预览；仍未压回 75% 低水位再触发二级摘要，喂给摘要模型只读用户目标/纠正与 `rN` 编号，生成带引用的 `[工作摘要]`。 |
| **轻量化快照持久化** | `>= 256 KiB` 的不可变大回执自动按 SHA-256 外置到 `<ID>.blobs/`，主快照 `.state.json` 保持轻量，每轮检查点零重复写盘。 |

## 核心能力一览

- **双协议、鲁棒性与可观测性**：支持 OpenAI Chat Completions 与 Responses API，支持 `reasoning_effort` 与独立 `subagent_reasoning_effort`；单轮命中 `finish_reason=length` 自动软打回拆小粒度而不直接中断长任务；按单轮落盘 `PromptTokens`、`CachedTokens`、`CompletionTokens` 与耗时，并基于真实用量自动校准估算。
- **文件、搜索与多模态工具**：内置 `read_file`、`write_file`、`edit_file`、`list_files`、`glob`、`grep`、`view_image`（自动缩放压图并支持 `MicroCompact` 折叠旧图）与 `bash`（进程组超时取消与 512 KiB 首尾保留）；普通工具默认并行执行，引导同轮合批提速。
- **持久化轻量计划板（`update_plan`）**：默认模式主 Agent 与普通子 Agent 均可使用 `update_plan` 拆解多步骤/并行子任务（支持多条 `in_progress`），状态随 `.state.json` 持久化、跨 `context_edit(base="fresh")` 不丢失，并通过尾部瞬时消息持续回显（不破坏前缀缓存）。
- **按需加载的 Skills 与容错 MCP**：`load_skill` 支持 `SKILL.md` 渐进式披露、附带资源列表与技能根目录绝对路径；多 stdio MCP server **并发启动、按确定顺序注册**、支持 `deferred` 按需加载、MCP 图片块转换、**`hidden_params` 宿主密钥注入**，以及子进程意外崩溃后的**带限频懒重启**。
- **有界嵌套与可续聊多 Agent**：内置 `general`、`explorer`、`coder`、`reviewer`、`context_recovery`、`memory_retriever`；支持有界嵌套（`subagent_max_depth`，默认 `2` 层）、按层独立无死锁并发信号量（`subagent_max_concurrent`，默认 `6`）、`resume_agent_id` 续聊追问（同进程 LRU=64 + `runTag` 防跨重启撞号），以及 `background: true` 后台执行（`job_wait` 支持 `job_ids` 批量等待、最长 30 分钟并附实时进度）。
- **跨会话记忆与独立验收**：偏好规则通过**逐字引文校验**与普通事实隔离存储，支持本地偏好卡 + Mem0 / Official Memory MCP 事实查询；可选启用 `[task] review = "independent"`，由全新只读上下文（同样具备自动压缩能力）在交付前独立核验产物与归档证据。

## 可视化客户端：Releaf-UI（Releaf Studio）

如果你更习惯在浏览器里运行长任务、实时看子 Agent 分工与上下文压缩效果，可以搭配官方独立本机 Web 客户端 **[Releaf-UI（Releaf Studio）](https://github.com/djhwyy/Releaf-UI)** 使用：

- **零前端依赖、纯本机运行**：基于 Node.js 20+ 原生 HTTP 服务，仅监听 `127.0.0.1:7317`，直接读取 `~/.releaf/sessions/` 下的 `.jsonl`、`.state.json` 与 `.blobs/`，启动时可从相邻 `releaf` 源码自动构建 CLI。
- **多 Agent 与上下文可观测**：支持按主 Agent / 单个子 Agent 实例筛选交互轨迹；自动统计 `update_plan`、`delegate_task`、主动整理、两级自动压缩与后续回读链路，支持点击 `rN` 按需还原外置 `.blobs/` 原文查看。
- **能力库与会话管理**：内置 Skills / MCP 能力库面板（调用 CLI `-print-capabilities`）、模型与轮数上限展示（`-print-runtime`），以及会话创建、搜索、重命名、归档与中途停止。

```bash
git clone https://github.com/djhwyy/Releaf-UI.git releaf-ui
cd releaf-ui && npm start
# 浏览器打开 http://127.0.0.1:7317
```

## 作为 Go 库嵌入

`pkg/contextmgr`、`pkg/agent`、`pkg/tool` 与 `pkg/llm` 解耦清晰，可直接作为轻量 Agent Harness 嵌入你自己的 Go 服务：

```go
client := llm.NewOpenAIClient(llm.OpenAIConfig{
    BaseURL: "https://api.openai.com/v1",
    APIKey:  os.Getenv("OPENAI_API_KEY"),
    Model:   "gpt-4o-mini",
})
reg := tool.NewRegistry()
_ = builtin.RegisterAll(reg, "./workspace")
mgr := contextmgr.New()
for _, t := range contextmgr.ToolsInWorkdir(mgr, "./workspace") {
    _ = reg.Register(t)
}
ag := agent.New(client, reg, mgr, agent.Options{Streaming: true})
res, err := ag.Run(ctx, "梳理这个目录的模块结构")
```

## 安全边界说明

- **工作目录隔离**：所有文件、搜索、看图与导出工具（`read_file` / `write_file` / `edit_file` / `list_files` / `glob` / `grep` / `view_image` / `context_export`）均基于 Go `os.OpenRoot` 强制限制在会话工作目录内，阻断 `..` 与符号链接逃逸。
- **`bash` 边界约束**：`bash` 以当前操作系统用户权限在工作目录下执行（非系统沙箱）；主 Agent 与子 Agent 提示词均明确禁止通过 `bash` 扫描 `~`、`/`、`~/.releaf/sessions` 或其他会话工作区及探测本地钥匙串，如需强隔离请在容器或受限环境中运行。
- **凭据保护**：MCP `hidden_params` 由宿主在调用瞬间注入参数并通过原始 Schema 校验，不暴露给模型；但请仍避免让远端工具把凭据回显在输出正文里。

## 文档与协议

- [CLI 使用、常见模型配置与轨迹观测](docs/cli.md)
- [一次工作视图编辑前后对比示例](docs/context-edit-example.md)
- [长任务状态与独立结束验收](docs/task-acceptance.md)
- 开源协议：[MIT License](LICENSE)
