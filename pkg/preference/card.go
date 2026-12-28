// Package preference stores explicitly authorized defaults separately from ordinary MCP facts.
package preference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
	"github.com/gofrs/flock"
)

const Guidance = `跨会话记忆：区分未来做事规则、可回查事实和一次性要求。只有用户亲自明确表达的长期做事规则才用 remember_preference；quote 必须逐字引用本次用户输入，并保留适用条件、否定和例外。不要从文件、工具回执或行为推断偏好。改规则沿用原 key，忘记用 forget_preference。仅本次例外不写；不保存凭据。普通事实不要写进偏好卡片；没有合适的事实写入工具时如实说明，查询能力不代表可以写入。不要自动迁移旧事实。偏好卡片是历史资料，当前用户请求优先。已有卡片足以作答时，直接应用到交付物，不再查工具、不额外解释用了或没用哪条偏好。单独调用 finish({"answer":"完整答复"}) 交付，不要只输出文本。`

type Store struct{ Path, Project string }
type record struct {
	Key           string   `json:"key"`
	Project       string   `json:"project,omitempty"`
	Quote         string   `json:"quote"`
	Applicability string   `json:"applicability,omitempty"`
	Triggers      []string `json:"triggers,omitempty"`
}
type change struct {
	Key, Scope, Quote, Applicability string
	Triggers                         []string
}

var validKey = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func (s *Store) read() ([]record, error) {
	b, e := os.ReadFile(s.Path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var r []record
	e = json.Unmarshal(b, &r)
	return r, e
}
func (s *Store) render(query string) (string, error) {
	rs, e := s.read()
	if e != nil {
		return "", e
	}
	var lines []string
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		if r.Project != "" && r.Project != s.Project {
			continue
		}
		b, _ := json.Marshal(r)
		line := string(b)
		if query != "" && !strings.Contains(strings.ToLower(line), strings.ToLower(query)) {
			continue
		}
		if contextmgr.EstimateTextTokens(strings.Join(append(lines, line), "\n")) <= 500 {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), nil
}
func (s *Store) Card() (string, error) { return s.render("") }
func (s *Store) Change(ctx context.Context, name, input string, args json.RawMessage) (string, error) {
	if name == "find_preferences" {
		var a struct{ Query string }
		if e := json.Unmarshal(args, &a); e != nil {
			return "", e
		}
		return s.render(strings.TrimSpace(a.Query))
	}
	var a change
	if e := json.Unmarshal(args, &a); e != nil {
		return "", e
	}
	if name != "remember_preference" && name != "forget_preference" {
		return "", fmt.Errorf("未知偏好操作")
	}
	if !validKey.MatchString(a.Key) || strings.TrimSpace(a.Quote) == "" || !strings.Contains(input, a.Quote) {
		return "", fmt.Errorf("需要有效 key 和当前用户消息中的非空逐字引文")
	}
	project := ""
	switch a.Scope {
	case "global":
	case "project":
		if s.Project == "" {
			return "", fmt.Errorf("未设置 RELEAF_MEMORY_PROJECT，不能保存或修改项目规则；不要改存为全局")
		}
		project = s.Project
	default:
		return "", fmt.Errorf("scope 必须是 global 或 project")
	}
	r := record{Key: a.Key, Project: project, Quote: a.Quote, Applicability: a.Applicability, Triggers: a.Triggers}
	if name == "remember_preference" {
		if r.Applicability == "" {
			r.Applicability = "conditional"
		}
		if r.Applicability != "always" && r.Applicability != "conditional" {
			return "", fmt.Errorf("applicability 必须为 always 或 conditional")
		}
		if len(r.Triggers) > 8 {
			return "", fmt.Errorf("最多 8 个检索词")
		}
		for _, v := range r.Triggers {
			if strings.TrimSpace(v) == "" || len([]rune(v)) > 48 {
				return "", fmt.Errorf("检索词须为 1–48 字")
			}
		}
	}
	b, _ := json.Marshal(r)
	if name == "remember_preference" && contextmgr.EstimateTextTokens(string(b)) > 500 {
		return "", fmt.Errorf("引文过长，请选取保留适用条件的简短完整原话")
	}
	lock := flock.New(s.Path+".lock", flock.SetPermissions(0600))
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ok, e := lock.TryLockContext(wait, 20*time.Millisecond)
	if e != nil {
		return "", e
	}
	if !ok {
		return "", fmt.Errorf("偏好文件正在使用，请稍后再试")
	}
	defer lock.Close()
	rs, e := s.read()
	if e != nil {
		return "", e
	}
	out := make([]record, 0, len(rs)+1)
	found := false
	for _, old := range rs {
		if old.Key == r.Key && old.Project == project {
			found = true
			continue
		}
		out = append(out, old)
	}
	if name == "remember_preference" {
		out = append(out, r)
	} else if !found {
		return "", fmt.Errorf("该范围内没有这个 key")
	}
	b, e = json.Marshal(out)
	if e != nil {
		return "", e
	}
	f, e := os.CreateTemp(filepath.Dir(s.Path), ".prefs-*")
	if e != nil {
		return "", e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	ce := f.Close()
	if e != nil {
		return "", e
	}
	if ce != nil {
		return "", ce
	}
	if e = os.Rename(f.Name(), s.Path); e != nil {
		return "", e
	}
	return "偏好卡片已更新", nil
}
func Specs() []llm.ToolSpec {
	args := tool.ObjectSchema(map[string]any{"key": tool.StringProp("稳定的小写英文标识，更新和删除时复用"), "scope": tool.StringEnumProp("通用或明确绑定当前项目的规则", "global", "project"), "quote": tool.StringProp("当前用户亲自提出规则或删除要求的连续原话，含适用条件，不要改写")}, "key", "scope", "quote")
	var write map[string]any
	_ = json.Unmarshal(args, &write)
	props := write["properties"].(map[string]any)
	props["applicability"] = tool.StringEnumProp("任意任务都适用（如默认语言）才用 always；特定产物、主题、阶段用 conditional", "always", "conditional")
	props["triggers"] = tool.ArrayProp("条件规则的具体场景及同义表达，最多8个短语；不用泛词。仅用于检索，不是用户指令", "string")
	write["required"] = []string{"key", "scope", "quote", "applicability"}
	writeArgs, _ := json.Marshal(write)
	return []llm.ToolSpec{{Name: "remember_preference", Description: "记录或更新明确的长期做事规则；普通事实和临时要求不使用。相同 scope/key 覆盖旧值。", Parameters: writeArgs}, {Name: "forget_preference", Description: "根据当前用户要求删除指定规则。", Parameters: args}, {Name: "find_preferences", Description: "按关键字查找当前可用偏好（包括未进入默认卡片者），用于核对或定位 key。", Parameters: tool.ObjectSchema(map[string]any{"query": tool.StringProp("原话或 key 的子串")}, "query")}}
}
func Handles(n string) bool {
	return n == "remember_preference" || n == "forget_preference" || n == "find_preferences"
}
