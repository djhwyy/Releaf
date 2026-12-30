# Releaf CLI 使用指南

```text
releaf [选项] [任务描述]
```

从源码构建：`go build -o ./releaf ./cmd/releaf`。下文用 `./releaf` 表示当前目录的可执行文件；也可以用 `go run ./cmd/releaf` 替代。**选项放在任务描述之前。** `./releaf -h` 显示当前版本的帮助，无需模型凭据。

## 连接模型

可直接复制仓库根目录的 [config.example.toml](../config.example.toml) 作为起点。示例默认只连接模型，另附上下文压缩、Skills、独立验收和 MCP 的可选配置。

Releaf 默认读取 `~/.releaf/config.toml`。首次使用 OpenAI 默认端点时，可以直接使用已设置的 `OPENAI_API_KEY`；默认模型为 `gpt-4o-mini`。使用其他兼容服务时，例如下面的 TOML（将占位值替换为实际配置）：

```toml
model = "<服务提供的模型名>"
model_provider = "local"

[model_providers.local]
base_url = "https://<服务地址>/v1"
wire_api = "responses"          # 或 "chat_completions"，按服务支持选择
api_key_env = "RELEAF_MODEL_KEY"
```

将密钥放入 `RELEAF_MODEL_KEY` 环境变量。这里的变量名由 `api_key_env` 指定，并非 Releaf 的固定名称。配置文件位置按 `-config`、`RELEAF_CONFIG`、默认路径的顺序选择，不自动加载启动目录的 `harness.toml`。运行参数以显式命令行选项优先，其次是 TOML，再是环境变量和内置默认值。

### 常见模型服务配置片段

以下片段可直接复制到 `~/.releaf/config.toml`，按实际模型名和环境变量名替换即可：

<details>
<summary>OpenAI（Responses API）</summary>

```toml
model = "gpt-5.2"
model_provider = "openai"

[model_providers.openai]
base_url = "https://api.openai.com/v1"
wire_api = "responses"
api_key_env = "OPENAI_API_KEY"
```

</details>

<details>
<summary>DeepSeek</summary>

```toml
model = "deepseek-chat"
model_provider = "deepseek"

[model_providers.deepseek]
base_url = "https://api.deepseek.com/v1"
wire_api = "chat_completions"
api_key_env = "DEEPSEEK_API_KEY"
```

</details>

<details>
<summary>OpenRouter</summary>

```toml
model = "anthropic/claude-sonnet-4"
model_provider = "openrouter"

[model_providers.openrouter]
base_url = "https://openrouter.ai/api/v1"
wire_api = "chat_completions"
api_key_env = "OPENROUTER_API_KEY"
```

</details>

<details>
<summary>本地 Ollama / vLLM（无需真实密钥）</summary>

```toml
model = "qwen2.5-coder:32b"
model_provider = "local"

[model_providers.local]
base_url = "http://localhost:11434/v1"  # vLLM 默认 http://localhost:8000/v1
wire_api = "chat_completions"
api_key = "ollama"                      # 本地无鉴权服务填任意非空占位即可
```

</details>

## 请求超时与取消

模型 provider 可设置 `request_timeout_sec`（默认 300 秒），从每次 HTTP 尝试开始计时，覆盖等待响应头、读取完整正文或流式输出。超时、临时网络故障或流意外结束时，按同一个 `max_retries` 预算重新请求本轮输入（默认最多重试 3 次）；每次尝试有完整时限。用户取消及 401/403 不重试。失败尝试的工具调用不会执行；已显示的流式进度是临时内容，重试时可能重复。没有按整个任务耗时自动取消的机制。

若单轮模型输出命中长度截断（`length` / `max_output_tokens` / `max_tokens`），运行时不会执行任何截断工具或交付半成品，而是自动软打回并提示模型缩小单次写入粒度（连续最多软重试 2 次，第 3 次仍截断或命中 `content_filter` 则停止报错）。

每个 MCP 服务的 `startup_timeout_sec` 默认 15 秒，覆盖握手及分页发现工具；`tool_timeout_sec` 默认 120 秒。启动超时跳过该服务；调用超时返回工具错误，不自动重发。在写入队列中取消表示尚未发送；已经发送但未拿到回包时，远端结果未知。写入过程中超时可能留下半条消息，因此关闭该服务连接，其他在途调用也会失败。若某个 MCP 子进程在长会话中途意外退出，下一次发起新调用前会自动触发带限频保护（默认 2 秒间隔）的懒重启与重新握手，不会盲目重放在途调用。以上超时项设为 0 或省略使用默认值。

