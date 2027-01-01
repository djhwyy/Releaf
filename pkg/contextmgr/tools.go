package contextmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

const Guidance = `你决定下一轮需要看到哪些证据。收到用户纠正、原假设被证伪或切换阶段时，判断：留下这些记录会帮助下一步，还是容易让你误用旧结论？后者应主动整理，不用等自动压缩；视图仍清楚就直接推进，不必按轮数整理。
- 启用自动压缩时，达到阈值会尝试把较早的记录折叠或换成摘要。摘要可能省略下一步要用的细节，原文仍可回查。已加载的 load_skill 规范记录默认不会被自动折叠或自动压缩，无需重复加载；只有你通过 context_edit 显式 exclude 对应 rN 时才会卸载该 skill 内容。其他重要证据可能被概括时，主动用 context_edit 固定原记录，或摘记关键数值、原话和 rN。每轮的输入估算是成本参考，阈值不是模型窗口上限，不必只为降低数字而编辑。
- 用户原话始终保留，以最新纠正为准。区分“以后不要再做”与“此前的证据不适用”。例如用户要求以新克隆的仓库为准，旧副本的正文容易与新证据混淆：可记下旧来源、为何不采用和接下来以什么为准，再移出旧正文。仍有效的约束、反例或失败原因不要一并丢掉。
- 已知 rN 就用 context_read 核对所需片段；未知引用用 context_inspect 按 query 搜关键词或按 tool 筛选指定工具（如 {"tool":"delegate_task"} 一键列出子 Agent 派发与回执摘要），照抄返回的 rN（命中时会附带 result、offset 与上下文片段）。大回执默认保留首尾预览，可按 ref、result 分页读原文；若需对超大 JSON/日志用 python3、jq、grep 做完整统计或解析，可用 context_export 导出到工作目录内的临时文件再处理，不要去查找宿主会话日志文件。只为核对一次不必 include；只有后续需要反复直接看到的记录才 include 固定，后续不再需要固定时可用 unpin 解除。
- 优先局部 context_edit：exclude 只移出工作视图，归档原文仍可回查。一个 rN 可能包含同批多个回执，不能只 exclude 其中一项。若长结果中仅几项有用，先核对同组其他回执；可在一次编辑中用 summary 保留关键原话、数值及其来源（rN，必要时注明 result 序号），再 exclude 整组。若同组还有必须直接看到的原始证据，就保留该组。摘要是你的笔记，请区分观测与推断。
- 长任务完成一个阶段并已把关键结论与证据细节完整落盘到本地工作文件（例如底稿/笔记）后，可用 context_edit 将已消化的原始查阅记录移出视图，只保留精炼摘要与关键引用 rN，避免主视图随轮次线性膨胀；未充分落盘前不要过早整批清空，以免后续反复派 context_recovery 大范围重翻归档。已落盘的结论优先直接用 read_file 回读工作文件，context_recovery 只用于定点查回底稿漏记的原始细节。
- 日常瘦身优先使用 exclude 精确移出已消化的旧大工具结果，保持当前工作台连续；仅在阶段切换、阶段成果已完整落盘到本地文件且视图中绝大多数记录均不再适用时，才使用 base="fresh"。base="fresh" 只默认保留用户原话、update_plan 计划板与当前仍可见的 load_skill 规范记录（无需手工 include 或重新 load_skill，卸载时显式 exclude），会移出对话中的普通记录与子 Agent 回执——因此调用 base="fresh" 时，须在 summary 中保留后续仍需引用或续聊的 agent_id、关键路径/版本标识与未完成细节（或用 include 保留对应 rN），避免清空后反复捞回执或返工。仅记录进度或阶段小结请使用 update_plan 或写入本地文件，不要只传 summary 而不做任何移出/固定/恢复操作（无视图变动会被拒绝）。大幅编辑可先 preview=true；看到预览再决定是否提交。context_edit 必须单独调用。核对编辑回执，误选可用 restore 指定编辑前的 vN；恢复视图不撤销外部操作。`

func ToolNames() []string {
	return []string{"context_inspect", "context_read", "context_edit", "context_export"}
}

