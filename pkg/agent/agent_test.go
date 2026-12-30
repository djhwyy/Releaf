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

func submit(text string) llm.Message {
	b, _ := json.Marshal(map[string]string{"answer": text})
	return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Type: "function", Function: llm.FunctionCall{Name: "finish", Arguments: string(b)}}}}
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
			Message: submit("完成：hi"),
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
	if len(reqs[0].Tools) != 3 || reqs[0].Tools[0].Name != "echo" || reqs[0].Tools[1].Name != planTool || reqs[0].Tools[2].Name != "finish" {
		t.Fatalf("first request tools = %+v", reqs[0].Tools)
	}
	previous := 0
	for _, req := range reqs {
		tail := req.Messages[len(req.Messages)-1]
		if tail.Role != llm.RoleUser || !strings.HasPrefix(tail.Content, "[运行时上下文]\n") {
			t.Fatalf("缺少独立尾部运行时上下文: %+v", tail)
		}
		_, line, ok := strings.Cut(tail.Content, "[工作上下文] ")
		var estimate, threshold int
		_, err := fmt.Sscanf(line, "本轮输入估算约 %d tokens；自动压缩阈值 %d tokens。", &estimate, &threshold)
		if !ok || err != nil || estimate <= previous || threshold != DefaultAutoCompactTokens {
			t.Fatalf("无效或未更新的上下文估算: %q", line)
		}
		previous = estimate
	}
	if reqs[0].Messages[0].Content != reqs[1].Messages[0].Content {
		t.Fatal("system prompt 应在同一次运行的不同轮次间保持静态不变以命中前缀缓存")
	}
	for _, msg := range mgr.Messages() {
		if strings.Contains(msg.Content, "[工作上下文]") || strings.Contains(msg.Content, "[运行时上下文]") {
			t.Fatal("瞬时估算不应累积在工作视图中")
		}
	}
	msgs := reqs[1].Messages
	if len(msgs) != 5 {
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

func TestSessionCheckpointBeforeEachRequestWithoutReview(t *testing.T) {
	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", nil)); err != nil {
		t.Fatal(err)
	}
	var a *Agent
	var saved []byte
	interrupted := errors.New("second request interrupted")
	n := 0
	c := newFakeClient(func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
		n++
		restored := New(nil, nil, nil, Options{})
		if err := restored.Restore(saved); err != nil {
			t.Fatalf("request %d has no valid checkpoint: %v", n, err)
		}
		msgs := restored.Context().Messages()
		if len(msgs) == 0 || msgs[0].Content != "original task" {
			t.Fatal("missing original user input")
		}
		if n == 1 {
			return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "step", Type: "function", Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"ok"}`}}}}}, nil
		}
		if len(msgs) != 3 || len(msgs[1].ToolCalls) != 1 || msgs[1].ToolCalls[0].ID != "step" || msgs[2].ToolCallID != "step" || msgs[2].Content != "echo:ok" {
			t.Fatal("missing completed tool round")
		}
		return nil, interrupted
	})
	a = New(c, reg, nil, Options{Checkpoint: func() error {
		var err error
		saved, err = a.Snapshot()
		return err
	}})
	if _, err := a.Run(context.Background(), "original task"); !errors.Is(err, interrupted) || n != 2 {
		t.Fatalf("requests=%d err=%v", n, err)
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
			if len(req.Messages) != 4 || !strings.Contains(req.Messages[3].Content, editBatchRejection) {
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
			return &llm.ChatResponse{Message: submit("已按新方向B完成")}, nil
		}
	})

	mgr := contextmgr.New()
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, Content: "旧方向排查"})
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
	if len(pivotMsgs) != 6 || pivotMsgs[1].Content != "帮我修复构建" || len(pivotMsgs[2].ToolCalls) != 1 || pivotMsgs[3].ToolCallID != "valid_edit" || pivotMsgs[4].Role != llm.RoleAssistant || !strings.Contains(pivotMsgs[4].Content, "改查构建脚本") {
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
		return &llm.ChatResponse{Message: submit("最终回答")}, nil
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
	if len(normalReq.Messages) != 5 {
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

func TestAgentTokenCalibrationAndPinPressure(t *testing.T) {
	mgr := contextmgr.New()
	mgr.AppendUser("保留关键证据")
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, Content: strings.Repeat("被固定的旧大段证据内容。", 40)})
	if _, err := mgr.Edit(contextmgr.Edit{Include: []int{2}}); err != nil {
		t.Fatal(err)
	}

	reg := tool.NewRegistry()
	_ = reg.Register(echoTool("echo", nil))

	var turn int
	var estimates []int
	var sawPinWarning bool
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		tail := req.Messages[len(req.Messages)-1].Content
		_, line, ok := strings.Cut(tail, "[工作上下文] ")
		var est int
		if ok {
			_, _ = fmt.Sscanf(line, "本轮输入估算约 %d tokens", &est)
		}
		estimates = append(estimates, est)
		if strings.Contains(tail, "固定记录") && strings.Contains(tail, "unpin") {
			sawPinWarning = true
		}
		if turn == 1 {
			return &llm.ChatResponse{
				Usage: llm.Usage{PromptTokens: est * 2, CompletionTokens: 10, TotalTokens: est*2 + 10},
				Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID: "c1", Type: "function",
						Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"ok"}`},
					}},
				},
			}, nil
		}
		return &llm.ChatResponse{Message: submit("done")}, nil
	})

	ag := New(client, reg, mgr, Options{
		SystemPrompt:          "sys",
		AutoCompactTokens:     100,
		AutoCompactKeepRecent: 1,
	})
	if _, err := ag.Run(context.Background(), "继续"); err != nil {
		t.Fatal(err)
	}
	if !sawPinWarning {
		t.Fatal("自动压缩因固定记录无法释放空间时，应在运行时上下文中提示 unpin/exclude")
	}
	if len(estimates) != 2 || estimates[1] < estimates[0]*3/2 {
		t.Fatalf("第二轮 token 估算未根据真实 PromptTokens 校准: %v", estimates)
	}
	reqs := client.Requests()
	if reqs[0].Messages[0].Content != reqs[1].Messages[0].Content {
		t.Fatal("两轮的 system prompt 前缀应保持完全一致")
	}
}

