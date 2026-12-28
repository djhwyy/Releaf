// Package subagent 实现主 Agent 向子 Agent 下发任务的能力：
// 内置多种带独立系统提示词的子 Agent 类型，子 Agent 默认继承主 Agent 的工具与 skill 范围，
// 并可选择是否继承主 Agent 的上下文。
package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/facts"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/preference"
	"github.com/djhwyy/Releaf/pkg/tool"
)

// ToolNameDelegateTask 是主 Agent 用于下发子任务给子 Agent 的工具名。
const ToolNameDelegateTask = "delegate_task"

// Options 是子 Agent 管理器的配置。
type Options struct {
	Preferences *preference.Store
	Facts       facts.Search
	Client      llm.Client
	Registry    *tool.Registry
	// SkillPrompt 是主 Agent 使用的 skill 目录提示词，会注入到每个子 Agent 的系统提示中，保持 skill 范围一致。
	SkillPrompt string
	Workdir     string
	// MaxTurns、AutoCompactTokens、AutoCompactKeepRecent、Streaming 透传给子 Agent 的运行选项。
	MaxTurns              int
	AutoCompactTokens     int
	AutoCompactKeepRecent int
	Streaming             bool
	// OnEvent 接收子 Agent 的事件（事件会被标记 AgentID 与 AgentType）。
	OnEvent func(agent.Event)
	// Types 自定义子 Agent 类型；为空时使用 DefaultTypes()。
	Types []Type
}

// Manager 负责创建并运行子 Agent，同时把自己注册为 delegate_task 工具。
type Manager struct {
	prefs                 *preference.Store
	facts                 facts.Search
	eventMu               sync.Mutex
	client                llm.Client
	tools                 *tool.Registry
	skillPrompt           string
	workdir               string
	maxTurns              int
	autoCompactTokens     int
	autoCompactKeepRecent int
	streaming             bool
	onEvent               func(agent.Event)
	types                 map[string]Type
	typeOrder             []string
	seq                   atomic.Int64
}

// NewManager 创建子 Agent 管理器。
func NewManager(opts Options) (*Manager, error) {
	if opts.Client == nil {
		return nil, fmt.Errorf("子 Agent 管理器需要 llm.Client")
	}
	if opts.Registry == nil {
		return nil, fmt.Errorf("子 Agent 管理器需要工具注册表")
	}
	types := opts.Types
	if len(types) == 0 {
		types = DefaultTypes()
		if opts.Preferences != nil || opts.Facts != nil {
			types = append(types, memoryType)
		}
	}
	m := &Manager{
		prefs: opts.Preferences, facts: opts.Facts,
		client:                opts.Client,
		tools:                 opts.Registry,
		skillPrompt:           opts.SkillPrompt,
		workdir:               opts.Workdir,
		maxTurns:              opts.MaxTurns,
		autoCompactTokens:     opts.AutoCompactTokens,
		autoCompactKeepRecent: opts.AutoCompactKeepRecent,
		streaming:             opts.Streaming,
		onEvent:               opts.OnEvent,
		types:                 make(map[string]Type, len(types)),
	}
	for _, t := range types {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return nil, fmt.Errorf("子 Agent 类型名称不能为空")
		}
		if _, exists := m.types[name]; exists {
			return nil, fmt.Errorf("子 Agent 类型 %q 重复定义", name)
		}
		if strings.TrimSpace(t.Description) == "" {
			return nil, fmt.Errorf("子 Agent 类型 %q 缺少描述", name)
		}
		if strings.TrimSpace(t.SystemPrompt) == "" {
			return nil, fmt.Errorf("子 Agent 类型 %q 缺少系统提示词", name)
		}
		t.Name = name
		t.Description = strings.TrimSpace(t.Description)
		t.SystemPrompt = strings.TrimSpace(t.SystemPrompt)
		m.types[name] = t
		m.typeOrder = append(m.typeOrder, name)
	}
	return m, nil
}

