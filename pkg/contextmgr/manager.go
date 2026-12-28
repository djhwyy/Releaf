// Package contextmgr 将原始记录与每次请求实际使用的工作视图分开保存。
package contextmgr

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// 引用从 1 开始。一组工具调用和全部返回共享一个引用，不能拆开编辑。
type record struct {
	Messages []*llm.Message `json:"messages"`
	Sources  []int          `json:"sources,omitempty"`
}

type view struct {
	Refs   []int `json:"refs"`
	Pins   []int `json:"pins,omitempty"`
	Folded []int `json:"folded,omitempty"`
}

func (v view) clone() view {
	return view{slices.Clone(v.Refs), slices.Clone(v.Pins), slices.Clone(v.Folded)}
}

type Manager struct {
	records             []record
	active              view
	versions            []view // 编辑前的视图；仅保存引用，不复制正文。
	pending             []Mutation
	threshold, overhead int // 来自当前 Agent 的系统提示和工具定义，不写入快照。
	tokenScale          float64
}

type Mutation struct {
	Action                                                   string
	Version                                                  int
	MessagesBefore, MessagesAfter, TokensBefore, TokensAfter int
}

type Stats struct{ Messages, EstimatedTokens, ArchivedToolResults int }

func New() *Manager { return &Manager{} }

func (m *Manager) add(r record) int {
	m.records = append(m.records, r)
	return len(m.records)
}

func (m *Manager) Append(msg *llm.Message) {
	if msg == nil {
		return
	}
	id := m.add(record{Messages: []*llm.Message{msg.Clone()}})
	m.active.Refs = append(m.active.Refs, id)
}
func (m *Manager) AppendUser(text string) { m.Append(&llm.Message{Role: llm.RoleUser, Content: text}) }

func (m *Manager) AppendToolResult(id, name, content string) error {
	ref := m.open()
	if ref == 0 {
		return fmt.Errorf("没有等待结果的工具轮：%s", id)
	}
	r := &m.records[ref-1]
	want := r.Messages[0].ToolCalls[len(r.Messages)-1]
	if want.ID != id || want.Function.Name != name {
		return fmt.Errorf("工具结果与待完成调用 %s/%s 不匹配", want.Function.Name, want.ID)
	}
	r.Messages = append(r.Messages, &llm.Message{Role: llm.RoleTool, ToolCallID: id, Name: name, Content: content})
	if len(r.Messages)-1 == len(r.Messages[0].ToolCalls) && len(m.records) > ref {
		// 执行期间把未闭合的工具组留在末尾，以便收齐回执。在此期间新建的
		// 记录只可能是工作摘要；闭合后把工具组放回这些可见摘要之前。
		refs := m.active.Refs
		last := len(refs) - 1
		if pos := slices.IndexFunc(refs[:last], func(id int) bool { return id > ref }); pos >= 0 {
			copy(refs[pos+1:], refs[pos:last])
			refs[pos] = ref
		}
	}
	return nil
}

// 返回尚未收齐工具结果的记录；闭合后原文不再改变。
func (m *Manager) open() int {
	if len(m.active.Refs) == 0 {
		return 0
	}
	id := m.active.Refs[len(m.active.Refs)-1]
	msgs := m.records[id-1].Messages
	if len(msgs[0].ToolCalls) > len(msgs)-1 {
		return id
	}
	return 0
}

func (m *Manager) FinishPending() {
	if id := m.open(); id != 0 {
		msgs := m.records[id-1].Messages
		for _, c := range msgs[0].ToolCalls[len(msgs)-1:] {
			_ = m.AppendToolResult(c.ID, c.Function.Name, "[工具调用中断，没有可用结果]")
		}
	}
}

func (m *Manager) messages(ids []int) []*llm.Message {
	return m.projectMessages(ids, true)
}

