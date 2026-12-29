package agent

import (
	"context"
	"encoding/json"
	"github.com/djhwyy/Releaf/pkg/tool"
	"strings"
	"testing"
	"time"
)

func TestJobsCancelAndRestoreInterrupted(t *testing.T) {
	ctx := context.Background()
	var s jobSet
	r := s.start(ctx, "example", "c", func(c context.Context) (tool.Result, error) { <-c.Done(); return tool.Result{}, c.Err() })
	var handle struct {
		ID string `json:"job_id"`
	}
	if err := json.Unmarshal([]byte(r.Content), &handle); err != nil {
		t.Fatal(err)
	}
	args := `{"job_id":"` + handle.ID + `"}`
	defer s.stop()
	var restored jobSet
	restored.restore(s.snapshot())
	if r := restored.control(ctx, "job_result", args); !r.IsError || !strings.Contains(r.Content, "结果未知") {
		t.Fatal(r)
	}
	s.control(ctx, "job_cancel", args)
	if r := s.control(ctx, "job_wait", args); !strings.Contains(r.Content, `"cancelled"`) {
		t.Fatal(r)
	}
	if s.notice() != "" {
		t.Fatal("cancelled job still gates final")
	}
}

func TestJobWaitMultiIDsAndProgressSummary(t *testing.T) {
	ctx := context.Background()
	var s jobSet
	releaseSlow := make(chan struct{})
	defer close(releaseSlow)
	slowDone := make(chan struct{})
	rSlow := s.start(ctx, "delegate_task", "c1", func(c context.Context) (tool.Result, error) {
		ReportJobActivity(c, "turn 3/60 · bash")
		close(slowDone)
		select {
		case <-releaseSlow:
		case <-c.Done():
		}
		return tool.TextResult("slow"), nil
	})
	<-slowDone
	rFast := s.start(ctx, "delegate_task", "c2", func(c context.Context) (tool.Result, error) {
		time.Sleep(20 * time.Millisecond)
		return tool.TextResult("fast"), nil
	})
	var hSlow, hFast struct {
		ID string `json:"job_id"`
	}
	_ = json.Unmarshal([]byte(rSlow.Content), &hSlow)
	_ = json.Unmarshal([]byte(rFast.Content), &hFast)
	defer s.stop()

	args, _ := json.Marshal(map[string]any{"job_ids": []string{hSlow.ID, hFast.ID}, "timeout_seconds": 300})
	res := s.control(ctx, "job_wait", string(args))
	if res.IsError {
		t.Fatalf("multi job_wait failed: %+v", res)
	}
	if !strings.Contains(res.Content, `"succeeded"`) || !strings.Contains(res.Content, "turn 3/60 · bash") {
		t.Fatalf("multi job_wait should return immediately on fast completion and include slow activity: %s", res.Content)
	}
}
