package contextmgr

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
)

func TestReviewReadsCurrentAndArchivedTaskEvidence(t *testing.T) {
	m := New()
	m.AppendUser("旧任务")
	first := m.NextRef()
	m.AppendUser("本任务")
	m.Append(&llm.Message{Role: llm.RoleAssistant, Content: "旧方向证据"})
	if _, err := m.Edit(Edit{Exclude: []int{3}, Summary: "新方向"}); err != nil {
		t.Fatal(err)
	}
	tools := m.ReviewTools(first)
	call := func(i int, args string) string {
		r, e := tools[i].Execute(context.Background(), json.RawMessage(args))
		if e != nil {
			t.Fatal(e)
		}
		return r.Content
	}
	s := call(0, "{}")
	if strings.Contains(s, "旧任务") || strings.Contains(s, "旧方向") || !strings.Contains(s, "新方向") {
		t.Fatal(s)
	}
	if s := call(0, `{"archive":true}`); !strings.Contains(s, "r3") || strings.Contains(s, "旧任务") {
		t.Fatal(s)
	}
	if s := call(1, `{"ref":"r3"}`); !strings.Contains(s, "旧方向证据") {
		t.Fatal(s)
	}
	if _, e := tools[1].Execute(context.Background(), json.RawMessage(`{"ref":"r1"}`)); e == nil {
		t.Fatal("审查越过任务边界")
	}
}
