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
	Messages     []*llm.Message `json:"messages"`
	Sources      []int          `json:"sources,omitempty"`
	FreshBudgets []int          `json:"fresh_budgets,omitempty"`
	blobRefs     []string       `json:"-"`
}

func (r record) freshBudgetFor(slot int) int {
	idx := slot - 1
	if idx < 0 || idx >= len(r.FreshBudgets) {
		return 0
	}
	return r.FreshBudgets[idx]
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
	blobDir             string
}

type Mutation struct {
	Action                                                   string
	Version                                                  int
	MessagesBefore, MessagesAfter, TokensBefore, TokensAfter int
	SkippedProtected                                         []int
	SkippedAbsent                                            []int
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
	return m.AppendToolResultWithImages(id, name, content, nil)
}

func (m *Manager) AppendToolResultWithImages(id, name, content string, images []llm.ImagePart) error {
	ref := m.open()
	if ref == 0 {
		return fmt.Errorf("没有等待结果的工具轮：%s", id)
	}
	r := &m.records[ref-1]
	want := r.Messages[0].ToolCalls[len(r.Messages)-1]
	if want.ID != id || want.Function.Name != name {
		return fmt.Errorf("工具结果与待完成调用 %s/%s 不匹配", want.Function.Name, want.ID)
	}
	r.Messages = append(r.Messages, &llm.Message{Role: llm.RoleTool, ToolCallID: id, Name: name, Content: content, Images: slices.Clone(images)})
	if len(r.Messages)-1 == len(r.Messages[0].ToolCalls) {
		m.freezeFreshBudgets(ref)
		if len(m.records) > ref {
			// 执行期间把未闭合的工具组留在末尾，以便收齐回执。在此期间新建的
			// 记录只可能是工作摘要；闭合后把工具组放回这些可见摘要之前。
			refs := m.active.Refs
			last := len(refs) - 1
			if pos := slices.IndexFunc(refs[:last], func(id int) bool { return id > ref }); pos >= 0 {
				copy(refs[pos+1:], refs[pos:last])
				refs[pos] = ref
			}
		}
	}
	return nil
}

// freezeFreshBudgets 在工具组闭合瞬间按当前可用预算冻结首次展示上限，后续轮次保持字节级稳定不破坏 KV Cache：
// - load_skill 独立豁免，且默认不被自动压缩折叠或清理；
// - context_read / parent_read / review_read 自身已受 16k 分页上限约束，首次展示豁免二次截断（进入历史后仍正常微压缩）；
// - 普通工具共享 24k/36k 批配额与注水分配；
// - delegate_task 及承载子 Agent 汇报的 job_result 独立走 90% 自动压缩阈值通道：按体积从小到大贪心完整透出，仅压缩超出 90% 的剩余汇报。
func (m *Manager) freezeFreshBudgets(ref int) {
	rec := &m.records[ref-1]
	resultCount := len(rec.Messages) - 1
	if resultCount <= 0 {
		return
	}
	runeCounts := make([]int, resultCount)
	ordinarySlots := make([]int, 0, resultCount)
	delegateSlots := make([]int, 0, resultCount)
	for idx := 0; idx < resultCount; idx++ {
		msg := rec.Messages[idx+1]
		if msg == nil || msg.Role != llm.RoleTool {
			continue
		}
		runeCounts[idx] = utf8.RuneCountInString(msg.Content)
		if msg.Name == loadSkillToolName || isContextReadTool(msg.Name) {
			continue
		}
		if isDelegateReportMessage(msg) {
			delegateSlots = append(delegateSlots, idx)
			continue
		}
		ordinarySlots = append(ordinarySlots, idx)
	}
	if len(ordinarySlots) == 0 && len(delegateSlots) == 0 {
		return
	}
	budgets := make([]int, resultCount)
	hasBudget := false

	if len(ordinarySlots) > 0 {
		if m.allocateOrdinaryFreshBudgets(ref, ordinarySlots, runeCounts, budgets) {
			hasBudget = true
		}
	}
	if len(delegateSlots) > 0 {
		if m.allocateDelegateFreshBudgets(ref, rec, delegateSlots, runeCounts, budgets) {
			hasBudget = true
		}
	}
	if hasBudget {
		rec.FreshBudgets = budgets
	}
}

