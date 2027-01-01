package contextmgr

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/llm"
)

func TestLargeResultRoundTrip(t *testing.T) {
	m := New()
	small := strings.Repeat("A", 8000)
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
	// 首次展示阶段：小结果完整保留，大结果按冻结预算保留首尾大段正文（而非立刻压成首尾 256 字），且不泄入中间段。
	freshMsgs := m.Messages()
	if freshMsgs[1].Content != small {
		t.Fatalf("同批小结果不应被挤压: got len=%d", len(freshMsgs[1].Content))
	}
	if !strings.Contains(freshMsgs[2].Content, "首次展示保留首部") || strings.Contains(freshMsgs[2].Content, "中🙂间") || len(freshMsgs[2].Content) < 10000 {
		t.Fatalf("超大结果首次展示应保留首尾大段正文并省略中间: len=%d", len(freshMsgs[2].Content))
	}
	assistant(m, "继续")
	// 一级微压缩折叠旧结果后，大结果才退回到首尾各 256 字。
	if mut, ok := m.MicroCompact(1, true); !ok || mut.TokensAfter >= mut.TokensBefore {
		t.Fatalf("MicroCompact 应折叠超限大结果: ok=%v mut=%+v", ok, mut)
	}
	foldedMsgs := m.Messages()
	if !strings.Contains(foldedMsgs[2].Content, "旧工具结果已折叠") || len(foldedMsgs[2].Content) > 2048 || strings.Contains(foldedMsgs[2].Content, "中🙂间") {
		t.Fatalf("旧大结果折叠后应退回首尾 256 字预览: len=%d content=%s", len(foldedMsgs[2].Content), foldedMsgs[2].Content)
	}
	_, changed, err := m.AutoCompact(context.Background(), 1, func(_ context.Context, msgs []*llm.Message) (string, error) {
		if msgs[1].Content != small || msgs[2].ToolCallID != "b" || strings.Contains(msgs[2].Content, "中🙂间") || !strings.Contains(msgs[2].Content, `"ref":"r1","result":2`) {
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
		if strings.Contains(got, "中🙂间") {
			t.Fatal("工作视图泄入大结果中间正文")
		}
		if !strings.Contains(got, "首🙂头") || !strings.Contains(got, "末🙂尾") || !strings.Contains(got, "省略中间") {
			t.Fatalf("大结果首次展示未同时保留首尾与省略标记: %s", got)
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

func TestChineseInlineRunesLoadSkillExemptionAndReadLimit(t *testing.T) {
	m := New()
	m.AppendUser("阅读中文规范和文档")
	// 22,000 个中文字符（约 66 KiB UTF-8），按字符上限 24,000 应完整内联不折叠
	cnDoc := strings.Repeat("中文规范正文内容。", 2400) // 21,600 runes
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "c1", Function: llm.FunctionCall{Name: "afs_cat"}},
	}})
	_ = m.AppendToolResult("c1", "afs_cat", cnDoc)
	// 40,000 个中文字符的 load_skill，享受 64,000 字符宽松上限应完整内联
	bigSkill := strings.Repeat("技能规范细节条文。", 4400) // 39,600 runes
	// 30,000 个中文字符的普通工具结果，超出 24,000 字符首次展示保留 24,000 字首尾正文（而非缩成 512 字），仅省略中间 6,608 字
	bigTool := "首部标记" + strings.Repeat("长工具结果行内容。", 3400) + "尾部标记" // 30,608 runes
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "c2", Function: llm.FunctionCall{Name: "load_skill"}},
		{ID: "c3", Function: llm.FunctionCall{Name: "afs_search"}},
	}})
	_ = m.AppendToolResult("c2", "load_skill", bigSkill)
	_ = m.AppendToolResult("c3", "afs_search", bigTool)

	msgs := m.Messages()
	if msgs[2].Content != cnDoc {
		t.Fatal("21.6k 中文字符（<24k runes）的普通工具结果不应被折叠")
	}
	if msgs[4].Content != bigSkill {
		t.Fatal("39.6k 中文字符的 load_skill 结果不应被折叠")
	}
	if !strings.Contains(msgs[5].Content, "首次展示保留首部 20000 字与尾部 4000 字，省略中间 6608 字") || !strings.Contains(msgs[5].Content, `"offset":20000,"limit":6608`) {
		t.Fatalf("超 24k 字符的普通工具结果首次展示应按 24k 保留首尾并给出精确续读区间: %s", msgs[5].Content[:min(300, len(msgs[5].Content))])
	}
	slot := 2
	page, err := m.read(readArgs{Ref: 3, Result: &slot, Offset: 256, Limit: 16000})
	if err != nil || !strings.Contains(page, "字符 [256,16256)/") {
		t.Fatalf("context_read 应支持单次读取 16000 字符: %q err=%v", page[:min(200, len(page))], err)
	}
}

