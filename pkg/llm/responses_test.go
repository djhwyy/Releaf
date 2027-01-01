package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponsesClientChatToolCall(t *testing.T) {
	var gotPath, gotAuth, gotAgent string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAgent = r.Header.Get("agent-name")
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("request body invalid: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status":"completed",
			"output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"bash","arguments":"{\"command\":\"echo hi\"}"}],
			"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}
		}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{
		BaseURL:      srv.URL + "/v1",
		APIKey:       "sk-test",
		Model:        "gpt-test",
		WireAPI:      "responses",
		ExtraHeaders: map[string]string{"agent-name": "test-agent"},
	})
	resp, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleSystem, Content: "sys prompt"},
			{Role: RoleUser, Content: "hi"},
		},
		Tools: []ToolSpec{{Name: "bash", Description: "run", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}},
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if gotPath != "/v1/responses" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-test" || gotAgent != "test-agent" {
		t.Fatalf("headers auth=%q agent=%q", gotAuth, gotAgent)
	}
	if gotBody["instructions"] != "sys prompt" {
		t.Fatalf("instructions = %v", gotBody["instructions"])
	}
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v", gotBody["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["strict"] != false {
		t.Fatalf("Responses 工具必须显式发送 strict:false，实际为 %#v", tool["strict"])
	}
	if tool["type"] != "function" || tool["name"] != "bash" || tool["description"] != "run" {
		t.Fatalf("tool = %#v", tool)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "call_1" || resp.Message.ToolCalls[0].Function.Name != "bash" || resp.Message.ToolCalls[0].Function.Arguments != `{"command":"echo hi"}` {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	if resp.FinishReason != "tool_calls" || resp.Usage.TotalTokens != 15 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestResponsesClientFollowupInputMapping(t *testing.T) {
	var input []any
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		if raw, ok := body["input"].([]any); ok {
			input = raw
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gpt-test", WireAPI: "responses"})
	resp, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleSystem, Content: "sys"},
			{Role: RoleUser, Content: "question"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Function: FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}}},
			{Role: RoleTool, ToolCallID: "call_1", Content: "file-a"},
		},
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if resp.Message.Content != "done" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
	if len(input) != 3 {
		t.Fatalf("input items = %d: %#v", len(input), input)
	}
	callItem := input[1].(map[string]any)
	if callItem["type"] != "function_call" || callItem["call_id"] != "call_1" || callItem["name"] != "bash" || callItem["arguments"] != `{"command":"ls"}` {
		t.Fatalf("function_call item = %#v", callItem)
	}
	outItem := input[2].(map[string]any)
	if outItem["type"] != "function_call_output" || outItem["call_id"] != "call_1" || outItem["output"] != "file-a" {
		t.Fatalf("function_call_output item = %#v", outItem)
	}
	userItem := input[0].(map[string]any)
	if userItem["type"] != "message" || userItem["role"] != "user" {
		t.Fatalf("user item = %#v", userItem)
	}
}

