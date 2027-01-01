package contextmgr

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// 按 Unicode 字符数控制单条回执内联上限，避免中文因 UTF-8 3 字节/字被过早折叠；
// load_skill 返回的是模型显式请求的规范说明，给予 64k 宽松上限；
// context_read/parent_read/review_read 自身已受 16k 分页上限约束，首次展示免于二次截断；
// delegate_task 及承载子 Agent 汇报的 job_result 在闭合时按自动压缩阈值 90% 水位优先完整透出，仅压缩超出部分。
const (
	loadSkillToolName            = "load_skill"
	delegateTaskToolName         = "delegate_task"
	jobResultToolName            = "job_result"
	subagentResultPrefix         = "[子 Agent 结果]"
	contextReadToolName          = "context_read"
	parentReadToolName           = "parent_read"
	reviewReadToolName           = "review_read"
	inlineResultRunes            = 24000
	skillInlineResultRunes       = 64000
	batchFreshResultRunes        = 36000
	delegateFallbackBatchRunes   = 96000
	delegateHeadroomPercent      = 90
	minFreshResultRunes          = 4000
	minFreshBatchFloorCap        = 12000
	freshTruncateMinSavingsRunes = 2000
	freshTailMaxRunes            = 4000
	microCompactMinRunes         = 2000
	previewEdgeRunes             = 256
)

func isContextReadTool(name string) bool {
	return name == contextReadToolName || name == parentReadToolName || name == reviewReadToolName
}

func isDelegateReportMessage(msg *llm.Message) bool {
	if msg == nil || msg.Role != llm.RoleTool {
		return false
	}
	if msg.Name == delegateTaskToolName {
		return true
	}
	return msg.Name == jobResultToolName && strings.HasPrefix(msg.Content, subagentResultPrefix)
}

func inlineLimitForTool(name string) int {
	if name == loadSkillToolName {
		return skillInlineResultRunes
	}
	return inlineResultRunes
}

// exceedsRunes 以 O(1) 快路径和有界扫描判断字符数是否超过 limit，不遍历超大字符串正文。
func exceedsRunes(s string, limit int) bool {
	if len(s) <= limit {
		return false
	}
	if len(s) > limit*utf8.UTFMax {
		return true
	}
	count := 0
	for i := 0; i < len(s); {
		_, n := utf8.DecodeRuneInString(s[i:])
		i += n
		count++
		if count > limit {
			return true
		}
	}
	return false
}

// 原文始终保存在 record.Messages，包括从旧快照恢复的记录。仅构造请求时投影。
func visibleMessage(ref, slot int, msg *llm.Message, folded bool, freshBudget int) *llm.Message {
	return visibleMessageWithReasoning(ref, slot, msg, folded, freshBudget, false)
}

