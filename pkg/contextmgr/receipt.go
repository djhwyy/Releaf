package contextmgr

import (
	"fmt"
	"slices"
	"strings"
)

type editArgs struct {
	Base                    string
	Include, Exclude, Unpin []recordRef
	Summary                 string
	Restore                 versionRef
	Preview                 bool
}

func ids(refs []recordRef) []int {
	out := make([]int, len(refs))
	for i, r := range refs {
		out[i] = int(r)
	}
	return out
}

func (m *Manager) editTool(a editArgs) (string, error) {
	e := Edit{Base: a.Base, Include: ids(a.Include), Exclude: ids(a.Exclude), Unpin: ids(a.Unpin), Summary: a.Summary, Restore: int(a.Restore)}
	next := m
	if a.Preview {
		// Edit 只追加不可变记录/版本、替换整个视图。截断容量，避免追加写入共享底层数组。
		copy := *m
		copy.records = slices.Clip(m.records)
		copy.versions = slices.Clip(m.versions)
		copy.pending = nil
		next = &copy
	}
	before := m.active
	oldCount, open := len(m.records), m.open()
	mut, err := next.Edit(e)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if a.Preview {
		b.WriteString("预览（未提交；不创建恢复版本）。\n")
	} else {
		fmt.Fprintf(&b, "已编辑；恢复本次编辑前的视图：restore=\"v%d\"。\n", mut.Version)
	}
	b.WriteString(next.goalLine())
	visible := map[int]bool{}
	for _, id := range next.active.Refs {
		visible[id] = true
	}
	var removed, kept []int
	for _, id := range before.Refs {
		if !visible[id] {
			removed = append(removed, id)
		}
	}
	// 优先显示本次点选的证据，再显示其余仍可见的材料。
	kept = append(kept, e.Include...)
	chosen := map[int]bool{}
	for _, id := range kept {
		chosen[id] = true
	}
	for _, id := range next.active.Refs {
		if id != open && id <= oldCount && !chosen[id] {
			kept = append(kept, id)
		}
	}
	writeList := func(title string, refs []int) {
		fmt.Fprintf(&b, "%s（%d）：", title, len(refs))
		for i, id := range refs[:min(5, len(refs))] {
			if i > 0 {
				b.WriteString("；")
			}
			b.WriteString(next.label(id))
		}
		if len(refs) > 5 {
			fmt.Fprintf(&b, "；另有 %d 条", len(refs)-5)
		}
		b.WriteByte('\n')
	}
	writeList("移出", removed)
	writeList("保留", kept)
	if len(e.Unpin) > 0 {
		writeList("取消固定", e.Unpin)
	}
	if len(mut.SkippedProtected) > 0 {
		fmt.Fprintf(&b, "已跳过受保护的用户原话（%d）：%s\n", len(mut.SkippedProtected), formatRefList(mut.SkippedProtected))
	}
	if len(mut.SkippedAbsent) > 0 {
		fmt.Fprintf(&b, "已跳过不在当前视图中的记录（%d）：%s\n", len(mut.SkippedAbsent), formatRefList(mut.SkippedAbsent))
	}
	if len(next.records) > oldCount {
		if a.Preview {
			fmt.Fprintf(&b, "拟新增助手摘要：%s\n", short(a.Summary, 64))
		} else {
			fmt.Fprintf(&b, "新增：r%d · 助手摘要（正文见独立记录）。\n", len(next.records))
		}
	}
	fmt.Fprintf(&b, "工作消息估算 token %d → %d（不含本回执）。", mut.TokensBefore, mut.TokensAfter)
	return b.String(), nil
}
