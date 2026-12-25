# Releaf

**原文留存，按需翻页。**

Releaf 是一个用 Go 编写的本地 Agent harness。它让模型自己决定下一轮需要看什么：保留用户目标和关键证据，把已经走错的方向移出工作视图，之后仍能按引用找回原文。模型可以在任务中途主动整理，不必等到上下文达到自动压缩阈值。

例如，模型刚查完一份旧配置，你告诉它“以发布版本为准”。它可以记下旧配置为什么失效，将旧正文移出视图，再用新版本继续核查。如果后来需要解释两个版本的差异，旧记录仍在。是否整理、保留哪些证据，由模型按任务判断。

## 快速开始

需要 Go 1.24 或更高版本，以及可用的模型服务。从项目根目录构建：

```bash
go build -o ./releaf ./cmd/releaf
./releaf -h
```

首次使用可从 [config.example.toml](config.example.toml) 开始。在环境中设置 `OPENAI_API_KEY` 后，运行 `./releaf -config ./config.example.toml "你好"` 即可试用，无需改动已有配置。要设为默认配置：

```bash
mkdir -p ~/.releaf
cp -n config.example.toml ~/.releaf/config.toml  # 不覆盖已有文件
```

Releaf 的配置、Skills 和会话默认保存在 `~/.releaf/`。接入其他模型服务见 [CLI 指南：连接模型](docs/cli.md#连接模型)；旧安装见[迁移说明](docs/cli.md#从旧名称迁移)。

```bash
./releaf -session notes "在工作目录创建 notes.md，写下三个待讨论的问题。"
./releaf -session notes "继续，把第二个问题展开。"
```

两次调用共用 `~/.releaf/workspaces/notes/`，第二次还会恢复上次整理后的工作视图。省略 `-session` 且未在配置中指定会话时，每次启动都会创建一个随机 ID 和独立工作目录。直接运行 `./releaf` 可在终端进入交互模式。

## 上下文如何工作

| 模型要做什么 | Releaf 提供的能力 |
|---|---|
| 换方向，或移走干扰下一步判断的内容 | `context_edit` 编辑工作视图，可附摘要、固定关键记录，或恢复到之前的视图。用户原话始终保留。 |
| 核对一句话或一条工具回执 | `context_inspect` 搜索并取得稳定引用（如 `r12`），`context_read` 按引用分页读取原文。 |
| 跨多条历史记录找证据 | 将问题交给 `context_recovery` 子 Agent。它只读查询父会话，返回引用和短摘录；搜索过程留在子 Agent 的上下文里。 |
| 工作视图接近预算 | 自动压缩较早的记录，保留用户原话、固定记录和最近消息；被移出的内容仍可查证。 |

Releaf 还提供本地文件工具、bash、按需加载的 Skills、MCP 工具、子 Agent 派遣和可选的独立结束验收。同一轮的普通工具调用默认并行；`context_edit` 必须是该轮唯一的调用，混发时整批不执行。

子 Agent 也支持[跨轮后台执行](docs/cli.md#后台子任务)：派遣时设置 `background: true` 即可先取得任务 ID，让主 Agent 继续独立工作，之后再取回结果。普通工具与未指定该参数的派遣保持原有行为。

继续阅读：[CLI 使用与参数](docs/cli.md) · [工作视图编辑示例](docs/context-edit-example.md) · [任务状态与结束验收](docs/task-acceptance.md)