// projectMessages 在 applyFold 为 false 时忽略一级微压缩折叠（仍对 >32KB 超大结果做首尾保护），
// 让二级摘要模型能看到被临时折叠的完整 <=32KB 工具回执。
func (m *Manager) projectMessages(ids []int, applyFold bool) []*llm.Message {
	var out []*llm.Message
	for _, id := range ids {
		folded := applyFold && slices.Contains(m.active.Folded, id)
		for slot, msg := range m.records[id-1].Messages {
			out = append(out, visibleMessage(id, slot, msg, folded))
		}
	}
	return out
}
func (m *Manager) Messages() []*llm.Message { return llm.CloneMessages(m.messages(m.active.Refs)) }
func (m *Manager) Stats() Stats {
	msgs := m.messages(m.active.Refs)
	s := Stats{Messages: len(msgs), EstimatedTokens: EstimateTokens(msgs)}
	for _, r := range m.records {
		s.ArchivedToolResults += len(r.Messages) - 1
	}
	return s
}
func (m *Manager) CloneInherited() *Manager {
	child := New()
	end := len(m.records)
	open := m.open()
	if open != 0 && open == end {
		end--
	}
	for i, r := range m.records[:end] {
		if i+1 == open {
			child.Append(&llm.Message{Role: llm.RoleAssistant, Content: "[父 Agent 未完成的工具调用已省略]"})
			continue
		}
		child.add(record{llm.CloneMessages(r.Messages), slices.Clone(r.Sources)})
	}
	child.active = m.active.clone()
	child.active.Refs = without(child.active.Refs, open)
	child.active.Folded = without(child.active.Folded, open)
	for _, v := range m.versions {
		child.versions = append(child.versions, v.clone())
	}
	return child
}

func (m *Manager) DrainMutations() []Mutation { out := m.pending; m.pending = nil; return out }

func (m *Manager) SetBudget(threshold, overhead int) {
	m.threshold, m.overhead = threshold, overhead
}

// SetTokenScale 设置基于真实模型 PromptTokens 校准的系数（<=0 时按 1.0 计算）。
func (m *Manager) SetTokenScale(scale float64) {
	m.tokenScale = scale
}

func (m *Manager) scaleTokens(raw int) int {
	if raw <= 0 || m.tokenScale <= 0 {
		return raw
	}
	scaled := int(float64(raw)*m.tokenScale + 0.5)
	if scaled < 1 {
		return 1
	}
	return scaled
}

// PinnedStats 返回当前工作视图中固定记录的数量与估算 token 占用。
func (m *Manager) PinnedStats() (count, tokens int) {
	if len(m.active.Pins) == 0 {
		return 0, 0
	}
	return len(m.active.Pins), m.scaleTokens(EstimateTokens(m.messages(m.active.Pins)))
}

type Edit struct {
	Base    string `json:"base"`
	Include []int  `json:"include"`
	Exclude []int  `json:"exclude"`
	Unpin   []int  `json:"unpin"`
	Summary string `json:"summary"`
	Restore int    `json:"restore"`
}

func (m *Manager) Edit(e Edit) (Mutation, error) { return m.edit(e, "edit") }

