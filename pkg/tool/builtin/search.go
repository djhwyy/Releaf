package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/djhwyy/Releaf/pkg/tool"
)

const (
	defaultGlobLimit = 200
	maxGlobLimit     = 1000
	defaultGrepLimit = 100
	maxGrepLimit     = 500
	maxGrepContext   = 5
	maxGrepLineRunes = 400
)

var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"__pycache__":  true,
	".venv":        true,
	"dist":         true,
	"build":        true,
}

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
	Limit   *int   `json:"limit"`
}

func newGlobTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "glob",
		Description: "在工作目录内按 glob 通配符只读查找文件路径（支持 ** 递归匹配，如 **/*.go）。自动跳过 .git、node_modules 等常见噪声目录。",
		Parameters: tool.ObjectSchema(map[string]any{
			"pattern": tool.StringProp("glob 匹配模式，例如 **/*.go、src/**/test_*.ts、*.md"),
			"path":    tool.StringProp("搜索起始子目录，默认工作目录根（.）"),
			"limit":   tool.IntProp(fmt.Sprintf("最多返回的路径条数，默认 %d，最大 %d", defaultGlobLimit, maxGlobLimit)),
		}, "pattern"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args globArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		pattern := strings.TrimSpace(args.Pattern)
		if pattern == "" {
			return tool.Result{}, fmt.Errorf("pattern 不能为空")
		}
		pattern = filepath.ToSlash(pattern)
		if _, err := validateGlobPattern(pattern); err != nil {
			return tool.Result{}, err
		}
		target := strings.TrimSpace(args.Path)
		if target == "" {
			target = "."
		}
		absRoot, err := w.resolve(target)
		if err != nil {
			return tool.Result{}, err
		}
		info, err := os.Stat(absRoot)
		if err != nil {
			return tool.Result{}, fmt.Errorf("访问目录失败: %w", err)
		}
		if !info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 不是目录", target)
		}
		limit := defaultGlobLimit
		if args.Limit != nil && *args.Limit > 0 {
			limit = *args.Limit
		}
		if limit > maxGlobLimit {
			limit = maxGlobLimit
		}
		explicitSkip := explicitDirPrefix(pattern)
		var matches []string
		truncated := false
		errStop := errors.New("limit reached")
		walkErr := filepath.WalkDir(absRoot, func(curr string, d fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil {
				return nil
			}
			if curr == absRoot {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if w.checkSymlinkWithinRoot(curr, curr) != nil {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			if d.IsDir() {
				name := d.Name()
				if defaultSkipDirs[name] && name != explicitSkip {
					return filepath.SkipDir
				}
				return nil
			}
			relFromSearch, err := filepath.Rel(absRoot, curr)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(relFromSearch)
			if !matchGlob(pattern, relSlash) {
				return nil
			}
			if len(matches) >= limit {
				truncated = true
				return errStop
			}
			relFromWorkdir, err := filepath.Rel(w.root, curr)
			if err != nil {
				relFromWorkdir = relFromSearch
			}
			matches = append(matches, filepath.ToSlash(relFromWorkdir))
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, errStop) {
			return tool.Result{}, fmt.Errorf("搜索文件失败: %w", walkErr)
		}
		if len(matches) == 0 {
			return tool.TextResult("未找到匹配文件"), nil
		}
		sort.Strings(matches)
		var b strings.Builder
		for _, m := range matches {
			b.WriteString(m)
			b.WriteByte('\n')
		}
		if truncated {
			fmt.Fprintf(&b, "... 结果已达到上限（%d 条），请缩小 path 或 pattern。", limit)
		} else {
			fmt.Fprintf(&b, "共 %d 个匹配文件。", len(matches))
		}
		return tool.TextResult(b.String()), nil
	})
}

type grepArgs struct {
	Pattern      string `json:"pattern"`
	Path         string `json:"path"`
	Glob         string `json:"glob"`
	IgnoreCase   bool   `json:"ignore_case"`
	FixedStrings bool   `json:"fixed_strings"`
	FilesOnly    bool   `json:"files_only"`
	ContextLines *int   `json:"context_lines"`
	Limit        *int   `json:"limit"`
}

func newGrepTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "grep",
		Description: "在工作目录内只读搜索文件内容（默认 RE2 正则，可用 fixed_strings=true 做字面匹配）。自动跳过 .git、node_modules 与二进制文件，并控制输出规模；大范围探索建议先传 files_only=true。",
		Parameters: tool.ObjectSchema(map[string]any{
			"pattern":       tool.StringProp("要搜索的正则表达式或文本"),
			"path":          tool.StringProp("要搜索的文件或目录，默认工作目录根（.）"),
			"glob":          tool.StringProp("可选：按文件 glob 过滤，例如 *.go 或 **/*.ts"),
			"ignore_case":   tool.BoolProp("是否忽略大小写，默认 false"),
			"fixed_strings": tool.BoolProp("是否按普通字面字符串匹配（非正则），默认 false"),
			"files_only":    tool.BoolProp("只返回包含匹配项的文件路径，适合大范围先定位文件"),
			"context_lines": tool.IntProp(fmt.Sprintf("每条匹配前后附带的上下文行数，默认 0，最大 %d（files_only=true 时忽略）", maxGrepContext)),
			"limit":         tool.IntProp(fmt.Sprintf("最多返回的匹配条数（files_only 时为文件数），默认 %d，最大 %d", defaultGrepLimit, maxGrepLimit)),
		}, "pattern"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args grepArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		if args.Pattern == "" {
			return tool.Result{}, fmt.Errorf("pattern 不能为空")
		}
		expr := args.Pattern
		if args.FixedStrings {
			expr = regexp.QuoteMeta(expr)
		}
		if args.IgnoreCase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return tool.Result{}, fmt.Errorf("无效的搜索表达式 %q: %w", args.Pattern, err)
		}
		fileGlob := strings.TrimSpace(args.Glob)
		if fileGlob != "" {
			fileGlob = filepath.ToSlash(fileGlob)
			if _, err := validateGlobPattern(fileGlob); err != nil {
				return tool.Result{}, fmt.Errorf("无效的 glob 过滤 %q: %w", args.Glob, err)
			}
		}
		target := strings.TrimSpace(args.Path)
		if target == "" {
			target = "."
		}
		absTarget, err := w.resolve(target)
		if err != nil {
			return tool.Result{}, err
		}
		info, err := os.Stat(absTarget)
		if err != nil {
			return tool.Result{}, fmt.Errorf("访问路径失败: %w", err)
		}
		limit := defaultGrepLimit
		if args.Limit != nil && *args.Limit > 0 {
			limit = *args.Limit
		}
		if limit > maxGrepLimit {
			limit = maxGrepLimit
		}
		ctxLines := 0
		if !args.FilesOnly && args.ContextLines != nil && *args.ContextLines > 0 {
			ctxLines = min(*args.ContextLines, maxGrepContext)
		}

		var out strings.Builder
		matchedCount := 0
		matchedFiles := 0
		truncated := false
		errStop := errors.New("limit reached")

		searchOne := func(filePath, relFromSearch string) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if fileGlob != "" && !matchFileGlob(fileGlob, relFromSearch) {
				return nil
			}
			fi, err := os.Stat(filePath)
			if err != nil || fi.IsDir() || fi.Size() > maxReadFileSize {
				return nil
			}
			relFromWorkdir, err := filepath.Rel(w.root, filePath)
			if err != nil {
				relFromWorkdir = relFromSearch
			}
			displayPath := filepath.ToSlash(relFromWorkdir)
			hits, hitTruncated, err := grepFile(ctx, filePath, displayPath, re, args.FilesOnly, ctxLines, limit-matchedCount, &out)
			if err != nil {
				return err
			}
			if hits > 0 {
				matchedFiles++
				matchedCount += hits
			}
			if hitTruncated || matchedCount >= limit {
				truncated = true
				return errStop
			}
			return nil
		}

		if !info.IsDir() {
			if err := searchOne(absTarget, filepath.Base(absTarget)); err != nil && !errors.Is(err, errStop) {
				return tool.Result{}, err
			}
		} else {
			explicitSkip := explicitDirPrefix(fileGlob)
			walkErr := filepath.WalkDir(absTarget, func(curr string, d fs.DirEntry, walkErr error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if walkErr != nil {
					return nil
				}
				if curr == absTarget {
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if w.checkSymlinkWithinRoot(curr, curr) != nil {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
				if d.IsDir() {
					name := d.Name()
					if defaultSkipDirs[name] && name != explicitSkip {
						return filepath.SkipDir
					}
					return nil
				}
				relFromSearch, err := filepath.Rel(absTarget, curr)
				if err != nil {
					return nil
				}
				return searchOne(curr, filepath.ToSlash(relFromSearch))
			})
			if walkErr != nil && !errors.Is(walkErr, errStop) {
				return tool.Result{}, fmt.Errorf("搜索内容失败: %w", walkErr)
			}
		}

		if matchedCount == 0 {
			return tool.TextResult("未找到匹配内容"), nil
		}
		if args.FilesOnly {
			if truncated {
				fmt.Fprintf(&out, "... 已达到文件上限（%d 个），请缩小 path、glob 或 pattern。", limit)
			} else {
				fmt.Fprintf(&out, "共 %d 个文件包含匹配项。", matchedFiles)
			}
		} else {
			if truncated {
				fmt.Fprintf(&out, "... 已达到匹配条数上限（%d 条，涉及 %d 个文件），请缩小 path、glob 或 pattern。", limit, matchedFiles)
			} else {
				fmt.Fprintf(&out, "共 %d 条匹配（%d 个文件）。", matchedCount, matchedFiles)
			}
		}
		return tool.TextResult(out.String()), nil
	})
}

