package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/skill"
	"github.com/djhwyy/Releaf/pkg/tool"
)

type fakeClient struct {
	mu      sync.Mutex
	calls   []*llm.ChatRequest
	respond func(req *llm.ChatRequest) (*llm.ChatResponse, error)
}

func (f *fakeClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	if f.respond != nil {
		return f.respond(req)
	}
	return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "default"}}, nil
}

func (f *fakeClient) StreamChat(ctx context.Context, req *llm.ChatRequest, onDelta func(llm.StreamDelta)) (*llm.ChatResponse, error) {
	resp, err := f.Chat(ctx, req)
	if err == nil && onDelta != nil && resp != nil && resp.Message.Content != "" {
		onDelta(llm.StreamDelta{Content: resp.Message.Content})
	}
	return resp, err
}

func (f *fakeClient) Model() string { return "fake-model" }

func (f *fakeClient) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeClient) lastCall() *llm.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	return f.calls[len(f.calls)-1]
}

func textResponse(text string) *llm.ChatResponse {
	return &llm.ChatResponse{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: text},
		FinishReason: "stop",
	}
}

func writeSkill(t *testing.T) *skill.Set {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "demo", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: demo\ndescription: 演示技能\n---\n# Demo\n按 demo 技能执行。\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	set, err := skill.Discover(root)
	if err != nil {
		t.Fatalf("skill.Discover: %v", err)
	}
	return set
}

// newTestEnv 构造与 CLI 类似的父 Agent 工具环境（自定义工具、skill 工具、上下文工具）。
func newTestEnv(t *testing.T, client *fakeClient, onEvent func(agent.Event)) (*Manager, *tool.Registry, *contextmgr.Manager, *skill.Set) {
	t.Helper()
	skillSet := writeSkill(t)
	reg := tool.NewRegistry()
	custom := tool.NewFuncTool(tool.Spec{
		Name:        "custom_echo",
		Description: "回显参数",
		Parameters:  tool.ObjectSchema(map[string]any{"text": tool.StringProp("text")}, "text"),
	}, func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
		return tool.TextResult("custom-ok"), nil
	})
	if err := reg.Register(custom); err != nil {
		t.Fatal(err)
	}
	if err := skill.RegisterTools(reg, skillSet); err != nil {
		t.Fatal(err)
	}
	parentCtx := contextmgr.New()
	for _, tl := range contextmgr.Tools(parentCtx) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := NewManager(Options{
		Client:      client,
		Registry:    reg,
		SkillPrompt: skillSet.PromptSection(),
		Workdir:     "/tmp/work",
		OnEvent:     onEvent,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Register(reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return mgr, reg, parentCtx, skillSet
}

func toolNames(req *llm.ChatRequest) []string {
	names := make([]string, 0, len(req.Tools))
	for _, s := range req.Tools {
		names = append(names, s.Name)
	}
	return names
}

func containsName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func systemPrompt(req *llm.ChatRequest) string {
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			return m.Content
		}
	}
	return ""
}

func userMessages(req *llm.ChatRequest) []string {
	var out []string
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser {
			out = append(out, m.Content)
		}
	}
	return out
}

func TestDefaultTypesAndPromptSection(t *testing.T) {
	types := DefaultTypes()
	if len(types) < 3 {
		t.Fatalf("默认类型太少: %d", len(types))
	}
	seenNames := map[string]bool{}
	seenPrompts := map[string]bool{}
	for _, tp := range types {
		if seenNames[tp.Name] {
			t.Fatalf("类型名重复: %s", tp.Name)
		}
		seenNames[tp.Name] = true
		if strings.TrimSpace(tp.Description) == "" || strings.TrimSpace(tp.SystemPrompt) == "" {
			t.Fatalf("类型缺少描述或提示词: %+v", tp)
		}
		if seenPrompts[tp.SystemPrompt] {
			t.Fatalf("类型 %s 的系统提示词与其他类型重复", tp.Name)
		}
		seenPrompts[tp.SystemPrompt] = true
	}
	for _, want := range []string{TypeGeneral, TypeExplorer, TypeCoder, TypeReviewer} {
		if !seenNames[want] {
			t.Fatalf("缺少默认类型 %s", want)
		}
	}

	client := &fakeClient{}
	mgr, reg, _, _ := newTestEnv(t, client, nil)
	section := mgr.PromptSection()
	for _, want := range []string{"delegate_task", "inherit_context", TypeGeneral, TypeExplorer, TypeCoder, TypeReviewer} {
		if !strings.Contains(section, want) {
			t.Fatalf("PromptSection 缺少 %q:\n%s", want, section)
		}
	}

	var spec *llm.ToolSpec
	for _, s := range reg.Specs() {
		if s.Name == ToolNameDelegateTask {
			cp := s
			spec = &cp
		}
	}
	if spec == nil {
		t.Fatal("未注册 delegate_task 工具")
	}
	var params map[string]any
	if err := json.Unmarshal(spec.Parameters, &params); err != nil {
		t.Fatalf("delegate_task schema 不是合法 JSON: %v", err)
	}
	props := params["properties"].(map[string]any)
	typeProp := props["type"].(map[string]any)
	enum := typeProp["enum"].([]any)
	if len(enum) != len(types) {
		t.Fatalf("type enum = %v", enum)
	}
	required := params["required"].([]any)
	if len(required) != 2 || required[0] != "type" || required[1] != "task" {
		t.Fatalf("required = %v", required)
	}
}