func (m *Manager) edit(e Edit, action string) (Mutation, error) {
	v := m.active.clone()
	open := m.open()
	switch {
	case e.Restore != 0:
		if e.Restore < 1 || e.Restore > len(m.versions) || e.Base != "" || len(e.Include)+len(e.Exclude)+len(e.Unpin) > 0 || e.Summary != "" {
			return Mutation{}, fmt.Errorf("restore 必须单独指定已有版本")
		}
		v = m.versions[e.Restore-1].clone()
	case e.Base == "fresh":
		v = view{}
	case e.Base == "" || e.Base == "current":
	default:
		return Mutation{}, fmt.Errorf("未知的 base: %s", e.Base)
	}
	show, pin, folded := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, id := range v.Refs {
		show[id] = true
	}
	for _, id := range v.Pins {
		pin[id] = true
	}
	for _, id := range v.Folded {
		folded[id] = true
	}
	seen := map[int]bool{}
	for _, ids := range [][]int{e.Include, e.Exclude, e.Unpin} {
		for _, id := range ids {
			if id <= 0 || id > len(m.records) || id == open || seen[id] {
				return Mutation{}, fmt.Errorf("引用 r%d 无效、重复或尚未闭合", id)
			}
			seen[id] = true
		}
	}
	for _, id := range e.Include {
		show[id] = true
		pin[id] = true
		delete(folded, id)
	}
	current := map[int]bool{}
	if len(e.Exclude) > 0 {
		for _, id := range m.active.Refs {
			current[id] = true
		}
	}
	for _, id := range e.Exclude {
		if m.records[id-1].Messages[0].Role == llm.RoleUser {
			return Mutation{}, fmt.Errorf("用户原话 r%d 受保护", id)
		}
		if !current[id] {
			return Mutation{}, fmt.Errorf("r%d 已不在工作视图中；请用 context_inspect 核对目标", id)
		}
		delete(show, id)
		delete(pin, id)
		delete(folded, id)
	}
	for _, id := range e.Unpin {
		if !pin[id] {
			return Mutation{}, fmt.Errorf("r%d 当前未被固定；请用 context_inspect 核对目标", id)
		}
		delete(pin, id)
	}
	next := view{}
	var removed []int
	for _, id := range m.active.Refs {
		if !show[id] && id != open && m.records[id-1].Messages[0].Role != llm.RoleUser {
			removed = append(removed, id)
		}
	}
	// 保留已有视图的相对顺序（摘要可能排在较新的工具调用之前）。
	for _, id := range v.Refs {
		if show[id] && id != open {
			next.Refs = append(next.Refs, id)
		}
	}
	present := map[int]bool{}
	for _, id := range next.Refs {
		present[id] = true
	}
	for i, r := range m.records {
		id := i + 1
		if id != open && !present[id] && (show[id] || r.Messages[0].Role == llm.RoleUser) {
			pos := slices.IndexFunc(next.Refs, func(other int) bool { return other > id })
			if pos < 0 {
				pos = len(next.Refs)
			}
			next.Refs = slices.Insert(next.Refs, pos, id)
		}
		if pin[id] {
			next.Pins = append(next.Pins, id)
		}
		if folded[id] && (show[id] || r.Messages[0].Role == llm.RoleUser) {
			next.Folded = append(next.Folded, id)
		}
	}
	summary := strings.TrimSpace(e.Summary)
	if summary == "" && slices.Equal(next.Refs, without(m.active.Refs, open)) && slices.Equal(next.Pins, m.active.Pins) && slices.Equal(next.Folded, m.active.Folded) {
		return Mutation{}, fmt.Errorf("视图没有变化")
	}
	before := m.messages(m.active.Refs)
	previous := m.active.clone()
	previous.Refs = without(previous.Refs, open)
	m.versions = append(m.versions, previous)
	if summary != "" {
		id := m.add(record{Messages: []*llm.Message{{Role: llm.RoleAssistant, Content: "[工作摘要]\n" + summary}}, Sources: removed})
		pos := len(next.Refs)
		if action == "auto_compact" && len(removed) > 0 {
			// 将摘要插入最后一条被移除记录原来的位置，避免跨用户纠正压缩时出现时序倒流。
			lastRemoved := removed[len(removed)-1]
			pos = 0
			for _, ref := range m.active.Refs {
				if ref == lastRemoved {
					break
				}
				if show[ref] {
					pos++
				}
			}
		}
		next.Refs = slices.Insert(next.Refs, pos, id)
	}
	if open != 0 {
		next.Refs = append(next.Refs, open)
	}
	m.active = next
	after := m.messages(next.Refs)
	mut := Mutation{action, len(m.versions), len(before), len(after), EstimateTokens(before), EstimateTokens(after)}
	m.pending = append(m.pending, mut)
	return mut, nil
}

func without(ids []int, id int) []int {
	return slices.DeleteFunc(slices.Clone(ids), func(n int) bool { return n == id })
}

const (
	SkipNone              = ""
	SkipNoCandidates      = "no_candidates"
	SkipPinnedBlocking    = "pinned_blocking"
	SkipTooSmall          = "too_small"
	SkipSummaryNotShorter = "summary_not_shorter"
)

// CompactOptions 控制二级 LLM 自动压缩的保留窗口与防抖门槛。
type CompactOptions struct {
	KeepRecent         int
	MinCandidateTokens int
	// MaxSummaryChars 限制单次送给摘要模型的记录总字符数（<=0 不限制）。
	// 超限时按完整记录边界截取前缀子集，确保未送审的记录不会被移出工作视图。
	MaxSummaryChars int
}

// CompactInput 打包传给摘要模型的只读背景与按 rN 编号的待压缩记录。
type CompactInput struct {
	ContextBrief string
	Transcript   string
	Messages     []*llm.Message
	Refs         []int
}

// CompactOutcome 描述一次二级自动压缩的结果或未触发替换的精确原因。
type CompactOutcome struct {
	Mutation        Mutation
	Changed         bool
	Skip            string
	CandidateTokens int
}

