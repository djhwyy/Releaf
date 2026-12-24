package contextmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func assistant(m *Manager, text string) {
	m.Append(&llm.Message{Role: llm.RoleAssistant, Content: text})
}
func edit(t *testing.T, m *Manager, e Edit) Mutation {
	t.Helper()
	v, err := m.Edit(e)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// 模拟二十轮后放弃假设，保留早期样本，随后收到新的用户纠正。
func TestChangeDirectionAndRecoverEvidence(t *testing.T) {
	m := New()
	m.AppendUser("保留字段 sample_id")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c", Function: llm.FunctionCall{Name: "lookup", Arguments: "{}"}}}})
	if err := m.AppendToolResult("c", "lookup", "罕见样本 α-007"); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		assistant(m, fmt.Sprintf("缓存假设 %02d", i))
	}
	v := edit(t, m, Edit{Base: "fresh", Include: []int{2}, Summary: "缓存假设不成立，查输入格式"})
	msgs := m.Messages()
	if len(msgs) != 4 || msgs[0].Role != llm.RoleUser || msgs[1].ToolCalls[0].ID != "c" || msgs[2].Content != "罕见样本 α-007" || msgs[3].Role != llm.RoleAssistant {
		t.Fatal(msgs)
	}
	list, err := m.inspect(inspectArgs{Query: "缓存假设 19", SourceOf: 23})
	if err != nil || !strings.Contains(list, "r22 · 助手消息 缓存假设 19 | 已移出") {
		t.Fatal(list, err)
	}
	orig, err := m.read(readArgs{Ref: 22})
	if err != nil || !strings.Contains(orig, "缓存假设 19") {
		t.Fatal(orig, err)
	}
	m.AppendUser("纠正：输出 TSV")
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New()
	if err = restored.Restore(data); err != nil {
		t.Fatal(err)
	}
	edit(t, restored, Edit{Restore: v.Version})
	text := FormatTranscript(restored.Messages())
	if !strings.Contains(text, "缓存假设 19") || !strings.Contains(text, "纠正：输出 TSV") || strings.Contains(text, "查输入格式") {
		t.Fatal(text)
	}
	if len(m.Messages()) != 5 {
		t.Fatal("独立会话被修改")
	}
}

func TestInvalidEditAndSnapshotAreAtomic(t *testing.T) {
	m := New()
	m.AppendUser("原话")
	assistant(m, "记录")
	before, _ := m.Snapshot()
	for _, e := range []Edit{{Exclude: []int{2, 1}}, {Include: []int{20}}, {Include: []int{2}, Exclude: []int{2}}, {Restore: 1}, {Base: "missing"}} {
		if _, err := m.Edit(e); err == nil {
			t.Fatalf("非法编辑被接受: %+v", e)
		}
	}
	for _, data := range []string{`{"version":1}`, `{"version":2,"active":{"refs":[3]}}`, `{"version":2,"records":[{"messages":[{"role":"user","content":"不能丢"}]}]}`} {
		if err := m.Restore([]byte(data)); err == nil {
			t.Fatal(data)
		}
	}
	after, _ := m.Snapshot()
	if !bytes.Equal(before, after) || len(m.DrainMutations()) != 0 {
		t.Fatal("失败操作修改了视图")
	}
}

func TestCompactHonoursPinsAndRestoresOrder(t *testing.T) {
	m := New()
	m.AppendUser("用户")
	assistant(m, "精确证据")
	assistant(m, strings.Repeat("应该折叠的输出", 100))
	m.AppendUser("最新目标")
	edit(t, m, Edit{Include: []int{2}})
	before := FormatTranscript(m.Messages())
	_, _, err := m.AutoCompact(context.Background(), 1, func(context.Context, []*llm.Message) (string, error) { return "", errors.New("模型不可用") })
	if err == nil || FormatTranscript(m.Messages()) != before {
		t.Fatal("压缩失败后视图不一致")
	}
	v, ok, err := m.AutoCompact(context.Background(), 1, func(_ context.Context, msgs []*llm.Message) (string, error) {
		if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "应该折叠") {
			t.Fatal(msgs)
		}
		return "日志已核对", nil
	})
	if err != nil || !ok || v.TokensAfter >= v.TokensBefore {
		t.Fatal(v, err)
	}
	msgs := m.Messages()
	if msgs[1].Content != "精确证据" || msgs[2].Role != llm.RoleAssistant || msgs[3].Content != "最新目标" {
		t.Fatal(msgs)
	}
	compacted := slices.Clone(m.active.Refs)
	next := edit(t, m, Edit{Restore: v.Version})
	if FormatTranscript(m.Messages()) != before {
		t.Fatal("恢复旧视图失败")
	}
	edit(t, m, Edit{Restore: next.Version})
	if !slices.Equal(m.active.Refs, compacted) {
		t.Fatal("摘要的位置发生变化")
	}
}

