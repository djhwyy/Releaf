package agent

import (
	"context"
	"encoding/json"
	"github.com/djhwyy/Releaf/pkg/tool"
	"strings"
	"testing"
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