// MicroCompact 是一级零模型调用压缩：把保留窗口之前未固定的较大工具回执（>2KB）在视图层折叠为首尾预览；
// 当 allowFoldUser 为 true（即当前 Agent 具备 context_read 回读能力）时，也折叠保留窗口之前的超长用户消息（>32KB）。
// 原文不受影响，可通过 context_read 读取或通过 restore / include 还原。
func (m *Manager) MicroCompact(keep int, allowFoldUser bool) (Mutation, bool) {
	cut := m.compactCut(keep)
	var toFold []int
	for _, id := range m.active.Refs[:cut] {
		r := m.records[id-1]
		if slices.Contains(m.active.Pins, id) || slices.Contains(m.active.Folded, id) || id == m.open() {
			continue
		}
		if r.Messages[0].Role == llm.RoleUser {
			if !allowFoldUser || len(r.Messages[0].Content) <= inlineResultBytes {
				continue
			}
			origTokens := EstimateTokens(m.messages([]int{id}))
			foldedMsg := visibleMessage(id, 0, r.Messages[0], true)
			if EstimateTokens([]*llm.Message{foldedMsg}) < origTokens {
				toFold = append(toFold, id)
			}
			continue
		}
		origTokens := EstimateTokens(m.messages([]int{id}))
		var foldedMsgs []*llm.Message
		canFold := false
		for slot, msg := range r.Messages {
			if msg.Role == llm.RoleTool && len(msg.Content) > microCompactMinBytes && len(msg.Content) <= inlineResultBytes {
				canFold = true
			}
			foldedMsgs = append(foldedMsgs, visibleMessage(id, slot, msg, true))
		}
		if canFold && EstimateTokens(foldedMsgs) < origTokens {
			toFold = append(toFold, id)
		}
	}
	if len(toFold) == 0 {
		return Mutation{}, false
	}
	before := m.messages(m.active.Refs)
	open := m.open()
	previous := m.active.clone()
	previous.Refs = without(previous.Refs, open)
	previous.Folded = without(previous.Folded, open)
	m.versions = append(m.versions, previous)
	folded := map[int]bool{}
	for _, id := range m.active.Folded {
		folded[id] = true
	}
	for _, id := range toFold {
		folded[id] = true
	}
	nextFolded := make([]int, 0, len(folded))
	for i := range m.records {
		if folded[i+1] {
			nextFolded = append(nextFolded, i+1)
		}
	}
	m.active.Folded = nextFolded
	after := m.messages(m.active.Refs)
	mut := Mutation{"micro_compact", len(m.versions), len(before), len(after), EstimateTokens(before), EstimateTokens(after)}
	m.pending = append(m.pending, mut)
	return mut, true
}

func (m *Manager) compactCut(keep int) int {
	cut := len(m.active.Refs)
	for keep > 0 && cut > 0 {
		cut--
		keep -= len(m.records[m.active.Refs[cut]-1].Messages)
	}
	return cut
}

func (m *Manager) AutoCompact(ctx context.Context, keep int, summarize func(context.Context, []*llm.Message) (string, error)) (Mutation, bool, error) {
	out, err := m.AutoCompactWith(ctx, CompactOptions{KeepRecent: keep}, func(ctx context.Context, in CompactInput) (string, error) {
		return summarize(ctx, in.Messages)
	})
	return out.Mutation, out.Changed, err
}

