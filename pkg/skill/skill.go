// Package skill 实现基于目录的 skill 发现与按需加载：
// 每个 skill 是 <skills-dir>/<name>/SKILL.md（可选 YAML frontmatter 提供 name、description，正文为技能指令），
// 通过系统提示中的目录清单做渐进式披露，模型需要时调用 load_skill 读取完整正文或技能目录内的参考文件。
package skill

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

const (
	skillFileName  = "SKILL.md"
	maxResourceLen = 512 << 10
)

// Skill 是一个从磁盘发现的技能。
type Skill struct {
	Name        string
	Description string
	Dir         string // 技能目录绝对路径
	Path        string // SKILL.md 绝对路径
	Body        string // SKILL.md 正文（已去除 frontmatter）
}

// Set 保存一次发现得到的全部 skill 及其加载状态。
type Set struct {
	skills map[string]*Skill
	order  []string

	mu     sync.Mutex
	loaded map[string]bool
}

// Discover 扫描 root 下的 <skill>/SKILL.md 并返回技能集合。
// root 不存在时返回空集合而不报错，便于在未配置 skills 时直接使用。
func Discover(root string) (*Set, error) {
	set := &Set{
		skills: make(map[string]*Skill),
		loaded: make(map[string]bool),
	}
	if strings.TrimSpace(root) == "" {
		return set, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("解析 skills 目录失败: %w", err)
	}
	entries, err := os.ReadDir(absRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return set, nil
		}
		return nil, fmt.Errorf("读取 skills 目录 %s 失败: %w", absRoot, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		dir := filepath.Join(absRoot, entry.Name())
		skillPath := filepath.Join(dir, skillFileName)
		info, statErr := os.Stat(skillPath)
		if statErr != nil || info.IsDir() {
			// 不是 skill 目录（缺少 SKILL.md），跳过。
			continue
		}
		data, readErr := os.ReadFile(skillPath)
		if readErr != nil {
			return nil, fmt.Errorf("读取 %s 失败: %w", skillPath, readErr)
		}
		meta, body, parseErr := parseFrontmatter(string(data))
		if parseErr != nil {
			return nil, fmt.Errorf("解析 %s 失败: %w", skillPath, parseErr)
		}
		name := strings.TrimSpace(meta["name"])
		if name == "" {
			name = entry.Name()
		}
		if err := validateName(name); err != nil {
			return nil, fmt.Errorf("skill %s 的名称 %q 非法: %w", skillPath, name, err)
		}
		desc := strings.TrimSpace(meta["description"])
		if desc == "" {
			return nil, fmt.Errorf("skill %s 缺少 description（请在 SKILL.md 的 frontmatter 中提供）", skillPath)
		}
		body = strings.TrimSpace(body)
		if body == "" {
			return nil, fmt.Errorf("skill %s 正文为空（SKILL.md frontmatter 之后需要有技能说明）", skillPath)
		}
		if _, exists := set.skills[name]; exists {
			return nil, fmt.Errorf("skill 名称 %q 重复（%s）", name, skillPath)
		}
		set.skills[name] = &Skill{
			Name:        name,
			Description: desc,
			Dir:         dir,
			Path:        skillPath,
			Body:        body,
		}
		set.order = append(set.order, name)
	}
	sort.Strings(set.order)
	return set, nil
}

// Len 返回 skill 数量。
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.order)
}

// Names 返回按名称排序的 skill 名称列表。
func (s *Set) Names() []string {
	if s == nil || len(s.order) == 0 {
		return nil
	}
	out := make([]string, len(s.order))
	copy(out, s.order)
	return out
}

// List 返回按名称排序的 skill 列表。
func (s *Set) List() []*Skill {
	if s == nil || len(s.order) == 0 {
		return nil
	}
	out := make([]*Skill, 0, len(s.order))
	for _, name := range s.order {
		out = append(out, s.skills[name])
	}
	return out
}

// Get 按名称查找 skill。
func (s *Set) Get(name string) (*Skill, bool) {
	if s == nil {
		return nil, false
	}
	sk, ok := s.skills[strings.TrimSpace(name)]
	return sk, ok
}

// IsLoaded 判断某个 skill 是否已被 load_skill 加载过。
func (s *Set) IsLoaded(name string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loaded[strings.TrimSpace(name)]
}

func (s *Set) markLoaded(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded == nil {
		s.loaded = make(map[string]bool)
	}
	s.loaded[name] = true
}

// PromptSection 生成注入 system prompt 的可用 skill 目录（渐进式披露，只含名称与描述）。
func (s *Set) PromptSection() string {
	if s == nil || len(s.order) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 可用 Skills（按需加载）\n")
	b.WriteString("以下 skill 尚未注入上下文。当任务与某个 skill 的描述匹配时，先调用 load_skill 读取完整说明，再按其中的步骤执行；需要补充资料时，可调用 load_skill 并传入 resource（技能目录内的相对路径，例如 references/guide.md）。已加载的 load_skill 内容默认不会被自动压缩或 base=\"fresh\" 清除，只有显式 context_edit(exclude) 才会卸载。\n")
	for _, name := range s.order {
		sk := s.skills[name]
		fmt.Fprintf(&b, "- %s: %s\n", sk.Name, oneLine(sk.Description))
	}
	return strings.TrimRight(b.String(), "\n")
}