func (m *Manager) allocateOrdinaryFreshBudgets(ref int, ordinarySlots []int, runeCounts []int, budgets []int) bool {
	totalDemand := 0
	anyTruncated := false
	for _, idx := range ordinarySlots {
		count := runeCounts[idx]
		totalDemand += min(count, inlineResultRunes)
		if count > inlineResultRunes+freshTruncateMinSavingsRunes {
			anyTruncated = true
		}
	}
	batchBudget := m.freshBatchBudget(ref, ordinarySlots, runeCounts)
	if totalDemand <= batchBudget && !anyTruncated {
		return false
	}
	hasBudget := false
	if totalDemand <= batchBudget {
		for _, idx := range ordinarySlots {
			if runeCounts[idx] > inlineResultRunes+freshTruncateMinSavingsRunes {
				budgets[idx] = inlineResultRunes
				hasBudget = true
			}
		}
		return hasBudget
	}
	// 注水分配：小结果完整保留，超出均分额的大结果按剩余总额公平共享。
	order := slices.Clone(ordinarySlots)
	slices.SortFunc(order, func(left, right int) int {
		leftDemand := min(runeCounts[left], inlineResultRunes)
		rightDemand := min(runeCounts[right], inlineResultRunes)
		if leftDemand != rightDemand {
			return leftDemand - rightDemand
		}
		return left - right
	})
	remaining := batchBudget
	for pos, idx := range order {
		leftCount := len(order) - pos
		share := remaining / leftCount
		demand := min(runeCounts[idx], inlineResultRunes)
		if demand <= share {
			if runeCounts[idx] > demand+freshTruncateMinSavingsRunes {
				budgets[idx] = demand
				hasBudget = true
			}
			remaining -= demand
		} else {
			alloc := max(1, share)
			if runeCounts[idx] > alloc+freshTruncateMinSavingsRunes {
				budgets[idx] = alloc
				hasBudget = true
				remaining -= alloc
			} else {
				remaining -= min(remaining, runeCounts[idx])
			}
		}
	}
	return hasBudget
}

// allocateDelegateFreshBudgets 为 delegate_task 汇报分配首次展示配额：
// 开启自动压缩时以 threshold*90% 为上限，按体积从小到大贪心完整透出，剩余汇报共享余量（保底 minFreshResultRunes）；
// 关闭自动压缩（threshold<=0）时退回 delegateFallbackBatchRunes 字兜底配额，保持相同的贪心策略。
func (m *Manager) allocateDelegateFreshBudgets(ref int, rec *record, delegateSlots []int, runeCounts []int, budgets []int) bool {
	hasBudget := false
	markFull := func(idx int) {
		if runeCounts[idx] > inlineResultRunes {
			budgets[idx] = runeCounts[idx]
			hasBudget = true
		}
	}
	if m.threshold <= 0 {
		order := slices.Clone(delegateSlots)
		slices.SortFunc(order, func(left, right int) int {
			if runeCounts[left] != runeCounts[right] {
				return runeCounts[left] - runeCounts[right]
			}
			return left - right
		})
		usedRunes := 0
		var overflow []int
		for _, idx := range order {
			if usedRunes+runeCounts[idx] <= delegateFallbackBatchRunes {
				usedRunes += runeCounts[idx]
				markFull(idx)
			} else {
				overflow = append(overflow, idx)
			}
		}
		if len(overflow) > 0 {
			remRunes := max(0, delegateFallbackBatchRunes-usedRunes)
			share := remRunes / len(overflow)
			for _, idx := range overflow {
				alloc := max(minFreshResultRunes, share)
				if runeCounts[idx] > alloc+freshTruncateMinSavingsRunes {
					budgets[idx] = alloc
					hasBudget = true
				} else {
					markFull(idx)
				}
			}
		}
		return hasBudget
	}

	targetTokens := m.threshold * delegateHeadroomPercent / 100
	priorRefs := without(m.active.Refs, ref)
	baseRawTokens := EstimateTokens(m.messages(priorRefs)) + m.overhead + EstimateTokens([]*llm.Message{rec.Messages[0]})
	resultCount := len(rec.Messages) - 1
	slotRawTokens := make([]int, resultCount)
	for idx := 0; idx < resultCount; idx++ {
		msg := rec.Messages[idx+1]
		if msg == nil || msg.Role != llm.RoleTool {
			continue
		}
		if isDelegateReportMessage(msg) {
			baseRawTokens += 4
			slotRawTokens[idx] = EstimateTextTokens(msg.Content)
			for _, img := range msg.Images {
				slotRawTokens[idx] += estimateImageTokens(img)
			}
			continue
		}
		proj := visibleMessage(ref, idx+1, msg, false, budgets[idx])
		baseRawTokens += EstimateTokens([]*llm.Message{proj})
	}

	order := slices.Clone(delegateSlots)
	slices.SortFunc(order, func(left, right int) int {
		if slotRawTokens[left] != slotRawTokens[right] {
			return slotRawTokens[left] - slotRawTokens[right]
		}
		return left - right
	})

	usedRawTokens := 0
	var overflow []int
	for _, idx := range order {
		if m.scaleTokens(baseRawTokens+usedRawTokens+slotRawTokens[idx]) <= targetTokens {
			usedRawTokens += slotRawTokens[idx]
			markFull(idx)
		} else {
			overflow = append(overflow, idx)
		}
	}
	if len(overflow) == 0 {
		return hasBudget
	}

	remScaled := max(0, targetTokens-m.scaleTokens(baseRawTokens+usedRawTokens))
	remRaw := remScaled
	if m.tokenScale > 0 {
		remRaw = int(float64(remScaled) / m.tokenScale)
	}
	shareRawTokens := remRaw / len(overflow)
	for _, idx := range overflow {
		alloc := minFreshResultRunes
		if shareRawTokens > 0 && slotRawTokens[idx] > 0 {
			// 按该条汇报自身的中英文 token 密度将剩余 token 配额折算为字符数，避免低估英文或高估中文。
			estRunes := shareRawTokens * runeCounts[idx] / slotRawTokens[idx]
			if estRunes > alloc {
				alloc = estRunes
			}
		}
		if runeCounts[idx] > alloc+freshTruncateMinSavingsRunes {
			budgets[idx] = alloc
			hasBudget = true
		} else {
			markFull(idx)
		}
	}
	return hasBudget
}

