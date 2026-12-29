package contextmgr

import (
	"encoding/json"
	"fmt"

	"github.com/djhwyy/Releaf/pkg/llm"
)

type snapshot struct {
	Version  int      `json:"version"`
	Records  []record `json:"records"`
	Active   view     `json:"active"`
	Versions []view   `json:"versions"`
}

func (m *Manager) Snapshot() ([]byte, error) {
	if m.open() != 0 {
		return nil, fmt.Errorf("工具轮尚未闭合，暂不能保存会话")
	}
	// ReasoningContent 仅用于事件轨迹复盘、不会回传模型接口；剥离以显著减小快照体积与落盘开销。
	compactRecords := make([]record, len(m.records))
	for i, r := range m.records {
		msgs := make([]*llm.Message, len(r.Messages))
		for j, msg := range r.Messages {
			if msg == nil {
				continue
			}
			if msg.ReasoningContent != "" {
				cp := *msg
				cp.ReasoningContent = ""
				msgs[j] = &cp
			} else {
				msgs[j] = msg
			}
		}
		compactRecords[i] = record{Messages: msgs, Sources: r.Sources, FreshBudgets: r.FreshBudgets}
	}
	return json.Marshal(snapshot{2, compactRecords, m.active, m.versions})
}
func (m *Manager) Restore(data []byte) error {
	var s snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s.Version != 2 {
		return fmt.Errorf("不支持快照版本 %d；旧会话文件未修改，请使用新的会话 ID", s.Version)
	}
	for i, r := range s.Records {
		if len(r.Messages) == 0 || r.Messages[0] == nil {
			return fmt.Errorf("记录 %d 为空", i+1)
		}
		first := r.Messages[0]
		if first.Role != llm.RoleUser && first.Role != llm.RoleAssistant || len(first.ToolCalls) != len(r.Messages)-1 {
			return fmt.Errorf("记录 %d 角色无效或工具轮未闭合", i+1)
		}
		if len(r.FreshBudgets) > 0 && len(r.FreshBudgets) != len(r.Messages)-1 {
			return fmt.Errorf("记录 %d 的首次展示预算数量无效", i+1)
		}
		for j, c := range first.ToolCalls {
			msg := r.Messages[j+1]
			if first.Role != llm.RoleAssistant || msg == nil || msg.Role != llm.RoleTool || msg.ToolCallID != c.ID {
				return fmt.Errorf("记录 %d 的工具配对无效", i+1)
			}
		}
	}
	for _, v := range append([]view{s.Active}, s.Versions...) {
		seen := map[int]bool{}
		for _, id := range v.Refs {
			if id <= 0 || id > len(s.Records) || seen[id] {
				return fmt.Errorf("视图引用 %d 无效", id)
			}
			seen[id] = true
		}
		for _, id := range v.Pins {
			if !seen[id] {
				return fmt.Errorf("视图保护引用 %d 无效", id)
			}
		}
		for _, id := range v.Folded {
			if !seen[id] {
				return fmt.Errorf("视图折叠引用 %d 无效", id)
			}
		}
	}
	active := map[int]bool{}
	for _, id := range s.Active.Refs {
		active[id] = true
	}
	for i, r := range s.Records {
		if r.Messages[0].Role == llm.RoleUser && !active[i+1] {
			return fmt.Errorf("快照遗漏用户消息 %d", i+1)
		}
	}
	*m = Manager{records: s.Records, active: s.Active, versions: s.Versions}
	return nil
}
