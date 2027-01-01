package contextmgr

import (
	"bytes"
	"context"
	"encoding/json"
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
	for _, e := range []Edit{{Exclude: []int{1}}, {Include: []int{20}}, {Include: []int{2}, Exclude: []int{2}}, {Restore: 1}, {Base: "missing"}} {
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
	assistant(m, "旧方向假设")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "edit", Function: llm.FunctionCall{Name: "context_edit"}},
		{ID: "child", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	edit(t, m, Edit{Exclude: []int{2}, Summary: "新的方向"})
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

func TestEditRejectsSummaryOnlyWithoutViewChange(t *testing.T) {
	m := New()
	m.AppendUser("分析项目")
	assistant(m, "初步探索记录")
	beforeVersions := len(m.versions)
	beforeRecords := len(m.records)

	if _, err := m.Edit(Edit{Summary: "纯进度笔记"}); err == nil || !strings.Contains(err.Error(), "update_plan") {
		t.Fatalf("仅传 summary 且无视图变动时应拒绝: err=%v", err)
	}
	if _, err := m.Edit(Edit{Exclude: []int{1}, Summary: "只排除受保护用户原话"}); err == nil || !strings.Contains(err.Error(), "受保护的用户原话") {
		t.Fatalf("exclude 全部被跳过导致 0 变动时应拒绝: err=%v", err)
	}
	if len(m.versions) != beforeVersions || len(m.records) != beforeRecords {
		t.Fatalf("被拒绝的空编辑不应写入摘要或版本栈: versions=%d records=%d", len(m.versions), len(m.records))
	}
	// 配合实际移出或 base=fresh 时应正常生效。
	if _, err := m.Edit(Edit{Base: "fresh"}); err == nil || !strings.Contains(err.Error(), "agent_id") {
		t.Fatalf("base=fresh 且无 summary/include 时应拒绝盲清空: err=%v", err)
	}
	mut, err := m.Edit(Edit{Base: "fresh", Summary: "清理旧探索后的结论"})
	if err != nil || mut.Version != 1 {
		t.Fatalf("带 base=fresh 的编辑应成功: mut=%+v err=%v", mut, err)
	}
	// include / unpin / restore 仍不受瘦身限制，可正常执行。
	if _, err := m.Edit(Edit{Include: []int{2}}); err != nil {
		t.Fatalf("include 应允许执行: %v", err)
	}
	if _, err := m.Edit(Edit{Unpin: []int{2}}); err != nil {
		t.Fatalf("unpin 应允许执行: %v", err)
	}
	if _, err := m.Edit(Edit{Restore: 1}); err != nil {
		t.Fatalf("restore 应允许执行: %v", err)
	}
}

func TestContextEditSummaryDeduplicatedInProjection(t *testing.T) {
	m := New()
	m.AppendUser("排查项目")
	assistant(m, "旧探索记录")
	reg := tool.NewRegistry()
	for _, tl := range Tools(m) {
		if err := reg.Register(tl); err != nil {
			t.Fatal(err)
		}
	}
	previewSummary := "PREVIEW_ONLY_MARKER:" + strings.Repeat("预演摘要正文内容。", 40)
	longSummary := "COMMITTED_SUMMARY_ONCE:" + strings.Repeat("详细阶段结论内容。", 80)
	argsJSON, err := json.Marshal(map[string]any{"base": "fresh", "summary": longSummary})
	if err != nil {
		t.Fatal(err)
	}

	// 1. preview=true 不生成独立摘要记录，投影层应保留原 summary。
	previewArgs, _ := json.Marshal(map[string]any{"base": "fresh", "summary": previewSummary, "preview": true})
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "p1", Type: "function", Function: llm.FunctionCall{Name: "context_edit", Arguments: string(previewArgs)}}}})
	pRes := reg.Execute(context.Background(), "context_edit", previewArgs)
	if pRes.IsError {
		t.Fatalf("preview failed: %+v", pRes)
	}
	if err := m.AppendToolResult("p1", "context_edit", pRes.Content); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.Messages()[2].ToolCalls[0].Function.Arguments, "PREVIEW_ONLY_MARKER") {
		t.Fatal("preview 模式的 context_edit 不应折叠 summary 参数")
	}

	// 2. 实际提交生成独立摘要记录后，投影视图里只应在独立 [工作摘要] 消息出现 1 次。
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "e1", Type: "function", Function: llm.FunctionCall{Name: "context_edit", Arguments: string(argsJSON)}}}})
	eRes := reg.Execute(context.Background(), "context_edit", argsJSON)
	if eRes.IsError {
		t.Fatalf("context_edit failed: %+v", eRes)
	}
	if err := m.AppendToolResult("e1", "context_edit", eRes.Content); err != nil {
		t.Fatal(err)
	}
	transcript := FormatTranscript(m.Messages())
	if count := strings.Count(transcript, "COMMITTED_SUMMARY_ONCE"); count != 1 {
		t.Fatalf("工作视图中 summary 正文应只出现 1 次，实际 %d 次", count)
	}
	// 校验投影后的 arguments 仍是合法 JSON 且指向独立摘要记录。
	var editCallArgs map[string]any
	var foundCompact bool
	for _, msg := range m.Messages() {
		if len(msg.ToolCalls) == 1 && msg.ToolCalls[0].ID == "e1" {
			if err := json.Unmarshal([]byte(msg.ToolCalls[0].Function.Arguments), &editCallArgs); err != nil {
				t.Fatalf("折叠后的 arguments 必须是合法 JSON: %v", err)
			}
			if s, _ := editCallArgs["summary"].(string); strings.Contains(s, "独立摘要记录") {
				foundCompact = true
			}
		}
	}
	if !foundCompact {
		t.Fatalf("未在投影视图中折叠 context_edit 的 summary 参数: %+v", editCallArgs)
	}
	// 原始归档记录中的 arguments 必须保持完整不可变（供快照、context_read 与 UI 整理卡使用）。
	if !strings.Contains(m.records[3].Messages[0].ToolCalls[0].Function.Arguments, "COMMITTED_SUMMARY_ONCE") {
		t.Fatal("原始归档中的 context_edit arguments 不应被原地修改")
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

func TestInspectStatusFilterMatchSnippetAndUnpin(t *testing.T) {
	m := New()
	m.AppendUser("排查订单导出失败")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "c1", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`}},
		{ID: "c2", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"go test"}`}},
	}})
	if err := m.AppendToolResult("c1", "read_file", "普通文件正文"); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendToolResult("c2", "bash", strings.Repeat("前缀日志 ", 10)+"关键报错 MissingPriceField 发生在 CSV 导出"+strings.Repeat(" 后续日志", 10)); err != nil {
		t.Fatal(err)
	}
	assistant(m, strings.Repeat("需要归档的旧分析 ", 30))
	m.AppendUser("只看 CSV")

	edit(t, m, Edit{Include: []int{2}, Exclude: []int{3}})

	archived, err := m.inspect(inspectArgs{Status: "archived"})
	if err != nil || !strings.Contains(archived, "r3 ·") || strings.Contains(archived, "r2 ·") {
		t.Fatalf("archived filter = %q err=%v", archived, err)
	}
	pinned, err := m.inspect(inspectArgs{Status: "pinned"})
	if err != nil || !strings.Contains(pinned, "\nr2 ·") || strings.Contains(pinned, "\nr1 ·") || strings.Contains(pinned, "\nr3 ·") {
		t.Fatalf("pinned filter = %q err=%v", pinned, err)
	}
	if !strings.Contains(pinned, "固定记录=1") {
		t.Fatalf("inspect header missing pinned stats: %q", pinned)
	}
	if _, err := m.inspect(inspectArgs{Status: "unknown"}); err == nil {
		t.Fatal("invalid status should fail")
	}

	found, err := m.inspect(inspectArgs{Query: "missingpricefield"})
	if err != nil || !strings.Contains(found, "命中 result=2 offset=") || !strings.Contains(found, "MissingPriceField") {
		t.Fatalf("inspect match snippet = %q err=%v", found, err)
	}
	var slot, off int
	_, line, ok := strings.Cut(found, "命中 result=")
	if !ok {
		t.Fatalf("missing match line: %q", found)
	}
	if _, err := fmt.Sscanf(line, "%d offset=%d", &slot, &off); err != nil || slot != 2 || off <= 0 {
		t.Fatalf("bad match location: %q err=%v", line, err)
	}
	page, err := m.read(readArgs{Ref: 2, Result: &slot, Offset: off, Limit: 20})
	if err != nil || !strings.Contains(page, "MissingPriceField") {
		t.Fatalf("read at inspect offset failed: %q err=%v", page, err)
	}

	if _, err := m.Edit(Edit{Unpin: []int{3}}); err == nil {
		t.Fatal("unpin non-pinned record should fail")
	}
	edit(t, m, Edit{Unpin: []int{2}})
	if count, _ := m.PinnedStats(); count != 0 {
		t.Fatalf("expected 0 pins after unpin, got %d", count)
	}
	if !strings.Contains(FormatTranscript(m.Messages()), "MissingPriceField") {
		t.Fatal("unpin should keep record in active working view")
	}
	_, compacted, err := m.AutoCompact(context.Background(), 1, func(context.Context, []*llm.Message) (string, error) {
		return "已归档测试结果", nil
	})
	if err != nil || !compacted {
		t.Fatalf("unpinned record should be compactable: compacted=%v err=%v", compacted, err)
	}
}