func bind[T any](spec tool.Spec, fn func(T) (string, error)) tool.Tool {
	return tool.NewFuncTool(spec, func(_ context.Context, raw json.RawMessage) (tool.Result, error) {
		var a T
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&a); err != nil {
			return tool.Result{}, err
		}
		s, err := fn(a)
		return tool.TextResult(s), err
	})
}
func Tools(m *Manager) []tool.Tool {
	return append(m.historyReaders("context_"), bind(tool.Spec{Name: "context_edit", Description: "调用 context_edit 时，它必须是本轮唯一的工具调用（含预览和恢复）；同轮重复调用或与其他工具混用，整批都不会执行。原子编辑下一轮的工作视图；工具调用与全部结果成组保留。用户消息及正在执行的工具轮不能移除。已加载的 load_skill 记录在自动压缩与 base=\"fresh\" 时默认保留不被压缩，只有显式 exclude 才会卸载。必须产生实际视图变动（移出、固定、取消固定或恢复），不可仅传 summary 追加笔记。回执给出本次编辑之前的版本号。", Parameters: tool.ObjectSchema(map[string]any{
		"base":    map[string]any{"type": "string", "enum": []string{"current", "fresh"}, "description": "默认 current 在现有视图局部修改；仅在阶段切换且成果已落盘时用 fresh（自动保留用户原话、计划板与可见 load_skill，其余记录须靠 summary 交接或 include 保留）"},
		"include": tool.ArrayProp("原样保留的记录号，例如 r18", "string"), "exclude": tool.ArrayProp("整组移出的记录号，例如 r21；日常瘦身优先用 exclude 精确移出已消化的大结果，或显式卸载不再需要的 load_skill。仅在阶段切换、产物已落盘且绝大多数记录均不再适用时才改用 base=\"fresh\"", "string"),
		"unpin":   tool.ArrayProp("取消固定但仍留在工作视图中的记录号，例如 r18；之后可参与自动压缩", "string"),
		"summary": tool.StringProp("配合 base=\"fresh\"、exclude、include 或 unpin 记录结论、失败证据与下一步（用 fresh 时一并交接关键路径/版本标识、仍需引用的 agent_id 与未完成细节）；不可脱离视图变动单独使用"), "restore": tool.StringProp("恢复编辑前版本，例如 v3；保留后来的用户消息"), "preview": tool.BoolProp("只预览差异，不提交编辑"),
	})}, m.editTool))
}

// RecoveryTools reads closed parent records with stable parent numbering.
// Background callers must bind these readers to the acceptance-time snapshot.
func (m *Manager) RecoveryTools() []tool.Tool { return m.historyReaders("parent_") }

func (m *Manager) historyReaders(prefix string) []tool.Tool {
	inspectTool := tool.NewFuncTool(tool.Spec{Name: prefix + "inspect", Description: `搜索原始记录（含已移出工作视图的记录），按新到旧返回 r 引用；支持按 tool 精确筛选工具调用（列出同组内匹配的 result 序号、参数与结果预览），传入 query 时会自动解码 JSON 工具参数（无需反斜杠转义）并给出命中的 result 序号、offset 与上下文片段。首次调用传 {}、{"tool":"delegate_task"} 或 {"query":"关键词"} 即可。无需筛选时省略 tool、before、version、source_of、status，不填空字符串或猜测编号；已知 rN 读原文请直接调用 ` + prefix + `read。`, Parameters: tool.ObjectSchema(map[string]any{
		"query":   tool.StringProp("正文、参数、工具名的关键词"),
		"tool":    tool.StringProp("按工具名精确筛选（忽略大小写），例如 delegate_task、write_file、edit_file、bash；可单独使用列出调用与回执摘要，也可与 query 组合检索"),
		"before":  tool.StringProp("翻页游标，例如 r18"),
		"limit":   tool.IntProp("条数，默认 10，最多 30"),
		"version": tool.StringProp("只看指定版本中可见的记录，例如 v3"), "source_of": tool.StringProp("摘要引用，例如 r23；列出它替代的记录"),
		"status": tool.StringEnumProp("按视图状态筛选：all（默认）、visible（当前可见）、archived（已移出）、pinned（已固定）", "all", "visible", "archived", "pinned"),
	})}, func(_ context.Context, raw json.RawMessage) (tool.Result, error) {
		var a inspectArgs
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&a); err != nil {
			if hasTopLevelJSONField(raw, "ref") {
				return tool.Result{}, fmt.Errorf("%w（已知 rN 读取指定记录原文请改用 %sread）", err, prefix)
			}
			return tool.Result{}, err
		}
		s, err := m.inspect(a)
		return tool.TextResult(s), err
	})
	return []tool.Tool{
		inspectTool,
		bind(tool.Spec{Name: prefix + "read", Description: "读取一组原始记录的片段；结果作为普通工具结果进入当前对话，不会固定该记录。指定 result 时头部会附带对应调用的参数摘要。", Parameters: tool.ObjectSchema(map[string]any{
			"ref": tool.StringProp("记录号，例如 r18"), "result": tool.IntProp("可选：回执给出的组内结果序号，从 1 开始。指定后只读该条结果原文"), "offset": tool.IntProp("字符偏移，从 0 开始"), "limit": tool.IntProp("字符数，默认 4000，最多 16000"),
		}, "ref")}, m.read),
	}
}

