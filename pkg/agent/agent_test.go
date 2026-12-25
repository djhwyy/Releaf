package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

type fakeClient struct {
	mu       sync.Mutex
	model    string
	handler  func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error)
	requests []*llm.ChatRequest
}

func newFakeClient(handler func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error)) *fakeClient {
	return &fakeClient{model: "fake-model", handler: handler}
}

func cloneRequest(req *llm.ChatRequest) *llm.ChatRequest {
	cp := *req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	cp.Tools = append([]llm.ToolSpec(nil), req.Tools...)
	return &cp
}

func (c *fakeClient) Chat(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
	c.mu.Lock()
	c.requests = append(c.requests, cloneRequest(req))
	c.mu.Unlock()
	return c.handler(ctx, req)
}

func (c *fakeClient) StreamChat(ctx context.Context, req *llm.ChatRequest, onDelta func(llm.StreamDelta)) (*llm.ChatResponse, error) {
	c.mu.Lock()
	c.requests = append(c.requests, cloneRequest(req))
	c.mu.Unlock()
	resp, err := c.handler(ctx, req)
	if err != nil || resp == nil {
		return resp, err
	}
	if onDelta != nil {
		if resp.Message.ReasoningContent != "" {
			onDelta(llm.StreamDelta{ReasoningContent: resp.Message.ReasoningContent})
		}
		r := []rune(resp.Message.Content)
		if len(r) > 0 && resp.Message.Content != "" {
			mid := len(r) / 2
			if mid == 0 {
				mid = len(r)
			}
			onDelta(llm.StreamDelta{Content: string(r[:mid])})
			if mid < len(r) {
				onDelta(llm.StreamDelta{Content: string(r[mid:])})
			}
		}
	}
	return resp, nil
}

func (c *fakeClient) Model() string { return c.model }

func (c *fakeClient) Requests() []*llm.ChatRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*llm.ChatRequest, len(c.requests))
	copy(out, c.requests)
	return out
}

func eventTypes(events []Event) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Type)
	}
	return out
}

func hasEvent(events []Event, typ string) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

func echoTool(name string, counter *int32) tool.Tool {
	return tool.NewFuncTool(tool.Spec{
		Name:        name,
		Description: "echo",
		Parameters:  tool.ObjectSchema(map[string]any{"text": tool.StringProp("text")}),
	}, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		if counter != nil {
			atomic.AddInt32(counter, 1)
		}
		var args struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(raw, &args)
		return tool.TextResult("echo:" + args.Text), nil
	})
}