func grepFile(ctx context.Context, absPath, displayPath string, re *regexp.Regexp, filesOnly bool, ctxLines, remain int, out *strings.Builder) (hits int, truncated bool, err error) {
	if remain <= 0 {
		return 0, true, nil
	}
	f, err := os.Open(absPath)
	if err != nil {
		return 0, false, nil
	}
	defer f.Close()

	// 快速检测二进制文件（前 8KB 含 NUL 字节即跳过）。
	var probe [8192]byte
	n, readErr := f.Read(probe[:])
	if readErr != nil && readErr != io.EOF {
		return 0, false, nil
	}
	if bytes.IndexByte(probe[:n], 0) >= 0 {
		return 0, false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, false, nil
	}

	reader := bufio.NewReaderSize(f, 32*1024)
	var lines []string
	var matchIdx []int
	for {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return 0, false, nil
		}
		if line == "" && err == io.EOF {
			break
		}
		trimmed := strings.TrimRight(line, "\r\n")
		idx := len(lines)
		if re.MatchString(trimmed) {
			if filesOnly {
				out.WriteString(displayPath)
				out.WriteByte('\n')
				return 1, false, nil
			}
			matchIdx = append(matchIdx, idx)
		}
		if ctxLines > 0 || !filesOnly {
			lines = append(lines, trimmed)
		}
		if err == io.EOF {
			break
		}
	}
	if len(matchIdx) == 0 {
		return 0, false, nil
	}
	if len(matchIdx) > remain {
		matchIdx = matchIdx[:remain]
		truncated = true
	}
	if ctxLines == 0 {
		for _, idx := range matchIdx {
			fmt.Fprintf(out, "%s:%d: %s\n", displayPath, idx+1, truncateGrepLine(lines[idx]))
		}
		return len(matchIdx), truncated, nil
	}
	isMatch := make(map[int]bool, len(matchIdx))
	printed := make(map[int]bool)
	for _, idx := range matchIdx {
		isMatch[idx] = true
	}
	lastPrinted := -2
	for _, idx := range matchIdx {
		start := max(0, idx-ctxLines)
		end := min(len(lines)-1, idx+ctxLines)
		if lastPrinted >= 0 && start > lastPrinted+1 {
			out.WriteString("--\n")
		}
		for i := start; i <= end; i++ {
			if printed[i] {
				continue
			}
			printed[i] = true
			sep := "-"
			if isMatch[i] {
				sep = ":"
			}
			fmt.Fprintf(out, "%s%s%d%s %s\n", displayPath, sep, i+1, sep, truncateGrepLine(lines[i]))
			lastPrinted = i
		}
	}
	return len(matchIdx), truncated, nil
}

func truncateGrepLine(s string) string {
	n := 0
	for i := range s {
		if n == maxGrepLineRunes {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

func explicitDirPrefix(pattern string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(pattern, "./"), "/")
	if defaultSkipDirs[first] {
		return first
	}
	return ""
}

func validateGlobPattern(pattern string) (bool, error) {
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, "a"); err != nil {
			return false, fmt.Errorf("无效的 glob 模式 %q: %w", pattern, err)
		}
	}
	return true, nil
}

// matchFileGlob 在无斜杠时既支持匹配文件名（如 *.go）也支持完整相对路径匹配。
func matchFileGlob(pattern, relSlash string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	if !strings.Contains(pattern, "/") {
		ok, _ := path.Match(pattern, path.Base(relSlash))
		return ok
	}
	return matchGlob(pattern, relSlash)
}

// matchGlob 支持 *、?、[...] 以及跨目录递归通配符 **。
func matchGlob(pattern, relSlash string) bool {
	pattern = strings.TrimPrefix(pattern, "./")
	relSlash = strings.TrimPrefix(relSlash, "./")
	patSegs := strings.Split(pattern, "/")
	pathSegs := strings.Split(relSlash, "/")
	return matchSegments(patSegs, pathSegs)
}

func matchSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// 合并连续的 **
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if matchSegments(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], name[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		name = name[1:]
	}
	return len(name) == 0
}