func TestMicroCompactFoldUnfoldAndSnapshot(t *testing.T) {
	m := New()
	m.AppendUser("排查测试失败")
	bigToolOut := "开头标记A" + strings.Repeat("日志正文数据", 400) + "中间关键ERROR" + strings.Repeat("更多日志内容", 400) + "结尾标记Z"
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := m.AppendToolResult("c1", "bash", bigToolOut); err != nil {
		t.Fatal(err)
	}
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := m.AppendToolResult("c2", "bash", bigToolOut); err != nil {
		t.Fatal(err)
	}
	m.AppendUser("继续")
	// 固定 r3，保留最近 1 条 (r4)；只有 r2 应该被微压缩折叠。
	edit(t, m, Edit{Include: []int{3}})

	mut, ok := m.MicroCompact(1, true)
	if !ok || mut.Action != "micro_compact" || mut.TokensAfter >= mut.TokensBefore {
		t.Fatalf("MicroCompact failed: ok=%v mut=%+v", ok, mut)
	}
	msgs := m.Messages()
	if !strings.Contains(msgs[2].Content, "旧工具结果已折叠") || !strings.Contains(msgs[2].Content, "开头标记A") || !strings.Contains(msgs[2].Content, "结尾标记Z") || strings.Contains(msgs[2].Content, "中间关键ERROR") {
		t.Fatalf("r2 未按首尾预览折叠: %s", msgs[2].Content)
	}
	if !strings.Contains(msgs[4].Content, "中间关键ERROR") {
		t.Fatal("被固定的 r3 不应被折叠")
	}
	// 快照往返应保留折叠状态，原文仍可 context_read
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New()
	if err := restored.Restore(data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(restored.Messages()[2].Content, "旧工具结果已折叠") {
		t.Fatal("快照恢复后丢失折叠状态")
	}
	slot := 1
	readBack, err := restored.read(readArgs{Ref: 2, Result: &slot, Offset: 2000, Limit: 1000})
	if err != nil || !strings.Contains(readBack, "中间关键ERROR") {
		t.Fatalf("折叠后应仍可读取原文: %q err=%v", readBack, err)
	}
	// 显式 include 固定 r2 应自动解除折叠，展示完整正文
	edit(t, restored, Edit{Include: []int{2}})
	if !strings.Contains(restored.Messages()[2].Content, "中间关键ERROR") {
		t.Fatal("include 固定记录后应恢复完整展示")
	}
	// restore 回到折叠前版本也能还原
	edit(t, m, Edit{Restore: mut.Version})
	if !strings.Contains(m.Messages()[2].Content, "中间关键ERROR") {
		t.Fatal("restore 应能撤销微压缩")
	}

	// 一级折叠后再触发二级摘要：摘要模型应看到 <=32KB 工具回执的完整中间原文，而不是折叠预览
	if _, ok := m.MicroCompact(1, true); !ok {
		t.Fatal("expected MicroCompact to fold r2 again")
	}
	if strings.Contains(m.Messages()[2].Content, "中间关键ERROR") {
		t.Fatal("工作视图中的 r2 应处于折叠状态")
	}
	var gotSummaryIn CompactInput
	out, err := m.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 1}, func(_ context.Context, in CompactInput) (string, error) {
		gotSummaryIn = in
		return "已确认 r2 中存在中间关键ERROR", nil
	})
	if err != nil || !out.Changed {
		t.Fatalf("折叠后二级摘要失败: out=%+v err=%v", out, err)
	}
	if !strings.Contains(gotSummaryIn.Transcript, "中间关键ERROR") || strings.Contains(gotSummaryIn.Transcript, "旧工具结果已折叠") {
		t.Fatalf("二级摘要转写未展开一级折叠原文: %s", gotSummaryIn.Transcript)
	}
	if !strings.Contains(FormatTranscript(gotSummaryIn.Messages), "中间关键ERROR") {
		t.Fatal("二级摘要 Messages 未展开一级折叠原文")
	}
}