func TestAgentTwoStageMicroCompactBeforeLLMAndSkipReasons(t *testing.T) {
	// 1. 一级微压缩足够降到阈值以下时，不应调用 LLM 摘要
	mgr := contextmgr.New()
	mgr.AppendUser("分析大日志")
	big := "头部标志" + strings.Repeat("详细输出日志行。", 600) + "尾部标志"
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := mgr.AppendToolResult("c1", "bash", big); err != nil {
		t.Fatal(err)
	}
	summarizeCalls := 0
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == SummarizeSystemPrompt {
			summarizeCalls++
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "不应被调用"}}, nil
		}
		return &llm.ChatResponse{Message: submit("已分析")}, nil
	})
	var events []Event
	reg := tool.NewRegistry()
	for _, tl := range contextmgr.Tools(mgr) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	ag := New(client, reg, mgr, Options{
		SystemPrompt:          "sys",
		AutoCompactTokens:     5000,
		AutoCompactKeepRecent: 1,
		OnEvent:               func(ev Event) { events = append(events, ev) },
	})
	if _, err := ag.Run(context.Background(), "继续"); err != nil {
		t.Fatal(err)
	}
	if summarizeCalls != 0 {
		t.Fatalf("一级微压缩已降至阈值以下，不应调用摘要模型，实际调用 %d 次", summarizeCalls)
	}
	sawMicro := false
	for _, ev := range events {
		if ev.Type == EventContextChanged && ev.Action == "micro_compact" {
			sawMicro = true
		}
	}
	if !sawMicro {
		t.Fatalf("缺少 micro_compact 事件: %v", events)
	}

	// 2. 无 Pin 且无较早可压记录时，应给出精确原因而不是空白或误报 Pin
	mgr2 := contextmgr.New()
	var tailSeen string
	client2 := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		tailSeen = req.Messages[len(req.Messages)-1].Content
		return &llm.ChatResponse{Message: submit("ok")}, nil
	})
	ag2 := New(client2, nil, mgr2, Options{
		SystemPrompt:          "sys",
		AutoCompactTokens:     10,
		AutoCompactKeepRecent: 4,
	})
	if _, err := ag2.Run(context.Background(), "只有一条用户消息"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tailSeen, "无可压缩的较早记录") {
		t.Fatalf("缺少精确的 SkipNoCandidates 诊断: %s", tailSeen)
	}
}

