package contextmgr

import (
	"fmt"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// 按字节控制单条回执；最大回读页（4000 个 Unicode 字符）也能直接进入工作视图。
const (
	inlineResultBytes    = 32 * 1024
	microCompactMinBytes = 2 * 1024
	previewEdgeRunes     = 256
)

// 原文始终保存在 record.Messages，包括从旧快照恢复的记录。仅构造请求时投影。
func visibleMessage(ref, slot int, msg *llm.Message, folded bool) *llm.Message {
	switch msg.Role {
	case llm.RoleUser:
		if !folded || len(msg.Content) <= inlineResultBytes {
			return msg
		}
		head, _, tail, _, omittedBytes := runeHeadTail(msg.Content, previewEdgeRunes, previewEdgeRunes)
		if omittedBytes <= 0 {
			return msg
		}
		out := *msg
		out.Content = fmt.Sprintf(
			"[超长用户原话已归档：%d 字节；首尾各保留 %d 字，中间省略 %d 字节]\n%s\n……（省略中间 %d 字节）……\n%s\n[按需读取完整原话：context_read({\"ref\":\"r%d\",\"offset\":0,\"limit\":1200})]",
			len(msg.Content), previewEdgeRunes, omittedBytes,
			head, omittedBytes, tail,
			ref,
		)
		return &out
	case llm.RoleTool:
		large := len(msg.Content) > inlineResultBytes
		if !large && !(folded && len(msg.Content) > microCompactMinBytes) {
			return msg
		}
		head, headCount, tail, _, omittedBytes := runeHeadTail(msg.Content, previewEdgeRunes, previewEdgeRunes)
		if omittedBytes <= 0 {
			return msg
		}
		label := "大工具结果已归档"
		if !large {
			label = "旧工具结果已折叠"
		}
		out := *msg
		out.Content = fmt.Sprintf(
			"[%s：%d 字节；首尾各保留 %d 字，中间省略 %d 字节]\n%s\n……（省略中间 %d 字节）……\n%s\n[按需读取原文：context_read({\"ref\":\"r%d\",\"result\":%d,\"offset\":%d,\"limit\":1200})]",
			label, len(msg.Content), previewEdgeRunes, omittedBytes,
			head, omittedBytes, tail,
			ref, slot, headCount,
		)
		return &out
	default:
		return msg
	}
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