func TestFreshBatchWaterFillingHeadroomAndKVCacheStability(t *testing.T) {
	m := New()
	m.AppendUser("并行读取多个大结果")
	small := "短结果正文" + strings.Repeat("s", 1000)
	bigA := "A首部" + strings.Repeat("a", 25000) + "A尾部"
	bigB := "B首部" + strings.Repeat("b", 25000) + "B尾部"
	bigC := "C首部" + strings.Repeat("c", 25000) + "C尾部"
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "t1", Function: llm.FunctionCall{Name: "read_file"}},
		{ID: "t2", Function: llm.FunctionCall{Name: "read_file"}},
		{ID: "t3", Function: llm.FunctionCall{Name: "read_file"}},
		{ID: "t4", Function: llm.FunctionCall{Name: "read_file"}},
	}})
	for idx, item := range []struct{ id, text string }{{"t1", small}, {"t2", bigA}, {"t3", bigB}, {"t4", bigC}} {
		if err := m.AppendToolResult(item.id, "read_file", item.text); err != nil {
			t.Fatalf("slot %d: %v", idx, err)
		}
	}

	msgs := m.Messages()
	if msgs[2].Content != small {
		t.Fatalf("注水分配不应挤压同批小结果: len=%d", len(msgs[2].Content))
	}
	for slotIdx := 3; slotIdx <= 5; slotIdx++ {
		content := msgs[slotIdx].Content
		if !strings.Contains(content, "首次展示保留首部") {
			t.Fatalf("slot %d 应共享批预算进行部分省略", slotIdx)
		}
		// 剩余批预算约 34995 均分给 3 个大结果，每个约 11665 字，显著大于 512 字且远小于 25000 字。
		if len(content) < 9000 || len(content) > 14000 {
			t.Fatalf("slot %d 共享批预算长度异常: len=%d", slotIdx, len(content))
		}
	}
	frozenSnapshot := msgs[3].Content

	// 后续追加更多消息并拉紧可用预算，已闭合记录 r2 的展示必须字节级保持不变（保护 KV Cache 前缀）。
	m.SetBudget(20000, 18000)
	m.AppendUser("继续下一步")
	if m.Messages()[3].Content != frozenSnapshot {
		t.Fatal("已冻结的首次展示结果随后续预算变化发生漂移，会破坏 KV Cache 前缀")
	}

	// 在预算紧张时新闭合的大结果应受可用预算收紧，但触发下限保底（>= minFreshResultRunes），不会直接压成 512 字。
	tightBig := "紧首" + strings.Repeat("z", 20000) + "紧尾"
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "t5", Function: llm.FunctionCall{Name: "afs_cat"}}}})
	if err := m.AppendToolResult("t5", "afs_cat", tightBig); err != nil {
		t.Fatal(err)
	}
	tightContent := m.Messages()[len(m.Messages())-1].Content
	if !strings.Contains(tightContent, "首次展示保留首部 3200 字与尾部 800 字") {
		t.Fatalf("紧预算下应按 minFreshResultRunes=4000 保底保留首尾: %s", tightContent[:min(240, len(tightContent))])
	}

	// 快照往返应完整保留冻结预算。
	data, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New()
	if err := restored.Restore(data); err != nil {
		t.Fatal(err)
	}
	if restored.Messages()[3].Content != frozenSnapshot || restored.Messages()[len(restored.Messages())-1].Content != tightContent {
		t.Fatal("快照恢复后首次展示预算未保持一致")
	}
}