func TestAgentAutoCompactMatchesReportedTailTokens(t *testing.T) {
	// 验证当“前缀+工作视图”未达阈值，但加上尾部任务状态/清单后达到阈值时，
	// 本轮确实会触发自动压缩，不会出现“显示超阈值却未尝试压缩”的口径不一致。
	mgr := contextmgr.New()
	mgr.AppendUser("整理方案")
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, Content: strings.Repeat("较早的中间分析记录。", 40)})

	summarizeCalls := 0
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == SummarizeSystemPrompt {
			summarizeCalls++
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "简短摘要"}}, nil
		}
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			return &llm.ChatResponse{Message: llm.Message{Content: `{"status":"complete","reason":"ok"}`}}, nil
		}
		return &llm.ChatResponse{Message: submit("完成")}, nil
	})

	ag := New(client, nil, mgr, Options{
		SystemPrompt:          "sys",
		Task:                  &TaskOptions{},
		AutoCompactKeepRecent: 1,
	})
	// 先给任务挂一份较大的验收清单，让尾部内容显著增加本轮输入 token。
	items := make([]string, 8)
	for i := range items {
		items[i] = fmt.Sprintf("验收条款%d：%s", i+1, strings.Repeat("核对实际交付物内容。", 15))
	}
	ag.state = &TaskState{
		Objective: "整理方案",
		FirstRef:  1,
		Revisions: []ChecklistRevision{{Version: 1, Reason: "测试", Items: items}},
	}
	ag.state.Status = "active"

	staticSys := ag.staticSystemPrompt(true, true, nil)
	reqTools := ag.turnSpecs(false, true, true, nil)
	withoutTail := contextmgr.EstimateTokens(mgr.Messages()) +
		contextmgr.EstimateTextTokens(staticSys) + 4 + contextmgr.EstimateToolTokens(reqTools) +
		contextmgr.EstimateTextTokens("[运行时上下文]") + 4
	// 把阈值卡在“不含尾部清单”之上、“含尾部清单”之下。
	ag.opts.AutoCompactTokens = withoutTail + 50

	if _, err := ag.Run(context.Background(), "继续"); err != nil {
		t.Fatal(err)
	}
	if summarizeCalls != 1 {
		t.Fatalf("尾部状态推高总估算超过阈值时应触发自动压缩，summarizeCalls = %d", summarizeCalls)
	}
}

func TestAgentPerTurnUsageCachedTokensAndDeferredSnapshot(t *testing.T) {
	// 1. 验证单轮事件携带 Usage（含 CachedTokens）与非负 DurationMs，且跨轮汇总等于 EventDone.Usage（无重复计数）
	reg1 := tool.NewRegistry()
	if err := reg1.RegisterDeferred(echoTool("extra_echo", nil)); err != nil {
		t.Fatal(err)
	}
	turn := 0
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		switch turn {
		case 1:
			return &llm.ChatResponse{
				Usage: llm.Usage{PromptTokens: 200, CachedTokens: 0, CompletionTokens: 20, TotalTokens: 220},
				Message: llm.Message{ToolCalls: []llm.ToolCall{{
					ID: "l1", Type: "function",
					Function: llm.FunctionCall{Name: tool.MetaLoadExtraTools, Arguments: `{"tools":["extra_echo"]}`},
				}}},
			}, nil
		default:
			return &llm.ChatResponse{
				Usage:   llm.Usage{PromptTokens: 260, CachedTokens: 180, CompletionTokens: 15, TotalTokens: 275},
				Message: submit("ok"),
			}, nil
		}
	})
	var events []Event
	ag1 := New(client, reg1, nil, Options{
		SystemPrompt: "sys",
		OnEvent:      func(ev Event) { events = append(events, ev) },
	})
	res, err := ag1.Run(context.Background(), "加载并使用额外工具")
	if err != nil {
		t.Fatal(err)
	}
	if res.Usage.PromptTokens != 460 || res.Usage.CachedTokens != 180 || res.Usage.TotalTokens != 495 {
		t.Fatalf("total usage = %+v", res.Usage)
	}
	var sumPrompt, sumCached, usageEvents int
	for _, ev := range events {
		if ev.Type == EventDone {
			if ev.Usage == nil || ev.Usage.CachedTokens != 180 {
				t.Fatalf("EventDone missing CachedTokens: %+v", ev.Usage)
			}
			continue
		}
		if ev.Usage != nil {
			usageEvents++
			sumPrompt += ev.Usage.PromptTokens
			sumCached += ev.Usage.CachedTokens
			if ev.DurationMs < 0 {
				t.Fatalf("negative DurationMs: %+v", ev)
			}
		}
	}
	if usageEvents != 2 || sumPrompt != 460 || sumCached != 180 {
		t.Fatalf("单轮 Usage 统计异常: events=%d prompt=%d cached=%d", usageEvents, sumPrompt, sumCached)
	}

	// 2. 验证 Snapshot / Restore 持久化已加载的 deferred 工具（跨进程续跑无需重新 load_extra_tools）
	snap, err := ag1.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	reg2 := tool.NewRegistry()
	if err := reg2.RegisterDeferred(echoTool("extra_echo", nil)); err != nil {
		t.Fatal(err)
	}
	ag2 := New(client, reg2, nil, Options{SystemPrompt: "sys"})
	if err := ag2.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if got := reg2.LoadedDeferred(); len(got) != 1 || got[0] != "extra_echo" {
		t.Fatalf("恢复后未还原已加载的 deferred 工具: %v", got)
	}
	if r := reg2.Execute(context.Background(), "extra_echo", []byte(`{"text":"hi"}`)); r.IsError || r.Content != "echo:hi" {
		t.Fatalf("恢复后应可直接调用已加载工具: %+v", r)
	}
}

