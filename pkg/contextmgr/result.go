package contextmgr

import (
	"fmt"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// 按字节控制单条回执；最大回读页（4000 个 Unicode 字符）也能直接进入工作视图。
const inlineResultBytes = 32 * 1024

// 原文始终保存在 record.Messages，包括从旧快照恢复的记录。仅构造请求时投影。
func visibleResult(ref, slot int, msg *llm.Message) *llm.Message {
	if msg.Role != llm.RoleTool || len(msg.Content) <= inlineResultBytes {
		return msg
	}
	page, _, _ := runePage(msg.Content, 0, 256)
	out := *msg
	out.Content = fmt.Sprintf("[大工具结果已归档：%d 字节；以下仅为开头预览]\n%s\n[按需读取原文：context_read({\"ref\":\"r%d\",\"result\":%d,\"offset\":0,\"limit\":1200})]", len(msg.Content), page, ref, slot)
	return &out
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
