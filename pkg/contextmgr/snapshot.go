package contextmgr

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/djhwyy/Releaf/pkg/llm"
)

const (
	blobOffloadMinBytes = 256 << 10
	blobPreviewRunes    = 200
)

type storedMessage struct {
	Role           llm.Role            `json:"role"`
	Content        string              `json:"content,omitempty"`
	ContentBlob    string              `json:"content_blob,omitempty"`
	ContentBytes   int                 `json:"content_bytes,omitempty"`
	Images         []llm.ImagePart     `json:"images,omitempty"`
	ReasoningItems []llm.ReasoningItem `json:"reasoning_items,omitempty"`
	Name           string              `json:"name,omitempty"`
	ToolCalls      []llm.ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID     string              `json:"tool_call_id,omitempty"`
}

type storedRecord struct {
	Messages     []*storedMessage `json:"messages"`
	Sources      []int            `json:"sources,omitempty"`
	FreshBudgets []int            `json:"fresh_budgets,omitempty"`
}

type snapshot struct {
	Version  int            `json:"version"`
	Records  []storedRecord `json:"records"`
	Active   view           `json:"active"`
	Versions []view         `json:"versions"`
}

func (m *Manager) Snapshot() ([]byte, error) {
	if m.open() != 0 {
		return nil, fmt.Errorf("工具轮尚未闭合，暂不能保存会话")
	}
	// ReasoningContent 仅用于事件轨迹复盘、不会回传模型接口；剥离以显著减小快照体积与落盘开销。
	// 仅对当前活跃用户轮次内且未折叠的助手记录持久化 Responses ReasoningItems，确保断点续跑不断链，同时避免旧轮思考膨胀快照。
	// 当配置了 blobDir 时，超过 256 KiB 的不可变正文外置为按内容寻址的 blob 文件，每轮快照无需重复序列化大正文。
	lastUser := m.lastActiveUserRef()
	activeSet := make(map[int]bool, len(m.active.Refs))
	for _, id := range m.active.Refs {
		activeSet[id] = true
	}
	foldedSet := make(map[int]bool, len(m.active.Folded))
	for _, id := range m.active.Folded {
		foldedSet[id] = true
	}
	compactRecords := make([]storedRecord, len(m.records))
	for recIdx := range m.records {
		recID := recIdx + 1
		persistReasoning := recID > lastUser && activeSet[recID] && !foldedSet[recID]
		rec := &m.records[recIdx]
		msgs := make([]*storedMessage, len(rec.Messages))
		for slot, msg := range rec.Messages {
			if msg == nil {
				continue
			}
			stored := &storedMessage{
				Role:       msg.Role,
				Content:    msg.Content,
				Images:     msg.Images,
				Name:       msg.Name,
				ToolCalls:  msg.ToolCalls,
				ToolCallID: msg.ToolCallID,
			}
			if persistReasoning && slot == 0 && len(msg.ReasoningItems) > 0 {
				stored.ReasoningItems = llm.CloneReasoningItems(msg.ReasoningItems)
			}
			if m.blobDir != "" && len(msg.Content) >= blobOffloadMinBytes {
				blobName, err := m.ensureBlobStored(rec, slot, msg.Content)
				if err != nil {
					return nil, err
				}
				stored.Content = truncateRunes(msg.Content, blobPreviewRunes)
				stored.ContentBlob = blobName
				stored.ContentBytes = len(msg.Content)
			}
			msgs[slot] = stored
		}
		compactRecords[recIdx] = storedRecord{Messages: msgs, Sources: rec.Sources, FreshBudgets: rec.FreshBudgets}
	}
	return json.Marshal(snapshot{2, compactRecords, m.active, m.versions})
}

func (m *Manager) ensureBlobStored(rec *record, slot int, content string) (string, error) {
	if slot < len(rec.blobRefs) && rec.blobRefs[slot] != "" {
		return rec.blobRefs[slot], nil
	}
	sum := sha256.Sum256([]byte(content))
	blobName := hex.EncodeToString(sum[:]) + ".txt"
	if err := os.MkdirAll(m.blobDir, 0o700); err != nil {
		return "", fmt.Errorf("创建快照 blob 目录失败: %w", err)
	}
	targetPath := filepath.Join(m.blobDir, blobName)
	if _, err := os.Stat(targetPath); err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("检查快照 blob 失败: %w", err)
		}
		tmpPath := fmt.Sprintf("%s.%d.tmp", targetPath, os.Getpid())
		if err := os.WriteFile(tmpPath, []byte(content), 0o600); err != nil {
			return "", fmt.Errorf("写入快照 blob 失败: %w", err)
		}
		if err := os.Rename(tmpPath, targetPath); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("提交快照 blob 失败: %w", err)
		}
	}
	if len(rec.blobRefs) < len(rec.Messages) {
		grown := make([]string, len(rec.Messages))
		copy(grown, rec.blobRefs)
		rec.blobRefs = grown
	}
	rec.blobRefs[slot] = blobName
	return blobName, nil
}

