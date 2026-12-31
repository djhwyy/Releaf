package skill

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/tool"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverAndPromptSection(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "pdf-tools", "SKILL.md"), `---
name: pdf-tools
description: "提取 PDF 文本与表格，并生成摘要"
---
# PDF Tools

1. 先用 bash 检查文件是否存在。
2. 参考 references/guide.md。
`)
	writeFile(t, filepath.Join(root, "code-review", "SKILL.md"), `---
name: code-review
description: >
  审查代码变更中的
  逻辑与安全缺陷
---
# Code Review

按严重程度输出问题。
`)
	// 应被忽略的目录/文件
	writeFile(t, filepath.Join(root, ".hidden", "SKILL.md"), "---\nname: hidden\ndescription: x\n---\nbody\n")
	if err := os.MkdirAll(filepath.Join(root, "not-a-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "README.md"), "not a skill")

	set, err := Discover(root)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if set.Len() != 2 {
		t.Fatalf("Len = %d, names=%v", set.Len(), set.Names())
	}
	names := set.Names()
	if names[0] != "code-review" || names[1] != "pdf-tools" {
		t.Fatalf("names = %v", names)
	}
	cs, ok := set.Get("code-review")
	if !ok || cs.Description != "审查代码变更中的 逻辑与安全缺陷" {
		t.Fatalf("code-review = %+v", cs)
	}
	if !strings.Contains(cs.Body, "按严重程度输出问题") {
		t.Fatalf("body = %q", cs.Body)
	}
	pdf, ok := set.Get("pdf-tools")
	if !ok || pdf.Description != "提取 PDF 文本与表格，并生成摘要" {
		t.Fatalf("pdf-tools = %+v", pdf)
	}
	if pdf.Dir != filepath.Join(root, "pdf-tools") || pdf.Path != filepath.Join(root, "pdf-tools", "SKILL.md") {
		t.Fatalf("paths = %q %q", pdf.Dir, pdf.Path)
	}

	section := set.PromptSection()
	for _, want := range []string{"## 可用 Skills", "load_skill", "pdf-tools", "提取 PDF", "code-review", "references/guide.md"} {
		if !strings.Contains(section, want) {
			t.Fatalf("PromptSection 缺少 %q:\n%s", want, section)
		}
	}
	if !strings.Contains(section, "默认不会被自动压缩") || !strings.Contains(section, "exclude") {
		t.Fatalf("PromptSection 应说明 load_skill 默认不压缩且仅显式 exclude 卸载:\n%s", section)
	}

	// 目录不存在时返回空集合且不报错
	empty, err := Discover(filepath.Join(root, "does-not-exist"))
	if err != nil || empty.Len() != 0 {
		t.Fatalf("missing dir: len=%d err=%v", empty.Len(), err)
	}
	if empty.PromptSection() != "" {
		t.Fatalf("empty prompt section = %q", empty.PromptSection())
	}
}

func TestParseFrontmatterQuotes(t *testing.T) {
	meta, body, err := parseFrontmatter("---\nname: 'demo-skill'\ndescription: \"带 \\\"引号\\\" 的描述\"\nlicense: MIT\n---\nbody here\n")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if meta["name"] != "demo-skill" {
		t.Fatalf("name = %q", meta["name"])
	}
	if meta["description"] != `带 "引号" 的描述` {
		t.Fatalf("description = %q", meta["description"])
	}
	if !strings.Contains(body, "body here") {
		t.Fatalf("body = %q", body)
	}
	// 无 frontmatter：元数据为空，正文保持原样
	meta2, body2, err := parseFrontmatter("# Just markdown\ncontent\n")
	if err != nil || len(meta2) != 0 || !strings.Contains(body2, "# Just markdown") {
		t.Fatalf("no frontmatter: meta=%v body=%q err=%v", meta2, body2, err)
	}
}

func TestDiscoverErrors(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(root string)
		wantErr string
	}{
		{
			name: "缺少 description",
			setup: func(root string) {
				writeFile(t, filepath.Join(root, "a", "SKILL.md"), "---\nname: a\n---\nbody\n")
			},
			wantErr: "description",
		},
		{
			name: "正文为空",
			setup: func(root string) {
				writeFile(t, filepath.Join(root, "a", "SKILL.md"), "---\nname: a\ndescription: d\n---\n\n")
			},
			wantErr: "正文为空",
		},
		{
			name: "frontmatter 未闭合",
			setup: func(root string) {
				writeFile(t, filepath.Join(root, "a", "SKILL.md"), "---\nname: a\ndescription: d\nbody\n")
			},
			wantErr: "结束分隔符",
		},
		{
			name: "重名",
			setup: func(root string) {
				writeFile(t, filepath.Join(root, "a", "SKILL.md"), "---\nname: dup\ndescription: d1\n---\nbody1\n")
				writeFile(t, filepath.Join(root, "b", "SKILL.md"), "---\nname: dup\ndescription: d2\n---\nbody2\n")
			},
			wantErr: "重复",
		},
		{
			name: "非法名称",
			setup: func(root string) {
				writeFile(t, filepath.Join(root, "bad name", "SKILL.md"), "---\ndescription: d\n---\nbody\n")
			},
			wantErr: "非法",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(root)
			_, err := Discover(root)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestSkillTools(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "alpha", "SKILL.md"), "---\nname: alpha\ndescription: 第一个技能\n---\n# Alpha\n按步骤执行 alpha。\n")
	writeFile(t, filepath.Join(root, "alpha", "references", "guide.md"), "Alpha 参考资料：细节说明。\n")
	writeFile(t, filepath.Join(root, "alpha", "references", "bin.dat"), "abc\x00def")
	writeFile(t, filepath.Join(root, "beta", "SKILL.md"), "---\nname: beta\ndescription: 第二个技能\n---\n# Beta\n执行 beta。\n")

	set, err := Discover(root)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	reg := tool.NewRegistry()
	if err := RegisterTools(reg, set); err != nil {
		t.Fatalf("RegisterTools error: %v", err)
	}
	if err := RegisterTools(reg, set); err == nil {
		t.Fatal("重复注册应报错")
	}

	names := map[string]bool{}
	for _, s := range reg.Specs() {
		names[s.Name] = true
	}
	if !names["list_skills"] || !names["load_skill"] {
		t.Fatalf("缺少 skill 工具: %v", names)
	}
	for _, spec := range reg.Specs() {
		if spec.Name == "load_skill" {
			if !strings.Contains(spec.Description, "默认不会被自动压缩") || !strings.Contains(spec.Description, "exclude") {
				t.Fatalf("load_skill 工具说明应明确默认不压缩且仅显式 exclude 卸载: %s", spec.Description)
			}
		}
	}

	exec := func(name string, args any) tool.Result {
		t.Helper()
		var raw json.RawMessage
		if args == nil {
			raw = json.RawMessage(`{}`)
		} else {
			data, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			raw = data
		}
		return reg.Execute(context.Background(), name, raw)
	}

	res := exec("list_skills", nil)
	if res.IsError || !strings.Contains(res.Content, "alpha [未加载]") || !strings.Contains(res.Content, "beta [未加载]") {
		t.Fatalf("list_skills = %+v", res)
	}

	res = exec("load_skill", map[string]any{"name": "alpha"})
	if res.IsError || !strings.Contains(res.Content, "[已加载 Skill: alpha]") || !strings.Contains(res.Content, "按步骤执行 alpha") || !strings.Contains(res.Content, "第一个技能") {
		t.Fatalf("load_skill = %+v", res)
	}
	if !set.IsLoaded("alpha") || set.IsLoaded("beta") {
		t.Fatal("加载状态记录错误")
	}
	res = exec("list_skills", nil)
	if !strings.Contains(res.Content, "alpha [已加载]") || !strings.Contains(res.Content, "beta [未加载]") {
		t.Fatalf("list_skills after load = %+v", res)
	}

	// 加载资源
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "references/guide.md"})
	if res.IsError || !strings.Contains(res.Content, "Alpha 参考资料") || !strings.Contains(res.Content, "references/guide.md") {
		t.Fatalf("load resource = %+v", res)
	}

	// 错误场景
	res = exec("load_skill", map[string]any{"name": "nope"})
	if !res.IsError || !strings.Contains(res.Content, "未找到 skill") || !strings.Contains(res.Content, "alpha") {
		t.Fatalf("unknown skill = %+v", res)
	}
	res = exec("load_skill", map[string]any{})
	if !res.IsError || !strings.Contains(res.Content, "name 不能为空") {
		t.Fatalf("empty name = %+v", res)
	}
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "../outside.md"})
	if !res.IsError || !strings.Contains(res.Content, "超出技能目录") {
		t.Fatalf("path escape = %+v", res)
	}
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "/etc/passwd"})
	if !res.IsError || !strings.Contains(res.Content, "相对路径") {
		t.Fatalf("absolute path = %+v", res)
	}
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "references"})
	if !res.IsError || !strings.Contains(res.Content, "目录") {
		t.Fatalf("directory resource = %+v", res)
	}
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "references/bin.dat"})
	if !res.IsError || !strings.Contains(res.Content, "二进制") {
		t.Fatalf("binary resource = %+v", res)
	}
	res = exec("load_skill", map[string]any{"name": "alpha", "resource": "references/missing.md"})
	if !res.IsError || !strings.Contains(res.Content, "失败") {
		t.Fatalf("missing resource = %+v", res)
	}
}

func TestSkillReadResourceRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "alpha")
	if err := os.MkdirAll(filepath.Join(skillDir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: alpha\ndescription: demo\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(skillDir, "references", "escape.md")); err != nil {
		t.Fatal(err)
	}
	set, err := Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	sk, ok := set.Get("alpha")
	if !ok {
		t.Fatal("missing alpha skill")
	}
	if content, err := sk.ReadResource("references/escape.md"); err == nil || strings.Contains(content, "TOP_SECRET") {
		t.Fatalf("ReadResource 应拒绝指向技能目录外的软链接: content=%q err=%v", content, err)
	}
	// ListResources 应列出目录内的普通资源并跳过越界软链接
	if err := os.WriteFile(filepath.Join(skillDir, "references", "guide.md"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	if err := RegisterTools(reg, set); err != nil {
		t.Fatal(err)
	}
	res := reg.Execute(context.Background(), "load_skill", []byte(`{"name":"alpha"}`))
	if res.IsError || !strings.Contains(res.Content, "技能目录: "+sk.Dir) || !strings.Contains(res.Content, "references/guide.md") || strings.Contains(res.Content, "escape.md") {
		t.Fatalf("load_skill 应返回技能目录绝对路径、列出合法附带资源并跳过越界软链接: %+v", res)
	}
}