func TestAutoCompactWithContextBriefChronologyAndAntiThrashing(t *testing.T) {
	m := New()
	m.AppendUser("最初目标：排查订单导出")
	assistant(m, strings.Repeat("旧探索JSON逻辑 ", 60))
	m.AppendUser("纠正：只看 CSV 导出，放弃 JSON")
	assistant(m, strings.Repeat("旧CSV中间日志 ", 60))
	m.AppendUser("继续核对 CSV")

	// 1. 防抖门槛：待压候选小于 MinCandidateTokens 时不调用 summarize
	called := false
	out, err := m.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 1, MinCandidateTokens: 100000}, func(context.Context, CompactInput) (string, error) {
		called = true
		return "不应触发", nil
	})
	if err != nil || out.Changed || out.Skip != SkipTooSmall || called {
		t.Fatalf("防抖未生效: out=%+v err=%v called=%v", out, err, called)
	}

	// 2. 正常触发：验证只读背景包含用户目标与纠正、待压文本含 === rN ===，且摘要插在 r3（用户纠正）之后、r5 之前
	var gotIn CompactInput
	out, err = m.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 1}, func(_ context.Context, in CompactInput) (string, error) {
		gotIn = in
		return "已废弃 JSON（见 r2），CSV 日志见 r4", nil
	})
	if err != nil || !out.Changed {
		t.Fatalf("AutoCompactWith failed: out=%+v err=%v", out, err)
	}
	if !strings.Contains(gotIn.ContextBrief, "最初目标：排查订单导出") || !strings.Contains(gotIn.ContextBrief, "只看 CSV 导出") {
		t.Fatalf("摘要输入缺少用户背景: %s", gotIn.ContextBrief)
	}
	if !strings.Contains(gotIn.Transcript, "=== r2 ===") || !strings.Contains(gotIn.Transcript, "=== r4 ===") {
		t.Fatalf("待压文本缺少 rN 编号: %s", gotIn.Transcript)
	}
	msgs := m.Messages()
	// 期望顺序：r1(user) -> r3(user 纠正) -> r6(摘要) -> r5(user 最新)
	if len(msgs) != 4 || msgs[0].Role != llm.RoleUser || msgs[1].Content != "纠正：只看 CSV 导出，放弃 JSON" || !strings.Contains(msgs[2].Content, "见 r2") || msgs[3].Content != "继续核对 CSV" {
		t.Fatalf("摘要插入位置导致时序错误: %+v", msgs)
	}

	// 3. 再次压缩且全部都在保留窗口或为用户原话 -> 返回 SkipNoCandidates
	out, err = m.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 2}, func(context.Context, CompactInput) (string, error) {
		return "不应触发", nil
	})
	if err != nil || out.Changed || out.Skip != SkipNoCandidates {
		t.Fatalf("无候选记录应返回 SkipNoCandidates: out=%+v err=%v", out, err)
	}
}