func TestDelegateTaskDirectAndToolScope(t *testing.T) {
	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		return textResponse("child result"), nil
	}}
	mgr, reg, parentCtx, _ := newTestEnv(t, client, nil)
	ctx := agent.WithContextManager(context.Background(), parentCtx)

	res := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"调研 X"}`))
	if res.IsError {
		t.Fatalf("delegate_task failed: %s", res.Content)
	}
	for _, want := range []string{"[子 Agent 结果]", "类型: explorer", "继承上下文: false", "轮数: 1", "child result"} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("结果缺少 %q:\n%s", want, res.Content)
		}
	}
	if client.callCount() != 1 {
		t.Fatalf("期望 1 次子 Agent 模型调用，实际 %d", client.callCount())
	}
	req := client.lastCall()
	sys := systemPrompt(req)
	if !strings.Contains(sys, "探索/调研型子 Agent") {
		t.Fatalf("子 Agent 系统提示词未使用 explorer 类型:\n%s", sys)
	}
	if !strings.Contains(sys, "## 可用 Skills") || !strings.Contains(sys, "demo") {
		t.Fatalf("子 Agent 系统提示词缺少 skill 目录:\n%s", sys)
	}
	if !strings.Contains(sys, "/tmp/work") {
		t.Fatalf("子 Agent 系统提示词缺少工作目录:\n%s", sys)
	}
	users := userMessages(req)
	if len(users) < 2 || !strings.Contains(users[len(users)-2], "[主 Agent 下发的子任务]") || !strings.Contains(users[len(users)-2], "调研 X") {
		t.Fatalf("子 Agent 任务输入不符: %v", users)
	}
	if !strings.Contains(users[len(users)-2], "独立空上下文") {
		t.Fatalf("inherit_context=false 未体现独立上下文: %v", users[len(users)-2])
	}

	// 工具范围：与主 Agent 相同（去掉 delegate_task），并绑定子 Agent 自己的上下文工具
	names := toolNames(req)
	parentNames := make([]string, 0)
	for _, s := range reg.Specs() {
		if s.Name == ToolNameDelegateTask {
			continue
		}
		parentNames = append(parentNames, s.Name)
	}
	for _, want := range []string{"custom_echo", "list_skills", "load_skill", "context_edit", "context_inspect", "context_read", "update_plan", ToolNameDelegateTask} {
		if !containsName(names, want) {
			t.Fatalf("子 Agent 缺少工具 %q: %v", want, names)
		}
	}
	if len(names) != len(parentNames)+2 {
		t.Fatalf("默认 MaxDepth=2 时，一级子 Agent 工具数量 %d 应为父 Agent(除 delegate_task) %d + update_plan + delegate_task: child=%v parent=%v", len(names), len(parentNames), names, parentNames)
	}
	// 父上下文没有被写入任务或子 Agent 消息
	if len(parentCtx.Messages()) != 0 {
		t.Fatalf("父上下文不应被子 Agent 修改: %+v", parentCtx.Messages())
	}
	_ = mgr
}

func TestDelegateTaskTypePrompts(t *testing.T) {
	for _, tp := range DefaultTypes() {
		t.Run(tp.Name, func(t *testing.T) {
			client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
				return textResponse("ok"), nil
			}}
			_, reg, parentCtx, _ := newTestEnv(t, client, nil)
			ctx := agent.WithContextManager(context.Background(), parentCtx)
			res := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":%q,"task":"do it"}`, tp.Name)))
			if res.IsError {
				t.Fatalf("delegate failed: %s", res.Content)
			}
			if got := systemPrompt(client.lastCall()); !strings.Contains(got, tp.SystemPrompt) {
				t.Fatalf("系统提示词未包含类型 %s 的专属提示词:\n%s", tp.Name, got)
			}
		})
	}
}

func TestDelegateTaskValidation(t *testing.T) {
	client := &fakeClient{}
	_, reg, parentCtx, _ := newTestEnv(t, client, nil)
	ctx := agent.WithContextManager(context.Background(), parentCtx)

	cases := []struct {
		name string
		args string
		want string
	}{
		{"缺少 type", `{"task":"x"}`, "type 不能为空"},
		{"未知 type", `{"type":"nope","task":"x"}`, "未知的子 Agent 类型"},
		{"缺少 task", `{"type":"general"}`, "task 不能为空"},
		{"非法 JSON", `{"type":"general"`, "参数不是合法的 JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(tc.args))
			if !res.IsError || !strings.Contains(res.Content, tc.want) {
				t.Fatalf("expected error containing %q, got %+v", tc.want, res)
			}
		})
	}

	// 没有父上下文时禁止 inherit_context=true
	noParentCtx := context.Background()
	res := reg.Execute(noParentCtx, ToolNameDelegateTask, json.RawMessage(`{"type":"general","task":"x","inherit_context":true}`))
	if !res.IsError || !strings.Contains(res.Content, "没有可继承的父上下文") {
		t.Fatalf("expected inherit error, got %+v", res)
	}
}

