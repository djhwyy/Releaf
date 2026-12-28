package subagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestBackgroundRecoveryAcrossParentTurns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &fakeClient{}
	_, reg, parent, _ := newTestEnv(t, client, nil)
	release := make(chan struct{})
	err := reg.Register(tool.NewFuncTool(tool.Spec{Name: "finish_b", Parameters: tool.ObjectSchema(nil)}, func(context.Context, json.RawMessage) (tool.Result, error) {
		close(release)
		return tool.TextResult("B done"), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	parent.AppendUser("原目标")
	parent.Append(&llm.Message{Role: llm.RoleAssistant, Content: "历史证据 A"})
	call := func(name, args string) *llm.ChatResponse {
		return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: name, Arguments: args}}}}}
	}
	attempt := 0
	var id string
	client.respond = func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		last := req.Messages[len(req.Messages)-2]
		if containsName(toolNames(req), "parent_inspect") {
			if last.Role == llm.RoleTool {
				if !strings.Contains(last.Content, "r2") || !strings.Contains(last.Content, "可见") {
					return nil, fmt.Errorf("未读取接单时的视图: %s", last.Content)
				}
				return textResponse("A done"), nil
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return call("parent_inspect", `{"query":"历史证据 A"}`), nil
		}
		attempt++
		switch attempt {
		case 1:
			return call("delegate_task", `{"type":"context_recovery","task":"核对原始证据","background":true}`), nil
		case 2:
			var receipt struct {
				ID     string `json:"job_id"`
				Status string `json:"status"`
			}
			if json.Unmarshal([]byte(last.Content), &receipt) != nil || receipt.Status != "accepted" || receipt.ID == "" {
				return nil, fmt.Errorf("invalid receipt: %s", last.Content)
			}
			id = receipt.ID
			return call("context_edit", `{"exclude":["r2"],"summary":"换方向"}`), nil
		case 3:
			return call("finish_b", "{}"), nil
		case 4:
			return call("finish", `{"answer":"premature"}`), nil
		case 5:
			return call("job_wait", fmt.Sprintf(`{"job_id":%q}`, id)), nil
		case 6:
			return call("job_result", fmt.Sprintf(`{"job_id":%q}`, id)), nil
		default:
			if !strings.Contains(last.Content, "A done") {
				return nil, fmt.Errorf("missing A: %s", last.Content)
			}
			return call("finish", `{"answer":"A+B"}`), nil
		}
	}
	a := agent.New(client, reg, parent, agent.Options{})
	res, err := a.Run(ctx, "并行完成 A 和 B")
	if err != nil || res.FinalText != "A+B" {
		t.Fatalf("res=%v err=%v", res, err)
	}
	raw, err := a.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.New(client, reg, nil, agent.Options{}).Restore(raw); err != nil {
		t.Fatal(err)
	}
}
