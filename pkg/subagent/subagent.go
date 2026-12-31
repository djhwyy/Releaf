// Package subagent 实现主 Agent 向子 Agent 下发任务的能力：
// 内置多种带独立系统提示词的子 Agent 类型，子 Agent 默认继承主 Agent 的工具与 skill 范围，
// 并可选择是否继承主 Agent 的上下文。
package subagent

import (
	"context"
	"crypto/rand"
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

// DefaultSubagentMaxTurns 是未显式配置 subagent_max_turns 时的默认子 Agent 轮数上限。
const DefaultSubagentMaxTurns = agent.DefaultMaxTurns

// DefaultSubagentMaxDepth 是未显式配置 subagent_max_depth 时的默认嵌套深度（主 Agent=0，一级=1，二级叶子=2）。
const DefaultSubagentMaxDepth = 2

// DefaultSubagentMaxConcurrent 是未显式配置 subagent_max_concurrent 时的单层并发子 Agent 上限。
const DefaultSubagentMaxConcurrent = 6

const maxResumableSubagents = 64

type depthKey struct{}
type parentAgentKey struct{}

func currentDepth(ctx context.Context) int {
	depth, _ := ctx.Value(depthKey{}).(int)
	return depth
}

func currentParentAgentID(ctx context.Context) string {
	id, _ := ctx.Value(parentAgentKey{}).(string)
	return id
}

func withAgentScope(ctx context.Context, depth int, agentID string) context.Context {
	ctx = context.WithValue(ctx, depthKey{}, depth)
	return context.WithValue(ctx, parentAgentKey{}, agentID)
}

type resumableChild struct {
	id          string
	typeName    string
	ownerID     string
	depth       int
	canDelegate bool
	ctxMgr      *contextmgr.Manager
	busy        bool
	lastUsed    int64
}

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
	// MaxDepth 控制子 Agent 最大嵌套深度（<=0 时使用 DefaultSubagentMaxDepth=2；设为 1 禁止嵌套）。
	MaxDepth int
	// MaxConcurrent 控制单层同时运行的子 Agent 并发上限（<=0 时使用 DefaultSubagentMaxConcurrent=6）。
	MaxConcurrent         int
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
	maxDepth              int
	maxConcurrent         int
	autoCompactTokens     int
	autoCompactKeepRecent int
	streaming             bool
	onEvent               func(agent.Event)
	types                 map[string]Type
	typeOrder             []string
	runTag                string
	seq                   atomic.Int64
	semMu                 sync.Mutex
	sems                  map[int]chan struct{}
	resumeMu              sync.Mutex
	resumable             map[string]*resumableChild
	resumeClock           int64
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
	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultSubagentMaxDepth
	}
	maxConcurrent := opts.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultSubagentMaxConcurrent
	}
	m := &Manager{
		prefs: opts.Preferences, facts: opts.Facts,
		client:                opts.Client,
		tools:                 opts.Registry,
		skillPrompt:           opts.SkillPrompt,
		workdir:               opts.Workdir,
		maxTurns:              opts.MaxTurns,
		maxDepth:              maxDepth,
		maxConcurrent:         maxConcurrent,
		autoCompactTokens:     opts.AutoCompactTokens,
		autoCompactKeepRecent: opts.AutoCompactKeepRecent,
		streaming:             opts.Streaming,
		onEvent:               opts.OnEvent,
		types:                 make(map[string]Type, len(types)),
		runTag:                strings.ToLower(rand.Text()[:6]),
		sems:                  make(map[int]chan struct{}),
		resumable:             make(map[string]*resumableChild),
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
	b.WriteString("简单小任务直接完成，不必为了并行而拆碎；但面对跨多仓库/多模块、多份长文档，或大批量独立调研、核验、独立文件撰写以及按独立文件拆分的批量修复/修订时，默认优先拆成互不重叠的均衡分片同轮并行下发给子 Agent（调研优先用 explorer 且 inherit_context=false；独立文件撰写与批量修复按文件边界拆给 coder（代码改动）或 general（文档/资料修订）），既显著压缩墙上耗时，也避免在高上下文下单线程逐项串行磨改。若分片涉及写不同文件，须先明确各自文件边界与命名/引用约定，再由你统一汇总核对跨文件一致性，绝不让多个子 Agent 并发修改同一文件。但对于存在产物修改与最终状态强依赖的上下游阶段（例如上游修改或修复仍可能改动文件/状态，下游全量测试、独立审查或最终验收依赖稳定产物时），严禁抢跑并行，必须等上游全部收敛且确认不再改动产物后再启动下游阶段，避免下游全量作废返工。")
	fmt.Fprintf(&b, "单层最多同时运行 %d 个子 Agent（超出自动排队），并行拆分时按不超过 %d 个均衡分片即可，既吃满并发又避免过度切碎。若接下来没有其他独立工作可做、只想等待子 Agent 结果，直接省略 background（可在同一轮并行下发多个同步 delegate_task）；仅在准备并行推进主线任务时才使用 background=true，避免用 job_wait 反复空转轮询。", m.maxConcurrent, m.maxConcurrent)
	b.WriteString("普通子 Agent 返回的结果会附带 agent_id；若需向刚处理过同一资料、文件或模块的子 Agent 追问遗漏细节或延续分析，优先传入 resume_agent_id 复用其已有上下文与归档，避免重复拉取或重查相同内容。仅当任务明确要求在全新独立上下文中验证（如独立审查或无先验背景的隔离测试）时，才必须新建子 Agent 而不传 resume_agent_id。")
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
	desc := fmt.Sprintf("把独立子任务下发给子 Agent 执行，并返回子 Agent 的最终结果（附带 agent_id）。子 Agent 默认使用与主 Agent 相同的工具/skill 范围，但拥有独立上下文；可通过 resume_agent_id 续聊你直接派出的已完成子 Agent 追问细节；单层最多同时运行 %d 个子 Agent（超出自动排队）。可用类型：%s。",
		m.maxConcurrent, strings.Join(typeNames, ", "))
	params := tool.ObjectSchema(map[string]any{
		"type": map[string]any{
			"type":        "string",
			"enum":        typeNames,
			"description": "子 Agent 类型：" + strings.Join(typeDesc, "；"),
		},
		"task":            tool.StringProp("要下发的完整任务描述：目标、约束、已有信息、期望输出。子 Agent 只能看到任务文本，以及 inherit_context=true 时继承的上下文。"),
		"inherit_context": tool.BoolProp("是否复制主 Agent 的工作视图、历史原文与版本（默认 false）。context_recovery 只按需查询父记录，必须省略或为 false。"),
		"resume_agent_id": tool.StringProp("可选：向当前运行中你直接派出的已完成子 Agent 追问同一资料或任务的遗漏细节（填上次结果中的 agent_id），优先复用其上下文与归档；不可与 inherit_context=true 同用。仅在需要全新独立上下文做隔离验证时不要传入。"),
		"background":      tool.BoolProp("默认 false（同步等待，可同批并行发多个 delegate_task）。仅当你打算期间继续做其他独立工作时传 true，再按需 job_wait / job_result。"),
		"max_turns":       tool.IntProp("可选：为本次子任务设置更紧的模型轮数上限（不能超过宿主配置的上限）。"),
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
		ResumeAgentID  string `json:"resume_agent_id"`
		Background     bool   `json:"background"`
		MaxTurns       *int   `json:"max_turns"`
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
	resumeID := strings.TrimSpace(args.ResumeAgentID)
	if typeName == TypeMemoryRetriever {
		if resumeID != "" {
			return nil, fmt.Errorf("memory_retriever 不支持通过 resume_agent_id 续聊")
		}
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
	if recovery && resumeID != "" {
		return nil, fmt.Errorf("context_recovery 不支持通过 resume_agent_id 续聊")
	}
	ownerID := currentParentAgentID(ctx)
	var resumeEntry *resumableChild
	childDepth := currentDepth(ctx) + 1
	var canDelegate bool
	var childCtx *contextmgr.Manager
	var childID string
	if resumeID != "" {
		if args.InheritContext {
			return nil, fmt.Errorf("续聊已有子 Agent（resume_agent_id）时不能同时设置 inherit_context=true")
		}
		m.resumeMu.Lock()
		entry := m.resumable[resumeID]
		if entry == nil {
			m.resumeMu.Unlock()
			return nil, fmt.Errorf("未找到可续聊的子 Agent %q（已过期或属于上一运行进程；仅支持续聊当前运行进程中近期由你直接派出的已完成子 Agent）", resumeID)
		}
		if entry.ownerID != ownerID {
			m.resumeMu.Unlock()
			return nil, fmt.Errorf("无权续聊子 Agent %q：只能续聊由当前上下文直接派出的已完成子 Agent", resumeID)
		}
		if entry.typeName != typeName {
			m.resumeMu.Unlock()
			return nil, fmt.Errorf("resume_agent_id %q 的类型为 %s，与传入 type=%s 不一致", resumeID, entry.typeName, typeName)
		}
		if entry.busy {
			m.resumeMu.Unlock()
			return nil, fmt.Errorf("子 Agent %q 正在执行中，不能并发续聊", resumeID)
		}
		resumeEntry = entry
		childDepth = entry.depth
		canDelegate = entry.canDelegate
		childCtx = entry.ctxMgr
		childID = entry.id
		m.resumeMu.Unlock()
	} else {
		if childDepth > m.maxDepth {
			return nil, fmt.Errorf("子 Agent 嵌套深度已达上限（%d 层），请直接完成当前子任务", m.maxDepth)
		}
		canDelegate = !recovery && childDepth < m.maxDepth
		childCtx = contextmgr.New()
		if args.InheritContext {
			if parentMgr == nil {
				return nil, fmt.Errorf("inherit_context=true 但当前工具执行上下文没有可继承的父上下文")
			}
			childCtx = parentMgr.CloneInherited()
		}
		childID = fmt.Sprintf("%s-%s-%d", typeName, m.runTag, m.seq.Add(1))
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
		childTools, err = m.buildChildRegistry(childCtx, canDelegate)
		if err != nil {
			return nil, err
		}
	}

	childMaxTurns := m.maxTurns
	if childMaxTurns <= 0 {
		childMaxTurns = DefaultSubagentMaxTurns
	}
	if args.MaxTurns != nil && *args.MaxTurns > 0 && *args.MaxTurns < childMaxTurns {
		childMaxTurns = *args.MaxTurns
	}
	return func(ctx context.Context) (tool.Result, error) {
		if resumeEntry != nil {
			m.resumeMu.Lock()
			if m.resumable[resumeEntry.id] != resumeEntry {
				m.resumeMu.Unlock()
				return tool.Result{}, fmt.Errorf("子 Agent %q 已过期淘汰，无法续聊", resumeEntry.id)
			}
			if resumeEntry.busy {
				m.resumeMu.Unlock()
				return tool.Result{}, fmt.Errorf("子 Agent %q 正在执行中，不能并发续聊", resumeEntry.id)
			}
			resumeEntry.busy = true
			m.resumeMu.Unlock()
			defer func() {
				m.resumeMu.Lock()
				resumeEntry.busy = false
				m.resumeClock++
				resumeEntry.lastUsed = m.resumeClock
				m.resumeMu.Unlock()
			}()
		}
		release, err := m.acquireSlot(ctx, childDepth)
		if err != nil {
			return tool.Result{}, err
		}
		defer release()
		onEvent := func(ev agent.Event) {
			activity := ""
			switch ev.Type {
			case agent.EventTurnStart:
				activity = fmt.Sprintf("turn %d/%d", ev.Turn, childMaxTurns)
			case agent.EventToolStart:
				activity = fmt.Sprintf("turn %d/%d · %s", ev.Turn, childMaxTurns, ev.ToolName)
			}
			ev.JobID = agent.ReportJobActivity(ctx, activity)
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
			EnablePlan:            !recovery,
			SystemPrompt:          m.systemPrompt(typ, childDepth, canDelegate),
			MaxTurns:              childMaxTurns,
			AutoCompactTokens:     m.autoCompactTokens,
			AutoCompactKeepRecent: m.autoCompactKeepRecent,
			Streaming:             m.streaming,
			OnEvent:               onEvent,
		})

		input := buildTaskInput(typeName, task, args.InheritContext)
		if resumeEntry != nil {
			input = buildFollowupInput(task)
		}
		res, runErr := child.Run(withAgentScope(ctx, childDepth, childID), input)
		if runErr != nil {
			if res != nil {
				content := fmt.Sprintf("[子 Agent 执行失败]\n类型: %s\n继承上下文: %t\n轮数: %d\n错误: %v\n结果:\n%s",
					typeName, args.InheritContext, res.Turns, runErr, strings.TrimSpace(res.FinalText))
				return tool.Result{Content: content, IsError: true}, nil
			}
			return tool.Result{}, fmt.Errorf("子 Agent 执行失败: %w", runErr)
		}
		if !recovery && resumeEntry == nil {
			m.saveResumable(&resumableChild{
				id:          childID,
				typeName:    typeName,
				ownerID:     ownerID,
				depth:       childDepth,
				canDelegate: canDelegate,
				ctxMgr:      childCtx,
			})
		}
		return tool.TextResult(formatChildResult(childID, typeName, args.InheritContext, resumeEntry != nil, res)), nil
	}, nil
}

func (m *Manager) saveResumable(entry *resumableChild) {
	m.resumeMu.Lock()
	defer m.resumeMu.Unlock()
	if m.resumable == nil {
		m.resumable = make(map[string]*resumableChild)
	}
	m.resumeClock++
	entry.lastUsed = m.resumeClock
	if len(m.resumable) >= maxResumableSubagents {
		var oldestID string
		var oldestTime int64
		for id, item := range m.resumable {
			if item.busy {
				continue
			}
			if oldestID == "" || item.lastUsed < oldestTime {
				oldestID = id
				oldestTime = item.lastUsed
			}
		}
		if oldestID != "" {
			delete(m.resumable, oldestID)
		}
	}
	m.resumable[entry.id] = entry
}

func (m *Manager) acquireSlot(ctx context.Context, depth int) (func(), error) {
	m.semMu.Lock()
	sem := m.sems[depth]
	if sem == nil {
		sem = make(chan struct{}, m.maxConcurrent)
		m.sems[depth] = sem
	}
	m.semMu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("等待子 Agent 并发配额时已取消: %w", ctx.Err())
	}
}

func (m *Manager) buildChildRegistry(childCtx *contextmgr.Manager, canDelegate bool) (*tool.Registry, error) {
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
		for _, t := range contextmgr.ToolsInWorkdir(childCtx, m.workdir) {
			name := t.Spec().Name
			if !m.tools.Has(name) {
				continue
			}
			if err := child.Register(t); err != nil {
				return nil, fmt.Errorf("注册子 Agent 上下文工具 %s 失败: %w", name, err)
			}
		}
	}
	if canDelegate {
		if err := m.Register(child); err != nil {
			return nil, fmt.Errorf("注册嵌套 %s 失败: %w", ToolNameDelegateTask, err)
		}
	}
	return child, nil
}