func TestDelegateInheritContextAndIsolation(t *testing.T) {
	client := &fakeClient{}
	var events []agent.Event
	var childCalls int
	client.respond = func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := systemPrompt(req)
		if !strings.Contains(sys, "编码实现型子 Agent") {
			return textResponse(fmt.Sprintf("unexpected system prompt: %s", sys)), nil
		}
		childCalls++
		if childCalls == 1 {
			return &llm.ChatResponse{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID:   "child_pivot_1",
						Type: "function",
						Function: llm.FunctionCall{
							Name:      "context_edit",
							Arguments: `{"base":"fresh","summary":"子 Agent 实验摘要"}`,
						},
					}},
				},
				FinishReason: "tool_calls",
			}, nil
		}
		// 第二次请求应看到子 Agent 自己 pivot 后的锚点，而不是父 Agent 的归档
		if !strings.Contains(llmMessagesText(req.Messages), "子 Agent 实验摘要") {
			t.Errorf("子 Agent 第二次请求未包含自己的 pivot 锚点")
		}
		return textResponse("child marker result"), nil
	}

	mgr, reg, _, _ := newTestEnv(t, client, func(ev agent.Event) { events = append(events, ev) })
	_ = mgr
	parentCtx := contextmgr.New()
	parentCtx.AppendUser("主任务：重构模块")
	parentCtx.Append(&llm.Message{Role: llm.RoleAssistant, Content: "已确认模块位置"})
	parentCtx.Append(&llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{
			ID:       "call_old",
			Type:     "function",
			Function: llm.FunctionCall{Name: "custom_echo", Arguments: `{"text":"a"}`},
		}},
	})
	if err := parentCtx.AppendToolResult("call_old", "custom_echo", "custom-ok"); err != nil {
		t.Fatal(err)
	}
	// 模拟父 Agent 当前正在执行的工具轮次（包含同一轮较早的工具结果），继承时应被排除
	parentCtx.Append(&llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{
			{ID: "call_other", Type: "function", Function: llm.FunctionCall{Name: "custom_echo", Arguments: `{"text":"b"}`}},
			{ID: "call_now", Type: "function", Function: llm.FunctionCall{Name: ToolNameDelegateTask, Arguments: `{}`}},
		},
	})
	if err := parentCtx.AppendToolResult("call_other", "custom_echo", "partial-current-turn"); err != nil {
		t.Fatal(err)
	}
	parentBefore := len(parentCtx.Messages())

	ctx := agent.WithContextManager(context.Background(), parentCtx)
	res := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"coder","task":"实现功能 Y","inherit_context":true}`))
	if res.IsError {
		t.Fatalf("delegate failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, "继承上下文: true") || !strings.Contains(res.Content, "child marker result") {
		t.Fatalf("unexpected result:\n%s", res.Content)
	}
	if childCalls != 2 {
		t.Fatalf("childCalls = %d, want 2", childCalls)
	}

	// 检查继承给子 Agent 的第一次请求
	client.mu.Lock()
	firstChildReq := client.calls[0]
	client.mu.Unlock()
	inheritedText := llmMessagesText(firstChildReq.Messages)
	for _, want := range []string{"主任务：重构模块", "已确认模块位置", "custom-ok", "[主 Agent 下发的子任务]", "实现功能 Y", "已继承主 Agent 调用前的会话上下文"} {
		if !strings.Contains(inheritedText, want) {
			t.Fatalf("继承消息缺少 %q:\n%s", want, inheritedText)
		}
	}
	for _, forbidden := range []string{"partial-current-turn", "call_other", "call_now"} {
		if strings.Contains(inheritedText, forbidden) {
			t.Fatalf("继承消息不应包含当前未完成轮次内容 %q:\n%s", forbidden, inheritedText)
		}
	}

	// 父上下文不受子 Agent 的 pivot/消息操作影响
	if len(parentCtx.Messages()) != parentBefore {
		t.Fatalf("父上下文消息数量被子 Agent 改变: %d -> %d", parentBefore, len(parentCtx.Messages()))
	}
	if strings.Contains(managerMessagesText(parentCtx.Messages()), "子 Agent 实验摘要") {
		t.Fatalf("父上下文被写入子 Agent 的 pivot 摘要")
	}

	// 子 Agent 事件带 AgentID/AgentType
	foundTagged := false
	for _, ev := range events {
		if ev.AgentID != "" && ev.AgentType == TypeCoder {
			foundTagged = true
			break
		}
	}
	if !foundTagged {
		t.Fatalf("未收到带 AgentID/AgentType 的子 Agent 事件: %+v", events)
	}
}

func managerMessagesText(msgs []*llm.Message) string {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if m != nil {
			out = append(out, *m)
		}
	}
	return llmMessagesText(out)
}

func llmMessagesText(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(string(m.Role))
		b.WriteString(":")
		b.WriteString(m.Content)
		b.WriteString("|")
		b.WriteString(m.ToolCallID)
		b.WriteString("|")
		for _, tc := range m.ToolCalls {
			b.WriteString(tc.ID)
			b.WriteString(":")
			b.WriteString(tc.Function.Name)
			b.WriteString(":")
			b.WriteString(tc.Function.Arguments)
			b.WriteString("|")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestDelegateFromParentAgentLoop(t *testing.T) {
	client := &fakeClient{}
	client.respond = func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := systemPrompt(req)
		if strings.Contains(sys, "探索/调研型子 Agent") {
			return textResponse("子 Agent 结论"), nil
		}
		// 父 Agent：第一轮调用 delegate_task，收到结果后收尾
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool && strings.Contains(m.Content, "[子 Agent 结果]") {
				return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: "finish", Arguments: `{"answer":"主 Agent 完成"}`}}}}}, nil
			}
		}
		return &llm.ChatResponse{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:   "parent_call_1",
					Type: "function",
					Function: llm.FunctionCall{
						Name:      ToolNameDelegateTask,
						Arguments: `{"type":"explorer","task":"查一下根因","inherit_context":false}`,
					},
				}},
			},
			FinishReason: "tool_calls",
		}, nil
	}

	var events []agent.Event
	skillSet := writeSkill(t)
	reg := tool.NewRegistry()
	parentCtx := contextmgr.New()
	for _, tl := range contextmgr.Tools(parentCtx) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	if err := skill.RegisterTools(reg, skillSet); err != nil {
		t.Fatal(err)
	}
	subMgr, err := NewManager(Options{
		Client:      client,
		Registry:    reg,
		SkillPrompt: skillSet.PromptSection(),
		Workdir:     ".",
		OnEvent:     func(ev agent.Event) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := subMgr.Register(reg); err != nil {
		t.Fatal(err)
	}
	parentPrompt := agent.DefaultSystemPrompt(".") + "\n\n" + subMgr.PromptSection()
	parent := agent.New(client, reg, parentCtx, agent.Options{
		SystemPrompt: parentPrompt,
		OnEvent:      func(ev agent.Event) { events = append(events, ev) },
	})
	res, err := parent.Run(context.Background(), "处理主任务")
	if err != nil {
		t.Fatalf("parent Run error: %v", err)
	}
	if res.FinalText != "主 Agent 完成" || res.Turns != 2 {
		t.Fatalf("parent result = %+v", res)
	}
	// 父上下文：user + assistant(tool_call) + tool_result + assistant(final) = 4 条，无子 Agent 内部消息
	msgs := parentCtx.Messages()
	if len(msgs) != 4 {
		t.Fatalf("父上下文消息数 = %d: %+v", len(msgs), msgs)
	}
	var toolResult string
	for _, m := range msgs {
		if m.Role == llm.RoleTool {
			toolResult = m.Content
		}
	}
	if !strings.Contains(toolResult, "[子 Agent 结果]") || !strings.Contains(toolResult, "子 Agent 结论") {
		t.Fatalf("父上下文工具结果缺少子 Agent 结论: %s", toolResult)
	}
	// 子 Agent 事件应被标记并转发
	taggedDone := false
	for _, ev := range events {
		if ev.AgentID != "" && ev.AgentType == TypeExplorer && ev.Type == agent.EventDone && ev.FinalText == "子 Agent 结论" {
			taggedDone = true
		}
	}
	if !taggedDone {
		t.Fatalf("未收到子 Agent 标记的 done 事件: %+v", events)
	}
}

func TestDelegateChildFailure(t *testing.T) {
	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		return nil, errors.New("mock model failure")
	}}
	_, reg, parentCtx, _ := newTestEnv(t, client, nil)
	ctx := agent.WithContextManager(context.Background(), parentCtx)
	res := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"general","task":"x"}`))
	if !res.IsError || !strings.Contains(res.Content, "[子 Agent 执行失败]") || !strings.Contains(res.Content, "mock model failure") {
		t.Fatalf("unexpected failure result: %+v", res)
	}
}