func (m *Manager) freshBatchBudget(ref int, normalSlots []int, runeCounts []int) int {
	if m.threshold <= 0 {
		return batchFreshResultRunes
	}
	priorRefs := without(m.active.Refs, ref)
	priorTokens := m.scaleTokens(EstimateTokens(m.messages(priorRefs)) + m.overhead)
	availTokens := m.threshold - priorTokens
	budget := availTokens * 60 / 100
	if budget > batchFreshResultRunes {
		budget = batchFreshResultRunes
	}
	largeCount := 0
	for _, idx := range normalSlots {
		if runeCounts[idx] > minFreshResultRunes {
			largeCount++
		}
	}
	floor := min(minFreshBatchFloorCap, max(1, largeCount)*minFreshResultRunes)
	if budget < floor {
		budget = floor
	}
	return budget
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

// lastActiveUserRef 返回当前工作视图中最后一条用户原话的记录号（无用户消息时返回 0）。
// 只有位于该记录之后且未被微压缩折叠的助手记录才允许向 Responses API 回传 ReasoningItems。
func (m *Manager) lastActiveUserRef() int {
	for i := len(m.active.Refs) - 1; i >= 0; i-- {
		id := m.active.Refs[i]
		if m.records[id-1].Messages[0].Role == llm.RoleUser {
			return id
		}
	}
	return 0
}

func (m *Manager) messages(ids []int) []*llm.Message {
	return m.projectMessages(ids, true)
}

// projectMessages 在 applyFold 为 false 时忽略一级微压缩折叠（仍对 >32KB 超大结果做首尾保护），
// 让二级摘要模型能看到被临时折叠的完整 <=32KB 工具回执。
func (m *Manager) projectMessages(ids []int, applyFold bool) []*llm.Message {
	var out []*llm.Message
	lastUser := m.lastActiveUserRef()
	for _, id := range ids {
		folded := applyFold && slices.Contains(m.active.Folded, id)
		keepReasoning := applyFold && !folded && id > lastUser
		rec := m.records[id-1]
		var editReceipt string
		if len(rec.Messages) == 2 && rec.Messages[1] != nil && rec.Messages[1].Role == llm.RoleTool && rec.Messages[1].Name == "context_edit" {
			editReceipt = rec.Messages[1].Content
		}
		for slot, msg := range rec.Messages {
			projected := visibleMessageWithReasoning(id, slot, msg, folded, rec.freshBudgetFor(slot), keepReasoning && slot == 0)
			if slot == 0 && editReceipt != "" {
				projected = compactContextEditSummary(projected, editReceipt)
			}
			out = append(out, projected)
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
		child.add(record{Messages: llm.CloneMessages(r.Messages), Sources: slices.Clone(r.Sources), FreshBudgets: slices.Clone(r.FreshBudgets)})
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

// SetBlobDir 设置超大消息正文的外部不可变 blob 归档目录（为空时全部内联保存在快照 JSON 中）。
func (m *Manager) SetBlobDir(dir string) {
	m.blobDir = strings.TrimSpace(dir)
}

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

func isLoadSkillRecord(r record) bool {
	for _, msg := range r.Messages[1:] {
		if msg != nil && msg.Role == llm.RoleTool && msg.Name == loadSkillToolName {
			return true
		}
	}
	return false
}

// SkillStats 返回当前工作视图中默认保留的 load_skill 记录引用与估算 token 占用。
func (m *Manager) SkillStats() (refs []int, tokens int) {
	open := m.open()
	for _, id := range m.active.Refs {
		if id == open {
			continue
		}
		if isLoadSkillRecord(m.records[id-1]) {
			refs = append(refs, id)
		}
	}
	if len(refs) == 0 {
		return nil, 0
	}
	return refs, m.scaleTokens(EstimateTokens(m.messages(refs)))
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
		if strings.TrimSpace(e.Summary) == "" && len(e.Include) == 0 {
			return Mutation{}, fmt.Errorf("使用 base=\"fresh\" 清空旧视图时，请通过 summary 写明已落盘路径、仍需引用的子 Agent agent_id/回执与待办项（或用 include 保留关键记录），避免清空后丢失上下文状态")
		}
		v = view{}
		// base="fresh" 默认保留当前仍可见的 load_skill 记录（已卸载的不复活；显式 exclude 可卸载）。
		for _, id := range m.active.Refs {
			if id == open {
				continue
			}
			if isLoadSkillRecord(m.records[id-1]) {
				v.Refs = append(v.Refs, id)
				if slices.Contains(m.active.Pins, id) {
					v.Pins = append(v.Pins, id)
				}
				if slices.Contains(m.active.Folded, id) {
					v.Folded = append(v.Folded, id)
				}
			}
		}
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
	var invalidRefs []string
	for _, ids := range [][]int{e.Include, e.Exclude, e.Unpin} {
		for _, id := range ids {
			if id <= 0 || id > len(m.records) || id == open || seen[id] {
				invalidRefs = append(invalidRefs, fmt.Sprintf("r%d", id))
				continue
			}
			seen[id] = true
		}
	}
	if len(invalidRefs) > 0 {
		return Mutation{}, fmt.Errorf("引用 %s 无效、重复或尚未闭合", strings.Join(invalidRefs, "、"))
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
	var skippedProtected, skippedAbsent []int
	for _, id := range e.Exclude {
		if m.records[id-1].Messages[0].Role == llm.RoleUser {
			skippedProtected = append(skippedProtected, id)
			continue
		}
		if !current[id] {
			skippedAbsent = append(skippedAbsent, id)
			continue
		}
		delete(show, id)
		delete(pin, id)
		delete(folded, id)
	}
	var notPinned []string
	for _, id := range e.Unpin {
		if !pin[id] {
			notPinned = append(notPinned, fmt.Sprintf("r%d", id))
			continue
		}
		delete(pin, id)
	}
	if len(notPinned) > 0 {
		return Mutation{}, fmt.Errorf("%s 当前未被固定；请用 context_inspect 核对目标", strings.Join(notPinned, "、"))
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
	viewUnchanged := slices.Equal(next.Refs, without(m.active.Refs, open)) && slices.Equal(next.Pins, m.active.Pins) && slices.Equal(next.Folded, m.active.Folded)
	if viewUnchanged {
		var reasons []string
		if len(skippedProtected) > 0 {
			reasons = append(reasons, "受保护的用户原话："+formatRefList(skippedProtected))
		}
		if len(skippedAbsent) > 0 {
			reasons = append(reasons, "已不在当前视图中："+formatRefList(skippedAbsent))
		}
		if summary != "" {
			msg := "本次 context_edit 未移出、固定、解除固定或恢复任何记录；仅记录进度或摘要请使用 update_plan 或写入本地文件，若要瘦身视图请配合 base=\"fresh\" 或指定有效的 exclude 记录号"
			if len(reasons) > 0 {
				msg += "（已跳过 " + strings.Join(reasons, "；") + "）"
			}
			return Mutation{}, fmt.Errorf("%s", msg)
		}
		if len(reasons) > 0 {
			return Mutation{}, fmt.Errorf("视图没有变化（已跳过 %s）", strings.Join(reasons, "；"))
		}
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
	mut := Mutation{
		Action:           action,
		Version:          len(m.versions),
		MessagesBefore:   len(before),
		MessagesAfter:    len(after),
		TokensBefore:     EstimateTokens(before),
		TokensAfter:      EstimateTokens(after),
		SkippedProtected: skippedProtected,
		SkippedAbsent:    skippedAbsent,
	}
	m.pending = append(m.pending, mut)
	return mut, nil
}

func formatRefList(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("r%d", id)
	}
	return strings.Join(parts, "、")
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

// MicroCompact 是一级零模型调用压缩：把保留窗口之前未固定且非 load_skill 的较大工具回执（>2KB）在视图层折叠为首尾预览；
// 当 allowFoldUser 为 true（即当前 Agent 具备 context_read 回读能力）时，也折叠保留窗口之前的超长用户消息（>32KB）。
// 原文不受影响，可通过 context_read 读取或通过 restore / include 还原。
func (m *Manager) MicroCompact(keep int, allowFoldUser bool) (Mutation, bool) {
	cut := m.compactCut(keep)
	lastUser := m.lastActiveUserRef()
	var toFold []int
	for _, id := range m.active.Refs[:cut] {
		r := m.records[id-1]
		if slices.Contains(m.active.Pins, id) || slices.Contains(m.active.Folded, id) || id == m.open() {
			continue
		}
		if r.Messages[0].Role == llm.RoleUser {
			hasImages := len(r.Messages[0].Images) > 0
			if !hasImages && (!allowFoldUser || !exceedsRunes(r.Messages[0].Content, inlineResultRunes)) {
				continue
			}
			origTokens := EstimateTokens(m.messages([]int{id}))
			foldedMsg := visibleMessage(id, 0, r.Messages[0], true, 0)
			if EstimateTokens([]*llm.Message{foldedMsg}) < origTokens {
				toFold = append(toFold, id)
			}
			continue
		}
		origTokens := EstimateTokens(m.messages([]int{id}))
		var foldedMsgs []*llm.Message
		canFold := false
		for slot, msg := range r.Messages {
			if len(msg.Images) > 0 ||
				(slot == 0 && id > lastUser && msg.Role == llm.RoleAssistant && len(msg.ReasoningItems) > 0) ||
				(msg.Role == llm.RoleTool && msg.Name != loadSkillToolName && exceedsRunes(msg.Content, microCompactMinRunes)) {
				canFold = true
			}
			foldedMsgs = append(foldedMsgs, visibleMessage(id, slot, msg, true, r.freshBudgetFor(slot)))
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
	mut := Mutation{
		Action:         "micro_compact",
		Version:        len(m.versions),
		MessagesBefore: len(before),
		MessagesAfter:  len(after),
		TokensBefore:   EstimateTokens(before),
		TokensAfter:    EstimateTokens(after),
	}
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
		if slices.Contains(m.active.Pins, id) || isLoadSkillRecord(r) {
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
					foldedMsgs = append(foldedMsgs, visibleMessage(id, slot, msg, true, 0))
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
	var users, pins, skills []int
	pinned := map[int]bool{}
	for _, id := range m.active.Pins {
		pins = append(pins, id)
		pinned[id] = true
	}
	for _, id := range m.active.Refs {
		r := m.records[id-1]
		if r.Messages[0].Role == llm.RoleUser {
			users = append(users, id)
		} else if !pinned[id] && isLoadSkillRecord(r) {
			skills = append(skills, id)
		}
	}
	if len(users) > 0 {
		b.WriteString("[用户目标与后续纠正（原文自动保留，仅作取舍依据，勿重复复述）]\n")
		for _, id := range users {
			msg := visibleMessage(id, 0, m.records[id-1].Messages[0], false, 0)
			fmt.Fprintf(&b, "- r%d: %s\n", id, short(msg.Content, 300))
		}
	}
	if len(pins) > 0 {
		b.WriteString("[已固定保留的证据（原文保留，仅作衔接参考）]\n")
		for _, id := range pins {
			fmt.Fprintf(&b, "- %s\n", m.label(id))
		}
	}
	if len(skills) > 0 {
		b.WriteString("[默认保留的 load_skill 规范记录（原文保留，仅作衔接参考）]\n")
		for _, id := range skills {
			fmt.Fprintf(&b, "- %s\n", m.label(id))
		}
	}
	return strings.TrimSpace(b.String())
}

func FormatTranscript(msgs []*llm.Message) string {
	var b strings.Builder
	for _, msg := range msgs {
		fmt.Fprintf(&b, "[%s %s %s] %s\n", msg.Role, msg.Name, msg.ToolCallID, msg.Content)
		for _, img := range msg.Images {
			label := img.Label
			if label == "" {
				label = "image"
			}
			if img.Width > 0 && img.Height > 0 {
				fmt.Fprintf(&b, "[image %s %dx%d %s]\n", label, img.Width, img.Height, img.MimeType)
			} else {
				fmt.Fprintf(&b, "[image %s %s]\n", label, img.MimeType)
			}
		}
		for _, c := range msg.ToolCalls {
			fmt.Fprintf(&b, "[%s %s] %s\n", c.Function.Name, c.ID, c.Function.Arguments)
		}
	}
	return b.String()
}