## 试用跨会话记忆

偏好与普通事实独立启用。只用偏好时配置 `[memory].preferences_file`，填可写目录下的绝对文件路径，无需 npm、MCP 或事实服务。只查事实时仅配置 `[memory.facts]`，不会创建偏好文件或暴露偏好编辑工具。两者均不配置时，新安装不启用跨会话记忆。

事实适配器见 [config.example.toml](../config.example.toml)：`official_mcp` 指定任意已注册的官方协议服务名和实体（默认 `current_user`）；`mem0` 直接按固定 `user_id` 调用自托管 OSS 的 `POST /search`，不要求工具名、MCP 进程或本地事实文件。查询适配器只读，不提供统一写入或迁移。换后端可保持偏好文件路径不变。没有 `[memory]` 表的旧配置，仍从名为 `memory` 的服务和绝对 `MEMORY_FILE_PATH` 推导原来的偏好路径及官方适配器；显式 `[memory]` 完全覆盖这项兼容推导。仅普通 MCP 工具不需事实适配器。

保存或删除规则的引文须来自本次用户输入；“是否长期适用”由模型判断。默认只读全局规则；显式设置 `RELEAF_MEMORY_PROJECT=项目标识` 时才读写匹配的项目偏好。事实源的用户范围由宿主另行配置。

默认使用混合检索。`remember_preference` 记录规则的适用方式：`always` 是大多数任务适用的默认约定；`conditional` 是只在特定任务生效的规则，可附触发词和同义短语。标签只用于检索，投给主模型的是用户原话。旧记录没有分类时按条件规则检索，不改写数据。每个新请求先限于当前项目和全局范围，再用短语、词和中文相邻字对匹配；不是向量搜索。相同得分优先最近更新。默认项先分配约 220 tokens；加上匹配结果，总预算约 500 tokens。超出预算的规则仍可查询。

候选超过三条、前两条得分接近，或请求提及过去的约定但没有强匹配时，运行时会把原始请求交给只读 `memory_retriever`。它不继承父历史、文件工具或 Skills，只暴露已启用的查询来源，每次最多 1000 轮，最终最多选三条有出处的原文。普通事实不变成指令。查不到可以返回空；子任务出错则退回直接候选。主 Agent 也能显式派遣此角色。JSONL 中看 `memory_selection.action`（`direct`、`retriever`、`direct_fallback`）与带 `memory_retriever` 标记的子任务事件。

可设 `RELEAF_MEMORY_MODE=direct` 关闭自动派遣，仅用本地匹配，或 `recent` 恢复单纯按新近顺序装卡；这两种模式不禁止模型主动查询。默认 `hybrid`。卡片不进入会话快照；更新或忘记后在本任务内重新本地匹配，不重复自动派遣。忘记不会重写历史工作消息或日志。

例如会话 A 说“请记住，今后写周报时标题带项目名”；新会话 B 只说“给 Releaf 写一份本周工作总结”，无需再提记忆。当前明确的标题要求优先，仅本次的例外不应更改长期规则。

## 由宿主提供 MCP 参数

在对应 MCP 服务下，按服务端公布的**原始工具名**配置顶层字段到环境变量名的映射。例如已配置 `tickets` 服务，且它提供 `get_ticket`：

```toml
[mcp_servers.tickets.tools.get_ticket.hidden_params]
token = "TICKETS_API_TOKEN"
```

从启动 Releaf 的环境导出 `TICKETS_API_TOKEN`。模型看到的工具定义移除了 `token`，只需提交 `{"ticket_id":"T123"}`。每次执行时 Releaf 读取环境变量，补全副本并按原始 JSON Schema 校验。模型显式传入隐藏字段会被拒绝。缺少必填隐藏字段的环境值会报配置错误；可选字段的环境值未设置或为空则保持省略。未映射的字段不会从环境变量补齐。

映射要求工具采用带 `properties` 的对象 schema，隐藏字段是直接声明单一 `type` 的顶层属性。字符串原样传入，其他类型的环境值按 JSON 解析；不支持需要重写顶层组合条件的 schema 或外部引用。会话中的调用参数仍是模型原始输出。**工具回执（包括服务端错误消息）保持原样，如果服务回显凭据，回显也可能进入模型上下文和日志。**

## 输入任务与恢复会话

```bash
./releaf "列出本次会话工作目录里的文件"              # 一次性任务
./releaf -session release-notes                     # 在终端进入命名交互会话
./releaf -session release-notes "继续上次的整理"     # 恢复上下文和文件
printf '%s\n' '把这段文字改成一句话：我们计划在下周进行发布。' | ./releaf
```