func TestAutoCompactRespectsMaxSummaryCharsWithoutDroppingUnseenRecords(t *testing.T) {
	m := New()
	m.AppendUser("排查线上报错")
	assistant(m, strings.Repeat("较早的探索记录A。", 40))
	assistant(m, "唯一一次失败回执_MUST_STAY："+strings.Repeat("关键错误上下文。", 40))
	assistant(m, strings.Repeat("后续尝试记录C。", 40))
	m.AppendUser("继续定位")

	// 预算只够装入 r2，装不下 r2+r3：应只摘要并移出 r2，r3（失败回执）与 r4 必须继续留在工作视图。
	var gotIn CompactInput
	out, err := m.AutoCompactWith(context.Background(), CompactOptions{
		KeepRecent:      1,
		MaxSummaryChars: 500,
	}, func(_ context.Context, in CompactInput) (string, error) {
		gotIn = in
		return "r2 探索已完成", nil
	})
	if err != nil || !out.Changed {
		t.Fatalf("AutoCompactWith failed: out=%+v err=%v", out, err)
	}
	if !slices.Equal(gotIn.Refs, []int{2}) {
		t.Fatalf("期望只送审 [2]，实际 Refs=%v", gotIn.Refs)
	}
	if !strings.Contains(gotIn.Transcript, "=== r2 ===") || strings.Contains(gotIn.Transcript, "=== r3 ===") {
		t.Fatalf("摘要输入越界包含未选中记录: %s", gotIn.Transcript)
	}
	visible := FormatTranscript(m.Messages())
	if strings.Contains(visible, "较早的探索记录A") {
		t.Fatal("已送审的 r2 应被移出工作视图")
	}
	if !strings.Contains(visible, "唯一一次失败回执_MUST_STAY") || !strings.Contains(visible, "后续尝试记录C") {
		t.Fatalf("未送审的 r3/r4 不应被移出工作视图: %s", visible)
	}

	// 单条记录自身超过 MaxSummaryChars 时：对该条记录的工具回执降级为首尾预览送审，且后续记录仍不被移出。
	m2 := New()
	m2.AppendUser("分析大回执")
	big := "头部错误A" + strings.Repeat("填充正文。", 600) + "尾部结论Z"
	m2.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := m2.AppendToolResult("c1", "bash", big); err != nil {
		t.Fatal(err)
	}
	assistant(m2, "后续不可丢失的记录")
	m2.AppendUser("继续")
	var gotBig CompactInput
	out2, err := m2.AutoCompactWith(context.Background(), CompactOptions{
		KeepRecent:      1,
		MaxSummaryChars: 1200,
	}, func(_ context.Context, in CompactInput) (string, error) {
		gotBig = in
		return "已处理大回执 r2", nil
	})
	if err != nil || !out2.Changed {
		t.Fatalf("单条超大记录压缩失败: out=%+v err=%v", out2, err)
	}
	if !slices.Equal(gotBig.Refs, []int{2}) || !strings.Contains(gotBig.Transcript, "头部错误A") || !strings.Contains(gotBig.Transcript, "尾部结论Z") {
		t.Fatalf("单条超大记录未按首尾预览送审: refs=%v transcript=%s", gotBig.Refs, gotBig.Transcript)
	}
	if !strings.Contains(FormatTranscript(m2.Messages()), "后续不可丢失的记录") {
		t.Fatal("未被送审的 r3 不应被移出")
	}
}

func TestReadOffsetOutOfRangeIncludesSiblingHints(t *testing.T) {
	m := New()
	m.AppendUser("核对结果")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "c1", Function: llm.FunctionCall{Name: "write_file"}},
		{ID: "c2", Function: llm.FunctionCall{Name: "afs_cat"}},
	}})
	_ = m.AppendToolResult("c1", "write_file", "已写入 note.md（26 字节）")
	_ = m.AppendToolResult("c2", "afs_cat", strings.Repeat("长内容", 500))

	slot := 1
	_, err := m.read(readArgs{Ref: 2, Result: &slot, Offset: 256, Limit: 4000})
	if err == nil {
		t.Fatal("expected out-of-range error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "write_file") || !strings.Contains(msg, "offset=256") || !strings.Contains(msg, "result=2（afs_cat，共 1500 字符）") {
		t.Fatalf("越界报错应提示实际长度与同组其他结果: %s", msg)
	}
}

func TestEditExcludeAutoSkipsProtectedAndAbsentAndStripsReasoningInSnapshot(t *testing.T) {
	m := New()
	m.AppendUser("最初目标")
	m.Append(&llm.Message{Role: llm.RoleAssistant, Content: "早期探索", ReasoningContent: "一大段不会回传的内部思考"})
	m.AppendUser("中途纠正")
	assistant(m, "需要清理的记录")

	// 先移出 r2
	edit(t, m, Edit{Exclude: []int{2}})

	// 再批量 exclude：混入受保护的 r1、r3 和已移出的 r2，以及有效的 r4
	reg := tool.NewRegistry()
	for _, tl := range Tools(m) {
		_ = reg.Register(tl)
	}
	res := reg.Execute(context.Background(), "context_edit", []byte(`{"exclude":["r1","r2","r3","r4"],"summary":"已收口"}`))
	if res.IsError {
		t.Fatalf("混入受保护/已移出记录时应自动跳过并完成有效移出: %+v", res)
	}
	for _, want := range []string{"已跳过受保护的用户原话（2）：r1、r3", "已跳过不在当前视图中的记录（1）：r2", "移出（1）：r4"} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("回执缺少 %q:\n%s", want, res.Content)
		}
	}
	// 快照应剥离 ReasoningContent 以防 .state.json 膨胀
	snap, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snap), "一大段不会回传的内部思考") {
		t.Fatal("Snapshot 不应保存不会回传的 reasoning_content")
	}
}