func TestNormalSubagentGetsUpdatePlanAndContextRecoveryDoesNot(t *testing.T) {
	explorerTurns := 0
	sawExplorerPlanTool := false
	sawExplorerPlanTail := false
	sawRecoveryPlanTool := false
	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := req.Messages[0].Content
		if strings.Contains(sys, "负责恢复父会话的历史证据") {
			for _, spec := range req.Tools {
				if spec.Name == "update_plan" {
					sawRecoveryPlanTool = true
				}
			}
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "无匹配记录"}}, nil
		}
		explorerTurns++
		if explorerTurns == 1 {
			for _, spec := range req.Tools {
				if spec.Name == "update_plan" {
					sawExplorerPlanTool = true
				}
			}
			return &llm.ChatResponse{Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:       "p1",
					Type:     "function",
					Function: llm.FunctionCall{Name: "update_plan", Arguments: `{"steps":[{"step":"核对模块A","status":"in_progress"},{"step":"核对模块B","status":"pending"}]}`},
				}},
			}}, nil
		}
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, "[当前任务计划 v1") {
			sawExplorerPlanTail = true
		}
		return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "调研完成"}}, nil
	}}
	_, reg, parentCtx, _ := newTestEnv(t, client, nil)
	ctx := agent.WithContextManager(context.Background(), parentCtx)

	expRes := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"分析两个模块"}`))
	if expRes.IsError || !strings.Contains(expRes.Content, "调研完成") {
		t.Fatalf("explorer 执行失败: %+v", expRes)
	}
	if !sawExplorerPlanTool || !sawExplorerPlanTail {
		t.Fatalf("普通子 Agent 应暴露 update_plan 并在后续轮次尾部回显: tool=%v tail=%v", sawExplorerPlanTool, sawExplorerPlanTail)
	}

	recRes := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"context_recovery","task":"找回 r1"}`))
	if recRes.IsError {
		t.Fatalf("context_recovery 执行失败: %+v", recRes)
	}
	if sawRecoveryPlanTool {
		t.Fatal("context_recovery 不应暴露 update_plan")
	}
}