type inspectArgs struct {
	Query    string
	Tool     string
	Before   recordRef
	Limit    int
	Version  versionRef
	SourceOf recordRef `json:"source_of"`
	Status   string
}

func (m *Manager) inspect(a inspectArgs) (string, error) {
	if int(a.Before) > len(m.records) || a.Limit < 0 || int(a.Version) > len(m.versions) || int(a.SourceOf) > len(m.records) {
		return "", fmt.Errorf("无效的范围、版本或来源引用")
	}
	statusFilter := strings.TrimSpace(a.Status)
	toolFilter := strings.TrimSpace(a.Tool)
	switch statusFilter {
	case "", "all", "visible", "archived", "pinned":
	default:
		return "", fmt.Errorf("无效的 status 筛选值 %q（可选 all、visible、archived、pinned）", a.Status)
	}
	if a.Limit == 0 {
		a.Limit = 10
	}
	a.Limit = min(a.Limit, 30)
	var b strings.Builder
	rawReqTokens := m.overhead + EstimateTokens(m.messages(m.active.Refs))
	fmt.Fprintf(&b, "请求估算 token=%d；自动压缩阈值=%d；记录数=%d", m.scaleTokens(rawReqTokens), m.threshold, len(m.records))
	if pinCount, pinTokens := m.PinnedStats(); pinCount > 0 {
		fmt.Fprintf(&b, "；固定记录=%d（~%d tokens）", pinCount, pinTokens)
	}
	if skillRefs, skillTokens := m.SkillStats(); len(skillRefs) > 0 {
		fmt.Fprintf(&b, "；默认保留 Skill=%s（~%d tokens，仅显式 exclude 卸载）", formatRefList(skillRefs), skillTokens)
	}
	if len(m.versions) > 0 {
		fmt.Fprintf(&b, "；可恢复 v1 至 v%d", len(m.versions))
	}
	b.WriteString("\n" + m.goalLine())
	var allowed map[int]bool
	if a.Version > 0 {
		allowed = map[int]bool{}
		for _, id := range m.versions[a.Version-1].Refs {
			allowed[id] = true
		}
	}
	if a.SourceOf > 0 {
		sources := map[int]bool{}
		for _, id := range m.records[a.SourceOf-1].Sources {
			if allowed == nil || allowed[id] {
				sources[id] = true
			}
		}
		allowed = sources
	}
	visible := map[int]bool{}
	for _, id := range m.active.Refs {
		visible[id] = true
	}
	pinned := map[int]bool{}
	for _, id := range m.active.Pins {
		pinned[id] = true
	}
	open := m.open()
	count := 0
	start := len(m.records)
	if a.Before > 0 {
		start = min(start, int(a.Before)-1)
	}
	last := 0
	for i := start - 1; i >= 0; i-- {
		id := i + 1
		if id == open || (allowed != nil && !allowed[id]) {
			continue
		}
		switch statusFilter {
		case "visible":
			if !visible[id] {
				continue
			}
		case "archived":
			if visible[id] {
				continue
			}
		case "pinned":
			if !pinned[id] {
				continue
			}
		}
		r := m.records[i]
		var toolSlots []int
		if toolFilter != "" {
			toolSlots = matchingToolSlots(r.Messages, toolFilter)
			if len(toolSlots) == 0 {
				continue
			}
		}
		var hits []inspectHit
		var omittedHits int
		if a.Query != "" {
			hits, omittedHits = findMatchesInSlots(r.Messages, a.Query, toolSlots)
			if len(hits) == 0 {
				continue
			}
		}
		if count == a.Limit {
			fmt.Fprintf(&b, "下一页 before=r%d", last)
			break
		}
		status := "已移出"
		if visible[id] {
			status = "可见"
		}
		if pinned[id] || r.Messages[0].Role == llm.RoleUser {
			status = "受保护"
		} else if visible[id] && isLoadSkillRecord(r) {
			status = "可见(Skill默认保留)"
		}
		fmt.Fprintf(&b, "%s | %s | ~%d tokens\n", m.label(id), status, m.scaleTokens(EstimateTokens(m.messages([]int{id}))))
		if a.Query != "" {
			for _, h := range hits {
				switch h.kind {
				case "result":
					fmt.Fprintf(&b, "  命中 result=%d offset=%d：%s\n", h.slot, h.offset, h.snippet)
				case "args":
					fmt.Fprintf(&b, "  命中调用参数 result=%d（%s）：%s\n", h.slot, h.tool, h.snippet)
				default:
					fmt.Fprintf(&b, "  命中正文 offset=%d：%s\n", h.offset, h.snippet)
				}
			}
			if omittedHits > 0 {
				fmt.Fprintf(&b, "  …同组另有 %d 处命中\n", omittedHits)
			}
		} else if len(toolSlots) > 0 {
			shown := min(len(toolSlots), maxInspectToolSlotsPerRecord)
			for _, slot := range toolSlots[:shown] {
				fmt.Fprintf(&b, "  %s\n", formatToolSlotSummary(r.Messages, slot))
			}
			if len(toolSlots) > shown {
				fmt.Fprintf(&b, "  …同组另有 %d 条 %s 调用\n", len(toolSlots)-shown, toolFilter)
			}
		}
		count++
		last = id
	}
	if count == 0 && toolFilter != "" {
		if hints := m.similarToolNames(toolFilter, open); len(hints) > 0 {
			fmt.Fprintf(&b, "未找到精确匹配工具 %q；历史中相近工具名：%s\n", toolFilter, strings.Join(hints, "、"))
		}
	}
	return b.String(), nil
}