func TestOmittedOutlineForMarkdownAndJSON(t *testing.T) {
	m := New()
	m.AppendUser("查看长文档与大配置")
	mdDoc := "# 总览\n" + strings.Repeat("开头说明内容。", 3000) +
		"\n```bash\n# 代码块里的注释不应被识别为标题\n```\n" +
		"\n## 路由规则\n" + strings.Repeat("路由规则正文。", 600) +
		"\n### 诊断分流\n" + strings.Repeat("诊断分流正文。", 600) +
		"\n## 尾声\n" + strings.Repeat("结尾总结内容。", 600)
	jsonDoc := `{"intent_model_endpoint":"ep-1","open_security":false,"biz_item_conf":{"laiKeWenWen":{"skip_fc":false},"saas_agent_ts":{"use_multi_agent":true}},"padding":"` +
		strings.Repeat("x", 30000) + `","items":[1,2,3,4]}`

	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "md1", Function: llm.FunctionCall{Name: "afs_cat"}}}})
	if err := m.AppendToolResult("md1", "afs_cat", mdDoc); err != nil {
		t.Fatal(err)
	}
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "js1", Function: llm.FunctionCall{Name: "afs_cat"}}}})
	if err := m.AppendToolResult("js1", "afs_cat", jsonDoc); err != nil {
		t.Fatal(err)
	}

	msgs := m.Messages()
	mdView := msgs[2].Content
	if !strings.Contains(mdView, "[省略区标题大纲") || !strings.Contains(mdView, "## 路由规则") || !strings.Contains(mdView, "### 诊断分流") {
		t.Fatalf("Markdown 超限结果应提取省略区标题大纲: %s", mdView)
	}
	// 核验大纲给出的 offset 可直接用 context_read 精确命中对应标题行。
	var headingOffset int
	for _, line := range strings.Split(mdView, "\n") {
		if strings.Contains(line, "## 路由规则") {
			if _, scanErr := fmt.Sscanf(line, "- offset=%d:", &headingOffset); scanErr != nil {
				t.Fatalf("解析标题 offset 失败: %q err=%v", line, scanErr)
			}
			break
		}
	}
	slot := 1
	page, err := m.read(readArgs{Ref: 2, Result: &slot, Offset: headingOffset, Limit: 20})
	if err != nil || !strings.Contains(page, "## 路由规则") {
		t.Fatalf("大纲 offset=%d 未精确命中标题行: %q err=%v", headingOffset, page, err)
	}
	if strings.Contains(mdView, "代码块里的注释不应被识别为标题") {
		t.Fatalf("代码块内的 # 注释不应进入标题大纲: %s", mdView)
	}
	jsView := msgs[4].Content
	if !strings.Contains(jsView, "[JSON 结构索引（顶层 object，共 5 个字段）") || !strings.Contains(jsView, "biz_item_conf(object,2 keys)") || !strings.Contains(jsView, "items(array,4)") {
		t.Fatalf("JSON 超限结果应提取顶层字段结构索引: %s", jsView)
	}

	// 一级微压缩折叠后退回纯 256+256 预览，彻底释放上下文。
	m.AppendUser("继续")
	if mut, ok := m.MicroCompact(1, true); !ok || mut.TokensAfter >= mut.TokensBefore {
		t.Fatalf("MicroCompact 应折叠长 Markdown/JSON 结果: ok=%v mut=%+v", ok, mut)
	}
	foldedMsgs := m.Messages()
	if strings.Contains(foldedMsgs[2].Content, "[省略区标题大纲") || len(foldedMsgs[2].Content) > 2560 {
		t.Fatalf("折叠后的旧 Markdown 结果应保持极致精简: len=%d", len(foldedMsgs[2].Content))
	}
	if strings.Contains(foldedMsgs[4].Content, "[JSON 结构索引") || len(foldedMsgs[4].Content) > 2560 {
		t.Fatalf("折叠后的旧 JSON 结果应保持极致精简: len=%d", len(foldedMsgs[4].Content))
	}
}