func TestSubagentSecurityPromptAndIsolatedContextExport(t *testing.T) {
	workdir := t.TempDir()
	parentCtx := contextmgr.New()
	parentCtx.AppendUser("父会话敏感内容_PARENT_ONLY")
	reg := tool.NewRegistry()
	for _, tl := range contextmgr.ToolsInWorkdir(parentCtx, workdir) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.Register(tool.NewFuncTool(tool.Spec{
		Name:        "big_fetch",
		Description: "fetch",
		Parameters:  tool.ObjectSchema(map[string]any{}),
	}, func(_ context.Context, _ json.RawMessage) (tool.Result, error) {
		return tool.TextResult(`{"child_payload":"OK_FROM_CHILD"}`), nil
	})); err != nil {
		t.Fatal(err)
	}

	turns := 0
	sawBoundary := false
	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turns++
		if turns == 1 {
			sys := req.Messages[0].Content
			if strings.Contains(sys, "~/.releaf/sessions") && strings.Contains(sys, "context_export") {
				sawBoundary = true
			}
			return &llm.ChatResponse{Message: llm.Message{
				Role:      llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{ID: "f1", Type: "function", Function: llm.FunctionCall{Name: "big_fetch", Arguments: `{}`}}},
			}}, nil
		}
		if turns == 2 {
			return &llm.ChatResponse{Message: llm.Message{
				Role:      llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{ID: "e1", Type: "function", Function: llm.FunctionCall{Name: "context_export", Arguments: `{"ref":"r2","result":1,"path":"_work/child_out.json"}`}}},
			}}, nil
		}
		return textResponse("导出完成"), nil
	}}
	mgr, err := NewManager(Options{Client: client, Registry: reg, Workdir: workdir})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Register(reg); err != nil {
		t.Fatal(err)
	}
	res := reg.Execute(agent.WithContextManager(context.Background(), parentCtx), ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"拉取并导出"}`))
	if res.IsError || !strings.Contains(res.Content, "导出完成") {
		t.Fatalf("explorer 执行失败: %+v", res)
	}
	if !sawBoundary {
		t.Fatal("子 Agent 系统提示词缺少 ~/.releaf/sessions 边界约束或 context_export 说明")
	}
	exported, err := os.ReadFile(filepath.Join(workdir, "_work", "child_out.json"))
	if err != nil || string(exported) != `{"child_payload":"OK_FROM_CHILD"}` {
		t.Fatalf("子 Agent context_export 未绑定自身归档: err=%v content=%q", err, string(exported))
	}
}

func TestNestedSubagentDepthTwoAndLeafRestriction(t *testing.T) {
	var leafSawDelegate bool
	var level1SawDelegate bool
	var reviewerCalls int32
	var leafCalls int32
	var mu sync.Mutex
	var seenAgentIDs []string

	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := req.Messages[0].Content
		hasDelegate := containsName(toolNames(req), ToolNameDelegateTask)
		if strings.Contains(sys, "探索/调研型子 Agent") {
			atomic.AddInt32(&leafCalls, 1)
			if hasDelegate {
				leafSawDelegate = true
			}
			return textResponse("叶子调研完成"), nil
		}
		if strings.Contains(sys, "审查/验证型子 Agent") {
			if hasDelegate {
				level1SawDelegate = true
			}
			if atomic.AddInt32(&reviewerCalls, 1) == 1 {
				return &llm.ChatResponse{Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{
						{ID: "d1", Type: "function", Function: llm.FunctionCall{Name: ToolNameDelegateTask, Arguments: `{"type":"explorer","task":"查模块A"}`}},
						{ID: "d2", Type: "function", Function: llm.FunctionCall{Name: ToolNameDelegateTask, Arguments: `{"type":"explorer","task":"查模块B"}`}},
					},
				}}, nil
			}
			return textResponse("主审汇总完毕"), nil
		}
		return textResponse("ok"), nil
	}}

	reg := tool.NewRegistry()
	parentCtx := contextmgr.New()
	mgr, err := NewManager(Options{
		Client:   client,
		Registry: reg,
		Workdir:  t.TempDir(),
		OnEvent: func(ev agent.Event) {
			if ev.Type == agent.EventDone && ev.AgentID != "" {
				mu.Lock()
				seenAgentIDs = append(seenAgentIDs, ev.AgentID)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Register(reg); err != nil {
		t.Fatal(err)
	}
	res := reg.Execute(agent.WithContextManager(context.Background(), parentCtx), ToolNameDelegateTask, json.RawMessage(`{"type":"reviewer","task":"独立审计两模块"}`))
	if res.IsError || !strings.Contains(res.Content, "主审汇总完毕") {
		t.Fatalf("一级 reviewer 嵌套派发失败: %+v", res)
	}
	if !level1SawDelegate {
		t.Fatal("一级子 Agent 在默认 MaxDepth=2 下应获得 delegate_task")
	}
	if leafSawDelegate {
		t.Fatal("二级叶子子 Agent 不应获得 delegate_task")
	}
	if atomic.LoadInt32(&leafCalls) != 2 {
		t.Fatalf("期望派发 2 个叶子 explorer，实际 %d", leafCalls)
	}
	if len(seenAgentIDs) != 3 {
		t.Fatalf("期望 3 个独立子 Agent 完成事件（1 主审 + 2 叶子），实际 %v", seenAgentIDs)
	}

	// MaxDepth=1 时一级子 Agent 不应获得 delegate_task。
	var flatChildSawDelegate bool
	var flatReviewerPrompt string
	flatClient := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		flatChildSawDelegate = containsName(toolNames(req), ToolNameDelegateTask)
		flatReviewerPrompt = req.Messages[0].Content
		return textResponse("done"), nil
	}}
	flatReg := tool.NewRegistry()
	flatMgr, err := NewManager(Options{Client: flatClient, Registry: flatReg, Workdir: t.TempDir(), MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = flatMgr.Register(flatReg)
	flatRes := flatReg.Execute(agent.WithContextManager(context.Background(), parentCtx), ToolNameDelegateTask, json.RawMessage(`{"type":"reviewer","task":"扁平模式"}`))
	if flatRes.IsError || flatChildSawDelegate {
		t.Fatalf("MaxDepth=1 时一级子 Agent 不应获得 delegate_task: res=%+v saw=%v", flatRes, flatChildSawDelegate)
	}
	if strings.Contains(flatReviewerPrompt, "并行下发只读 explorer") {
		t.Fatalf("无下发能力的 reviewer 不应看到并行派发 explorer 提示: %s", flatReviewerPrompt)
	}
	if !strings.Contains(mgr.systemPrompt(mgr.types[TypeReviewer], 1, true), "并行下发只读 explorer") {
		t.Fatal("有下发能力的一级 reviewer 应包含并行派发 explorer 提示")
	}
	if strings.Contains(mgr.systemPrompt(mgr.types[TypeReviewer], 2, false), "并行下发只读 explorer") {
		t.Fatal("二级叶子 reviewer 不应包含并行派发 explorer 提示")
	}
}

func TestNestedSubagentConcurrencyLimitNoDeadlockAndCancel(t *testing.T) {
	var activeLeaf int32
	var maxActiveLeaf int32
	var l1Started int32
	allL1Ready := make(chan struct{})

	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		sys := req.Messages[0].Content
		if strings.Contains(sys, "探索/调研型子 Agent") {
			cur := atomic.AddInt32(&activeLeaf, 1)
			for {
				prev := atomic.LoadInt32(&maxActiveLeaf)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxActiveLeaf, prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			atomic.AddInt32(&activeLeaf, -1)
			return textResponse("leaf ok"), nil
		}
		// 一级子 Agent：等两个一级子 Agent 同时进入后再各自派发 2 个叶子（验证满载 depth-1 调 depth-2 绝不死锁）。
		if len(req.Messages) == 3 {
			if atomic.AddInt32(&l1Started, 1) == 2 {
				close(allL1Ready)
			}
			<-allL1Ready
			return &llm.ChatResponse{Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{
					{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: ToolNameDelegateTask, Arguments: `{"type":"explorer","task":"leaf-1"}`}},
					{ID: "c2", Type: "function", Function: llm.FunctionCall{Name: ToolNameDelegateTask, Arguments: `{"type":"explorer","task":"leaf-2"}`}},
				},
			}}, nil
		}
		return textResponse("l1 done"), nil
	}}

	reg := tool.NewRegistry()
	parentCtx := contextmgr.New()
	mgr, err := NewManager(Options{Client: client, Registry: reg, Workdir: t.TempDir(), MaxDepth: 2, MaxConcurrent: 2})
	if err != nil {
		t.Fatal(err)
	}
	_ = mgr.Register(reg)

	var wg sync.WaitGroup
	results := make([]tool.Result, 2)
	for idx := 0; idx < 2; idx++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			results[slot] = reg.Execute(agent.WithContextManager(context.Background(), parentCtx), ToolNameDelegateTask, json.RawMessage(`{"type":"reviewer","task":"并发测试"}`))
		}(idx)
	}
	wg.Wait()
	for idx, res := range results {
		if res.IsError || !strings.Contains(res.Content, "l1 done") {
			t.Fatalf("一级子 Agent %d 失败: %+v", idx, res)
		}
	}
	if got := atomic.LoadInt32(&maxActiveLeaf); got > 2 || got < 1 {
		t.Fatalf("叶子层最大并发应受 MaxConcurrent=2 限制且有并发执行，实际峰值=%d", got)
	}
	if !strings.Contains(mgr.PromptSection(), "单层最多同时运行 2 个子 Agent") || !strings.Contains(mgr.delegateSpec().Description, "单层最多同时运行 2 个子 Agent") {
		t.Fatalf("PromptSection 与 delegate_task 描述应动态透出实际 MaxConcurrent=2: prompt=%s desc=%s", mgr.PromptSection(), mgr.delegateSpec().Description)
	}

	// 验证在并发配额队列等待时，父上下文取消会立即返回取消错误。
	cancelCtx, cancel := context.WithCancel(context.Background())
	mgr.semMu.Lock()
	mgr.sems[1] = make(chan struct{}, 1)
	mgr.sems[1] <- struct{}{}
	mgr.semMu.Unlock()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	cancelRes := reg.Execute(agent.WithContextManager(cancelCtx, parentCtx), ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"应立即取消"}`))
	if !cancelRes.IsError || !strings.Contains(cancelRes.Content, "已取消") {
		t.Fatalf("排队等待配额时取消应立即报错返回: %+v", cancelRes)
	}
}