type inspectHit struct {
	kind    string // "result"、"args"、"body"
	slot    int    // 1-based 工具序号（仅 result/args 有效）
	tool    string
	offset  int
	snippet string
}

const maxInspectHitsPerRecord = 4

// findMatches 分别检索组内每个工具结果与解码后的调用参数（支持单组多处命中），均未命中时再回退到整组转写。
func matchingToolSlots(msgs []*llm.Message, toolFilter string) []int {
	if len(msgs) == 0 {
		return nil
	}
	seen := map[int]bool{}
	var slots []int
	if msgs[0] != nil {
		for idx, tc := range msgs[0].ToolCalls {
			if strings.EqualFold(tc.Function.Name, toolFilter) {
				slot := idx + 1
				seen[slot] = true
				slots = append(slots, slot)
			}
		}
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i] != nil && msgs[i].Role == llm.RoleTool && strings.EqualFold(msgs[i].Name, toolFilter) && !seen[i] {
			seen[i] = true
			slots = append(slots, i)
		}
	}
	slices.Sort(slots)
	return slots
}

func formatToolSlotSummary(msgs []*llm.Message, slot int) string {
	name := ""
	argsSummary := ""
	if len(msgs) > 0 && msgs[0] != nil && slot >= 1 && slot <= len(msgs[0].ToolCalls) {
		tc := msgs[0].ToolCalls[slot-1]
		name = tc.Function.Name
		argsSummary = formatToolArgsForSearch(tc.Function.Arguments)
	}
	resPreview := ""
	if slot >= 1 && slot < len(msgs) && msgs[slot] != nil {
		if name == "" {
			name = msgs[slot].Name
		}
		resPreview = short(msgs[slot].Content, 100)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "result=%d（%s）", slot, name)
	if argsSummary != "" {
		fmt.Fprintf(&b, " 参数：%s", short(argsSummary, 100))
	}
	if resPreview != "" {
		fmt.Fprintf(&b, " => %s", resPreview)
	}
	return b.String()
}