func TestMicroCompactFoldsImagesAndRestoresOnInclude(t *testing.T) {
	m := New()
	m.AppendUser("查看架构图")
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "view_image"}}}})
	img := llm.ImagePart{Label: "arch.png", MimeType: "image/png", DataURL: "data:image/png;base64,SECRET_BASE64_PAYLOAD", Detail: "auto", Width: 1024, Height: 1024}
	if err := m.AppendToolResultWithImages("c1", "view_image", "已加载图片 arch.png", []llm.ImagePart{img}); err != nil {
		t.Fatal(err)
	}
	m.AppendUser("继续")

	// 转写日志与估算：转写不泄露 base64，估算计入图片 token
	transcript := FormatTranscript(m.Messages())
	if strings.Contains(transcript, "SECRET_BASE64_PAYLOAD") || !strings.Contains(transcript, "[image arch.png 1024x1024 image/png]") {
		t.Fatalf("FormatTranscript 异常: %s", transcript)
	}
	beforeTokens := EstimateTokens(m.Messages())
	if beforeTokens < 700 {
		t.Fatalf("图片 token 未计入估算: %d", beforeTokens)
	}

	// 一级微压缩折叠旧图片，工作视图移出视觉载荷并显著降低估算 token
	mut, ok := m.MicroCompact(1, true)
	if !ok || mut.TokensAfter >= mut.TokensBefore {
		t.Fatalf("MicroCompact 应折叠旧图片: ok=%v mut=%+v", ok, mut)
	}
	foldedMsgs := m.Messages()
	if len(foldedMsgs[2].Images) != 0 || !strings.Contains(foldedMsgs[2].Content, "旧图片已折叠") {
		t.Fatalf("图片未正确折叠: %+v", foldedMsgs[2])
	}

	// 快照往返 + include 固定可重新唤回原始图片
	snap, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored := New()
	if err := restored.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.Edit(Edit{Include: []int{2}}); err != nil {
		t.Fatal(err)
	}
	unfolded := restored.Messages()
	if len(unfolded[2].Images) != 1 || unfolded[2].Images[0].DataURL != img.DataURL {
		t.Fatalf("include 固定后应恢复原始图片: %+v", unfolded[2])
	}
}

