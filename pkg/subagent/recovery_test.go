package subagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
)

func TestRecoveryFindsArchivedEvidenceWithoutImportingSearchTrail(t *testing.T) {
	client := &fakeClient{}
	_, reg, parent, _ := newTestEnv(t, client, nil)
	parent.AppendUser("核实仓库来源")
	parent.Append(&llm.Message{Role: llm.RoleAssistant, Content: "历史回执：必须新克隆。检索专用标记"})
	if _, err := parent.Edit(contextmgr.Edit{Exclude: []int{2}, Summary: "已切换方向"}); err != nil {
		t.Fatal(err)
	}
	call := func(name, args string) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: name, Arguments: args}}}}}
	}
	const evidence = "父记录 r2（助手记录）：「必须新克隆」。"
	childTurns := 0
	client.respond = func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if containsName(toolNames(req), ToolNameDelegateTask) {
			last := req.Messages[len(req.Messages)-2]
			if last.Role == llm.RoleTool {
				if !strings.Contains(last.Content, evidence) || strings.Contains(llmMessagesText(req.Messages), "检索专用标记") {
					t.Fatalf("父请求未隔离检索过程: %s", llmMessagesText(req.Messages))
				}
				return call("finish", `{"answer":"已核实"}`), nil
			}
			return call(ToolNameDelegateTask, `{"type":"context_recovery","task":"找出历史结论"}`), nil
		}
		names := toolNames(req)
		if len(names) != 2 || !containsName(names, "parent_read") || !containsName(names, "parent_inspect") {
			t.Errorf("unexpected recovery tools: %v", names)
		}
		childTurns++
		last := req.Messages[len(req.Messages)-2].Content
		switch childTurns {
		case 1:
			if len(req.Messages) != 3 || strings.Contains(llmMessagesText(req.Messages), "已切换方向") {
				t.Error("recovery inherited parent messages")
			}
			return call("parent_inspect", `{"query":"历史回执"}`), nil
		case 2:
			if !strings.Contains(last, "r2") || !strings.Contains(last, "已移出") {
				t.Errorf("missing archive match: %s", last)
			}
			return call("parent_read", `{"ref":"r2"}`), nil
		default:
			if !strings.Contains(last, "检索专用标记") {
				t.Errorf("missing original evidence: %s", last)
			}
			return textResponse(evidence), nil
		}
	}
	ctx := context.Background()
	res := reg.Execute(agent.WithContextManager(ctx, parent), ToolNameDelegateTask, json.RawMessage(`{"type":"context_recovery","task":"查证","inherit_context":true}`))
	if !res.IsError || client.callCount() != 0 {
		t.Fatal("recovery must not copy parent history")
	}
	a := agent.New(client, reg, parent, agent.Options{})
	if _, err := a.Run(ctx, "查证"); err != nil || childTurns != 3 {
		t.Fatalf("recovery turns=%d err=%v", childTurns, err)
	}
	if s := managerMessagesText(parent.Messages()); strings.Contains(s, "检索专用标记") || !strings.Contains(s, evidence) {
		t.Fatalf("unexpected parent working view: %s", s)
	}
}