// AutoCompactWith 执行二级自动压缩，向摘要模型提供用户目标/纠正/固定记录背景及 rN 编号，并返回精确的跳过原因。
func (m *Manager) AutoCompactWith(ctx context.Context, opts CompactOptions, summarize func(context.Context, CompactInput) (string, error)) (CompactOutcome, error) {
	cut := m.compactCut(opts.KeepRecent)
	var ids []int
	pinnedBeforeCut := 0
	for _, id := range m.active.Refs[:cut] {
		r := m.records[id-1]
		if r.Messages[0].Role == llm.RoleUser || id == m.open() {
			continue
		}
		if slices.Contains(m.active.Pins, id) {
			pinnedBeforeCut++
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		if pinnedBeforeCut > 0 {
			return CompactOutcome{Skip: SkipPinnedBlocking}, nil
		}
		return CompactOutcome{Skip: SkipNoCandidates}, nil
	}
	selectedIDs, summaryMsgs, transcript := m.selectSummaryBatch(ids, opts.MaxSummaryChars)
	msgs := m.messages(selectedIDs)
	rawCandTokens := EstimateTokens(msgs)
	scaledCandTokens := m.scaleTokens(rawCandTokens)
	if opts.MinCandidateTokens > 0 && scaledCandTokens < opts.MinCandidateTokens {
		return CompactOutcome{Skip: SkipTooSmall, CandidateTokens: scaledCandTokens}, nil
	}
	in := CompactInput{
		ContextBrief: m.compactContextBrief(),
		Transcript:   transcript,
		Messages:     llm.CloneMessages(summaryMsgs),
		Refs:         slices.Clone(selectedIDs),
	}
	text, err := summarize(ctx, in)
	if err != nil {
		return CompactOutcome{CandidateTokens: scaledCandTokens}, err
	}
	if strings.TrimSpace(text) == "" {
		return CompactOutcome{CandidateTokens: scaledCandTokens}, fmt.Errorf("摘要为空")
	}
	if EstimateTextTokens("[工作摘要]\n"+text)+4 >= rawCandTokens {
		return CompactOutcome{Skip: SkipSummaryNotShorter, CandidateTokens: scaledCandTokens}, nil
	}
	mut, err := m.edit(Edit{Exclude: selectedIDs, Summary: text}, "auto_compact")
	if err != nil {
		return CompactOutcome{CandidateTokens: scaledCandTokens}, err
	}
	return CompactOutcome{Mutation: mut, Changed: true, CandidateTokens: scaledCandTokens}, nil
}

// selectSummaryBatch 按整条记录边界选择本次送给摘要模型的候选前缀。
// 若首条记录自身已超过 maxChars，则将该记录各回执降级为首尾预览后单独送审，避免跨记录盲切丢失中间记录。
func (m *Manager) selectSummaryBatch(ids []int, maxChars int) (selected []int, summaryMsgs []*llm.Message, transcript string) {
	var b strings.Builder
	totalRunes := 0
	for _, id := range ids {
		recMsgs := m.projectMessages([]int{id}, false)
		chunk := fmt.Sprintf("=== r%d ===\n%s", id, FormatTranscript(recMsgs))
		chunkRunes := utf8.RuneCountInString(chunk)
		if maxChars > 0 {
			if len(selected) > 0 && totalRunes+chunkRunes > maxChars {
				break
			}
			if len(selected) == 0 && chunkRunes > maxChars {
				var foldedMsgs []*llm.Message
				for slot, msg := range m.records[id-1].Messages {
					foldedMsgs = append(foldedMsgs, visibleMessage(id, slot, msg, true))
				}
				recMsgs = foldedMsgs
				chunk = fmt.Sprintf("=== r%d ===\n%s", id, FormatTranscript(recMsgs))
				selected = append(selected, id)
				summaryMsgs = append(summaryMsgs, recMsgs...)
				b.WriteString(chunk)
				break
			}
		}
		selected = append(selected, id)
		summaryMsgs = append(summaryMsgs, recMsgs...)
		b.WriteString(chunk)
		totalRunes += chunkRunes
	}
	return selected, summaryMsgs, b.String()
}

func (m *Manager) compactContextBrief() string {
	var b strings.Builder
	var users, pins []int
	for _, id := range m.active.Refs {
		if m.records[id-1].Messages[0].Role == llm.RoleUser {
			users = append(users, id)
		}
	}
	for _, id := range m.active.Pins {
		pins = append(pins, id)
	}
	if len(users) > 0 {
		b.WriteString("[用户目标与后续纠正（原文自动保留，仅作取舍依据，勿重复复述）]\n")
		for _, id := range users {
			msg := visibleMessage(id, 0, m.records[id-1].Messages[0], false)
			fmt.Fprintf(&b, "- r%d: %s\n", id, short(msg.Content, 300))
		}
	}
	if len(pins) > 0 {
		b.WriteString("[已固定保留的证据（原文保留，仅作衔接参考）]\n")
		for _, id := range pins {
			fmt.Fprintf(&b, "- %s\n", m.label(id))
		}
	}
	return strings.TrimSpace(b.String())
}

func FormatTranscript(msgs []*llm.Message) string {
	var b strings.Builder
	for _, msg := range msgs {
		fmt.Fprintf(&b, "[%s %s %s] %s\n", msg.Role, msg.Name, msg.ToolCallID, msg.Content)
		for _, c := range msg.ToolCalls {
			fmt.Fprintf(&b, "[%s %s] %s\n", c.Function.Name, c.ID, c.Function.Arguments)
		}
	}
	return b.String()
}