// ReadResource 读取技能目录内的参考文件（相对技能目录的路径，禁止越界）。
func (s *Skill) ReadResource(rel string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("skill 不能为空")
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("resource 不能为空")
	}
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("resource 路径包含非法字符")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("resource 必须是技能目录内的相对路径: %q", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("resource %q 超出技能目录范围", rel)
	}
	// 使用 os.OpenRoot 将打开行为严格限制在技能目录内，防止符号链接逃逸与 TOCTOU。
	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return "", fmt.Errorf("打开 skill 目录失败: %w", err)
	}
	defer root.Close()
	f, err := root.Open(filepath.ToSlash(clean))
	if err != nil {
		return "", fmt.Errorf("读取 skill 资源 %q 失败: %w", rel, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("读取 skill 资源 %q 失败: %w", rel, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("resource %q 是目录，请指定具体文件", rel)
	}
	if info.Size() > maxResourceLen {
		return "", fmt.Errorf("skill 资源 %q 过大（%d 字节，上限 %d）", rel, info.Size(), maxResourceLen)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxResourceLen+1))
	if err != nil {
		return "", fmt.Errorf("读取 skill 资源 %q 失败: %w", rel, err)
	}
	if len(data) > maxResourceLen {
		return "", fmt.Errorf("skill 资源 %q 过大（超过上限 %d 字节）", rel, maxResourceLen)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("skill 资源 %q 看起来是二进制文件，无法按文本加载", rel)
	}
	return string(data), nil
}

// ListResources 返回技能目录内可供 load_skill(name, resource) 读取的相对文件路径（跳过 SKILL.md、隐藏项及越界软链接）。
func (s *Skill) ListResources() []string {
	if s == nil || s.Dir == "" {
		return nil
	}
	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return nil
	}
	defer root.Close()
	const maxResources = 50
	var out []string
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || p == "." {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p == skillFileName {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if _, statErr := root.Stat(p); statErr != nil {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if len(out) >= maxResources {
			return fs.SkipAll
		}
		out = append(out, p)
		return nil
	})
	sort.Strings(out)
	return out
}
func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("名称不能为空")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("名称不能包含路径分隔符")
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("名称只能包含字母、数字、下划线、连字符和点")
	}
	return nil
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// parseFrontmatter 解析 SKILL.md 开头的简单 YAML frontmatter，返回元数据与正文。
// 支持 key: value、带引号的值以及 | / > 多行块，无需引入额外依赖。
func parseFrontmatter(content string) (meta map[string]string, body string, err error) {
	meta = make(map[string]string)
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(content, "---\n") {
		return meta, content, nil
	}
	lines := strings.Split(content[len("---\n"):], "\n")
	end := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, "", fmt.Errorf("frontmatter 缺少结束分隔符 ---")
	}
	fmLines := lines[:end]
	body = strings.Join(lines[end+1:], "\n")

	for i := 0; i < len(fmLines); i++ {
		line := fmLines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			// 没有归属到任何 key 的缩进行，忽略。
			continue
		}
		colon := strings.Index(line, ":")
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		switch val {
		case "|", "|-", "|+", ">", ">-", ">+":
			block, next := collectIndentedBlock(fmLines, i+1)
			i = next - 1
			if strings.HasPrefix(val, ">") {
				val = joinFolded(block)
			} else {
				val = strings.Join(block, "\n")
			}
		default:
			val = unquoteYAMLValue(val)
		}
		meta[key] = val
	}
	return meta, body, nil
}

func collectIndentedBlock(lines []string, start int) ([]string, int) {
	var raw []string
	i := start
	for ; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			raw = append(raw, "")
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		raw = append(raw, line)
	}
	for len(raw) > 0 && strings.TrimSpace(raw[len(raw)-1]) == "" {
		raw = raw[:len(raw)-1]
	}
	minIndent := -1
	for _, l := range raw {
		if strings.TrimSpace(l) == "" {
			continue
		}
		indent := 0
		for _, r := range l {
			if r == ' ' || r == '\t' {
				indent++
			} else {
				break
			}
		}
		if minIndent < 0 || indent < minIndent {
			minIndent = indent
		}
	}
	if minIndent < 0 {
		minIndent = 0
	}
	out := make([]string, len(raw))
	for idx, l := range raw {
		if len(l) >= minIndent {
			out[idx] = l[minIndent:]
		} else {
			out[idx] = strings.TrimLeft(l, " \t")
		}
	}
	return out, i
}

func joinFolded(lines []string) string {
	parts := make([]string, 0, len(lines))
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

func unquoteYAMLValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) < 2 {
		return v
	}
	if v[0] == '"' && v[len(v)-1] == '"' {
		if unquoted, err := strconv.Unquote(v); err == nil {
			return unquoted
		}
		return v[1 : len(v)-1]
	}
	if v[0] == '\'' && v[len(v)-1] == '\'' {
		return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
	}
	return v
}
