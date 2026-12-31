package skill

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/djhwyy/Releaf/pkg/tool"
)

// RegisterTools 把 list_skills 与 load_skill 注册进工具注册表。
func RegisterTools(r *tool.Registry, set *Set) error {
	if r == nil {
		return fmt.Errorf("工具注册表不能为空")
	}
	if set == nil {
		return fmt.Errorf("skill.Set 不能为空")
	}

	listTool := tool.NewFuncTool(tool.Spec{
		Name:        "list_skills",
		Description: "列出当前已发现的可用 skill（名称、描述与加载状态）。skill 是按需加载的专项流程说明；当任务与某个 skill 的描述匹配时，应先调用 load_skill 加载完整说明再执行任务。",
		Parameters:  tool.ObjectSchema(map[string]any{}),
	}, func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
		return tool.TextResult(set.describeList()), nil
	})

	loadTool := tool.NewFuncTool(tool.Spec{
		Name: "load_skill",
		Description: "按名称加载一个 skill 的完整说明（SKILL.md 正文）到当前上下文中；也可以通过 resource 参数读取该技能目录内的参考资料（相对路径，例如 references/guide.md）。" +
			"加载后请按照 skill 中的步骤与约束完成任务。" +
			"已加载的 load_skill 结果默认不会被自动压缩、微压缩折叠或 context_edit(base=\"fresh\") 清除，无需重复加载；只有显式调用 context_edit 的 exclude 才会卸载对应 skill 内容。",
		Parameters: tool.ObjectSchema(map[string]any{
			"name":     tool.StringProp("要加载的 skill 名称（可从系统提示的可用 Skills 列表或 list_skills 获取）"),
			"resource": tool.StringProp("可选：要读取的技能目录内参考文件相对路径，例如 references/guide.md；不传则加载技能主说明"),
		}, "name"),
	}, func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
		var payload struct {
			Name     string `json:"name"`
			Resource string `json:"resource"`
		}
		if err := json.Unmarshal(args, &payload); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		name := strings.TrimSpace(payload.Name)
		if name == "" {
			return tool.Result{}, fmt.Errorf("name 不能为空")
		}
		sk, ok := set.Get(name)
		if !ok {
			names := set.Names()
			if len(names) == 0 {
				return tool.Result{}, fmt.Errorf("未找到 skill %q：当前没有发现任何 skill", name)
			}
			return tool.Result{}, fmt.Errorf("未找到 skill %q，可用 skills: %s", name, strings.Join(names, ", "))
		}
		resource := strings.TrimSpace(payload.Resource)
		if resource != "" {
			content, err := sk.ReadResource(resource)
			if err != nil {
				return tool.Result{}, err
			}
			set.markLoaded(sk.Name)
			return tool.TextResult(fmt.Sprintf("[Skill 资源: %s / %s]\n%s", sk.Name, resource, strings.TrimRight(content, "\n"))), nil
		}
		set.markLoaded(sk.Name)
		var b strings.Builder
		fmt.Fprintf(&b, "[已加载 Skill: %s]\n描述: %s\n技能目录: %s\n---\n%s", sk.Name, sk.Description, sk.Dir, sk.Body)
		if resources := sk.ListResources(); len(resources) > 0 {
			fmt.Fprintf(&b, "\n\n[技能目录附带资源（参考文档请用 load_skill(name=%q, resource=\"相对路径\") 读取；需用 bash 执行附带脚本时请直接拼接上方技能目录路径，不要用 ls/find 探测技能目录）]\n", sk.Name)
			for _, res := range resources {
				fmt.Fprintf(&b, "- %s\n", res)
			}
		}
		return tool.TextResult(b.String()), nil
	})

	if err := r.Register(listTool); err != nil {
		return fmt.Errorf("注册 list_skills 失败: %w", err)
	}
	if err := r.Register(loadTool); err != nil {
		return fmt.Errorf("注册 load_skill 失败: %w", err)
	}
	return nil
}

func (s *Set) describeList() string {
	if s == nil || len(s.order) == 0 {
		return "当前没有发现任何 skill。"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "可用 skills（共 %d 个）：\n", len(s.order))
	for _, name := range s.order {
		sk := s.skills[name]
		status := "未加载"
		if s.IsLoaded(name) {
			status = "已加载"
		}
		fmt.Fprintf(&b, "- %s [%s]: %s\n", sk.Name, status, oneLine(sk.Description))
	}
	fmt.Fprintf(&b, "使用 load_skill(name) 加载完整说明；需要参考资料时可传 resource 参数。")
	return b.String()
}
