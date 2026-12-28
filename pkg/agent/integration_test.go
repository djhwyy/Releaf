package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
	"github.com/djhwyy/Releaf/pkg/tool/builtin"
)

// TestEndToEndWithOpenAIClient 串起真实 OpenAI 兼容 HTTP 客户端、内置工具、上下文控制工具与 agent loop。
func TestEndToEndWithOpenAIClient(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var step int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("invalid request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch atomic.AddInt32(&step, 1) {
		case 1:
			// 第一轮：工具列表应包含内置工具和上下文控制工具
			toolSet := map[string]bool{}
			for _, tl := range body.Tools {
				toolSet[tl.Function.Name] = true
			}
			for _, want := range []string{"read_file", "glob", "grep", "bash", "context_inspect", "context_edit", "context_read"} {
				if !toolSet[want] {
					t.Errorf("缺少工具 %s", want)
				}
			}
			fmt.Fprint(w, `{
				"choices":[{"message":{"role":"assistant","content":"先读文件","tool_calls":[{
					"id":"call_read","type":"function",
					"function":{"name":"read_file","arguments":"{\"path\":\"hello.txt\"}"}
				}]},"finish_reason":"tool_calls"}]
			}`)
		case 2:
			// 第二轮：应能看到 read_file 的真实结果
			last := body.Messages[len(body.Messages)-2]
			if last.Role != "tool" || last.ToolCallID != "call_read" || !strings.Contains(last.Content, "hello world") {
				t.Errorf("unexpected tool result message: %+v", last)
			}
			fmt.Fprint(w, `{
				"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{
					"id":"call_pivot","type":"function",
					"function":{"name":"context_edit","arguments":"{\"base\":\"fresh\",\"include\":[\"r2\"],\"summary\":\"切换到方案B完成任务\"}"}
				}]},"finish_reason":"tool_calls"}]
			}`)
		case 3:
			var evidence, note bool
			for _, msg := range body.Messages {
				if msg.Role == "tool" && msg.ToolCallID == "call_read" && strings.Contains(msg.Content, "hello world") {
					evidence = true
				}
				if msg.Role == "assistant" && strings.Contains(msg.Content, "切换到方案B完成任务") {
					note = true
				}
			}
			if !evidence || !note || body.Messages[1].Role != "user" {
				t.Errorf("重组后缺少原始证据、用户任务或助手摘要：%+v", body.Messages)
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"f","type":"function","function":{"name":"finish","arguments":"{\"answer\":\"已按方案B完成\"}"}}]},"finish_reason":"tool_calls"}]}`)
		default:
			t.Errorf("unexpected extra model call #%d", step)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := llm.NewOpenAIClient(llm.OpenAIConfig{BaseURL: srv.URL, Model: "test-model"})
	reg := tool.NewRegistry()
	if err := builtin.RegisterAll(reg, dir); err != nil {
		t.Fatal(err)
	}
	mgr := contextmgr.New()
	for _, ct := range contextmgr.Tools(mgr) {
		if err := reg.Register(ct); err != nil {
			t.Fatal(err)
		}
	}

	var events []agent.Event
	ag := agent.New(client, reg, mgr, agent.Options{
		SystemPrompt:      agent.DefaultSystemPrompt(dir),
		OnEvent:           func(ev agent.Event) { events = append(events, ev) },
		AutoCompactTokens: 100000,
	})
	res, err := ag.Run(context.Background(), "读取 hello.txt 并完成任务")
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.FinalText != "已按方案B完成" || res.Turns != 3 {
		t.Fatalf("result = %+v", res)
	}
	if atomic.LoadInt32(&step) != 3 {
		t.Fatalf("model calls = %d", step)
	}

	sawPivot := false
	for _, ev := range events {
		if ev.Type == agent.EventContextChanged && ev.Action == "edit" && ev.ViewVersion == 1 {
			sawPivot = true
		}
	}
	if !sawPivot {
		t.Fatalf("缺少 pivot 事件: %+v", events)
	}
}