未提供任务描述时，终端进入交互模式；有管道输入时，读取标准输入直到 EOF。交互模式中输入 `exit`、`quit` 或按 Ctrl+D 退出。启动信息会显示 session ID 和实际工作目录，用打印的 ID 也能恢复随机创建的会话。

默认用户目录的布局：

主会话在首次请求模型前、每个完整工具批次结束后保存恢复快照，无需启用 review 或创建后台任务。若进程在工具批次中途被强制终止，只能恢复到上一个已保存的检查点；重试前应核实该批次是否已产生外部副作用。

| 路径 | 内容 |
|---|---|
| `~/.releaf/config.toml` | 模型、Agent、MCP 和任务验收配置 |
| `~/.releaf/skills/` | 会话共用的 Skills |
| `~/.releaf/workspaces/<ID>/` | 会话文件和交付物 |
| `~/.releaf/sessions/<ID>.state.json` | 用于恢复的原始记录、工作视图、冻结展示预算、任务计划、已加载的 deferred 工具及验收状态 |
| `~/.releaf/sessions/<ID>.blobs/` | `>= 256 KiB` 不可变超大消息正文的 SHA-256 外置存储目录（按需创建，避免快照膨胀） |
| `~/.releaf/sessions/<ID>.jsonl` | 用于复盘的事件流，包括工具和子 Agent 事件 |

## 查看上下文变更与缓存命中轨迹

主会话与子 Agent 的所有运行事件都会以 JSONL 写入 `~/.releaf/sessions/<ID>.jsonl`。可直接用 `jq` 复盘自主上下文编辑的效果和 Prompt Cache 命中率：

```bash
# 查看所有主动编辑与两级自动压缩（edit / micro_compact / auto_compact）
jq -c 'select(.type == "context_changed") | {turn, action, view_version, tokens_before, tokens_after}' \
  ~/.releaf/sessions/<ID>.jsonl

# 查看每一轮的真实 prompt_tokens、cached_tokens 与单轮耗时
jq -c 'select(.usage != null and .type != "done") | {turn, type, duration_ms, prompt: .usage.prompt_tokens, cached: (.usage.cached_tokens // 0), completion: .usage.completion_tokens}' \
  ~/.releaf/sessions/<ID>.jsonl
```

`-workdir` 指定**父目录**。例如 `./releaf -workdir ./runs -session demo "查看工作目录"` 的实际工具目录是 `./runs/demo/`。恢复时要沿用相同的工作目录父路径、会话存储路径和 ID；快照不会重建被移动或删除的文件。独立工作目录也不是系统沙箱：bash 仍以当前用户的权限运行。

同一 `-session-dir` 下，一个 session 同时只能由一个 Releaf 进程使用。交互会话等待输入时也持锁；第二个进程会立即提示“会话正在使用中”。使用不同 ID 可并行工作。正常退出或进程被强制终止后，操作系统会释放锁；保留在会话目录的 `<ID>.lock` 文件不是占用标记，无需手动删除。

## 后台子任务

主 Agent 可以用 `delegate_task({"type":"explorer","task":"核对实现","background":true})` 开始后台子任务。默认省略 `background` 时仍同步执行。目前只有 `delegate_task` 支持后台模式。`accepted` 回执只表示已受理；父 Agent 可在下一轮继续独立工作。子 Agent 共享会话工作目录，因此有读写依赖的任务仍应分开安排。

每轮显示未处理任务的 ID、状态、最近进度与距最后一次可观测事件的时间。没有其他工作时可用 `job_wait({"job_ids":["…"],"timeout_seconds":120})` 有界等待单个或多个任务（任一完成即返回，默认 `120` 秒，最长 `1800` 秒 / 30 分钟）；用 `job_result({"job_id":"…"})` 按需取回结果，或 `job_cancel({"job_id":"…"})` 放弃结果并请求取消。未领取或放弃的任务会阻止提交最终答复。取消不保证撤销外部操作，久未返回也不代表失败；没有自动重试。

后台执行限于当前运行，不是常驻服务。会话检查点保存任务状态和已有结果；从记录为运行中的检查点重启，状态为 `interrupted`，不会自动重放。父视图快照在派遣时确定，后台线程不改写原始受理回执。

## 子 Agent 嵌套、并发与续聊

在 `[agent]` 中可细粒度控制子 Agent 行为（均支持省略使用内置默认值）：