func (m *Manager) systemPrompt(t Type, depth int, canDelegate bool) string {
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
	b.WriteString("- 文件与搜索工具（read_file、write_file、edit_file、list_files、glob、grep、view_image、context_export）仅限工作目录内路径；Skill 正文及 references/ 文档通过 load_skill（或 context_read）读取，不要用 read_file 访问技能绝对路径，也不要用 bash ls/find 探测技能目录。\n")
	b.WriteString("- 除非任务明确指定外部路径，禁止通过 bash 扫描主目录 ~、根目录 /、~/.releaf/sessions 或其他会话工作区，禁止读取/复制工作区外的历史任务产物与会话日志，禁止使用 security 或 git credential 探测系统钥匙串或本地凭据。\n")
	b.WriteString("- 执行 git、ssh 等远端命令时保持非交互（如 GIT_TERMINAL_PROMPT=0、BatchMode=yes）；遇到明确的认证或权限拒绝核实一次即可，不要反复换参数试探。\n")
	if canDelegate {
		fmt.Fprintf(&b, "- 当前为第 %d/%d 层子 Agent，可用 delegate_task 将大批量独立只读检索或分片核验并行下发给下级子 Agent（到达第 %d 层后不可再嵌套，单层最多同时运行 %d 个）；最终结论与文件写入由你统一收口，避免多个下级并发修改同一文件。\n", depth, m.maxDepth, m.maxDepth, m.maxConcurrent)
		if t.Name == TypeReviewer {
			fmt.Fprintf(&b, "- 面对跨多个模块/仓库或大批量独立断言的审查核验时，优先先盘点待核查清单，再按模块/目录或信息源（含本地代码仓与外部资料）拆成不超过 %d 个独立分片、同轮并行下发只读 explorer 子 Agent 回查原始证据（要求返回精确位置与原文摘录），再由你复核关键边界并统一汇总裁决，避免自己单线程串行跑上百轮。\n", m.maxConcurrent)
		}
	} else {
		b.WriteString("- 不要尝试再次下发子 Agent（你不会获得 delegate_task 工具）。\n")
	}
	b.WriteString("- 主 Agent 只会看到你的最终回复，请返回自包含、简洁、可验证的结果。\n")
	b.WriteString("\n## 上下文自我管理\n")
	b.WriteString(contextmgr.Guidance + "\n")
	if canDelegate {
		b.WriteString("\n")
		b.WriteString(m.PromptSection())
		b.WriteString("\n")
	}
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

func buildFollowupInput(task string) string {
	var b strings.Builder
	b.WriteString("[上级 Agent 追问/续派]\n")
	b.WriteString(strings.TrimSpace(task))
	b.WriteString("\n\n请基于你已有的上下文与归档继续核实或补充回答，并直接返回自包含、简洁、可验证的结果。")
	return b.String()
}

func formatChildResult(childID, typeName string, inherit, resumed bool, res *agent.Result) string {
	idLine := ""
	if childID != "" && typeName != TypeContextRecovery {
		idLine = fmt.Sprintf("agent_id: %s（追问细节或延续分析可传 resume_agent_id 复用）\n", childID)
	}
	if res == nil {
		return fmt.Sprintf("[子 Agent 结果]\n%s类型: %s\n继承上下文: %t\n结果: （无结果）", idLine, typeName, inherit)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[子 Agent 结果]\n%s类型: %s\n继承上下文: %t\n", idLine, typeName, inherit)
	if resumed {
		b.WriteString("续聊: true\n")
	}
	fmt.Fprintf(&b, "轮数: %d\n", res.Turns)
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
