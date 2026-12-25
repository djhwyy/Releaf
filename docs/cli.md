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

| 路径 | 内容 |
|---|---|
| `~/.releaf/config.toml` | 模型、Agent、MCP 和任务验收配置 |
| `~/.releaf/skills/` | 会话共用的 Skills |
| `~/.releaf/workspaces/<ID>/` | 会话文件和交付物 |
| `~/.releaf/sessions/<ID>.state.json` | 用于恢复的原始记录、工作视图及任务状态 |
| `~/.releaf/sessions/<ID>.jsonl` | 用于复盘的事件流，包括工具和子 Agent 事件 |

`-workdir` 指定**父目录**。例如 `./releaf -workdir ./runs -session demo "查看工作目录"` 的实际工具目录是 `./runs/demo/`。恢复时要沿用相同的工作目录父路径、会话存储路径和 ID；快照不会重建被移动或删除的文件。独立工作目录也不是系统沙箱：bash 仍以当前用户的权限运行。

## 后台子任务

主 Agent 可以用 `delegate_task({"type":"explorer","task":"核对实现","background":true})` 开始后台子任务。默认省略 `background` 时仍同步执行。目前只有 `delegate_task` 支持后台模式。`accepted` 回执只表示已受理；父 Agent 可在下一轮继续独立工作。子 Agent 共享会话工作目录，因此有读写依赖的任务仍应分开安排。

每轮显示未处理任务的 ID、状态和距最后一次可观测事件的时间。没有其他工作时可用 `job_wait({"job_id":"…","timeout_seconds":10})` 有界等待；用 `job_result({"job_id":"…"})` 按需取回结果，或 `job_cancel({"job_id":"…"})` 放弃结果并请求取消。未领取或放弃的任务会阻止提交最终答复。取消不保证撤销外部操作，久未返回也不代表失败；没有自动重试。

后台执行限于当前运行，不是常驻服务。会话检查点保存任务状态和已有结果；从记录为运行中的检查点重启，状态为 `interrupted`，不会自动重放。父视图快照在派遣时确定，后台线程不改写原始受理回执。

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
| `-max-turns N` | 每次运行的最大模型轮数，默认 `50`。 |
| `-auto-compact-tokens N` | 自动压缩触发阈值，默认估算 `100000` tokens。`0` 使用内置默认值，负数关闭自动压缩；主动编辑仍可用。 |
| `-stream=false` | 关闭流式模型调用；默认 `true`。布尔值用等号传入。 |
| `-system TEXT` | 自定义系统提示词。未设置时使用配置或默认提示。 |
| `-mcp-config PATH` | 读取兼容旧格式的 MCP JSON（`{"servers":[...]}`）；新配置推荐使用 TOML 的 `[mcp_servers.<名称>]`。 |

若要让独立审查者判断本次任务是否完成，在 TOML 添加 `[task]` 并设置 `review = "independent"`，详见[结束验收](task-acceptance.md)。

## 从旧名称迁移

退出旧版进程。如果数据仍在 `~/.my-harness/` 且新目录不存在，可执行 `mv ~/.my-harness ~/.releaf`。若两处都有数据，先备份并核对同名会话，再分别合并配置、Skills、会话文件和工作目录，不要覆盖。快照格式未变；历史记录中的原始路径保留原样。若配置显式指定过旧绝对路径，应相应更新。

将启动脚本里的 `HARNESS_CONFIG`、`HARNESS_MODEL`、`HARNESS_BASE_URL`、`HARNESS_API_KEY` 改为对应的 `RELEAF_*`。新版不会自动读取旧变量或旧目录；通用 `OPENAI_*` 和配置中显式指定的凭据变量仍可用。源码入口改为 `./cmd/releaf`。