func isValidBlobName(name string) bool {
	if len(name) != 68 || !strings.HasSuffix(name, ".txt") {
		return false
	}
	for idx := 0; idx < 64; idx++ {
		ch := name[idx]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

func readBlobFile(blobDir, blobName string) (string, error) {
	if !isValidBlobName(blobName) {
		return "", fmt.Errorf("非法的快照 blob 名称 %q", blobName)
	}
	if strings.TrimSpace(blobDir) == "" {
		return "", fmt.Errorf("快照引用了外置正文 %s，但当前未配置 blob 目录", blobName)
	}
	root, err := os.OpenRoot(blobDir)
	if err != nil {
		return "", fmt.Errorf("打开快照 blob 目录失败: %w", err)
	}
	defer root.Close()
	file, err := root.Open(blobName)
	if err != nil {
		return "", fmt.Errorf("读取快照 blob %s 失败: %w", blobName, err)
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf("读取快照 blob %s 失败: %w", blobName, err)
	}
	return string(raw), nil
}

func (m *Manager) Restore(data []byte) error {
	blobDir := m.blobDir
	var s snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s.Version != 2 {
		return fmt.Errorf("不支持快照版本 %d；旧会话文件未修改，请使用新的会话 ID", s.Version)
	}
	records := make([]record, len(s.Records))
	for recIdx, sr := range s.Records {
		if len(sr.Messages) == 0 || sr.Messages[0] == nil {
			return fmt.Errorf("记录 %d 为空", recIdx+1)
		}
		msgs := make([]*llm.Message, len(sr.Messages))
		var blobRefs []string
		for slot, sm := range sr.Messages {
			if sm == nil {
				continue
			}
			content := sm.Content
			if sm.ContentBlob != "" {
				loaded, err := readBlobFile(blobDir, sm.ContentBlob)
				if err != nil {
					return fmt.Errorf("记录 %d 第 %d 条消息恢复失败: %w", recIdx+1, slot+1, err)
				}
				content = loaded
				if blobRefs == nil {
					blobRefs = make([]string, len(sr.Messages))
				}
				blobRefs[slot] = sm.ContentBlob
			}
			msgs[slot] = &llm.Message{
				Role:           sm.Role,
				Content:        content,
				Images:         sm.Images,
				ReasoningItems: llm.CloneReasoningItems(sm.ReasoningItems),
				Name:           sm.Name,
				ToolCalls:      sm.ToolCalls,
				ToolCallID:     sm.ToolCallID,
			}
		}
		first := msgs[0]
		if first.Role != llm.RoleUser && first.Role != llm.RoleAssistant || len(first.ToolCalls) != len(msgs)-1 {
			return fmt.Errorf("记录 %d 角色无效或工具轮未闭合", recIdx+1)
		}
		if len(sr.FreshBudgets) > 0 && len(sr.FreshBudgets) != len(msgs)-1 {
			return fmt.Errorf("记录 %d 的首次展示预算数量无效", recIdx+1)
		}
		for callIdx, c := range first.ToolCalls {
			msg := msgs[callIdx+1]
			if first.Role != llm.RoleAssistant || msg == nil || msg.Role != llm.RoleTool || msg.ToolCallID != c.ID {
				return fmt.Errorf("记录 %d 的工具配对无效", recIdx+1)
			}
		}
		records[recIdx] = record{Messages: msgs, Sources: sr.Sources, FreshBudgets: sr.FreshBudgets, blobRefs: blobRefs}
	}
	for _, v := range append([]view{s.Active}, s.Versions...) {
		seen := map[int]bool{}
		for _, id := range v.Refs {
			if id <= 0 || id > len(records) || seen[id] {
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
	for recIdx, rec := range records {
		if rec.Messages[0].Role == llm.RoleUser && !active[recIdx+1] {
			return fmt.Errorf("快照遗漏用户消息 %d", recIdx+1)
		}
	}
	*m = Manager{records: records, active: s.Active, versions: s.Versions, blobDir: blobDir}
	return nil
}
