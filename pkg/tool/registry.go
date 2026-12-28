package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/djhwyy/Releaf/pkg/llm"
)

const (
	// MetaListExtraTools 列出尚未加载的额外工具。
	MetaListExtraTools = "list_extra_tools"
	// MetaLoadExtraTools 加载指定的额外工具。
	MetaLoadExtraTools = "load_extra_tools"
)

type entry struct {
	tool     Tool
	deferred bool
	loaded   bool
}

// Registry 管理工具的注册、按需加载与执行。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]*entry
	order   []string
}

// NewRegistry 创建空注册表。
func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]*entry)}
}

// Register 注册一个默认可见的工具。
func (r *Registry) Register(t Tool) error {
	return r.add(t, false)
}

// Has 判断指定名称的工具是否已注册（包括尚未加载的 deferred 工具）。
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.entries[name]
	return ok
}

// CloneFiltered 返回当前注册表的独立副本（共享工具实现与 deferred 加载状态），
// filter 返回 false 的工具会被排除。
func (r *Registry) CloneFiltered(filter func(name string, spec Spec) bool) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	clone := NewRegistry()
	for _, name := range r.order {
		e := r.entries[name]
		spec := e.tool.Spec()
		if filter != nil && !filter(name, spec) {
			continue
		}
		clone.entries[name] = &entry{tool: e.tool, deferred: e.deferred, loaded: e.loaded}
		clone.order = append(clone.order, name)
	}
	return clone
}

// RegisterDeferred 注册一个按需加载的额外工具（初始不出现在工具列表中）。
func (r *Registry) RegisterDeferred(t Tool) error {
	return r.add(t, true)
}

func (r *Registry) add(t Tool, deferred bool) error {
	if t == nil {
		return fmt.Errorf("工具不能为空")
	}
	name := strings.TrimSpace(t.Spec().Name)
	if name == "" {
		return fmt.Errorf("工具名不能为空")
	}
	if name == MetaListExtraTools || name == MetaLoadExtraTools || name == "job_wait" || name == "job_result" || name == "job_cancel" {
		return fmt.Errorf("工具名 %q 为系统保留名称", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.entries[name]; exists {
		return fmt.Errorf("工具 %q 重复注册", name)
	}
	r.entries[name] = &entry{tool: t, deferred: deferred}
	r.order = append(r.order, name)
	return nil
}

// Specs 返回当前模型可见的工具列表（已加载工具 + 按需加载元工具）。
func (r *Registry) Specs() []llm.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := make([]llm.ToolSpec, 0, len(r.entries)+2)
	for _, name := range r.order {
		e := r.entries[name]
		if e.deferred && !e.loaded {
			continue
		}
		spec := e.tool.Spec()
		specs = append(specs, llm.ToolSpec{
			Name:        spec.Name,
			Description: spec.Description,
			Parameters:  spec.Parameters,
		})
	}
	if r.hasDeferredLocked() {
		specs = append(specs, metaToolSpecs()...)
	}
	return specs
}

func (r *Registry) hasDeferredLocked() bool {
	for _, e := range r.entries {
		if e.deferred {
			return true
		}
	}
	return false
}

// DeferredSpecs 返回尚未加载的额外工具定义。
func (r *Registry) DeferredSpecs() []Spec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Spec, 0)
	for _, name := range r.order {
		e := r.entries[name]
		if e.deferred && !e.loaded {
			out = append(out, e.tool.Spec())
		}
	}
	return out
}

// LoadedDeferred 按注册顺序返回已加载的 deferred 工具名称，供会话快照持久化。
func (r *Registry) LoadedDeferred() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for _, name := range r.order {
		e := r.entries[name]
		if e.deferred && e.loaded {
			out = append(out, name)
		}
	}
	return out
}

// LoadDeferred 加载指定的额外工具，返回新加载成功的名称与不存在的名称。
func (r *Registry) LoadDeferred(names []string) (loaded []string, unknown []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]bool, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		e, ok := r.entries[name]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		e.loaded = true
		loaded = append(loaded, name)
	}
	return loaded, unknown
}