func visibleMessageWithReasoning(ref, slot int, msg *llm.Message, folded bool, freshBudget int, keepReasoning bool) *llm.Message {
	out := *msg
	changed := false
	if !keepReasoning && len(out.ReasoningItems) > 0 {
		out.ReasoningItems = nil
		changed = true
	}
	switch msg.Role {
	case llm.RoleUser:
		if folded && exceedsRunes(msg.Content, inlineResultRunes) {
			head, _, tail, _, omittedBytes := runeHeadTail(msg.Content, previewEdgeRunes, previewEdgeRunes)
			if omittedBytes > 0 {
				out.Content = fmt.Sprintf(
					"[超长用户原话已归档：%d 字节；首尾各保留 %d 字，中间省略 %d 字节]\n%s\n……（省略中间 %d 字节）……\n%s\n[按需读取完整原话：context_read({\"ref\":\"r%d\",\"offset\":0,\"limit\":16000})]",
					len(msg.Content), previewEdgeRunes, omittedBytes,
					head, omittedBytes, tail,
					ref,
				)
				changed = true
			}
		}
	case llm.RoleTool:
		if folded && msg.Name != loadSkillToolName && exceedsRunes(msg.Content, microCompactMinRunes) {
			head, headCount, tail, _, omittedBytes := runeHeadTail(msg.Content, previewEdgeRunes, previewEdgeRunes)
			if omittedBytes > 0 {
				out.Content = fmt.Sprintf(
					"[旧工具结果已折叠：%d 字节；首尾各保留 %d 字，中间省略 %d 字节]\n%s\n……（省略中间 %d 字节）……\n%s\n[按需读取原文：context_read({\"ref\":\"r%d\",\"result\":%d,\"offset\":%d,\"limit\":16000})；需要多段时可在同一轮并行调用]",
					len(msg.Content), previewEdgeRunes, omittedBytes,
					head, omittedBytes, tail,
					ref, slot, headCount,
				)
				changed = true
			}
		} else if !folded || msg.Name == loadSkillToolName {
			limit := freshBudget
			if limit <= 0 {
				limit = inlineLimitForTool(msg.Name)
			}
			if exceedsRunes(msg.Content, limit+freshTruncateMinSavingsRunes) {
				headLimit, tailLimit := freshHeadTailLimits(limit)
				head, headCount, tail, tailCount, omittedBytes := runeHeadTail(msg.Content, headLimit, tailLimit)
				if omittedBytes > 0 {
					totalRunes := utf8.RuneCountInString(msg.Content)
					omittedRunes := totalRunes - headCount - tailCount
					suggestedLimit := min(omittedRunes, 16000)
					if suggestedLimit <= 0 {
						suggestedLimit = 16000
					}
					outline := buildOmittedOutline(msg.Content, headCount, totalRunes-tailCount)
					middleNote := fmt.Sprintf("……（省略中间 %d 字 / %d 字节）……", omittedRunes, omittedBytes)
					if outline != "" {
						middleNote += "\n" + outline
					}
					if isDelegateReportMessage(msg) {
						out.Content = fmt.Sprintf(
							"[子 Agent 汇报因上下文空间不足已压缩：共 %d 字（%d 字节）；首次展示保留首部 %d 字与尾部 %d 字，省略中间 %d 字]\n%s\n%s\n%s\n[当前上下文空间紧张，建议先按需用 context_edit 整理已消化记录（避免回读后立刻触发自动压缩被再次折叠），再调用 context_read({\"ref\":\"r%d\",\"result\":%d,\"offset\":%d,\"limit\":%d}) 回读省略原文；或先 context_export({\"ref\":\"r%d\",\"result\":%d,\"path\":\"_tmp/out.txt\"}) 落盘分析]",
							totalRunes, len(msg.Content), headCount, tailCount, omittedRunes,
							head, middleNote, tail,
							ref, slot, headCount, suggestedLimit,
							ref, slot,
						)
					} else {
						out.Content = fmt.Sprintf(
							"[大工具结果已归档：共 %d 字（%d 字节）；首次展示保留首部 %d 字与尾部 %d 字，省略中间 %d 字]\n%s\n%s\n%s\n[按需读取省略原文：context_read({\"ref\":\"r%d\",\"result\":%d,\"offset\":%d,\"limit\":%d})（可同轮并行读多段）；需用 python3/jq 完整分析时可 context_export({\"ref\":\"r%d\",\"result\":%d,\"path\":\"_work/out.txt\"}) 落盘到工作目录]",
							totalRunes, len(msg.Content), headCount, tailCount, omittedRunes,
							head, middleNote, tail,
							ref, slot, headCount, suggestedLimit,
							ref, slot,
						)
					}
					changed = true
				}
			}
		}
	}
	// 一级微压缩折叠旧图片：移出活跃视图的视觉载荷，保留标签提示以便按需重看。
	if folded && len(msg.Images) > 0 {
		labels := make([]string, 0, len(msg.Images))
		for _, img := range msg.Images {
			name := img.Label
			if name == "" {
				name = img.MimeType
			}
			if img.Width > 0 && img.Height > 0 {
				labels = append(labels, fmt.Sprintf("%s(%dx%d)", name, img.Width, img.Height))
			} else if name != "" {
				labels = append(labels, name)
			}
		}
		note := fmt.Sprintf("[旧图片已折叠（共 %d 张：%s）；需要重看时可调用 view_image 或 context_edit({\"include\":[\"r%d\"]}) 恢复]", len(msg.Images), strings.Join(labels, "、"), ref)
		if out.Content != "" {
			out.Content += "\n" + note
		} else {
			out.Content = note
		}
		out.Images = nil
		changed = true
	}
	if !changed {
		return msg
	}
	return &out
}