- `subagent_max_turns`：单个子 Agent 的最大轮数上限，默认取 `min(max_turns, 1000)`；调用 `delegate_task` 时也可传更紧的 `max_turns`。
- `subagent_max_depth`：最大嵌套深度，默认 `2`（主 Agent 为第 0 层，一级子 Agent 为第 1 层可再派叶子，二级叶子不再拥有 `delegate_task`）。设为 `1` 可切回扁平模式；`context_recovery` 与 `memory_retriever` 永不允许嵌套。
- `subagent_max_concurrent`：单层同时运行的子 Agent 并发上限，默认 `6`（按层独立信号量防死锁，超出自动排队并响应取消）。
- `subagent_reasoning_effort`：可选为子 Agent 单独指定较低思考强度（如 `"medium"`），兼顾主 Agent 规划质量与子 Agent 并行速度。
- **续聊追问（`resume_agent_id`）**：普通子 Agent 结果会返回带运行前缀的 `agent_id`（如 `explorer-k4m9x2-1`），同一次运行内直接父级可通过 `resume_agent_id` 追问细节、复用其上下文与 KV Cache（进程内 LRU 保留最近 64 个，跨进程重启自动隔离不撞号；要求独立新上下文的复测审计与试读不应复用）。

## 参数速查

下表是未设置 TOML 或环境变量时的内置行为。

| 选项 | 用途与默认值 |
|---|---|
| `-h` | 打印帮助并退出。 |
| `-config PATH` | 指定 TOML，默认 `~/.releaf/config.toml`。 |
| `-base-url URL` | 模型接口地址，默认 `https://api.openai.com/v1`。环境变量 `RELEAF_BASE_URL` 或 `OPENAI_BASE_URL`。 |
| `-model NAME` | 模型名，默认 `gpt-4o-mini`。环境变量 `RELEAF_MODEL` 或 `OPENAI_MODEL`。 |
| `-api-key KEY` | 显式指定密钥。通常使用 `RELEAF_API_KEY`、`OPENAI_API_KEY` 或 provider 的 `api_key_env`，避免把密钥写入命令历史。 |
| `-session ID` | 新建或恢复命名会话。省略时使用 `[agent].session`；两处均未设置则随机生成。 |
| `-workdir DIR` | 会话工作目录的父目录，默认 `~/.releaf/workspaces`。 |
| `-session-dir DIR` | 快照和事件日志目录，默认 `~/.releaf/sessions`。 |
| `-skills-dir DIR` | Skills 根目录，默认 `~/.releaf/skills`。 |
| `-max-turns N` | 主 Agent 和普通子 Agent 每次运行各自的最大轮数，默认 `1000`；显式参数覆盖 `[agent].max_turns`。 |
| `-print-model` | 输出当前配置解析出的模型名并退出，不运行任务。 |
| `-print-runtime` | 以 JSON 输出当前配置生效的模型名和轮数上限，不运行任务。 |
| `-print-capabilities` | 以 JSON 输出已发现的 Skills 与已配置的 MCP 清单，不启动任务或 MCP 服务。 |
| `-auto-compact-tokens N` | 自动压缩触发阈值，默认估算 `100000` tokens。`0` 使用内置默认值，负数关闭自动压缩；主动编辑仍可用。 |
| `-stream=false` | 关闭流式模型调用；默认 `true`。布尔值用等号传入。 |
| `-system TEXT` | 自定义系统提示词。未设置时使用配置或默认提示。 |
| `-mcp-config PATH` | 读取兼容旧格式的 MCP JSON（`{"servers":[...]}`）；新配置推荐使用 TOML 的 `[mcp_servers.<名称>]`。 |

若要让独立审查者判断本次任务是否完成，在 TOML 添加 `[task]` 并设置 `review = "independent"`，详见[结束验收](task-acceptance.md)。

## 从旧名称迁移

退出旧版进程。如果数据仍在 `~/.my-harness/` 且新目录不存在，可执行 `mv ~/.my-harness ~/.releaf`。若两处都有数据，先备份并核对同名会话，再分别合并配置、Skills、会话文件和工作目录，不要覆盖。快照格式未变；历史记录中的原始路径保留原样。若配置显式指定过旧绝对路径，应相应更新。

将启动脚本里的 `HARNESS_CONFIG`、`HARNESS_MODEL`、`HARNESS_BASE_URL`、`HARNESS_API_KEY` 改为对应的 `RELEAF_*`。新版不会自动读取旧变量或旧目录；通用 `OPENAI_*` 和配置中显式指定的凭据变量仍可用。源码入口改为 `./cmd/releaf`。