func TestSearchCursorAndUnicodePages(t *testing.T) {
	m := New()
	for i := range 4 {
		assistant(m, fmt.Sprintf("样本甲乙丙%d", i))
	}
	page, _ := m.inspect(inspectArgs{Query: "样本", Limit: 2})
	if !strings.Contains(page, "下一页 before=r3") {
		t.Fatal(page)
	}
	assistant(m, "样本新记录")
	page, _ = m.inspect(inspectArgs{Query: "样本", Before: 3, Limit: 2})
	if strings.Contains(page, "新记录") || !strings.Contains(page, "样本甲乙丙0") {
		t.Fatal(page)
	}
	text := []rune(FormatTranscript(m.records[0].Messages))
	page, err := m.read(readArgs{Ref: 1, Offset: len(text) - 4, Limit: 2})
	if err != nil || !strings.HasSuffix(page, "乙丙") {
		t.Fatal(page, err)
	}
}

func TestInheritanceDuringBatchAndInterruptedSnapshot(t *testing.T) {
	m := New()
	m.AppendUser("父任务")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "edit", Function: llm.FunctionCall{Name: "context_edit"}},
		{ID: "child", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	edit(t, m, Edit{Summary: "新的方向"})
	if err := m.AppendToolResult("wrong", "context_edit", "错配"); err == nil {
		t.Fatal("接受了错配结果")
	}
	if err := m.AppendToolResult("edit", "context_edit", "内部回执"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(); err == nil {
		t.Fatal("不应持久化不完整的工具轮")
	}
	child := m.CloneInherited()
	if got := FormatTranscript(child.Messages()); strings.Contains(got, "内部回执") || !strings.Contains(got, "新的方向") {
		t.Fatal(got)
	}
	edit(t, child, Edit{Restore: 1})
	if strings.Contains(FormatTranscript(child.Messages()), "新的方向") || !strings.Contains(FormatTranscript(m.Messages()), "新的方向") {
		t.Fatal("父子视图不独立")
	}
	m.FinishPending()
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New()
	if err := restored.Restore(data); err != nil {
		t.Fatal(err)
	}
	msgs := restored.Messages()
	if result, summary := msgs[len(msgs)-2], msgs[len(msgs)-1]; result.ToolCallID != "child" || !strings.Contains(result.Content, "中断") || summary.Content != "[工作摘要]\n新的方向" {
		t.Fatal(msgs)
	}
}

func TestModelEditPreviewLabelsAndNamespaces(t *testing.T) {
	m := New()
	m.AppendUser("输出样本原文")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "a", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"sample"}`}},
		{ID: "b", Function: llm.FunctionCall{Name: "check_sample"}},
	}})
	m.AppendToolResult("a", "read_file", "证据")
	m.AppendToolResult("b", "check_sample", "通过")
	assistant(m, "旧假设")
	m.AppendUser("纠正：输出 TSV")
	reg := tool.NewRegistry()
	for _, tl := range Tools(m) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	call := func(name, args string) tool.Result { return reg.Execute(context.Background(), name, []byte(args)) }
	start, _ := m.Snapshot()
	for _, args := range []string{`{"exclude":["v2"]}`, `{"restore":"r2"}`, `{"exclude":[2]}`, `{"exclude":["r03"]}`, `{"exclude":["r4"]}`} {
		if !call("context_edit", args).IsError {
			t.Fatalf("错误引用应被拒绝：%s", args)
		}
	}
	label := m.label(2)
	if !strings.Contains(label, "r2 · 工具组(2)：read_file、check_sample") {
		t.Fatal(label)
	}
	if s := call("context_inspect", `{"query":"证据"}`).Content; !strings.Contains(s, label) {
		t.Fatal(s)
	}
	args := `{"base":"fresh","include":["r2"],"summary":"核对样本"`
	preview := call("context_edit", args+`,"preview":true}`)
	after, _ := m.Snapshot()
	if preview.IsError || !bytes.Equal(start, after) || len(m.pending) != 0 {
		t.Fatal(preview)
	}
	done := call("context_edit", args+`}`)
	for _, result := range []tool.Result{preview, done} {
		for _, s := range []string{label, "移出（1）：r3", "最初请求：r1", "最近请求：r4", "纠正：输出 TSV"} {
			if result.IsError || !strings.Contains(result.Content, s) {
				t.Fatal(result, s)
			}
		}
	}
	if !strings.Contains(done.Content, `restore="v1"`) || !strings.Contains(done.Content, "r5 · 助手摘要") {
		t.Fatal(done)
	}
	if result := call("context_edit", `{"restore":"v1"}`); result.IsError || !strings.Contains(FormatTranscript(m.Messages()), "旧假设") {
		t.Fatal(result)
	}
}