func TestResponsesClientStream(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		w.Header().Set("Content-Type", "text/event-stream")
		sse := strings.Join([]string{
			"event: response.output_item.added",
			`data: {"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":""},"output_index":0}`,
			"event: response.function_call_arguments.delta",
			`data: {"type":"response.function_call_arguments.delta","delta":"{\"command\":","item_id":"fc_1","output_index":0}`,
			"event: response.function_call_arguments.delta",
			`data: {"type":"response.function_call_arguments.delta","delta":"\"echo hi\"}","item_id":"fc_1","output_index":0}`,
			"event: response.output_item.done",
			`data: {"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"command\":\"echo hi\"}"},"output_index":0}`,
			"event: response.completed",
			`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"bash","arguments":"{\"command\":\"echo hi\"}"}],"usage":{"input_tokens":20,"output_tokens":6,"total_tokens":26}}}`,
			"data: [DONE]",
			"",
		}, "\n")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gpt-test", WireAPI: "responses"})
	resp, err := client.StreamChat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleSystem, Content: "sys"}, {Role: RoleUser, Content: "hi"}},
	}, func(StreamDelta) {})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if body["stream"] != true {
		t.Fatalf("stream = %v", body["stream"])
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	tc := resp.Message.ToolCalls[0]
	if tc.ID != "call_1" || tc.Function.Name != "bash" || tc.Function.Arguments != `{"command":"echo hi"}` {
		t.Fatalf("tool call = %+v", tc)
	}
	if resp.Usage.TotalTokens != 26 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestResponsesClientStreamText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sse := strings.Join([]string{
			"event: response.output_text.delta",
			`data: {"type":"response.output_text.delta","delta":"你"}`,
			"event: response.output_text.delta",
			`data: {"type":"response.output_text.delta","delta":"好"}`,
			"event: response.completed",
			`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"你好"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5,"input_tokens_details":{"cached_tokens":2}}}}`,
			"data: [DONE]",
			"",
		}, "\n")
		_, _ = w.Write([]byte(sse))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gpt-test", WireAPI: "responses"})
	var deltas []string
	resp, err := client.StreamChat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "say hi"}},
	}, func(d StreamDelta) {
		deltas = append(deltas, d.Content)
	})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if strings.Join(deltas, "") != "你好" {
		t.Fatalf("deltas = %v", deltas)
	}
	if resp.Message.Content != "你好" || resp.Usage.PromptTokens != 3 || resp.Usage.CachedTokens != 2 || resp.Usage.CompletionTokens != 2 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestResponsesNonStreamRejectsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_inc",
			"status":"incomplete",
			"incomplete_details":{"reason":"max_output_tokens"},
			"output":[
				{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"command\":\"rm -rf"}
			]
		}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gpt-test", WireAPI: "responses"})
	resp, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "test"}},
	})
	if err == nil || resp != nil {
		t.Fatalf("非流式 incomplete 响应不应返回成功或工具调用: resp=%+v err=%v", resp, err)
	}
	if !strings.Contains(err.Error(), "不完整") || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResponsesMultimodalFunctionCallOutput(t *testing.T) {
	var capturedInput []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []map[string]any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		capturedInput = body.Input
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"seen"}]}]}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gpt-test", WireAPI: "responses"})
	_, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Content: "看图"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: FunctionCall{Name: "view_image", Arguments: `{"path":"a.png"}`}}}},
			{Role: RoleTool, ToolCallID: "c1", Name: "view_image", Content: "已加载图片 a.png", Images: []ImagePart{{DataURL: "data:image/png;base64,CCC", Detail: "original"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(capturedInput) != 3 || capturedInput[2]["type"] != "function_call_output" {
		t.Fatalf("unexpected input: %+v", capturedInput)
	}
	outArr, ok := capturedInput[2]["output"].([]any)
	if !ok || len(outArr) != 2 {
		t.Fatalf("function_call_output.output should be array with text+image: %+v", capturedInput[2]["output"])
	}
	imgObj, ok := outArr[1].(map[string]any)
	if !ok || imgObj["type"] != "input_image" || imgObj["image_url"] != "data:image/png;base64,CCC" || imgObj["detail"] != "original" {
		t.Fatalf("unexpected input_image part: %+v", outArr[1])
	}
}

func TestResponsesReasoningItemRoundTripStreamingAndNonStreaming(t *testing.T) {
	var capturedInputs [][]map[string]any
	callNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callNum++
		var body struct {
			Input  []map[string]any `json:"input"`
			Stream bool             `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request %d: %v", callNum, err)
		}
		capturedInputs = append(capturedInputs, body.Input)
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"流式思考片段\"}\n\n"))
			_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"rs_stream\",\"type\":\"reasoning\",\"summary\":[],\"encrypted_content\":\"enc-stream-1\",\"content\":[{\"type\":\"reasoning_text\",\"text\":\"流式思考片段\"}]}}\n\n"))
			_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_2\",\"type\":\"function_call\",\"call_id\":\"c2\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if callNum == 1 {
			_, _ = w.Write([]byte(`{
				"id":"resp_1","status":"completed",
				"output":[
					{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc-1","content":[{"type":"reasoning_text","text":"先查 handler.go 确认入口"}]},
					{"id":"fc_1","type":"function_call","call_id":"c1","name":"read_file","arguments":"{\"path\":\"handler.go\"}"}
				]
			}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"resp_2","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"已完成"}]}]}`))
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "deepseek-test", WireAPI: "responses"})

	// 1. 非流式解析 reasoning item（含 encrypted_content 与 content）
	resp1, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "分析入口"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp1.Message.ReasoningContent != "先查 handler.go 确认入口" || len(resp1.Message.ReasoningItems) != 1 {
		t.Fatalf("reasoning 解析异常: content=%q items=%+v", resp1.Message.ReasoningContent, resp1.Message.ReasoningItems)
	}
	if resp1.Message.ReasoningItems[0].EncryptedContent != "enc-1" {
		t.Fatalf("缺少 encrypted_content: %+v", resp1.Message.ReasoningItems[0])
	}
	// llm.Message 序列化到事件流 JSONL 时不应重复写出 reasoning_items（快照由 storedMessage 单独持久化）
	if rawMsg, err := json.Marshal(resp1.Message); err != nil || strings.Contains(string(rawMsg), "reasoning_items") || strings.Contains(string(rawMsg), "enc-1") {
		t.Fatalf("llm.Message JSON 不应重复序列化 ReasoningItems: raw=%s err=%v", string(rawMsg), err)
	}

	// 2. 下一轮将 resp1.Message 与工具回执一起回传：应把 type=reasoning 置于 function_call 之前，不带 id 且保留 summary=[]
	_, err = client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Content: "分析入口"},
			resp1.Message,
			{Role: RoleTool, ToolCallID: "c1", Name: "read_file", Content: "package main"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(capturedInputs) != 2 || len(capturedInputs[1]) != 4 {
		t.Fatalf("期望 4 条 input(user, reasoning, function_call, function_call_output)，实际: %+v", capturedInputs)
	}
	reaItem := capturedInputs[1][1]
	if reaItem["type"] != "reasoning" || reaItem["encrypted_content"] != "enc-1" {
		t.Fatalf("reasoning 回传项异常: %+v", reaItem)
	}
	if _, hasID := reaItem["id"]; hasID {
		t.Fatalf("stateless Responses 回传不应携带服务端 reasoning id: %+v", reaItem)
	}
	if sumArr, ok := reaItem["summary"].([]any); !ok || len(sumArr) != 0 {
		t.Fatalf("reasoning.summary 应序列化为空数组 []: %#v", reaItem["summary"])
	}
	if capturedInputs[1][2]["type"] != "function_call" {
		t.Fatalf("reasoning 必须位于对应 function_call 之前: %+v", capturedInputs[1])
	}

	// 3. 流式无 response.completed 时，也应从 response.output_item.done 保真收集 ReasoningItems
	streamResp, err := client.StreamChat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "流式测试"}},
		Stream:   true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(streamResp.Message.ReasoningItems) != 1 || streamResp.Message.ReasoningItems[0].EncryptedContent != "enc-stream-1" || streamResp.Message.ReasoningContent != "流式思考片段" {
		t.Fatalf("流式 reasoning item 收集失败: %+v", streamResp.Message)
	}
}