// TypeNames 返回按注册顺序排列的子 Agent 类型名称。
func (m *Manager) TypeNames() []string {
	if m == nil {
		return nil
	}
	out := make([]string, len(m.typeOrder))
	copy(out, m.typeOrder)
	return out
}

// PromptSection 生成注入主 Agent system prompt 的子 Agent 类型说明。
func (m *Manager) PromptSection() string {
	if m == nil || len(m.typeOrder) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 子 Agent 下发（delegate_task）\n")
	b.WriteString("你可以把适合独立完成的子任务交给子 Agent：调用 delegate_task，通过 type 选择类型，通过 inherit_context 选择是否让子 Agent 继承你调用前的上下文。")
	b.WriteString("普通子 Agent 使用与你相同的工具/skill 范围，但拥有独立上下文，完成后只把最终结果返回给你。\n")
	b.WriteString("可用类型：\n")
	for _, name := range m.typeOrder {
		t := m.types[name]
		fmt.Fprintf(&b, "- %s: %s\n", name, oneLine(t.Description))
	}
	b.WriteString("使用建议：在 task 中写清目标、约束、已有信息与期望输出；inherit_context=true 会复制调用前的工作视图、可检索原文和历史版本（不含未闭合的工具轮），false 则子 Agent 从空上下文开始。")
	if _, ok := m.types[TypeContextRecovery]; ok {
		b.WriteString("\n已知 rN 只需看一小段时直接 context_read；不知道证据在哪、需多次搜索或对照历史时，派遣 context_recovery，给出问题及已知线索。此角色必须省略 inherit_context 或设为 false，只能只读查询父会话。通常保留它返回的短证据即可；需要固定原记录时由你单独调用 context_edit(include)。")
	}
	return b.String()
}

// Register 把 delegate_task 工具注册到主 Agent 的工具注册表。
func (m *Manager) Register(reg *tool.Registry) error {
	if reg == nil {
		return fmt.Errorf("工具注册表不能为空")
	}
	t := tool.NewBackgroundTool(m.delegateSpec(), m.prepareDelegate)
	if err := reg.Register(t); err != nil {
		return fmt.Errorf("注册 %s 失败: %w", ToolNameDelegateTask, err)
	}
	return nil
}

func (m *Manager) delegateSpec() tool.Spec {
	typeNames := make([]string, 0, len(m.typeOrder))
	typeDesc := make([]string, 0, len(m.typeOrder))
	for _, name := range m.typeOrder {
		typeNames = append(typeNames, name)
		typeDesc = append(typeDesc, name+": "+oneLine(m.types[name].Description))
	}
	desc := fmt.Sprintf("把独立子任务下发给子 Agent 执行，并返回子 Agent 的最终结果。子 Agent 默认使用与主 Agent 相同的工具/skill 范围，但拥有独立上下文。可用类型：%s。",
		strings.Join(typeNames, ", "))
	params := tool.ObjectSchema(map[string]any{
		"type": map[string]any{
			"type":        "string",
			"enum":        typeNames,
			"description": "子 Agent 类型：" + strings.Join(typeDesc, "；"),
		},
		"task":            tool.StringProp("要下发的完整任务描述：目标、约束、已有信息、期望输出。子 Agent 只能看到任务文本，以及 inherit_context=true 时继承的上下文。"),
		"inherit_context": tool.BoolProp("是否复制主 Agent 的工作视图、历史原文与版本（默认 false）。context_recovery 只按需查询父记录，必须省略或为 false。"),
		"background":      tool.BoolProp("默认 false，同步返回结果。true 先返回 job_id；可继续独立工作，再 job_wait / job_result，放弃时 job_cancel。受理不代表完成。"),
	}, "type", "task")
	return tool.Spec{
		Name:        ToolNameDelegateTask,
		Description: desc,
		Parameters:  params,
	}
}

