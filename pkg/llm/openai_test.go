package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestChatToolCallParsingAndWireFormat(t *testing.T) {
	var gotBody map[string]any
	var gotAuth string
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"choices":[{
				"message":{
					"role":"assistant",
					"content":"",
					"reasoning_content":"先看一下文件",
					"tool_calls":[{
						"id":"call_1",
						"type":"function",
						"function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}
					}]
				},
				"finish_reason":"tool_calls"
			}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
		}`)
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "test-key",
		Model:   "test-model",
	})
	resp, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleSystem, Content: "sys"},
			{Role: RoleUser, Content: "hi"},
			{Role: RoleAssistant, Content: "prev", ReasoningContent: "不应回传的思考", ToolCalls: []ToolCall{{
				ID: "old", Type: "function", Function: FunctionCall{Name: "x", Arguments: "{}"},
			}}},
			{Role: RoleTool, ToolCallID: "old", Content: "result"},
		},
		Tools: []ToolSpec{{
			Name:        "read_file",
			Description: "read",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		}},
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}

	if gotAuth != "Bearer test-key" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("unexpected path: %q", gotPath)
	}

	// 校验请求体：model 来自配置，reasoning_content 不应回传，tools 被转换为 function 包装。
	if gotBody["model"] != "test-model" {
		t.Fatalf("model = %v", gotBody["model"])
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages len = %d", len(msgs))
	}
	assistant, _ := msgs[2].(map[string]any)
	if _, exists := assistant["reasoning_content"]; exists {
		t.Fatalf("reasoning_content 不应回传给模型接口: %v", assistant)
	}
	if !strings.Contains(fmt.Sprint(assistant["tool_calls"]), "old") {
		t.Fatalf("assistant tool_calls 丢失: %v", assistant)
	}
	tools, _ := gotBody["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools len = %d", len(tools))
	}
	toolDef, _ := tools[0].(map[string]any)
	if toolDef["type"] != "function" {
		t.Fatalf("tool type = %v", toolDef["type"])
	}

	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls)
	}
	if resp.Message.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("unexpected args: %q", resp.Message.ToolCalls[0].Function.Arguments)
	}
	if resp.Message.ReasoningContent != "先看一下文件" {
		t.Fatalf("reasoning = %q", resp.Message.ReasoningContent)
	}
	if resp.FinishReason != "tool_calls" || resp.Usage.TotalTokens != 15 {
		t.Fatalf("unexpected resp metadata: %+v", resp)
	}
}

func TestChatContentArrayCompatibility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":[{"type":"text","text":"hello"},{"type":"text","text":"world"}]}}]}`)
	}))
	defer srv.Close()
	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m"})
	resp, err := client.Chat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if resp.Message.Content != "hello\nworld" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
}

func TestStreamChatAssemblesDeltasAndToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		if body["stream"] != true {
			t.Errorf("stream should be true, body=%s", string(data))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			`{"choices":[{"delta":{"role":"assistant","reasoning_content":"想"}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"一下","content":"我来"}}]}`,
			`{"choices":[{"delta":{"content":"看看","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.txt\"}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"list_files","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m"})
	var content, reasoning strings.Builder
	resp, err := client.StreamChat(context.Background(), &ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	}, func(d StreamDelta) {
		content.WriteString(d.Content)
		reasoning.WriteString(d.ReasoningContent)
	})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if content.String() != "我来看看" {
		t.Fatalf("content deltas = %q", content.String())
	}
	if reasoning.String() != "想一下" {
		t.Fatalf("reasoning deltas = %q", reasoning.String())
	}
	if resp.Message.Content != "我来看看" || resp.Message.ReasoningContent != "想一下" {
		t.Fatalf("unexpected message: %+v", resp.Message)
	}
	if len(resp.Message.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", resp.Message.ToolCalls)
	}
	if resp.Message.ToolCalls[0].ID != "call_1" || resp.Message.ToolCalls[0].Function.Name != "read_file" || resp.Message.ToolCalls[0].Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("tool call 0 = %+v", resp.Message.ToolCalls[0])
	}
	if resp.Message.ToolCalls[1].ID != "call_2" || resp.Message.ToolCalls[1].Function.Name != "list_files" {
		t.Fatalf("tool call 1 = %+v", resp.Message.ToolCalls[1])
	}
	if resp.FinishReason != "tool_calls" || resp.Usage.TotalTokens != 7 {
		t.Fatalf("metadata = %+v", resp)
	}
}

func TestStreamChatJSONFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"直接返回 JSON"}}]}`)
	}))
	defer srv.Close()
	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m"})
	var got string
	resp, err := client.StreamChat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d StreamDelta) {
		got += d.Content
	})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if got != "直接返回 JSON" || resp.Message.Content != "直接返回 JSON" {
		t.Fatalf("got=%q resp=%q", got, resp.Message.Content)
	}
}

func TestRetryOnServerError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":{"message":"boom","type":"server_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m", MaxRetries: 2, RetryBackoff: time.Millisecond})
	resp, err := client.Chat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if resp.Message.Content != "ok" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestNoRetryOnBadRequest(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"bad_key"}}`)
	}))
	defer srv.Close()
	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m", MaxRetries: 3, RetryBackoff: time.Millisecond})
	_, err := client.Chat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("expected *APIError, got %T: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest || !strings.Contains(apiErr.Error(), "invalid api key") {
		t.Fatalf("unexpected error: %+v", apiErr)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("400 不应重试, calls = %d", calls)
	}
}
