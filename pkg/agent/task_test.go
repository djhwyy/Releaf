package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/task"
)

func TestTaskRejectsPrematureFinishAndResumes(t *testing.T) {
	ready := false
	client := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
			v := `{"status":"needs_repair","reason":"缺 report.md"}`
			if ready {
				v = `{"status":"complete","reason":"已交付报告"}`
			}
			return &llm.ChatResponse{Message: llm.Message{Content: v}}, nil
		}
		return &llm.ChatResponse{Message: submit("任务已完成")}, nil
	})
	var events []Event
	opts := Options{Streaming: true, MaxTurns: 2, OnEvent: func(e Event) { events = append(events, e) }, Task: &TaskOptions{}}
	a := New(client, nil, nil, opts)
	r, err := a.Run(context.Background(), "交付报告")
	if !errors.Is(err, ErrTaskBlocked) || r.Task.Status != task.Blocked || hasEvent(events, EventDone) || hasEvent(events, EventTextDelta) || hasEvent(events, EventAssistantMessage) {
		t.Fatalf("未经验证的完成：%v %+v", err, r)
	}
	req := client.Requests()[2] // 第二次生产者请求，中间有一轮审查。
	if !strings.Contains(req.Messages[len(req.Messages)-1].Content, "缺 report.md") {
		t.Fatal("缺少修复反馈")
	}
	b, err := a.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	a = New(client, nil, nil, opts)
	if err := a.Restore(b); err != nil {
		t.Fatal(err)
	}
	ready = true
	r, err = a.Run(context.Background(), "继续")
	if err != nil || r.Task.Objective != "交付报告" || r.Task.Turns != 3 || r.Task.Checks != 3 || r.Task.Status != task.Complete || !hasEvent(events, EventDone) {
		t.Fatalf("断点恢复失败：%+v %v", r, err)
	}
}

func TestOnlyValidFinishStartsAcceptance(t *testing.T) {
	mixed := submit("未写入")
	mixed.ToolCalls = append(mixed.ToolCalls, llm.ToolCall{Function: llm.FunctionCall{Name: "write_file"}})
	bad := submit(" ")
	for _, tc := range []struct {
		name string
		seq  []llm.Message
		ok   bool
	}{
		{"拒绝后成功", []llm.Message{{Content: "接下来写文件"}, mixed, submit("最终答案")}, true},
		{"连续三次违规", []llm.Message{mixed, bad, {Content: "我准备好了"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns, checks, rejected, delivered int
			c := newFakeClient(func(_ context.Context, req *llm.ChatRequest) (*llm.ChatResponse, error) {
				if strings.HasPrefix(req.Messages[0].Content, reviewPrompt) {
					checks++
					return &llm.ChatResponse{Message: llm.Message{Content: `{"status":"complete","reason":"已回答"}`}}, nil
				}
				if turns >= len(tc.seq) {
					t.Fatal("未遵循重试上限")
				}
				last := req.Messages[len(req.Messages)-1].Content
				if turns > 0 && !strings.Contains(last, "上一") && !strings.Contains(last, "参数无效") {
					t.Fatal("缺少打回反馈")
				}
				m := tc.seq[turns]
				turns++
				return &llm.ChatResponse{Message: m}, nil
			})
			a := New(c, nil, nil, Options{Streaming: true, Task: &TaskOptions{}, OnEvent: func(e Event) {
				switch e.Type {
				case EventToolStart, EventTextDelta:
					t.Errorf("违规文本被展示或同批工具启动: %s", e.Type)
				case EventBatchRejected:
					rejected++
				case EventDone:
					delivered++
				}
			}})
			r, err := a.Run(context.Background(), "执行任务")
			if r.Turns != 3 || (err == nil) != tc.ok {
				t.Fatal(r, err)
			}
			if tc.ok {
				if checks != 1 || rejected != 2 || delivered != 1 || r.FinalText != "最终答案" {
					t.Fatal(r, checks, rejected, delivered)
				}
			} else if checks != 0 || delivered != 0 || rejected != 3 || !errors.Is(err, ErrTaskBlocked) || !strings.Contains(err.Error(), "未遵守结束协议") {
				t.Fatal(r, err, checks, rejected)
			}
		})
	}
}