func findMatches(msgs []*llm.Message, query string) (hits []inspectHit, omitted int) {
	return findMatchesInSlots(msgs, query, nil)
}

func findMatchesInSlots(msgs []*llm.Message, query string, slots []int) (hits []inspectHit, omitted int) {
	lowerQ := strings.ToLower(query)
	var slotSet map[int]bool
	if len(slots) > 0 {
		slotSet = make(map[int]bool, len(slots))
		for _, s := range slots {
			slotSet[s] = true
		}
	}
	appendHit := func(h inspectHit) {
		if len(hits) < maxInspectHitsPerRecord {
			hits = append(hits, h)
		} else {
			omitted++
		}
	}
	for i := 1; i < len(msgs); i++ {
		if slotSet != nil && !slotSet[i] {
			continue
		}
		if msgs[i] == nil {
			continue
		}
		if off, snip, hit := matchSnippet(msgs[i].Content, lowerQ); hit {
			appendHit(inspectHit{kind: "result", slot: i, offset: off, snippet: snip})
		}
	}
	if len(msgs) > 0 && msgs[0] != nil {
		for idx, tc := range msgs[0].ToolCalls {
			slot := idx + 1
			if slotSet != nil && !slotSet[slot] {
				continue
			}
			readable := formatToolArgsForSearch(tc.Function.Arguments)
			if off, snip, hit := matchSnippet(readable, lowerQ); hit {
				appendHit(inspectHit{kind: "args", slot: slot, tool: tc.Function.Name, offset: off, snippet: snip})
				continue
			}
			if off, snip, hit := matchSnippet(tc.Function.Arguments, lowerQ); hit {
				appendHit(inspectHit{kind: "args", slot: slot, tool: tc.Function.Name, offset: off, snippet: snip})
				continue
			}
			if strings.Contains(strings.ToLower(tc.Function.Name), lowerQ) {
				snip := tc.Function.Name
				if readable != "" {
					snip += "(" + short(readable, 120) + ")"
				}
				appendHit(inspectHit{kind: "args", slot: slot, tool: tc.Function.Name, offset: 0, snippet: snip})
			}
		}
	}
	if len(hits) > 0 || slotSet != nil {
		return hits, omitted
	}
	transcript := FormatTranscript(msgs)
	if off, snip, hit := matchSnippet(transcript, lowerQ); hit {
		return []inspectHit{{kind: "body", offset: off, snippet: snip}}, 0
	}
	return nil, 0
}

// formatToolArgsForSearch 将 JSON 序列化的工具参数解码为易读文本，消除字符串字段中的反斜杠转义，
// 便于 context_inspect 搜索真实命令参数，并在 context_read 头部展示简洁入参摘要。
func formatToolArgsForSearch(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil {
		if len(obj) == 0 {
			return ""
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			switch v := obj[k].(type) {
			case string:
				parts = append(parts, k+"="+v)
			default:
				enc, err := json.Marshal(v)
				if err != nil {
					parts = append(parts, fmt.Sprintf("%s=%v", k, v))
				} else {
					parts = append(parts, k+"="+string(enc))
				}
			}
		}
		return strings.Join(parts, ", ")
	}
	var str string
	if err := json.Unmarshal([]byte(trimmed), &str); err == nil {
		return str
	}
	return trimmed
}

func formatToolCallSummary(slot int, tc llm.ToolCall, maxArgRunes int) string {
	readable := strings.Join(strings.Fields(formatToolArgsForSearch(tc.Function.Arguments)), " ")
	if readable == "" {
		return fmt.Sprintf("[调用 result=%d：%s]", slot, tc.Function.Name)
	}
	return fmt.Sprintf("[调用 result=%d：%s(%s)]", slot, tc.Function.Name, short(readable, maxArgRunes))
}