func TestAgentLoopToolCallThenFinal(t *testing.T) {
	var calls int
	client := newFakeClient(func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		calls++
		if calls == 1 {
			return &llm.ChatResponse{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: "先调用工具",
					ToolCalls: []llm.ToolCall{{
						ID:       "c1",
						Type:     "function",
						Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"hi"}`},
					}},
				},
				FinishReason: "tool_calls",
				Usage:        llm.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12},
			}, nil
		}
		return &llm.ChatResponse{
			Message: llm.Message{Role: llm.RoleAssistant, Content: "完成：hi"},
			Usage:   llm.Usage{PromptTokens: 20, CompletionTokens: 3, TotalTokens: 23},
		}, nil
	})

	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", nil)); err != nil {
		t.Fatal(err)
	}
	mgr := contextmgr.New()
	var events []Event
	ag := New(client, reg, mgr, Options{
		SystemPrompt: "test system",
		OnEvent:      func(ev Event) { events = append(events, ev) },
	})

	res, err := ag.Run(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "完成：hi" || res.Turns != 2 {
		t.Fatalf("result = %+v", res)
	}
	if res.Usage.TotalTokens != 35 {
		t.Fatalf("usage = %+v", res.Usage)
	}

	for _, want := range []string{EventUserMessage, EventTurnStart, EventAssistantMessage, EventToolStart, EventToolEnd, EventDone} {
		if !hasEvent(events, want) {
			t.Fatalf("缺少事件 %s: %v", want, eventTypes(events))
		}
	}

	reqs := client.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	if len(reqs[0].Tools) != 1 || reqs[0].Tools[0].Name != "echo" {
		t.Fatalf("first request tools = %+v", reqs[0].Tools)
	}
	previous := 0
	for _, req := range reqs {
		_, line, ok := strings.Cut(req.Messages[0].Content, "\n[工作上下文] ")
		var estimate, threshold int
		_, err := fmt.Sscanf(line, "本轮输入估算约 %d tokens；自动压缩阈值 %d tokens。", &estimate, &threshold)
		if !ok || err != nil || estimate <= previous || threshold != DefaultAutoCompactTokens {
			t.Fatalf("无效或未更新的上下文估算: %q", line)
		}
		previous = estimate
	}
	for _, msg := range mgr.Messages() {
		if strings.Contains(msg.Content, "[工作上下文]") {
			t.Fatal("瞬时估算不应累积在工作视图中")
		}
	}
	msgs := reqs[1].Messages
	if len(msgs) != 4 {
		t.Fatalf("second request messages = %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != llm.RoleSystem || !strings.HasPrefix(msgs[0].Content, "test system\n") || !strings.Contains(msgs[0].Content, "同一轮发出的工具调用默认并行") {
		t.Fatalf("system message = %+v", msgs[0])
	}
	if msgs[1].Role != llm.RoleUser || msgs[1].Content != "hi" {
		t.Fatalf("user message = %+v", msgs[1])
	}
	if msgs[2].Role != llm.RoleAssistant || len(msgs[2].ToolCalls) != 1 || msgs[2].ToolCalls[0].ID != "c1" {
		t.Fatalf("assistant tool call message = %+v", msgs[2])
	}
	if msgs[3].Role != llm.RoleTool || msgs[3].ToolCallID != "c1" || msgs[3].Content != "echo:hi" {
		t.Fatalf("tool message = %+v", msgs[3])
	}
	if stats := mgr.Stats(); stats.Messages != 4 || stats.ArchivedToolResults != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestAgentRejectsMixedEditBeforeToolsAndRegenerates(t *testing.T) {
	var echoCount int32
	var calls int
	client := newFakeClient(func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		calls++
		switch calls {
		case 1:
			return &llm.ChatResponse{Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{
					{
						ID:   "p1",
						Type: "function",
						Function: llm.FunctionCall{
							Name:      "context_edit",
							Arguments: `{"base":"fresh","summary":"根因不在依赖，改查构建脚本"}`,
						},
					},
					{
						ID:       "e_skip",
						Type:     "function",
						Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"should-not-run"}`},
					},
				},
			}}, nil
		case 2:
			if len(req.Messages) != 2 || !strings.Contains(req.Messages[0].Content, editBatchRejection) {
				t.Fatalf("重试应保留原工作视图并说明拒绝原因: %+v", req.Messages)
			}
			return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{
				ID: "valid_edit", Function: llm.FunctionCall{Name: "context_edit", Arguments: `{"base":"fresh","summary":"改查构建脚本"}`},
			}}}}, nil
		case 3:
			return &llm.ChatResponse{Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:       "e_after",
					Type:     "function",
					Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"after-pivot"}`},
				}},
			}}, nil
		default:
			return &llm.ChatResponse{Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: "已按新方向B完成",
			}}, nil
		}
	})

	mgr := contextmgr.New()
	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", &echoCount)); err != nil {
		t.Fatal(err)
	}
	for _, ct := range contextmgr.Tools(mgr) {
		if err := reg.Register(ct); err != nil {
			t.Fatal(err)
		}
	}
	var events []Event
	ag := New(client, reg, mgr, Options{
		SystemPrompt: "sys",
		OnEvent:      func(ev Event) { events = append(events, ev) },
	})
	res, err := ag.Run(context.Background(), "帮我修复构建")
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "已按新方向B完成" || res.Turns != 4 {
		t.Fatalf("result = %+v", res)
	}
	if got := atomic.LoadInt32(&echoCount); got != 1 {
		t.Fatalf("只应执行合法轮次的 echo，次数 = %d", got)
	}

	reqs := client.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d", len(reqs))
	}
	pivotMsgs := reqs[2].Messages
	if len(pivotMsgs) != 5 || pivotMsgs[1].Content != "帮我修复构建" || len(pivotMsgs[2].ToolCalls) != 1 || pivotMsgs[3].ToolCallID != "valid_edit" || pivotMsgs[4].Role != llm.RoleAssistant || !strings.Contains(pivotMsgs[4].Content, "改查构建脚本") {
		t.Fatalf("编辑后消息序列异常: %+v", pivotMsgs)
	}

	foundPivotEvent := false
	for _, ev := range events {
		if ev.Type == EventToolStart && ev.Turn == 1 {
			t.Fatal("被拒绝的轮次不应启动任何工具")
		}
		if ev.Type == EventContextChanged && ev.Action == "edit" && ev.ViewVersion == 1 {
			foundPivotEvent = true
		}
	}
	if !foundPivotEvent {
		t.Fatalf("缺少 pivot 上下文变更事件: %v", events)
	}
}

func TestAgentAutoCompact(t *testing.T) {
	var summarizeCalls, normalCalls int
	client := newFakeClient(func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == SummarizeSystemPrompt {
			summarizeCalls++
			if len(req.Tools) != 0 {
				t.Errorf("摘要请求不应携带工具")
			}
			if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "旧回答内容") {
				t.Errorf("摘要输入缺少旧历史: %s", req.Messages[len(req.Messages)-1].Content)
			}
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "自动摘要：旧任务已完成"}}, nil
		}
		normalCalls++
		return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "最终回答"}}, nil
	})

	mgr := contextmgr.New()
	mgr.AppendUser(strings.Repeat("旧历史内容。", 50))
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, Content: strings.Repeat("旧回答内容。", 50)})

	var events []Event
	ag := New(client, tool.NewRegistry(), mgr, Options{
		SystemPrompt:          "sys",
		AutoCompactTokens:     1,
		AutoCompactKeepRecent: 1,
		OnEvent:               func(ev Event) { events = append(events, ev) },
	})
	res, err := ag.Run(context.Background(), "新任务")
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "最终回答" || res.Turns != 1 {
		t.Fatalf("result = %+v", res)
	}
	if summarizeCalls != 1 || normalCalls != 1 {
		t.Fatalf("summarizeCalls=%d normalCalls=%d", summarizeCalls, normalCalls)
	}
	reqs := client.Requests()
	var normalReq *llm.ChatRequest
	for _, r := range reqs {
		if len(r.Messages) > 0 && strings.HasPrefix(r.Messages[0].Content, "sys\n") {
			normalReq = r
		}
	}
	if normalReq == nil {
		t.Fatal("没有正常的模型请求")
	}
	if len(normalReq.Messages) != 4 {
		t.Fatalf("自动压缩后 messages = %d: %+v", len(normalReq.Messages), normalReq.Messages)
	}
	last := normalReq.Messages[2].Content + normalReq.Messages[3].Content
	if !strings.Contains(last, "自动摘要：旧任务已完成") || !strings.Contains(last, "新任务") {
		t.Fatalf("压缩后上下文缺少锚点或新任务:\n%s", last)
	}
	if strings.Contains(last, "旧回答内容") {
		t.Fatalf("旧历史应已归档:\n%s", last)
	}
	found := false
	for _, ev := range events {
		if ev.Type == EventContextChanged && ev.Action == "auto_compact" && ev.ViewVersion == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺少 auto_compact 事件: %v", events)
	}
}

func TestAgentStreamingDeltas(t *testing.T) {
	client := newFakeClient(func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{Message: llm.Message{
			Role:             llm.RoleAssistant,
			Content:          "你好，世界！",
			ReasoningContent: "思考一下",
		}}, nil
	})
	var events []Event
	ag := New(client, tool.NewRegistry(), contextmgr.New(), Options{
		SystemPrompt: "sys",
		Streaming:    true,
		OnEvent:      func(ev Event) { events = append(events, ev) },
	})
	res, err := ag.Run(context.Background(), "hi")
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "你好，世界！" {
		t.Fatalf("result = %+v", res)
	}
	var text, reasoning strings.Builder
	for _, ev := range events {
		switch ev.Type {
		case EventTextDelta:
			text.WriteString(ev.Text)
		case EventReasoningDelta:
			reasoning.WriteString(ev.Text)
		}
	}
	if text.String() != "你好，世界！" {
		t.Fatalf("text deltas = %q", text.String())
	}
	if reasoning.String() != "思考一下" {
		t.Fatalf("reasoning deltas = %q", reasoning.String())
	}
	if !hasEvent(events, EventDone) {
		t.Fatal("缺少 done 事件")
	}
}

func TestAgentMaxTurns(t *testing.T) {
	var calls int
	client := newFakeClient(func(ctx context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		calls++
		return &llm.ChatResponse{Message: llm.Message{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{
				ID:       "c" + string(rune('0'+calls)),
				Type:     "function",
				Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"x"}`},
			}},
		}}, nil
	})
	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", nil)); err != nil {
		t.Fatal(err)
	}
	ag := New(client, reg, contextmgr.New(), Options{SystemPrompt: "sys", MaxTurns: 2})
	res, err := ag.Run(context.Background(), "loop")
	if !errors.Is(err, ErrMaxTurnsExceeded) {
		t.Fatalf("expected ErrMaxTurnsExceeded, got %v", err)
	}
	if res.Turns != 2 || calls != 2 {
		t.Fatalf("res=%+v calls=%d", res, calls)
	}
}