func metaToolSpecs() []llm.ToolSpec {
	return []llm.ToolSpec{
		{
			Name:        MetaListExtraTools,
			Description: "获取当前还没有出现在工具列表中、但可以按需加载的额外工具列表。返回结果里包含工具名称和描述，便于你判断是否需要加载",
			Parameters:  ObjectSchema(map[string]any{}),
		},
		{
			Name:        MetaLoadExtraTools,
			Description: "加载指定的额外工具。加载成功后，这些工具会固定出现在后续所有轮次的工具列表中",
			Parameters: ObjectSchema(map[string]any{
				"tools": ArrayProp("需要加载的额外工具名称列表", "string"),
			}, "tools"),
		},
	}
}

// Execute 执行指定工具，任何参数错误、工具错误或 panic 都会转换为 IsError 结果返回给模型。
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage) Result {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) {
		return ErrorResult(fmt.Sprintf("工具 %q 的参数不是合法的 JSON：%s", name, string(trimmed)))
	}
	if name == MetaListExtraTools || name == MetaLoadExtraTools {
		return r.executeMeta(name, trimmed)
	}

	r.mu.RLock()
	e, ok := r.entries[name]
	var t Tool
	var deferredUnloaded bool
	if ok {
		t = e.tool
		deferredUnloaded = e.deferred && !e.loaded
	}
	r.mu.RUnlock()

	if !ok {
		return ErrorResult(fmt.Sprintf("未知工具 %q，请只使用当前工具列表中的工具。", name))
	}
	if deferredUnloaded {
		return ErrorResult(fmt.Sprintf("工具 %q 尚未加载，请先调用 %s 加载后再使用。", name, MetaLoadExtraTools))
	}

	res, err := safeExecute(ctx, t, trimmed)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return res
}

func safeExecute(ctx context.Context, t Tool, args json.RawMessage) (res Result, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("工具 %s 执行发生 panic: %v", t.Spec().Name, rec)
		}
	}()
	return t.Execute(ctx, args)
}

func (r *Registry) executeMeta(name string, args json.RawMessage) Result {
	switch name {
	case MetaListExtraTools:
		specs := r.DeferredSpecs()
		if len(specs) == 0 {
			return TextResult("当前所有额外工具都已加载，没有更多可加载的工具。")
		}
		var b strings.Builder
		fmt.Fprintf(&b, "可加载的额外工具（共 %d 个）：\n", len(specs))
		for _, s := range specs {
			desc := strings.TrimSpace(s.Description)
			if desc == "" {
				desc = "（无描述）"
			}
			fmt.Fprintf(&b, "- %s: %s\n", s.Name, desc)
		}
		fmt.Fprintf(&b, "如需使用，请调用 %s 并传入工具名称列表。", MetaLoadExtraTools)
		return TextResult(b.String())
	case MetaLoadExtraTools:
		var payload struct {
			Tools []string `json:"tools"`
		}
		if err := json.Unmarshal(args, &payload); err != nil {
			return ErrorResult(fmt.Sprintf("参数解析失败：%v（需要 {\"tools\":[\"工具名\"]}）", err))
		}
		if len(payload.Tools) == 0 {
			return ErrorResult("tools 不能为空，请传入要加载的工具名称列表")
		}
		loaded, unknown := r.LoadDeferred(payload.Tools)
		var parts []string
		if len(loaded) > 0 {
			parts = append(parts, "已加载额外工具: "+strings.Join(loaded, ", "))
		}
		if len(unknown) > 0 {
			parts = append(parts, "不存在或不可加载的工具: "+strings.Join(unknown, ", "))
		}
		if len(parts) == 0 {
			return TextResult("没有加载任何工具。")
		}
		res := TextResult(strings.Join(parts, "；"))
		if len(loaded) == 0 {
			res.IsError = true
		}
		return res
	}
	return ErrorResult(fmt.Sprintf("未知的元工具 %q", name))
}