func extractAgentID(t *testing.T, content string) string {
	t.Helper()
	for _, line := range strings.Split(content, "\n") {
		if id, ok := strings.CutPrefix(line, "agent_id: "); ok {
			if before, _, cut := strings.Cut(id, "（"); cut {
				id = before
			}
			return strings.TrimSpace(id)
		}
	}
	t.Fatalf("结果缺少 agent_id 行: %s", content)
	return ""
}

func TestResumeSubagentPreservesContextAndEnforcesBoundaries(t *testing.T) {
	var childCall int32
	var sawPriorDetailOnFollowup bool
	client := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		n := atomic.AddInt32(&childCall, 1)
		if n == 1 {
			return &llm.ChatResponse{Message: llm.Message{
				Role:      llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{ID: "r1", Type: "function", Function: llm.FunctionCall{Name: "custom_echo", Arguments: `{"text":"LINE_42_SECRET_DETAIL"}`}}},
			}}, nil
		}
		if n == 2 {
			return textResponse("首轮摘要：已分析目标文件"), nil
		}
		if n == 3 {
			for _, msg := range req.Messages {
				if strings.Contains(msg.Content, "custom-ok") {
					sawPriorDetailOnFollowup = true
					break
				}
				for _, tc := range msg.ToolCalls {
					if strings.Contains(tc.Function.Arguments, "LINE_42_SECRET_DETAIL") {
						sawPriorDetailOnFollowup = true
						break
					}
				}
			}
			return textResponse("补充细节：LINE_42_SECRET_DETAIL"), nil
		}
		return textResponse("ok"), nil
	}}

	mgr, reg, parentCtx, _ := newTestEnv(t, client, nil)
	ctx := agent.WithContextManager(context.Background(), parentCtx)

	// 1. 首轮派发应返回 agent_id。
	first := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"分析文件"}`))
	if first.IsError {
		t.Fatalf("首轮结果异常: %+v", first)
	}
	firstID := extractAgentID(t, first.Content)
	if !strings.HasPrefix(firstID, "explorer-") || !strings.HasSuffix(firstID, "-1") {
		t.Fatalf("agent_id 格式不符合 explorer-<runTag>-1: %q", firstID)
	}

	// 2. 通过 resume_agent_id 追问应复用已有上下文，无需重调工具。
	second := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"task":"刚才第42行原文是什么"}`, firstID)))
	if second.IsError || !strings.Contains(second.Content, "续聊: true") || !strings.Contains(second.Content, "LINE_42_SECRET_DETAIL") {
		t.Fatalf("续聊结果异常: %+v", second)
	}
	if !sawPriorDetailOnFollowup {
		t.Fatal("续聊子 Agent 未能看到首轮保留的工具上下文")
	}

	// 3. 校验边界：类型不匹配、与 inherit_context 同用、跨父级越权、context_recovery 均应拒绝。
	badType := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"reviewer","resume_agent_id":%q,"task":"追问"}`, firstID)))
	if !badType.IsError || !strings.Contains(badType.Content, "不一致") {
		t.Fatalf("类型不匹配应拒绝: %+v", badType)
	}
	badInherit := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"inherit_context":true,"task":"追问"}`, firstID)))
	if !badInherit.IsError || !strings.Contains(badInherit.Content, "inherit_context") {
		t.Fatalf("与 inherit_context 同用应拒绝: %+v", badInherit)
	}
	wrongOwnerCtx := withAgentScope(ctx, 1, "reviewer-99")
	badOwner := reg.Execute(wrongOwnerCtx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"task":"越权追问"}`, firstID)))
	if !badOwner.IsError || !strings.Contains(badOwner.Content, "无权续聊") {
		t.Fatalf("跨父级越权续聊应拒绝: %+v", badOwner)
	}
	badRec := reg.Execute(ctx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"context_recovery","resume_agent_id":%q,"task":"追问"}`, firstID)))
	if !badRec.IsError || !strings.Contains(badRec.Content, "不支持") {
		t.Fatalf("context_recovery 不应允许续聊: %+v", badRec)
	}

	// 3b. 模拟同一命名会话在新进程重启：新 Manager 派出的首个 explorer 不会复用旧 ID，拿旧 ID 追问应明确报错“已过期/未找到”。
	_, restartedReg, restartedParent, _ := newTestEnv(t, &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		return textResponse("新进程 B 结果"), nil
	}}, nil)
	restartedCtx := agent.WithContextManager(context.Background(), restartedParent)
	newProcFirst := restartedReg.Execute(restartedCtx, ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"查新配置"}`))
	if newProcFirst.IsError {
		t.Fatalf("新进程首轮派发失败: %+v", newProcFirst)
	}
	newProcID := extractAgentID(t, newProcFirst.Content)
	if newProcID == firstID {
		t.Fatalf("进程重启后新子 Agent 复用了旧进程 ID: %q", newProcID)
	}
	staleResume := restartedReg.Execute(restartedCtx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"task":"追问旧配置"}`, firstID)))
	if !staleResume.IsError || !strings.Contains(staleResume.Content, "已过期") {
		t.Fatalf("拿旧进程 agent_id 在新进程续聊应明确报已过期，而非错连到新子 Agent: %+v", staleResume)
	}

	// 4. 校验 PromptSection 包含优先复用与独立隔离边界说明。
	if !strings.Contains(mgr.PromptSection(), "优先传入 resume_agent_id") || !strings.Contains(mgr.PromptSection(), "全新独立上下文") {
		t.Fatalf("PromptSection 缺少 resume_agent_id 复用引导与独立隔离说明: %s", mgr.PromptSection())
	}
	if !strings.Contains(mgr.PromptSection(), "按独立文件拆分的批量修复") || !strings.Contains(mgr.PromptSection(), "严禁抢跑并行") {
		t.Fatalf("PromptSection 缺少批量修复并行引导与快照强依赖禁抢跑红线: %s", mgr.PromptSection())
	}

	// 5. 校验并发续聊同一子 Agent 被互斥拦截。
	started := make(chan struct{})
	release := make(chan struct{})
	busyClient := &fakeClient{respond: func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Messages) > 3 {
			close(started)
			<-release
		}
		return textResponse("done"), nil
	}}
	busyMgr, busyReg, busyParent, _ := newTestEnv(t, busyClient, nil)
	busyCtx := agent.WithContextManager(context.Background(), busyParent)
	initRes := busyReg.Execute(busyCtx, ToolNameDelegateTask, json.RawMessage(`{"type":"explorer","task":"init"}`))
	if initRes.IsError {
		t.Fatalf("init failed: %+v", initRes)
	}
	busyID := extractAgentID(t, initRes.Content)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = busyReg.Execute(busyCtx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"task":"slow followup"}`, busyID)))
	}()
	<-started
	conflict := busyReg.Execute(busyCtx, ToolNameDelegateTask, json.RawMessage(fmt.Sprintf(`{"type":"explorer","resume_agent_id":%q,"task":"concurrent followup"}`, busyID)))
	close(release)
	wg.Wait()
	if !conflict.IsError || !strings.Contains(conflict.Content, "正在执行中") {
		t.Fatalf("并发续聊同一子 Agent 应被拒绝: %+v", conflict)
	}

	// 6. 校验 LRU 容量上限不超过 maxResumableSubagents。
	for idx := 0; idx < maxResumableSubagents+3; idx++ {
		busyMgr.saveResumable(&resumableChild{id: fmt.Sprintf("exp-%d", idx), typeName: TypeExplorer, ctxMgr: contextmgr.New()})
	}
	busyMgr.resumeMu.Lock()
	cachedCount := len(busyMgr.resumable)
	busyMgr.resumeMu.Unlock()
	if cachedCount > maxResumableSubagents {
		t.Fatalf("可续聊子 Agent 缓存超过上限: got=%d max=%d", cachedCount, maxResumableSubagents)
	}
}