// compactContextEditSummary 在视图投影层折叠已成功生成独立摘要记录的 context_edit 参数中的 summary，
// 避免同一份摘要正文在 tool_call arguments 与紧随其后的独立 [工作摘要] 消息里重复出现两遍。
// 原始归档记录保持不可变（不影响 context_read、快照与 UI 展示）。
func compactContextEditSummary(msg *llm.Message, receipt string) *llm.Message {
	if msg == nil || msg.Role != llm.RoleAssistant || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "context_edit" {
		return msg
	}
	summaryRef := committedSummaryRef(receipt)
	if summaryRef == "" {
		return msg
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(msg.ToolCalls[0].Function.Arguments), &args); err != nil {
		return msg
	}
	rawSummary, ok := args["summary"].(string)
	if !ok || strings.TrimSpace(rawSummary) == "" {
		return msg
	}
	placeholder := fmt.Sprintf("(正文见 %s 独立摘要记录)", summaryRef)
	if len(rawSummary) <= len(placeholder) {
		return msg
	}
	args["summary"] = placeholder
	encoded, err := json.Marshal(args)
	if err != nil {
		return msg
	}
	out := *msg
	out.ToolCalls = slices.Clone(msg.ToolCalls)
	out.ToolCalls[0].Function.Arguments = string(encoded)
	return &out
}

func committedSummaryRef(receipt string) string {
	const marker = " · 助手摘要（正文见独立记录）。"
	idx := strings.Index(receipt, marker)
	if idx < 0 {
		return ""
	}
	prefix := receipt[:idx]
	const lead = "新增："
	pos := strings.LastIndex(prefix, lead)
	if pos < 0 {
		return ""
	}
	ref := strings.TrimSpace(prefix[pos+len(lead):])
	if !strings.HasPrefix(ref, "r") || len(ref) < 2 {
		return ""
	}
	return ref
}
func freshHeadTailLimits(budget int) (headLimit, tailLimit int) {
	if budget <= 2*previewEdgeRunes {
		half := max(1, budget/2)
		return budget - half, half
	}
	tailLimit = min(budget/5, freshTailMaxRunes)
	if tailLimit < previewEdgeRunes {
		tailLimit = previewEdgeRunes
	}
	headLimit = budget - tailLimit
	if headLimit < previewEdgeRunes {
		headLimit = previewEdgeRunes
	}
	return headLimit, tailLimit
}

// runeHeadTail 仅扫描首尾各若干 Unicode 字符，O(1) 复杂度，不遍历中间正文。
func runeHeadTail(s string, headLimit, tailLimit int) (head string, headCount int, tail string, tailCount int, omittedBytes int) {
	headEnd := 0
	for headCount < headLimit && headEnd < len(s) {
		_, n := utf8.DecodeRuneInString(s[headEnd:])
		headEnd += n
		headCount++
	}
	head = s[:headEnd]
	tailStart := len(s)
	for tailCount < tailLimit && tailStart > headEnd {
		_, n := utf8.DecodeLastRuneInString(s[:tailStart])
		tailStart -= n
		tailCount++
	}
	tail = s[tailStart:]
	omittedBytes = tailStart - headEnd
	return head, headCount, tail, tailCount, omittedBytes
}

// 不把整份原文转成 []rune，读取末页也只分配返回页所需空间。
func runePage(s string, offset, limit int) (text string, count int, ok bool) {
	if offset < 0 {
		return "", 0, false
	}
	for offset > 0 && len(s) > 0 {
		_, n := utf8.DecodeRuneInString(s)
		s = s[n:]
		offset--
	}
	if offset != 0 {
		return "", 0, false
	}
	end := 0
	for count < limit && end < len(s) {
		_, n := utf8.DecodeRuneInString(s[end:])
		end += n
		count++
	}
	return s[:end], count, true
}
