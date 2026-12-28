# Releaf

**原文留存，按需翻页。**

Releaf 是一个用 Go 编写的轻量级本地 Agent Harness（仅 3 个直接第三方依赖）。在集成主流 Agent Harness 能力（双协议 LLM、并行工具、Skills、MCP、子 Agent、后台任务、跨会话记忆、独立验收）的基础上，它把**“让模型自己管理工作上下文”**做成了一等公民：原始记录永久不可变归档，模型随时可以编辑下一轮的工作视图，把已证伪的方向或噪声移出视野，需要时仍能按稳定引用 `rN` 精准回读原文。

例如，模型刚查完一份旧配置，你告诉它“以发布版本为准”。它可以记下旧配置为什么失效，将旧正文移出视图，再用新版本继续核查。如果后来需要解释两个版本的差异，旧记录仍在。是否整理、保留哪些证据，由模型按任务判断。

## 为什么选择 Releaf

| 维度 | 常见覆盖式压缩 / 滑动窗口 | Releaf（不可变归档 + 自主视图） |
|---|---|---|
| **整理时机** | 只能等撞到 token 阈值被动触发 | 模型可在换方向、假设被证伪或切换阶段时**主动 `context_edit`**，也保留两级自动压缩兜底 |
| **原文留存** | 被压缩掉的旧消息和报错细节永久丢失 | 全部记录按 `r1..rN` 不可变留存；移出视图或折叠后仍可 `context_read` / `context_recovery` 回读原文 |
| **安全与可逆** | 切错位置容易拆散工具调用与回执，无法撤销 | 工具调用与全部回执成组不可拆；用户原话受保护；支持 `preview` 预演与 `restore="vN"` 随时回退 |
| **KV Cache 友好** | 动态状态混入头部或频繁全量重写前缀 | 系统提示词严格静态，每轮动态观测放独立尾部瞬时消息，单轮 `cached_tokens` 落盘可观测 |

```mermaid
flowchart LR
    Loop["Agent 主循环<br/>Chat/Responses · 并行工具 · 强制 finish"] <--> View["工作视图 active view<br/>引用列表 · Pins · Folded · 版本栈 v1..vN"]
    View --> Archive["不可变归档 records (r1..rN)<br/>工具组原子成对 · 用户原话受保护"]
    Loop --> Tools["内置与扩展能力<br/>glob/grep/文件/bash · Skills · MCP · 跨会话记忆"]
    Archive --> Recovery["只读 context_recovery 子 Agent<br/>隔离搜索过程，只返 rN 与短摘录"]
    View --> Store["会话持久化 & 独立审查<br/>.state.json · .jsonl · independent_review"]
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
| **换方向或清理干扰内容** | `context_edit` 原子编辑下一轮工作视图，支持 `base="fresh"`、`include` 固定、`exclude` 移出、`unpin` 解除固定、`preview` 预览、`restore="vN"` 回退。用户原话始终受保护。 |
| **精准查证一句历史或大回执** | `context_inspect` 按关键词和 `status`（`visible`/`archived`/`pinned`）搜索，直接返回 `rN`、命中的 `result` 序号、字符 `offset` 与上下文片段；`context_read` 按引用分页读取原文。超过 32 KiB 的大回执默认首尾各留 256 字预览，不丢尾部报错。 |
| **跨多条归档记录找证据** | 派遣只读 `context_recovery` 子 Agent 查询父会话归档，只返回 `rN` 引用和短摘录，把繁杂搜索过程隔绝在父视图之外。 |
| **工作视图接近预算** | **两级自动压缩**：一级零模型调用微压缩（`micro_compact`）先将较早未固定的大回执折为首尾预览；仍超阈值再触发二级摘要，喂给摘要模型只读用户目标/纠正与 `rN` 编号，生成带引用的 `[工作摘要]`。 |

## 主流 Harness 能力一览

- **双协议与可观测性**：支持 OpenAI Chat Completions 与 Responses API，流式输出自动带 `stream_options.include_usage`（遇旧网关 400 自动降级），按单轮记录 `PromptTokens`、`CachedTokens`、`CompletionTokens` 与耗时，并基于真实 `PromptTokens` 自动校准本地估算。
- **文件与只读搜索工具**：内置 `read_file`、`write_file`、`edit_file`、`list_files`、`glob`、`grep`、`bash`（支持进程组超时取消与 512 KiB 首尾保留捕获）；同一轮普通工具默认并行执行，`context_edit` 强制独占整轮。
- **按需加载的 Skills 与 MCP**：支持 `SKILL.md` 渐进式披露；支持多 stdio MCP server **并发启动并按确定顺序注册**、`deferred` 按需加载（已加载工具随会话快照恢复），以及 **`hidden_params` 宿主密钥注入**（凭据不进入模型上下文）。
- **多 Agent 与后台子任务**：内置 `general`、`explorer`、`coder`、`reviewer`、`context_recovery`、`memory_retriever`；支持 `background: true` 跨轮后台执行，通过 `job_wait` / `job_result` / `job_cancel` 管理生命周期。
- **跨会话记忆与独立验收**：偏好规则通过**逐字引文校验**与普通事实隔离存储，支持本地偏好卡 + Mem0 / Official Memory MCP 事实查询；可选启用 `[task] review = "independent"`，由全新只读上下文在交付前独立核验产物与归档证据。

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
for _, t := range contextmgr.Tools(mgr) {
    _ = reg.Register(t)
}
ag := agent.New(client, reg, mgr, agent.Options{Streaming: true})
res, err := ag.Run(ctx, "梳理这个目录的模块结构")
```

## 安全边界说明

- **工作目录隔离**：所有文件与只读搜索工具（`read_file` / `write_file` / `edit_file` / `list_files` / `glob` / `grep`）均限制在会话工作目录内，并通过符号链接解析阻断目录外逃逸。
- **`bash` 非系统沙箱**：`bash` 以当前操作系统用户权限在工作目录下执行，如需强隔离请在容器或受限环境中运行。
- **凭据保护**：MCP `hidden_params` 由宿主在调用瞬间注入参数并通过原始 Schema 校验，不暴露给模型；但请仍避免让远端工具把凭据回显在输出正文里。

## 文档与协议

- [CLI 使用、常见模型配置与轨迹观测](docs/cli.md)
- [一次工作视图编辑前后对比示例](docs/context-edit-example.md)
- [长任务状态与独立结束验收](docs/task-acceptance.md)
- 开源协议：[MIT License](LICENSE)