func matchSnippet(text, lowerQuery string) (offset int, snippet string, ok bool) {
	lowerText := strings.ToLower(text)
	byteIdx := strings.Index(lowerText, lowerQuery)
	if byteIdx < 0 {
		return 0, "", false
	}
	offset = utf8.RuneCountInString(lowerText[:byteIdx])
	qRunes := utf8.RuneCountInString(lowerQuery)
	const beforeCtx, afterCtx = 40, 100
	start := offset - beforeCtx
	if start < 0 {
		start = 0
	}
	limit := (offset - start) + qRunes + afterCtx
	page, count, valid := runePage(text, start, limit)
	if !valid {
		return offset, "", true
	}
	clean := strings.Join(strings.Fields(page), " ")
	total := utf8.RuneCountInString(text)
	var out strings.Builder
	if start > 0 {
		out.WriteString("…")
	}
	out.WriteString(clean)
	if start+count < total {
		out.WriteString("…")
	}
	return offset, out.String(), true
}

type readArgs struct {
	Ref           recordRef
	Result        *int
	Offset, Limit int
}

func (m *Manager) read(a readArgs) (string, error) {
	if a.Ref < 1 || int(a.Ref) > len(m.records) || int(a.Ref) == m.open() {
		return "", fmt.Errorf("引用不存在或尚未闭合")
	}
	msgs := m.records[a.Ref-1].Messages
	if a.Offset < 0 || a.Limit < 0 {
		return "", fmt.Errorf("分页范围无效")
	}
	if a.Limit == 0 {
		a.Limit = 4000
	}
	var raw string
	if a.Result != nil {
		i := *a.Result
		if i < 1 || i >= len(msgs) {
			if len(msgs) <= 1 {
				return "", fmt.Errorf("r%d 不包含工具结果", a.Ref)
			}
			return "", fmt.Errorf("r%d 没有第 %d 个工具结果（有效范围 1..%d）", a.Ref, i, len(msgs)-1)
		}
		raw = msgs[i].Content
	} else {
		raw = FormatTranscript(msgs)
	}
	page, n, ok := runePage(raw, a.Offset, min(a.Limit, 16000))
	if !ok {
		total := utf8.RuneCountInString(raw)
		if a.Result != nil {
			slot := *a.Result
			msg := fmt.Sprintf("r%d 第 %d 个工具结果（%s）共 %d 字符，offset=%d 超出范围", a.Ref, slot, msgs[slot].Name, total, a.Offset)
			if len(msgs) > 2 {
				var others []string
				for j := 1; j < len(msgs); j++ {
					if j == slot {
						continue
					}
					others = append(others, fmt.Sprintf("result=%d（%s，共 %d 字符）", j, msgs[j].Name, utf8.RuneCountInString(msgs[j].Content)))
				}
				msg += "；同组其他结果：" + strings.Join(others, "、")
			}
			return "", fmt.Errorf("%s", msg)
		}
		return "", fmt.Errorf("r%d 转写共 %d 字符，offset=%d 超出范围", a.Ref, total, a.Offset)
	}
	if a.Result != nil {
		slot := *a.Result
		if len(msgs) > 0 && msgs[0] != nil && slot-1 < len(msgs[0].ToolCalls) {
			callLine := formatToolCallSummary(slot, msgs[0].ToolCalls[slot-1], 500)
			return fmt.Sprintf("%s 字符 [%d,%d)/%d\n%s\n%s", m.label(int(a.Ref)), a.Offset, a.Offset+n, utf8.RuneCountInString(raw), callLine, page), nil
		}
	}
	return fmt.Sprintf("%s 字符 [%d,%d)/%d\n%s", m.label(int(a.Ref)), a.Offset, a.Offset+n, utf8.RuneCountInString(raw), page), nil
}
const maxInspectToolSlotsPerRecord = 8

func hasTopLevelJSONField(raw json.RawMessage, field string) bool {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return false
	}
	_, ok := obj[field]
	return ok
}

func (m *Manager) similarToolNames(toolFilter string, open int) []string {
	lower := strings.ToLower(toolFilter)
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		if strings.Contains(strings.ToLower(name), lower) {
			seen[name] = true
			out = append(out, name)
		}
	}
	for i := len(m.records) - 1; i >= 0; i-- {
		if i+1 == open {
			continue
		}
		msgs := m.records[i].Messages
		if len(msgs) > 0 && msgs[0] != nil {
			for _, tc := range msgs[0].ToolCalls {
				add(tc.Function.Name)
			}
		}
		for j := 1; j < len(msgs); j++ {
			if msgs[j] != nil && msgs[j].Role == llm.RoleTool {
				add(msgs[j].Name)
			}
		}
	}
	slices.Sort(out)
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}