func TestDelegateTaskBatchBudgetAndSmallOverflowNoMicroTruncation(t *testing.T) {
	// 1. 开启自动压缩且总上下文 <= 阈值 90%：4 份总计 120k 字（超旧 96k 上限）的 delegate_task 汇报应全部完整透出
	mFull := New()
	mFull.SetBudget(272000, 10000)
	mFull.AppendUser("并行调研 4 个模块")
	fullReports := []string{
		"报告A：" + strings.Repeat("甲", 30000),
		"报告B：" + strings.Repeat("乙", 35000),
		"报告C：" + strings.Repeat("丙", 35000),
		"报告D：" + strings.Repeat("丁", 20000),
	}
	mFull.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "d1", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "d2", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "d3", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "d4", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	for i, rep := range fullReports {
		if err := mFull.AppendToolResult(fmt.Sprintf("d%d", i+1), "delegate_task", rep); err != nil {
			t.Fatal(err)
		}
	}
	msgs := mFull.Messages()
	for i, rep := range fullReports {
		if msgs[i+2].Content != rep {
			t.Fatalf("不超过阈值 90%% 时，delegate_task 报告 #%d 应完整透出: got len=%d want len=%d", i+1, len(msgs[i+2].Content), len(rep))
		}
	}
	// 快照往返后仍应完整透出，不退回 24k 截断
	snap, err := mFull.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	restoredFull := New()
	if err := restoredFull.Restore(snap); err != nil {
		t.Fatal(err)
	}
	if restoredFull.Messages()[3].Content != fullReports[1] {
		t.Fatal("快照恢复后 delegate_task 全量透出预算未保持一致")
	}

	// 2. 超出阈值 90% 时：按体积从小到大贪心保全量，巨无霸放第一位也不挤爆后面的中小报告，仅压缩巨无霸并保留剩余配额首尾
	mOver := New()
	mOver.SetBudget(100000, 15000) // 90% = 90k tokens，扣 15k overhead 后余约 75k tokens
	mOver.AppendUser("超 90% 贪心拆分")
	giant := "巨无霸首" + strings.Repeat("巨", 60000) + "巨无霸尾" // ~78k tokens
	sA := "小报A" + strings.Repeat("甲", 10000)             // ~13k tokens
	sB := "小报B" + strings.Repeat("乙", 15000)             // ~19.5k tokens
	sC := "小报C" + strings.Repeat("丙", 20000)             // ~26k tokens (三份合计 ~58.5k <= 75k)
	mOver.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "g1", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "g2", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "g3", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "g4", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	for i, rep := range []string{giant, sA, sB, sC} {
		if err := mOver.AppendToolResult(fmt.Sprintf("g%d", i+1), "delegate_task", rep); err != nil {
			t.Fatal(err)
		}
	}
	overMsgs := mOver.Messages()
	for idx, want := range map[int]string{3: sA, 4: sB, 5: sC} {
		if overMsgs[idx].Content != want {
			t.Fatalf("中小报告 slot=%d 应完整透出而非被巨无霸挤爆: got len=%d", idx, len(overMsgs[idx].Content))
		}
	}
	if !strings.Contains(overMsgs[2].Content, "首次展示保留首部") || !strings.Contains(overMsgs[2].Content, "巨无霸首") || !strings.Contains(overMsgs[2].Content, "巨无霸尾") {
		t.Fatalf("超限的巨无霸报告应被压缩为首尾预览而非全量或压成 256 字: %s", overMsgs[2].Content[:min(220, len(overMsgs[2].Content))])
	}
	if !strings.Contains(overMsgs[2].Content, "子 Agent 汇报因上下文空间不足已压缩") || !strings.Contains(overMsgs[2].Content, "建议先按需用 context_edit 整理已消化记录") {
		t.Fatalf("超限子 Agent 汇报应明确提示因空间不足已压缩并建议先整理上下文再回读: %s", overMsgs[2].Content)
	}
	// 剩余约 16k tokens 折合 ~12k 中文字符，应显著大于 4000 字保底
	if len([]rune(overMsgs[2].Content)) < 8000 || len([]rune(overMsgs[2].Content)) > 18000 {
		t.Fatalf("超限巨无霸应分得距 90%% 的剩余配额，实际 runes=%d", len([]rune(overMsgs[2].Content)))
	}

	// 3. 混合批次隔离：同轮混含普通大工具（afs_cat 60k）与 delegate_task（40k）时，普通工具仍受 24k 限制，delegate_task 完整透出
	mMix := New()
	mMix.SetBudget(272000, 10000)
	mMix.AppendUser("混合批次")
	bigAFS := "AFS首" + strings.Repeat("数", 60000) + "AFS尾"
	bigDel := "汇报首" + strings.Repeat("报", 40000) + "汇报尾"
	mMix.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "x1", Function: llm.FunctionCall{Name: "afs_cat"}},
		{ID: "x2", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	_ = mMix.AppendToolResult("x1", "afs_cat", bigAFS)
	_ = mMix.AppendToolResult("x2", "delegate_task", bigDel)
	mixMsgs := mMix.Messages()
	if !strings.Contains(mixMsgs[2].Content, "首次展示保留首部 20000 字与尾部 4000 字") {
		t.Fatalf("混合批次中普通大工具仍应受 24k 上限约束，不应借道 90%% 通道: %s", mixMsgs[2].Content[:min(220, len(mixMsgs[2].Content))])
	}
	if mixMsgs[3].Content != bigDel {
		t.Fatalf("混合批次中 90%% 水位内的 delegate_task 汇报应完整透出")
	}

	// 4. 关闭自动压缩（threshold<=0）兜底：总上限 96k 字，4 个 40k 报告按贪心保全 2 个（80k），剩余 2 个共享余量 16k（各 8k）
	mBig := New()
	mBig.AppendUser("并行超长汇报")
	r40 := strings.Repeat("长", 40000)
	mBig.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "b1", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "b2", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "b3", Function: llm.FunctionCall{Name: "delegate_task"}},
		{ID: "b4", Function: llm.FunctionCall{Name: "delegate_task"}},
	}})
	for i := 1; i <= 4; i++ {
		if err := mBig.AppendToolResult(fmt.Sprintf("b%d", i), "delegate_task", r40); err != nil {
			t.Fatal(err)
		}
	}
	bigMsgs := mBig.Messages()
	if bigMsgs[2].Content != r40 || bigMsgs[3].Content != r40 {
		t.Fatal("无阈值兜底 96k 时，前 2 个 40k 汇报（共 80k）应完整透出")
	}
	for i := 4; i <= 5; i++ {
		if !strings.Contains(bigMsgs[i].Content, "首次展示保留首部 6400 字与尾部 1600 字") {
			t.Fatalf("无阈值兜底剩余 2 个汇报应共享余量 16k（各 8k）: %s", bigMsgs[i].Content[:min(220, len(bigMsgs[i].Content))])
		}
	}

	// 5. 仅超出预算不足 2000 字的结果免于碎截断：
	// 5a) 正常单条 25,500 字（超出 24,000 仅 1,500 字）直接完整保留
	mSmall := New()
	mSmall.AppendUser("防碎截断")
	near24k := "首" + strings.Repeat("x", 25498) + "尾"
	mSmall.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "n1", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := mSmall.AppendToolResult("n1", "bash", near24k); err != nil {
		t.Fatal(err)
	}
	if mSmall.Messages()[2].Content != near24k {
		t.Fatalf("仅超出 24k 上限 1500 字的结果不应触发碎截断")
	}

	// 5b) 紧预算下（保底 4,000 字）5,600 字的 bash 输出（仅多 1,600 字）免于截断，避免次轮立刻 context_read
	mSmall.SetBudget(20000, 18000)
	nearTight := "紧首" + strings.Repeat("y", 5596) + "紧尾"
	mSmall.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "n2", Function: llm.FunctionCall{Name: "bash"}}}})
	if err := mSmall.AppendToolResult("n2", "bash", nearTight); err != nil {
		t.Fatal(err)
	}
	if mSmall.Messages()[4].Content != nearTight {
		t.Fatalf("紧预算下仅多出 1600 字的 bash 输出不应被碎截断: %s", mSmall.Messages()[4].Content[:min(200, len(mSmall.Messages()[4].Content))])
	}
}