func TestLoadSkillPreservedAcrossCompactionAndFreshUntilExcluded(t *testing.T) {
	m := New()
	m.AppendUser("按规范完成冷启动任务")

	// r2: 纯 load_skill 长结果（>2000 字符）
	skillMain := "[已加载 Skill: coldstart]\n" + strings.Repeat("规范条文甲。", 500)
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "s1", Function: llm.FunctionCall{Name: "load_skill"}},
	}})
	if err := m.AppendToolResult("s1", "load_skill", skillMain); err != nil {
		t.Fatal(err)
	}

	// r3: 同组混含大 bash 与 load_skill（类似真实会话中的并行工具组）
	bigBash := "BASH_HEAD_" + strings.Repeat("普通命令日志。", 500) + "_BASH_TAIL"
	skillRef := "[Skill 资源: coldstart / references/audit.md]\n" + strings.Repeat("审计细则乙。", 500)
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "b1", Function: llm.FunctionCall{Name: "bash"}},
		{ID: "s2", Function: llm.FunctionCall{Name: "load_skill"}},
	}})
	if err := m.AppendToolResult("b1", "bash", bigBash); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendToolResult("s2", "load_skill", skillRef); err != nil {
		t.Fatal(err)
	}

	// r4: 可压缩的普通长助手记录
	assistant(m, strings.Repeat("早期调研过程记录。", 120))
	// r5: 最新用户消息（位于保留窗口内）
	m.AppendUser("继续下一阶段")

	// 1. 一级 MicroCompact：纯 load_skill r2 不折叠；混组 r3 仅折叠 bash，load_skill 正文保持完整
	if _, ok := m.MicroCompact(1, true); !ok {
		t.Fatal("MicroCompact 应折叠混组 r3 中的大 bash 回执")
	}
	if slices.Contains(m.active.Folded, 2) {
		t.Fatal("纯 load_skill 记录 r2 不应进入 Folded")
	}
	visibleAfterMicro := FormatTranscript(m.Messages())
	if !strings.Contains(visibleAfterMicro, skillMain) {
		t.Fatal("r2 的 load_skill 正文在 MicroCompact 后必须保持完整")
	}
	if !strings.Contains(visibleAfterMicro, skillRef) {
		t.Fatal("混组 r3 中的 load_skill 正文在 MicroCompact 后必须保持完整")
	}
	if strings.Contains(visibleAfterMicro, bigBash) || !strings.Contains(visibleAfterMicro, "旧工具结果已折叠") {
		t.Fatal("混组 r3 中的普通大 bash 回执应被 MicroCompact 折叠")
	}

	// 2. 二级 AutoCompactWith：跳过 r2/r3，仅压缩普通记录 r4，且在背景中告知保留的 load_skill
	var gotIn CompactInput
	out, err := m.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 1}, func(_ context.Context, in CompactInput) (string, error) {
		gotIn = in
		return "已完成早期调研（见 r4）", nil
	})
	if err != nil || !out.Changed {
		t.Fatalf("AutoCompactWith 应压缩普通记录 r4: out=%+v err=%v", out, err)
	}
	if !slices.Equal(gotIn.Refs, []int{4}) {
		t.Fatalf("AutoCompactWith 应跳过 load_skill 记录 r2/r3，仅压缩 [4]，实际 Refs=%v", gotIn.Refs)
	}
	if !strings.Contains(gotIn.ContextBrief, "默认保留的 load_skill 规范记录") {
		t.Fatalf("摘要背景应标明默认保留的 load_skill 记录: %s", gotIn.ContextBrief)
	}

	// 3. context_inspect 展示默认保留 Skill 头部清单与行状态
	reg := tool.NewRegistry()
	for _, tl := range Tools(m) {
		_ = reg.Register(tl)
	}
	inspectRes := reg.Execute(context.Background(), "context_inspect", []byte(`{"status":"visible"}`))
	if inspectRes.IsError {
		t.Fatalf("context_inspect 失败: %+v", inspectRes)
	}
	for _, want := range []string{"默认保留 Skill=r2、r3", "可见(Skill默认保留)"} {
		if !strings.Contains(inspectRes.Content, want) {
			t.Fatalf("context_inspect 应提示 %q:\n%s", want, inspectRes.Content)
		}
	}

	// 4. base="fresh" 未传 include 时，默认自动保留当前可见的 load_skill（r2、r3），同时移出普通记录 r6
	freshRes := reg.Execute(context.Background(), "context_edit", []byte(`{"base":"fresh","summary":"切换阶段二"}`))
	if freshRes.IsError {
		t.Fatalf("base=fresh 失败: %+v", freshRes)
	}
	visibleAfterFresh := FormatTranscript(m.Messages())
	if !strings.Contains(visibleAfterFresh, skillMain) || !strings.Contains(visibleAfterFresh, skillRef) {
		t.Fatal("base=fresh 应默认保留当前可见的 load_skill 记录 r2 与 r3")
	}
	if strings.Contains(visibleAfterFresh, "已完成早期调研") {
		t.Fatal("base=fresh 应移出旧普通摘要记录 r6")
	}

	// 5. 显式 exclude 可卸载 load_skill r2，且后续再做 base="fresh" 不会复活已卸载的 r2
	exRes := reg.Execute(context.Background(), "context_edit", []byte(`{"exclude":["r2"]}`))
	if exRes.IsError {
		t.Fatalf("显式 exclude 卸载 load_skill r2 失败: %+v", exRes)
	}
	if strings.Contains(FormatTranscript(m.Messages()), skillMain) {
		t.Fatal("显式 exclude 后 r2 应被卸载")
	}
	assistant(m, "阶段二临时探索")
	freshAgain := reg.Execute(context.Background(), "context_edit", []byte(`{"base":"fresh","summary":"切换阶段三"}`))
	if freshAgain.IsError {
		t.Fatalf("第二次 base=fresh 失败: %+v", freshAgain)
	}
	visibleAfterFresh2 := FormatTranscript(m.Messages())
	if strings.Contains(visibleAfterFresh2, skillMain) {
		t.Fatal("已显式卸载的 r2 不应在后续 base=fresh 中复活")
	}
	if !strings.Contains(visibleAfterFresh2, skillRef) {
		t.Fatal("未卸载的 r3 应在后续 base=fresh 中继续保留")
	}

	// 6. base="fresh" 配合显式 exclude 可在重组时直接卸载 r3
	freshUnload := reg.Execute(context.Background(), "context_edit", []byte(`{"base":"fresh","exclude":["r3"],"summary":"卸载旧 skill"}`))
	if freshUnload.IsError {
		t.Fatalf("base=fresh + exclude 卸载 r3 失败: %+v", freshUnload)
	}
	if strings.Contains(FormatTranscript(m.Messages()), skillRef) {
		t.Fatal("base=fresh 配合显式 exclude 应成功卸载 r3")
	}

	// 7. 仅剩 load_skill 阻塞 AutoCompactWith 时返回 SkipPinnedBlocking
	m2 := New()
	m2.AppendUser("仅剩 skill 的场景")
	m2.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "s1", Function: llm.FunctionCall{Name: "load_skill"}}}})
	_ = m2.AppendToolResult("s1", "load_skill", skillMain)
	m2.AppendUser("继续")
	out2, err := m2.AutoCompactWith(context.Background(), CompactOptions{KeepRecent: 1}, func(context.Context, CompactInput) (string, error) {
		return "不应触发", nil
	})
	if err != nil || out2.Changed || out2.Skip != SkipPinnedBlocking {
		t.Fatalf("仅剩 load_skill 阻塞时应返回 SkipPinnedBlocking: out=%+v err=%v", out2, err)
	}
}

