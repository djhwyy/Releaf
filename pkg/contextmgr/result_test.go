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
