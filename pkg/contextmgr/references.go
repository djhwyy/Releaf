package contextmgr

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// 仅工具边界使用带前缀的引用；内部索引与会话快照格式保持不变。
type recordRef int
type versionRef int

func parseRef(raw []byte, prefix string) (int, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && strings.HasPrefix(s, prefix) {
		n, err := strconv.Atoi(s[1:])
		if err == nil && n > 0 && s == prefix+strconv.Itoa(n) {
			return n, nil
		}
	}
	return 0, fmt.Errorf("需要形如 %q 的真实引用；不使用的可选字段请直接省略。如不知道编号，先调用 context_inspect({})", prefix+"1")
}
func (r *recordRef) UnmarshalJSON(raw []byte) error {
	n, e := parseRef(raw, "r")
	*r = recordRef(n)
	return e
}
func (r *versionRef) UnmarshalJSON(raw []byte) error {
	n, e := parseRef(raw, "v")
	*r = versionRef(n)
	return e
}

func short(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func (m *Manager) label(id int) string {
	msg := m.records[id-1].Messages[0]
	kind, detail := "助手消息", msg.Content
	switch {
	case msg.Role == llm.RoleUser:
		kind = "用户原话"
	case len(msg.ToolCalls) > 0:
		names := make([]string, 0, min(4, len(msg.ToolCalls)))
		for _, c := range msg.ToolCalls[:min(4, len(msg.ToolCalls))] {
			names = append(names, c.Function.Name)
		}
		kind = fmt.Sprintf("工具组(%d)：%s", len(msg.ToolCalls), short(strings.Join(names, "、"), 64))
		if len(msg.ToolCalls) > 4 {
			kind += " 等"
		}
		detail = msg.ToolCalls[0].Function.Arguments
	case strings.HasPrefix(detail, "[工作摘要]\n"):
		kind = "助手摘要"
		detail = strings.TrimPrefix(detail, "[工作摘要]\n")
	}
	return fmt.Sprintf("r%d · %s %s", id, kind, short(detail, 64))
}

func (m *Manager) goalLine() string {
	first, last := 0, 0
	for _, id := range m.active.Refs {
		if m.records[id-1].Messages[0].Role == llm.RoleUser {
			if first == 0 {
				first = id
			}
			last = id
		}
	}
	if first == 0 {
		return ""
	}
	line := "最初请求：" + m.label(first)
	if last != first {
		line += "；最近请求：" + m.label(last)
	}
	return line + "\n"
}
