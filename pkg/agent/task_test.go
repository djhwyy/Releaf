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
	client := newFakeClient(func(context.Context, *llm.ChatRequest) (*llm.ChatResponse, error) {
		return &llm.ChatResponse{Message: llm.Message{Content: "任务已完成"}}, nil
	})
	var events []Event
	ready := false
	opts := Options{Streaming: true, MaxTurns: 2, OnEvent: func(e Event) { events = append(events, e) }, Task: &TaskOptions{Verify: func(context.Context) task.Check {
		if ready {
			return task.Check{Status: task.Complete}
		}
		return task.Check{Status: task.Repair, Reason: "缺 report.md"}
	}}}
	a := New(client, nil, nil, opts)
	r, err := a.Run(context.Background(), "交付报告")
	if !errors.Is(err, ErrTaskBlocked) || r.Task.Status != task.Blocked || hasEvent(events, EventDone) || hasEvent(events, EventTextDelta) || hasEvent(events, EventAssistantMessage) {
		t.Fatalf("未经验证的完成：%v %+v", err, r)
	}
	req := client.Requests()[1]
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