func TestAgentRejectsIncompleteFinishReasonWithoutExecutingTools(t *testing.T) {
	var executed int32
	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", &executed)); err != nil {
		t.Fatal(err)
	}
	client := newFakeClient(func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{
			FinishReason: "length",
			Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID: "c1", Type: "function",
					Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"should-not-run"}`},
				}},
			},
		}, nil
	})
	ag := New(client, reg, nil, Options{SystemPrompt: "sys"})
	_, err := ag.Run(context.Background(), "执行工具")
	if err == nil || !strings.Contains(err.Error(), "不完整") || !strings.Contains(err.Error(), "length") {
		t.Fatalf("期望因 finish_reason=length 拒绝执行，实际 err=%v", err)
	}
	if atomic.LoadInt32(&executed) != 0 {
		t.Fatalf("模型输出不完整时不应执行任何工具，实际执行 %d 次", executed)
	}
}

func TestAgentRecoversFromLengthTruncationAndStopsOnContentFilter(t *testing.T) {
	var executed int32
	reg := tool.NewRegistry()
	if err := reg.Register(echoTool("echo", &executed)); err != nil {
		t.Fatal(err)
	}
	turn := 0
	sawRetryHint := false
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		if turn == 1 {
			return &llm.ChatResponse{
				FinishReason: "length",
				Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID: "c1", Type: "function",
						Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"truncated"}`},
					}},
				},
			}, nil
		}
		if turn == 2 {
			tail := req.Messages[len(req.Messages)-1].Content
			if strings.Contains(tail, "finish_reason=length") && strings.Contains(tail, "缩小单次输出粒度") {
				sawRetryHint = true
			}
			return &llm.ChatResponse{
				FinishReason: "tool_calls",
				Message: llm.Message{
					Role: llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{
						ID: "c2", Type: "function",
						Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"ok"}`},
					}},
				},
			}, nil
		}
		return &llm.ChatResponse{Message: submit("恢复完成")}, nil
	})
	var events []Event
	ag := New(client, reg, nil, Options{SystemPrompt: "sys", MaxTurns: 5, OnEvent: func(ev Event) { events = append(events, ev) }})
	res, err := ag.Run(context.Background(), "写长文档")
	if err != nil || res.FinalText != "恢复完成" {
		t.Fatalf("期望从单次 length 截断恢复: res=%+v err=%v", res, err)
	}
	if !sawRetryHint || atomic.LoadInt32(&executed) != 1 || !hasEvent(events, EventBatchRejected) {
		t.Fatalf("恢复行为不符合预期: sawRetryHint=%v executed=%d", sawRetryHint, atomic.LoadInt32(&executed))
	}

	// content_filter 仍应立即失败，不走软重试。
	filterCalls := 0
	filterClient := newFakeClient(func(_ context.Context, _ *llm.ChatRequest) (*llm.ChatResponse, error) {
		filterCalls++
		return &llm.ChatResponse{FinishReason: "content_filter", Message: llm.Message{Role: llm.RoleAssistant, Content: "blocked"}}, nil
	})
	ag2 := New(filterClient, reg, nil, Options{SystemPrompt: "sys", MaxTurns: 5})
	if _, err := ag2.Run(context.Background(), "测试过滤"); err == nil || !strings.Contains(err.Error(), "content_filter") || filterCalls != 1 {
		t.Fatalf("content_filter 应立即失败且不重试: err=%v calls=%d", err, filterCalls)
	}
}

func TestAgentTurnBudgetWarningOnlyInFinalTenPercent(t *testing.T) {
	reg := tool.NewRegistry()
	_ = reg.Register(echoTool("echo", nil))
	turn := 0
	var warnedTurns []int
	var sawFinalFinishDirective bool
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		turn++
		tail := req.Messages[len(req.Messages)-1].Content
		if strings.Contains(tail, "[轮次预算提醒]") {
			warnedTurns = append(warnedTurns, turn)
		}
		if turn == 10 && strings.Contains(tail, "最后一轮") && strings.Contains(tail, "立即单独调用 finish") {
			sawFinalFinishDirective = true
		}
		if turn == 10 {
			return &llm.ChatResponse{Message: submit("在第 10 轮收口")}, nil
		}
		return &llm.ChatResponse{Message: llm.Message{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{
				ID: fmt.Sprintf("c%d", turn), Type: "function",
				Function: llm.FunctionCall{Name: "echo", Arguments: `{"text":"step"}`},
			}},
		}}, nil
	})
	ag := New(client, reg, nil, Options{SystemPrompt: "sys", MaxTurns: 10})
	res, err := ag.Run(context.Background(), "推进十轮")
	if err != nil || res.FinalText != "在第 10 轮收口" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// MaxTurns=10 时 10% 为 1 轮，仅在第 10 轮提示，前 9 轮静默。
	if len(warnedTurns) != 1 || warnedTurns[0] != 10 {
		t.Fatalf("期望仅在最后 10%% 轮次提醒（[10]），实际=%v", warnedTurns)
	}
	if !sawFinalFinishDirective {
		t.Fatal("最后一轮缺少明确要求立即调用 finish 的强收口提示")
	}
}

func TestAgentMicroCompactLowWaterTriggersLevel2(t *testing.T) {
	// 验证：当一级微压缩仅把估算略微压到阈值以下（仍在阈值 75% 以上）时，
	// 不应停在高水位悬崖边抖动，而应继续触发二级 LLM 摘要。
	mgr := contextmgr.New()
	mgr.AppendUser("整理长日志")
	// 塞入 1 条刚好 >2000 字符的工具回执 + 若干条短助手消息，使微压缩后仅释放一小部分
	mgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash"}}}})
	_ = mgr.AppendToolResult("c1", "bash", "首部"+strings.Repeat("日志片段。", 450)+"尾部")
	for i := 0; i < 6; i++ {
		mgr.Append(&llm.Message{Role: llm.RoleAssistant, Content: fmt.Sprintf("第%d轮分析：%s", i, strings.Repeat("短消息累积内容。", 40))})
	}
	reg := tool.NewRegistry()
	for _, tl := range contextmgr.Tools(mgr) {
		_ = reg.Register(tl)
	}
	summarizeCalls := 0
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == SummarizeSystemPrompt {
			summarizeCalls++
			return &llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "阶段摘要"}}, nil
		}
		return &llm.ChatResponse{Message: submit("done")}, nil
	})
	ag := New(client, reg, mgr, Options{
		SystemPrompt:          "sys",
		AutoCompactKeepRecent: 1,
	})
	// 计算微压缩后的总估算，将阈值设在微压缩后估算的 ~105%（使微压缩后仍 >= 75% 低水位，而微压缩前 >= 阈值）
	preCopy := mgr.CloneInherited()
	preTokens := contextmgr.EstimateTokens(preCopy.Messages())
	preCopy.MicroCompact(1, true)
	postTokens := contextmgr.EstimateTokens(preCopy.Messages())
	staticSys := ag.staticSystemPrompt(true, false, nil)
	overhead := turnOverhead(staticSys, "", ag.turnSpecs(false, false, true, nil), nil)
	if preTokens <= postTokens {
		t.Fatalf("expected MicroCompact to save tokens: pre=%d post=%d", preTokens, postTokens)
	}
	// 让 threshold 恰好落在 (postTokens+overhead, preTokens+overhead) 且 postTokens+overhead >= threshold*75/100
	threshold := postTokens + overhead + (preTokens-postTokens)/3
	if postTokens+overhead < threshold*75/100 {
		threshold = (postTokens+overhead)*100/90
	}
	ag.opts.AutoCompactTokens = threshold

	if _, err := ag.Run(context.Background(), "继续"); err != nil {
		t.Fatal(err)
	}
	if summarizeCalls != 1 {
		t.Fatalf("微压缩后仍高于 75%% 低水位时应继续触发二级摘要，summarizeCalls=%d", summarizeCalls)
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
		Worker:       true,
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
