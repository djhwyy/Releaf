package contextmgr

import (
	"context"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
)

func TestLargeResultRoundTrip(t *testing.T) {
	m := New()
	small := strings.Repeat("A", inlineResultBytes)
	const offset = 10636262
	raw := strings.Repeat("x", offset) + "末🙂尾"
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "a", Function: llm.FunctionCall{Name: "lookup"}},
		{ID: "b", Function: llm.FunctionCall{Name: "lookup"}},
	}})
	for i, text := range []string{small, raw} {
		if err := m.AppendToolResult([]string{"a", "b"}[i], "lookup", text); err != nil {
			t.Fatal(err)
		}
	}
	assistant(m, "继续")
	_, changed, err := m.AutoCompact(context.Background(), 1, func(_ context.Context, msgs []*llm.Message) (string, error) {
		if msgs[1].Content != small || msgs[2].ToolCallID != "b" || len(msgs[2].Content) > 1024 || !strings.Contains(msgs[2].Content, `"ref":"r1","result":2`) {
			t.Fatal("摘要请求没有保留小结果及大结果的正确引用")
		}
		return "已查阅", nil
	})
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	edit(t, m, Edit{Include: []int{1}})
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	recovered := New()
	if err := recovered.Restore(data); err != nil {
		t.Fatal(err)
	}
	for _, mgr := range []*Manager{m, m.CloneInherited(), recovered} {
		if got := FormatTranscript(mgr.Messages()); len(got) > len(small)+2048 || strings.Contains(got, "末🙂尾") {
			t.Fatal("工作视图泄入大结果正文")
		}
		slot := 2
		page, err := mgr.read(readArgs{Ref: 1, Result: &slot, Offset: offset + 1, Limit: 2})
		if err != nil || !strings.HasSuffix(page, "\n🙂尾") {
			t.Fatal(page, err)
		}
	}
}
