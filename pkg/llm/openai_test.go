package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAttemptTimeoutAndIncompleteStream(t *testing.T) {
	for _, mode := range []string{"stall", "eof", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if requests.Add(1) == 1 {
					fmt.Fprintln(w, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"bad","name":"finish","arguments":"{}"}}`)
					w.(http.Flusher).Flush()
					if mode == "cancel" {
						cancel()
					}
					if mode != "eof" {
						<-r.Context().Done()
					}
					return
				}
				fmt.Fprintln(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)
			}))
			defer srv.Close()
			c := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, WireAPI: WireAPIResponses, RequestTimeout: 250 * time.Millisecond, MaxRetries: 1, RetryBackoff: time.Millisecond})
			r, err := c.StreamChat(ctx, &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "test"}}}, nil)
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) || requests.Load() != 1 || r != nil {
					t.Fatal(requests.Load(), r, err)
				}
			} else if err != nil || requests.Load() != 2 || r.Message.Content != "ok" || len(r.Message.ToolCalls) > 0 {
				t.Fatal(requests.Load(), r, err)
			}
		})
	}
}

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

func TestOpenAICachedTokensParsing(t *testing.T) {
	// 1. 非流式：标准 prompt_tokens_details.cached_tokens
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1000,"completion_tokens":50,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":800}}
		}`)
	}))
	defer srv.Close()
	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m"})
	resp, err := client.Chat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage.PromptTokens != 1000 || resp.Usage.CachedTokens != 800 || resp.Usage.CompletionTokens != 50 || resp.Usage.TotalTokens != 1050 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}

	// 2. 流式：兼容 prompt_cache_hit_tokens
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":10,\"total_tokens\":510,\"prompt_cache_hit_tokens\":400}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv2.Close()
	client2 := NewOpenAIClient(OpenAIConfig{BaseURL: srv2.URL, Model: "m"})
	resp2, err := client2.StreamChat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp2.Usage.PromptTokens != 500 || resp2.Usage.CachedTokens != 400 || resp2.Usage.TotalTokens != 510 {
		t.Fatalf("unexpected stream usage: %+v", resp2.Usage)
	}
}

func TestStreamOptionsIncludeUsageAndFallback(t *testing.T) {
	var calls int32
	var sawIncludeUsage []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var body struct {
			Stream        bool `json:"stream"`
			StreamOptions *struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		hasOpt := body.StreamOptions != nil && body.StreamOptions.IncludeUsage
		sawIncludeUsage = append(sawIncludeUsage, hasOpt)
		if hasOpt {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"unknown field: stream_options","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok-%d\"},\"finish_reason\":\"stop\"}]}\n\n", n)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m", MaxRetries: 1, RetryBackoff: time.Millisecond})
	// 第一次调用：默认带 stream_options -> 遇 400 自动降级重试成功
	resp1, err := client.StreamChat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, nil)
	if err != nil || resp1.Message.Content != "ok-2" {
		t.Fatalf("first stream call failed: resp=%+v err=%v", resp1, err)
	}
	// 第二次调用：记住降级标记，直接不再发送 stream_options（仅 1 次 HTTP 请求）
	resp2, err := client.StreamChat(context.Background(), &ChatRequest{Messages: []Message{{Role: RoleUser, Content: "hi2"}}}, nil)
	if err != nil || resp2.Message.Content != "ok-3" {
		t.Fatalf("second stream call failed: resp=%+v err=%v", resp2, err)
	}
	if len(sawIncludeUsage) != 3 || !sawIncludeUsage[0] || sawIncludeUsage[1] || sawIncludeUsage[2] {
		t.Fatalf("unexpected stream_options sequence: %v", sawIncludeUsage)
	}
}

func TestChatCompletionsMultimodalToolAndUserImages(t *testing.T) {
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		captured = body.Messages
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"seen"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	client := NewOpenAIClient(OpenAIConfig{BaseURL: srv.URL, Model: "m"})
	_, err := client.Chat(context.Background(), &ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Content: "看这张用户图", Images: []ImagePart{{DataURL: "data:image/png;base64,AAA", Detail: "high"}}},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "c1", Type: "function", Function: FunctionCall{Name: "view_image", Arguments: `{"path":"a.png"}`}}}},
			{Role: RoleTool, ToolCallID: "c1", Name: "view_image", Content: "已加载图片 a.png", Images: []ImagePart{{DataURL: "data:image/png;base64,BBB", Detail: "auto"}}},
			{Role: RoleUser, Content: "[运行时上下文]"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 期望：user(多模态) -> assistant(tool_calls) -> tool(纯文本回执) -> 伴随 user(工具图片) -> user(运行时上下文)
	if len(captured) != 5 {
		t.Fatalf("captured len = %d: %+v", len(captured), captured)
	}
	if _, ok := captured[0]["content"].([]any); !ok {
		t.Fatalf("user multimodal message should use array content: %+v", captured[0])
	}
	if toolStr, ok := captured[2]["content"].(string); !ok || toolStr != "已加载图片 a.png" {
		t.Fatalf("tool message content must stay string in chat_completions: %+v", captured[2])
	}
	if captured[3]["role"] != "user" {
		t.Fatalf("companion image message must be user role: %+v", captured[3])
	}
	parts, ok := captured[3]["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("companion image parts = %+v", captured[3]["content"])
	}
}
