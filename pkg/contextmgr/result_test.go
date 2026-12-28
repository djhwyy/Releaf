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
	const half = 500000
	raw := "首🙂头" + strings.Repeat("x", half) + "中🙂间" + strings.Repeat("y", half) + "末🙂尾"
	const midOffset = 3 + half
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
		if msgs[1].Content != small || msgs[2].ToolCallID != "b" || len(msgs[2].Content) > 2048 || !strings.Contains(msgs[2].Content, `"ref":"r1","result":2`) {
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
		got := FormatTranscript(mgr.Messages())
		if len(got) > len(small)+2560 || strings.Contains(got, "中🙂间") {
			t.Fatal("工作视图泄入大结果中间正文")
		}
		if !strings.Contains(got, "首🙂头") || !strings.Contains(got, "末🙂尾") || !strings.Contains(got, "省略中间") {
			t.Fatalf("大结果预览未同时保留首尾 256 字: %s", got)
		}
		slot := 2
		page, err := mgr.read(readArgs{Ref: 1, Result: &slot, Offset: midOffset, Limit: 3})
		if err != nil || !strings.HasSuffix(page, "\n中🙂间") {
			t.Fatal(page, err)
		}
	}
}

func TestOversizedUserMessageProjectionAndRead(t *testing.T) {
	m := New()
	const half = 20000
	raw := "用户首🙂头" + strings.Repeat("a", half) + "用户中🙂间" + strings.Repeat("b", half) + "用户末🙂尾"
	m.AppendUser(raw)
	// 未触发微压缩（以及作为最新请求时）必须完整展示，不无条件折叠。
	if got := m.Messages()[0].Content; got != raw {
		t.Fatal("最新或未压缩的超长用户原话不应被无条件折叠")
	}
	assistant(m, "收到，正在排查")
	m.AppendUser("补充：再查下一步")
	// 无 context_read 能力（allowFoldUser=false）时不折叠用户消息。
	if _, ok := m.MicroCompact(1, false); ok {
		t.Fatal("allowFoldUser=false 时不应折叠用户消息")
	}
	// 落出保留窗口且允许折叠用户消息时，一级微压缩折叠为首尾预览。
	if mut, ok := m.MicroCompact(1, true); !ok || mut.Action != "micro_compact" {
		t.Fatalf("期望微压缩折叠较早的超长用户消息: ok=%v mut=%+v", ok, mut)
	}
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	recovered := New()
	if err := recovered.Restore(data); err != nil {
		t.Fatal(err)
	}
	for _, mgr := range []*Manager{m, recovered} {
		msgs := mgr.Messages()
		if len(msgs) != 3 || msgs[0].Role != llm.RoleUser {
			t.Fatalf("unexpected msgs: %+v", msgs)
		}
		got := msgs[0].Content
		if !strings.Contains(got, "超长用户原话已归档") || !strings.Contains(got, "用户首🙂头") || !strings.Contains(got, "用户末🙂尾") || strings.Contains(got, "用户中🙂间") {
			t.Fatalf("超长用户原话投影异常: %s", got)
		}
		if len(got) > 2560 {
			t.Fatalf("超长用户原话投影过长: %d", len(got))
		}
		// 通过 context_read 仍可回读中间原文
		page, err := mgr.read(readArgs{Ref: 1, Offset: 9 + 5 + half, Limit: 5})
		if err != nil || !strings.Contains(page, "用户中🙂间") {
			t.Fatalf("回读超长用户原文失败: %q err=%v", page, err)
		}
	}
}