func TestInspectDecodesJSONArgsMultiSlotAndReadShowsCallSummary(t *testing.T) {
	m := New()
	m.AppendUser("拉取线上 TCC 配置")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "c1", Function: llm.FunctionCall{
			Name:      "mcp_afs",
			Arguments: `{"Command":"afs cat /knowledge/code/resources/tcc -key=\"copilot_fc_conf\" -psm=\"life.qa.copilot\""}`,
		}},
		{ID: "c2", Function: llm.FunctionCall{
			Name:      "mcp_afs",
			Arguments: `{"Command":"afs cat /knowledge/code/resources/tcc -key=\"rag_config\" -psm=\"life.agent.rag\""}`,
		}},
	}})
	if err := m.AppendToolResult("c1", "mcp_afs", `{"Result":"copilot payload"}`); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendToolResult("c2", "mcp_afs", `{"Result":"rag payload"}`); err != nil {
		t.Fatal(err)
	}
	// 模拟已归档移出视图后回查
	edit(t, m, Edit{Exclude: []int{2}})

	// 1. 直接用未转义引号搜索 JSON 工具参数（之前会被 \" 转义卡死返回空）
	hitRag, err := m.inspect(inspectArgs{Query: `-key="rag_config"`, Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"r2 ·", "命中调用参数 result=2（mcp_afs）", `-key="rag_config"`, `-psm="life.agent.rag"`} {
		if !strings.Contains(hitRag, want) {
			t.Fatalf("搜索未转义参数应命中并完整展示 %q:\n%s", want, hitRag)
		}
	}

	// 2. 同组两个调用同时命中时，两条调用参数均应列出
	hitBoth, err := m.inspect(inspectArgs{Query: "resources/tcc", Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"命中调用参数 result=1（mcp_afs）", "copilot_fc_conf", "命中调用参数 result=2（mcp_afs）", "rag_config"} {
		if !strings.Contains(hitBoth, want) {
			t.Fatalf("同组多调用命中应列出 %q:\n%s", want, hitBoth)
		}
	}

	// 3. context_read 指定 result=2 时，头部应附带对应调用的参数摘要
	slot := 2
	page, err := m.read(readArgs{Ref: 2, Result: &slot, Offset: 0, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`[调用 result=2：mcp_afs(Command=afs cat /knowledge/code/resources/tcc -key="rag_config" -psm="life.agent.rag")]`, `"Result":"rag payload"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("context_read(result=2) 缺少 %q:\n%s", want, page)
		}
	}
}

func TestReasoningItemsTurnBoundaryMicroCompactTokensAndSnapshot(t *testing.T) {
	m := New()
	m.AppendUser("第一轮：核查 40 条审计结论")

	makeReason := func(tag string) []llm.ReasoningItem {
		return []llm.ReasoningItem{{
			ID:               "rs_" + tag,
			EncryptedContent: "enc_" + tag,
			Content:          []llm.ReasoningPart{{Type: "reasoning_text", Text: tag + ":" + strings.Repeat("详细推理步骤。", 80)}},
		}}
	}

	// r2 & r3: 同一用户轮次内的两次工具调用（均带 ReasoningItems）
	m.Append(&llm.Message{
		Role:             llm.RoleAssistant,
		ReasoningContent: "展示用旧思考",
		ReasoningItems:   makeReason("STEP1"),
		ToolCalls:        []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "bash"}}},
	})
	_ = m.AppendToolResult("c1", "bash", "ok1")

	m.Append(&llm.Message{
		Role:           llm.RoleAssistant,
		ReasoningItems: makeReason("STEP2"),
		ToolCalls:      []llm.ToolCall{{ID: "c2", Function: llm.FunctionCall{Name: "bash"}}},
	})
	_ = m.AppendToolResult("c2", "bash", "ok2")

	// 1. 同用户轮次内：r2 与 r3 均保留 ReasoningItems，且 EstimateTokens 计入其占用
	msgs := m.Messages()
	if len(msgs[1].ReasoningItems) != 1 || len(msgs[3].ReasoningItems) != 1 {
		t.Fatalf("同用户轮次内应保留 ReasoningItems: r2=%d r3=%d", len(msgs[1].ReasoningItems), len(msgs[3].ReasoningItems))
	}
	tokensWithReasoning := EstimateTokens(msgs)
	if tokensWithReasoning < 1000 {
		t.Fatalf("EstimateTokens 应计入同轮回传的 ReasoningItems: got=%d", tokensWithReasoning)
	}

	// 2. MicroCompact(keep=2) 折叠较早记录 r2（即使工具输出仅 3 字节，也应折叠释放其 ReasoningItems），同时保留最近 r3
	mut, ok := m.MicroCompact(2, true)
	if !ok || mut.TokensAfter >= mut.TokensBefore {
		t.Fatalf("MicroCompact 应能折叠较早记录的 ReasoningItems 并释放 token: ok=%v mut=%+v", ok, mut)
	}
	afterMicro := m.Messages()
	if len(afterMicro[1].ReasoningItems) != 0 {
		t.Fatalf("已折叠记录 r2 的 ReasoningItems 应被剥离: %+v", afterMicro[1].ReasoningItems)
	}
	if len(afterMicro[3].ReasoningItems) != 1 || afterMicro[3].ReasoningItems[0].EncryptedContent != "enc_STEP2" {
		t.Fatalf("保留窗口内 r3 的 ReasoningItems 应保持完整: %+v", afterMicro[3].ReasoningItems)
	}

	// 3. Snapshot 仅持久化活跃且未折叠的同轮 ReasoningItems（r3 保留、已折叠的 r2 与 ReasoningContent 不落盘）
	snap, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snapStr := string(snap)
	if !strings.Contains(snapStr, "enc_STEP2") {
		t.Fatal("Snapshot 应保留当前活跃用户轮未折叠记录 r3 的 ReasoningItems")
	}
	if strings.Contains(snapStr, "enc_STEP1") || strings.Contains(snapStr, "展示用旧思考") {
		t.Fatal("Snapshot 不应持久化已折叠记录 r2 的 ReasoningItems 或 ReasoningContent")
	}
	restored := New()
	if err := restored.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if rMsgs := restored.Messages(); len(rMsgs[3].ReasoningItems) != 1 || rMsgs[3].ReasoningItems[0].EncryptedContent != "enc_STEP2" {
		t.Fatalf("Restore 后应恢复当前活跃轮 r3 的 ReasoningItems: %+v", rMsgs[3].ReasoningItems)
	}

	// 4. 新用户消息到达（跨用户轮）：旧轮次 r3 的 ReasoningItems 自动剥离，快照亦不再保存它；新轮次 r5 保留
	restored.AppendUser("第二轮：继续下一步")
	afterNewUser := restored.Messages()
	if len(afterNewUser[3].ReasoningItems) != 0 {
		t.Fatalf("跨新用户轮后旧轮次 r3 的 ReasoningItems 应自动剥离: %+v", afterNewUser[3].ReasoningItems)
	}
	if EstimateTokens(afterNewUser) >= EstimateTokens(afterMicro) {
		t.Fatalf("跨用户轮剥离旧 reasoning 后估算 token 应下降")
	}
	snap2, err := restored.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snap2), "enc_STEP2") {
		t.Fatal("跨新用户轮后 Snapshot 不应再持久化旧轮次的 ReasoningItems")
	}

	restored.Append(&llm.Message{
		Role:           llm.RoleAssistant,
		ReasoningItems: makeReason("STEP3"),
		ToolCalls:      []llm.ToolCall{{ID: "c3", Function: llm.FunctionCall{Name: "bash"}}},
	})
	_ = restored.AppendToolResult("c3", "bash", "ok3")
	if finalMsgs := restored.Messages(); len(finalMsgs[len(finalMsgs)-2].ReasoningItems) != 1 || finalMsgs[len(finalMsgs)-2].ReasoningItems[0].EncryptedContent != "enc_STEP3" {
		t.Fatalf("新用户轮内的 r5 应保留自身 ReasoningItems: %+v", finalMsgs[len(finalMsgs)-2].ReasoningItems)
	}

	// 5. 子 Agent CloneInherited 后追加子任务 user 消息，继承来的父轮次 ReasoningItems 自动剥离
	child := restored.CloneInherited()
	child.AppendUser("子 Agent 独立任务")
	for _, cm := range child.Messages() {
		if len(cm.ReasoningItems) > 0 {
			t.Fatalf("子 Agent 开启独立用户轮后不应回传继承自父会话的旧 ReasoningItems: %+v", cm.ReasoningItems)
		}
	}
}

func TestInspectToolFilterAndRefHint(t *testing.T) {
	m := New()
	m.AppendUser("排查并派发子任务")
	// r2: 混合工具组 [bash, delegate_task]
	m.Append(&llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{
			{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo shared_token"}`}},
			{ID: "c2", Type: "function", Function: llm.FunctionCall{Name: "delegate_task", Arguments: `{"type":"reviewer","task":"核查规则"}`}},
		},
	})
	if err := m.AppendToolResult("c1", "bash", "shared_token in bash"); err != nil {
		t.Fatal(err)
	}
	if err := m.AppendToolResult("c2", "delegate_task", "agent_id: reviewer-1\n结果：全部通过"); err != nil {
		t.Fatal(err)
	}
	// r3: 纯 write_file
	m.Append(&llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{
			{ID: "c3", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"notes.md"}`}},
		},
	})
	if err := m.AppendToolResult("c3", "write_file", "已写入 notes.md"); err != nil {
		t.Fatal(err)
	}
	// 把 r2 移出视图，确保 archived 记录也能被 tool 筛出
	if _, err := m.Edit(Edit{Exclude: []int{2}}); err != nil {
		t.Fatalf("exclude r2 失败: %v", err)
	}

	reg := tool.NewRegistry()
	for _, tl := range Tools(m) {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Spec().Name, err)
		}
	}
	for _, tl := range m.RecoveryTools() {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Spec().Name, err)
		}
	}

	// 1. 单独按 tool 筛选（忽略大小写），应只返回 r2 且仅展示 delegate_task 的 result=2 槽位及回执摘要
	res := reg.Execute(context.Background(), "context_inspect", []byte(`{"tool":"DELEGATE_TASK"}`))
	if res.IsError {
		t.Fatalf("context_inspect(tool) 失败: %+v", res)
	}
	for _, want := range []string{"r2", "已移出", "result=2（delegate_task）", "reviewer-1"} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("context_inspect(tool) 缺少 %q:\n%s", want, res.Content)
		}
	}
	if strings.Contains(res.Content, "r3") || strings.Contains(res.Content, "result=1（bash）") {
		t.Fatalf("context_inspect(tool) 不应包含其他记录或同组其他工具槽位:\n%s", res.Content)
	}

	// 2. tool + query 组合：query 仅匹配目标 tool 槽位，不应被同组 bash 槽位的 shared_token 误命中
	noHit := reg.Execute(context.Background(), "context_inspect", []byte(`{"tool":"delegate_task","query":"shared_token"}`))
	if noHit.IsError || strings.Contains(noHit.Content, "r2") {
		t.Fatalf("tool+query 不应被同组其他工具结果误命中:\n%s", noHit.Content)
	}
	hit := reg.Execute(context.Background(), "context_inspect", []byte(`{"tool":"delegate_task","query":"reviewer-1"}`))
	if hit.IsError || !strings.Contains(hit.Content, "r2") || !strings.Contains(hit.Content, "result=2") {
		t.Fatalf("tool+query 应精确命中 delegate_task 槽位:\n%s", hit.Content)
	}

	// 3. parent_inspect 同样支持 tool 筛选，且误传 ref 时给出改用 parent_read 的提示
	pRes := reg.Execute(context.Background(), "parent_inspect", []byte(`{"tool":"write_file","status":"visible"}`))
	if pRes.IsError || !strings.Contains(pRes.Content, "r3") || !strings.Contains(pRes.Content, "notes.md") {
		t.Fatalf("parent_inspect(tool+status) 异常:\n%s", pRes.Content)
	}
	badRef := reg.Execute(context.Background(), "parent_inspect", []byte(`{"ref":"r2"}`))
	if !badRef.IsError || !strings.Contains(badRef.Content, "parent_read") {
		t.Fatalf("parent_inspect 误传 ref 应提示改用 parent_read: %+v", badRef)
	}
	badRefAfterOther := reg.Execute(context.Background(), "parent_inspect", []byte(`{"unknown_first":1,"ref":"r2"}`))
	if !badRefAfterOther.IsError || !strings.Contains(badRefAfterOther.Content, "parent_read") {
		t.Fatalf("即使 ref 非首个未知字段也应提示改用 parent_read: %+v", badRefAfterOther)
	}

	// 4. 长 MCP 工具名简写未精确命中时，应提示历史中相近工具名；且单批 6 并发可一次全部展示
	calls := make([]llm.ToolCall, 0, 6)
	for i := 1; i <= 6; i++ {
		calls = append(calls, llm.ToolCall{
			ID:   fmt.Sprintf("m%d", i),
			Type: "function",
			Function: llm.FunctionCall{
				Name:      "mcp__ai_efficiency_afs__ai_efficiency_afs_command",
				Arguments: fmt.Sprintf(`{"command":"afs ls /doc/%d"}`, i),
			},
		})
	}
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: calls})
	for i := 1; i <= 6; i++ {
		if err := m.AppendToolResult(fmt.Sprintf("m%d", i), "mcp__ai_efficiency_afs__ai_efficiency_afs_command", fmt.Sprintf("ok-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	missHint := reg.Execute(context.Background(), "context_inspect", []byte(`{"tool":"afs"}`))
	if missHint.IsError || !strings.Contains(missHint.Content, "mcp__ai_efficiency_afs__ai_efficiency_afs_command") {
		t.Fatalf("工具名简写未精确命中时应给出相近工具名提示:\n%s", missHint.Content)
	}
	allSix := reg.Execute(context.Background(), "context_inspect", []byte(`{"tool":"mcp__ai_efficiency_afs__ai_efficiency_afs_command"}`))
	if allSix.IsError {
		t.Fatalf("按完整 MCP 工具名筛选失败: %+v", allSix)
	}
	for _, want := range []string{"result=1（", "result=5（", "result=6（", "ok-6"} {
		if !strings.Contains(allSix.Content, want) {
			t.Fatalf("单批 6 并发调用应一次完整展示 %q:\n%s", want, allSix.Content)
		}
	}
}
