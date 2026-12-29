package contextmgr

import (
	"fmt"
	"strings"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func (m *Manager) NextRef() int { return len(m.records) + 1 }

// 旧任务快照没有起始引用；找不到原始用户消息时，不向审查者开放旧记录。
func (m *Manager) TaskStart(objective string) int {
	for i := len(m.records) - 1; i >= 0; i-- {
		msg := m.records[i].Messages[0]
		if msg.Role == llm.RoleUser && msg.Content == objective {
			return i + 1
		}
	}
	return m.NextRef()
}

// ReviewTools 由同步审查者持有。两个闭包只读取生产者记录，不改变任一工作视图。
func (m *Manager) ReviewTools(first int) []tool.Tool {
	type page struct {
		Archive bool
		Offset  int
	}
	return []tool.Tool{
		bind(tool.Spec{Name: "review_inspect", Description: "按当前工作视图顺序列出本次任务记录的引用及角色标签；archive=true 仅列已移出记录。每页最多 20 条。", Parameters: tool.ObjectSchema(map[string]any{"archive": tool.BoolProp("是否列归档"), "offset": tool.IntProp("分页起点，默认 0")})}, func(p page) (string, error) {
			if p.Offset < 0 {
				return "", fmt.Errorf("offset 不能为负")
			}
			ids := m.active.Refs
			if p.Archive {
				visible := map[int]bool{}
				for _, id := range ids {
					visible[id] = true
				}
				ids = nil
				for id := first; id <= len(m.records); id++ {
					if !visible[id] {
						ids = append(ids, id)
					}
				}
			}
			var b strings.Builder
			n := 0
			for _, id := range ids {
				if id < first {
					continue
				}
				if n >= p.Offset {
					if n-p.Offset == 20 {
						fmt.Fprintf(&b, "下一页 offset=%d", n)
						break
					}
					b.WriteString(m.label(id) + "\n")
				}
				n++
			}
			if b.Len() == 0 {
				return "本页无记录", nil
			}
			return b.String(), nil
		}),
		bind(tool.Spec{Name: "review_read", Description: "按引用分页读取本任务工作记录或归档原文，保留消息角色；result 指定组内工具结果。", Parameters: tool.ObjectSchema(map[string]any{"ref": tool.StringProp("记录引用，如 r12"), "result": tool.IntProp("组内工具结果序号，从 1 开始"), "offset": tool.IntProp("字符偏移"), "limit": tool.IntProp("字符数，默认 4000，最大 16000")}, "ref")}, func(a readArgs) (string, error) {
			if int(a.Ref) < first {
				return "", fmt.Errorf("引用不属于本次任务")
			}
			return m.read(a)
		}),
	}
}