func TestContextReadAndBackgroundJobResultFreshBudget(t *testing.T) {
	// 1. 紧预算下 context_read 显式回读的 15k 片段绝不能被 freezeFreshBudgets 二次截断（杜绝套娃 context_read）
	m := New()
	m.SetBudget(20000, 18000) // 故意设极紧预算，普通工具会被压到 4000 字
	m.AppendUser("核对归档片段")
	readOut := "r10 · 工具组(1)：bash 字符 [0,15000)/30000\n" + strings.Repeat("正", 15000)
	m.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "cr1", Function: llm.FunctionCall{Name: "context_read"}},
	}})
	if err := m.AppendToolResult("cr1", "context_read", readOut); err != nil {
		t.Fatal(err)
	}
	if m.Messages()[2].Content != readOut {
		t.Fatalf("紧预算下 context_read 首次展示不应被二次截断: got len=%d", len(m.Messages()[2].Content))
	}
	// 进入历史后，MicroCompact 仍应正常折叠旧 context_read 结果避免永久占空间
	m.AppendUser("继续下一步")
	if _, ok := m.MicroCompact(1, true); !ok {
		t.Fatal("旧 context_read 结果进入历史后仍应可被 MicroCompact 折叠")
	}
	if !strings.Contains(m.Messages()[2].Content, "旧工具结果已折叠") {
		t.Fatalf("MicroCompact 后旧 context_read 应被折叠: %s", m.Messages()[2].Content[:min(200, len(m.Messages()[2].Content))])
	}

	// 2. job_result 承载后台子 Agent 汇报（[子 Agent 结果]）应走 90% delegate_task 通道完整透出；
	// 普通后台 job_result（非子 Agent 汇报）仍走普通预算上限。
	m2 := New()
	m2.SetBudget(150000, 40000) // 90% = 135k；40k overhead + plainJob 投影(~31k) + subReport(~39k) ≈ 110k <= 135k
	m2.AppendUser("回收后台任务")
	subReport := "[子 Agent 结果]\nagent_id: explorer-1\n类型: explorer\n继承上下文: false\n" + strings.Repeat("报", 30000)
	plainJob := "普通后台日志：" + strings.Repeat("日", 30000)
	m2.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: "j1", Function: llm.FunctionCall{Name: "job_result"}},
		{ID: "j2", Function: llm.FunctionCall{Name: "job_result"}},
	}})
	_ = m2.AppendToolResult("j1", "job_result", subReport)
	_ = m2.AppendToolResult("j2", "job_result", plainJob)
	msgs2 := m2.Messages()
	if msgs2[2].Content != subReport {
		t.Fatalf("承载 [子 Agent 结果] 的 job_result 在 90%% 阈值内应完整透出: got len=%d", len(msgs2[2].Content))
	}
	if !strings.Contains(msgs2[3].Content, "首次展示保留首部") {
		t.Fatalf("非子 Agent 汇报的普通 job_result 仍应受普通预算限制")
	}
}