func (m *Manager) prepareDelegate(ctx context.Context, raw json.RawMessage) (tool.Work, error) {
	var args struct {
		Type           string `json:"type"`
		Task           string `json:"task"`
		InheritContext bool   `json:"inherit_context"`
		Background     bool   `json:"background"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, fmt.Errorf("参数解析失败: %w", err)
	}
	typeName := strings.TrimSpace(args.Type)
	if typeName == "" {
		return nil, fmt.Errorf("type 不能为空，可用类型: %s", strings.Join(m.typeOrder, ", "))
	}
	typ, ok := m.types[typeName]
	if !ok {
		return nil, fmt.Errorf("未知的子 Agent 类型 %q，可用类型: %s", typeName, strings.Join(m.typeOrder, ", "))
	}
	task := strings.TrimSpace(args.Task)
	if task == "" {
		return nil, fmt.Errorf("task 不能为空")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if typeName == TypeMemoryRetriever {
		if args.InheritContext || (m.prefs == nil && m.facts == nil) {
			return nil, fmt.Errorf("memory_retriever 只读且不继承上下文")
		}
		original := agent.CurrentUserInput(ctx)
		plan, e := m.prefs.Select(original + " " + task)
		if e != nil {
			return nil, e
		}
		return func(ctx context.Context) (tool.Result, error) {
			es, e := m.Retrieve(ctx, original, task, plan.Candidates)
			if e != nil {
				return tool.Result{}, e
			}
			return tool.TextResult(preference.CardFor(nil, es)), nil
		}, nil
	}

	parentMgr := agent.ContextManagerFromContext(ctx)
	recovery := typeName == TypeContextRecovery
	if recovery && (args.InheritContext || parentMgr == nil) {
		return nil, fmt.Errorf("context_recovery 需要当前父会话；inherit_context 必须省略或为 false")
	}
	childCtx := contextmgr.New()
	if args.InheritContext {
		if parentMgr == nil {
			return nil, fmt.Errorf("inherit_context=true 但当前工具执行上下文没有可继承的父上下文")
		}
		childCtx = parentMgr.CloneInherited()
	}
	var childTools *tool.Registry
	if recovery {
		if args.Background {
			parentMgr = parentMgr.CloneInherited()
		}
		childTools = tool.NewRegistry()
		for _, t := range parentMgr.RecoveryTools() {
			if err := childTools.Register(t); err != nil {
				return nil, err
			}
		}
	} else {
		var err error
		childTools, err = m.buildChildRegistry(childCtx)
		if err != nil {
			return nil, err
		}
	}

	childID := fmt.Sprintf("%s-%d", typeName, m.seq.Add(1))
	return func(ctx context.Context) (tool.Result, error) {
		onEvent := func(ev agent.Event) {
			ev.JobID = agent.ReportJobProgress(ctx)
			if m.onEvent == nil {
				return
			}
			ev.AgentID = childID
			ev.AgentType = typeName
			m.eventMu.Lock()
			defer m.eventMu.Unlock()
			m.onEvent(ev)
		}
		child := agent.New(m.client, childTools, childCtx, agent.Options{
			Worker:                true,
			SystemPrompt:          m.systemPrompt(typ),
			MaxTurns:              m.maxTurns,
			AutoCompactTokens:     m.autoCompactTokens,
			AutoCompactKeepRecent: m.autoCompactKeepRecent,
			Streaming:             m.streaming,
			OnEvent:               onEvent,
		})

		res, runErr := child.Run(ctx, buildTaskInput(typeName, task, args.InheritContext))
		if runErr != nil {
			if res != nil {
				content := fmt.Sprintf("[子 Agent 执行失败]\n类型: %s\n继承上下文: %t\n轮数: %d\n错误: %v\n结果:\n%s",
					typeName, args.InheritContext, res.Turns, runErr, strings.TrimSpace(res.FinalText))
				return tool.Result{Content: content, IsError: true}, nil
			}
			return tool.Result{}, fmt.Errorf("子 Agent 执行失败: %w", runErr)
		}
		return tool.TextResult(formatChildResult(typeName, args.InheritContext, res)), nil
	}, nil
}

func (m *Manager) buildChildRegistry(childCtx *contextmgr.Manager) (*tool.Registry, error) {
	contextNames := make(map[string]bool)
	for _, name := range contextmgr.ToolNames() {
		contextNames[name] = true
	}
	parentHasContext := false
	for name := range contextNames {
		if m.tools.Has(name) {
			parentHasContext = true
			break
		}
	}
	child := m.tools.CloneFiltered(func(name string, _ tool.Spec) bool {
		if name == ToolNameDelegateTask {
			return false
		}
		return !contextNames[name]
	})
	if parentHasContext {
		for _, t := range contextmgr.Tools(childCtx) {
			name := t.Spec().Name
			if !m.tools.Has(name) {
				continue
			}
			if err := child.Register(t); err != nil {
				return nil, fmt.Errorf("注册子 Agent 上下文工具 %s 失败: %w", name, err)
			}
		}
	}
	return child, nil
}

func (m *Manager) systemPrompt(t Type) string {
	if t.Name == TypeContextRecovery {
		return t.SystemPrompt
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(t.SystemPrompt))
	b.WriteString("\n\n## 运行环境与边界\n")
	workdir := strings.TrimSpace(m.workdir)
	if workdir == "" {
		workdir = "."
	}
	fmt.Fprintf(&b, "- 工作目录: %s\n", workdir)
	b.WriteString("- 你是主 Agent 下发的子 Agent，初始工具与 skill 范围与主 Agent 相同；如系统提示中包含可用 Skills，请按需调用 load_skill 加载后再使用。\n")
	b.WriteString("- 不要尝试再次下发子 Agent（你不会获得 delegate_task 工具）。\n")
	b.WriteString("- 主 Agent 只会看到你的最终回复，请返回自包含、简洁、可验证的结果。\n")
	b.WriteString("\n## 上下文自我管理\n")
	b.WriteString(contextmgr.Guidance + "\n")
	if skillPrompt := strings.TrimSpace(m.skillPrompt); skillPrompt != "" {
		b.WriteString("\n")
		b.WriteString(skillPrompt)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func buildTaskInput(typeName, task string, inherit bool) string {
	var b strings.Builder
	b.WriteString("[主 Agent 下发的子任务]\n")
	fmt.Fprintf(&b, "子 Agent 类型: %s\n", typeName)
	if inherit {
		b.WriteString("上下文: 已继承主 Agent 调用前的会话上下文\n")
	} else {
		b.WriteString("上下文: 独立空上下文（未继承主 Agent 历史）\n")
	}
	b.WriteString("\n任务:\n")
	b.WriteString(strings.TrimSpace(task))
	b.WriteString("\n\n请独立完成上述任务，并直接返回自包含的最终结果（主 Agent 只会看到你的最终回复）。")
	if inherit {
		b.WriteString("\n请结合已继承的主 Agent 上下文理解背景，但只聚焦本任务，不要重复主 Agent 已完成的无关工作。")
	}
	return b.String()
}

func formatChildResult(typeName string, inherit bool, res *agent.Result) string {
	if res == nil {
		return fmt.Sprintf("[子 Agent 结果]\n类型: %s\n继承上下文: %t\n结果: （无结果）", typeName, inherit)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[子 Agent 结果]\n类型: %s\n继承上下文: %t\n轮数: %d\n", typeName, inherit, res.Turns)
	if res.Usage.TotalTokens > 0 || res.Usage.PromptTokens > 0 || res.Usage.CompletionTokens > 0 {
		fmt.Fprintf(&b, "tokens: prompt=%d completion=%d total=%d\n", res.Usage.PromptTokens, res.Usage.CompletionTokens, res.Usage.TotalTokens)
	}
	b.WriteString("结果:\n")
	final := strings.TrimSpace(res.FinalText)
	if typeName == TypeContextRecovery {
		n := 0
		for pos := range final {
			if n == 2000 {
				final = final[:pos] + "\n[恢复答复已截短；按父记录引用回读细节。]"
				break
			}
			n++
		}
	}
	if final == "" {
		final = "（子 Agent 未返回文本结果）"
	}
	b.WriteString(final)
	return b.String()
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
