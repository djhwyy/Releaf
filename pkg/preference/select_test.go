package preference

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectionRanksByTaskAndLimitsProject(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "preferences"), Project: "alpha"}
	rs := []record{{Key: "legacy", Quote: "周报标题附项目名"}, {Key: "weekly", Quote: "周报标题用银杏", Triggers: []string{"本周工作总结"}}, {Key: "locale", Quote: "默认中文", Applicability: "always"}, {Key: "foreign", Project: "beta", Quote: "不能泄露", Triggers: []string{"本周工作总结"}}, {Key: "test", Quote: "运行单测", Triggers: []string{"测试"}}}
	save := func() {
		b, _ := json.Marshal(rs)
		if e := os.WriteFile(s.Path, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	save()
	p, e := s.Select("本周工作总结")
	if e != nil || len(p.Candidates) != 1 || p.Candidates[0].Key != "weekly" || p.Reason != "" {
		t.Fatal(p, e)
	}
	if len(p.Defaults) != 1 || p.Defaults[0].Key != "locale" {
		t.Fatal(p.Defaults)
	}
	p, _ = s.Select("上次的样例是什么")
	if p.Reason == "" || len(p.Candidates) != 0 {
		t.Fatal(p)
	}
	rs = append(rs, record{Key: "conflict", Quote: "标题不用代号", Triggers: []string{"本周工作总结"}})
	save()
	p, _ = s.Select("本周工作总结")
	if p.Reason == "" || strings.Contains(CardFor(p.Defaults, p.Candidates), "不能泄露") {
		t.Fatal(p)
	}
}
