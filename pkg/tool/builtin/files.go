package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/djhwyy/Releaf/pkg/tool"
)

const (
	defaultReadLimit = 400
	maxReadLimit     = 2000
	maxReadFileSize  = 4 << 20
	maxLineRunes     = 4000
)

type workspace struct {
	root     string
	realRoot string
}

func newWorkspace(root string) (*workspace, error) {
	if strings.TrimSpace(root) == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("解析工作目录失败: %w", err)
	}
	clean := filepath.Clean(abs)
	realRoot := clean
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		realRoot = filepath.Clean(resolved)
	}
	return &workspace{root: clean, realRoot: realRoot}, nil
}

// resolve 把模型传入的路径限制在工作目录内，并校验符号链接真实目标不越界。
func (w *workspace) resolve(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("path 不能为空")
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Join(w.root, p)
	}
	rel, err := filepath.Rel(w.root, abs)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径 %q 超出工作目录 %s", p, w.root)
	}
	if err := w.checkSymlinkWithinRoot(p, abs); err != nil {
		return "", err
	}
	return abs, nil
}

func (w *workspace) checkSymlinkWithinRoot(orig, abs string) error {
	realRoot := w.realRoot
	if resolved, err := filepath.EvalSymlinks(w.root); err == nil {
		realRoot = filepath.Clean(resolved)
	}
	probe := abs
	for {
		if _, err := os.Lstat(probe); err == nil {
			realProbe, err := filepath.EvalSymlinks(probe)
			if err != nil {
				// 悬空软链接：若目标是相对或绝对外部路径则拒绝。
				if target, readErr := os.Readlink(probe); readErr == nil {
					resolvedTarget := target
					if !filepath.IsAbs(resolvedTarget) {
						resolvedTarget = filepath.Join(filepath.Dir(probe), resolvedTarget)
					}
					resolvedTarget = filepath.Clean(resolvedTarget)
					if r, relErr := filepath.Rel(w.root, resolvedTarget); relErr != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
						return fmt.Errorf("路径 %q 通过符号链接超出工作目录 %s", orig, w.root)
					}
				}
				return nil
			}
			rel, err := filepath.Rel(realRoot, filepath.Clean(realProbe))
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("路径 %q 通过符号链接超出工作目录 %s", orig, w.root)
			}
			return nil
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return nil
		}
		probe = parent
	}
}

// RegisterAll 注册内置的文件与命令工具。
func RegisterAll(r *tool.Registry, workdir string) error {
	w, err := newWorkspace(workdir)
	if err != nil {
		return err
	}
	tools := []tool.Tool{
		newReadFileTool(w),
		newWriteFileTool(w),
		newEditFileTool(w),
		newListFilesTool(w),
		newGlobTool(w),
		newGrepTool(w),
		newBashTool(w),
	}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

type readFileArgs struct {
	Path   string `json:"path"`
	Offset *int   `json:"offset"`
	Limit  *int   `json:"limit"`
}

func newReadFileTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "read_file",
		Description: "读取工作目录内的文本文件，返回带行号的内容。大文件可用 offset（从 0 开始的行偏移）与 limit 分页读取。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":   tool.StringProp("文件路径（相对于工作目录，或工作目录内的绝对路径）"),
			"offset": tool.IntProp("起始行偏移，从 0 开始，默认 0"),
			"limit":  tool.IntProp(fmt.Sprintf("最多返回的行数，默认 %d，最大 %d", defaultReadLimit, maxReadLimit)),
		}, "path"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args readFileArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		abs, err := w.resolve(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，请使用 list_files", args.Path)
		}
		if info.Size() > maxReadFileSize {
			return tool.Result{}, fmt.Errorf("文件过大（%d 字节，上限 %d），请使用 bash 工具配合 head/sed 分段读取", info.Size(), maxReadFileSize)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return tool.Result{}, fmt.Errorf("%q 看起来是二进制文件，无法按文本读取", args.Path)
		}
		content := string(data)
		lines := strings.Split(content, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			return tool.TextResult(fmt.Sprintf("%s 是空文件", args.Path)), nil
		}
		offset := 0
		if args.Offset != nil && *args.Offset > 0 {
			offset = *args.Offset
		}
		limit := defaultReadLimit
		if args.Limit != nil && *args.Limit > 0 {
			limit = *args.Limit
		}
		if limit > maxReadLimit {
			limit = maxReadLimit
		}
		if offset >= len(lines) {
			return tool.TextResult(fmt.Sprintf("文件 %s 共 %d 行，offset=%d 超出范围", args.Path, len(lines), offset)), nil
		}
		end := offset + limit
		if end > len(lines) {
			end = len(lines)
		}
		var b strings.Builder
		for i := offset; i < end; i++ {
			line := lines[i]
			if r := []rune(line); len(r) > maxLineRunes {
				line = string(r[:maxLineRunes]) + "...（该行过长，已截断）"
			}
			fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
		}
		if offset > 0 || end < len(lines) {
			fmt.Fprintf(&b, "\n（文件共 %d 行，本次显示第 %d-%d 行）", len(lines), offset+1, end)
		}
		return tool.TextResult(b.String()), nil
	})
}

type writeFileArgs struct {
	Path    string  `json:"path"`
	Content *string `json:"content"`
}

func newWriteFileTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "write_file",
		Description: "在工作目录内创建或覆盖写入文本文件（会自动创建父目录）。修改已有文件前建议先用 read_file 确认内容。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":    tool.StringProp("文件路径（相对于工作目录，或工作目录内的绝对路径）"),
			"content": tool.StringProp("要写入的完整文件内容"),
		}, "path", "content"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args writeFileArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		if args.Content == nil {
			return tool.Result{}, fmt.Errorf("缺少 content 参数")
		}
		abs, err := w.resolve(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		if info, statErr := os.Stat(abs); statErr == nil && info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，不能作为文件写入", args.Path)
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return tool.Result{}, fmt.Errorf("创建父目录失败: %w", err)
		}
		if err := os.WriteFile(abs, []byte(*args.Content), 0o644); err != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", err)
		}
		return tool.TextResult(fmt.Sprintf("已写入 %s（%d 字节）", args.Path, len(*args.Content))), nil
	})
}

type editFileArgs struct {
	Path       string  `json:"path"`
	OldText    string  `json:"old_text"`
	NewText    *string `json:"new_text"`
	ReplaceAll bool    `json:"replace_all"`
}

func newEditFileTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "edit_file",
		Description: "对工作目录内的文本文件做精确字符串替换。默认要求 old_text 只匹配一次；若匹配多次可提供更多上下文或设置 replace_all=true。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":        tool.StringProp("文件路径"),
			"old_text":    tool.StringProp("要被替换的原始文本（必须在文件中精确匹配）"),
			"new_text":    tool.StringProp("替换后的新文本；如需删除内容请显式传入空字符串"),
			"replace_all": tool.BoolProp("是否替换所有匹配项，默认 false"),
		}, "path", "old_text", "new_text"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args editFileArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		if args.OldText == "" {
			return tool.Result{}, fmt.Errorf("old_text 不能为空")
		}
		if args.NewText == nil {
			return tool.Result{}, fmt.Errorf("缺少 new_text 参数（如需删除内容请显式传入空字符串）")
		}
		if args.OldText == *args.NewText {
			return tool.TextResult("old_text 与 new_text 相同，未做修改"), nil
		}
		abs, err := w.resolve(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，不能编辑", args.Path)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		content := string(data)
		count := strings.Count(content, args.OldText)
		if count == 0 {
			return tool.Result{}, fmt.Errorf("未在 %s 中找到 old_text，请先用 read_file 确认原文", args.Path)
		}
		if count > 1 && !args.ReplaceAll {
			return tool.Result{}, fmt.Errorf("old_text 在 %s 中出现 %d 次，请提供更多上下文，或设置 replace_all=true 替换全部", args.Path, count)
		}
		replaced := 1
		if args.ReplaceAll {
			replaced = count
		}
		updated := strings.Replace(content, args.OldText, *args.NewText, replaced)
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := os.WriteFile(abs, []byte(updated), perm); err != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", err)
		}
		return tool.TextResult(fmt.Sprintf("已替换 %s 中 %d 处内容", args.Path, replaced)), nil
	})
}

type listFilesArgs struct {
	Path       string `json:"path"`
	Recursive  bool   `json:"recursive"`
	MaxEntries *int   `json:"max_entries"`
}

func newListFilesTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "list_files",
		Description: "列出工作目录内某个目录的文件与子目录。可设置 recursive=true 递归列出，结果受 max_entries 限制。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":        tool.StringProp("目录路径，默认为工作目录根（.）"),
			"recursive":   tool.BoolProp("是否递归列出子目录，默认 false"),
			"max_entries": tool.IntProp("最多返回的条目数，默认 200，最大 1000"),
		}),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args listFilesArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		if strings.TrimSpace(args.Path) == "" {
			args.Path = "."
		}
		abs, err := w.resolve(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取目录失败: %w", err)
		}
		if !info.IsDir() {
			return tool.TextResult(absDisplay(w, abs)), nil
		}
		maxEntries := 200
		if args.MaxEntries != nil && *args.MaxEntries > 0 {
			maxEntries = *args.MaxEntries
		}
		if maxEntries > 1000 {
			maxEntries = 1000
		}

		var entries []string
		truncated := false
		if args.Recursive {
			_ = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if path == abs {
					return nil
				}
				if len(entries) >= maxEntries {
					truncated = true
					return filepath.SkipAll
				}
				rel := absDisplay(w, path)
				if d.IsDir() {
					rel += "/"
				}
				entries = append(entries, rel)
				return nil
			})
		} else {
			dirEntries, err := os.ReadDir(abs)
			if err != nil {
				return tool.Result{}, fmt.Errorf("读取目录失败: %w", err)
			}
			names := make([]string, 0, len(dirEntries))
			for _, de := range dirEntries {
				names = append(names, de.Name())
			}
			sort.Strings(names)
			for _, name := range names {
				if len(entries) >= maxEntries {
					truncated = true
					break
				}
				full := filepath.Join(abs, name)
				rel := absDisplay(w, full)
				if fi, statErr := os.Stat(full); statErr == nil && fi.IsDir() {
					rel += "/"
				}
				entries = append(entries, rel)
			}
		}
		if len(entries) == 0 {
			return tool.TextResult("（空目录）"), nil
		}
		out := strings.Join(entries, "\n")
		if truncated {
			out += fmt.Sprintf("\n...（条目过多，仅显示前 %d 项；可增大 max_entries 或缩小目录范围）", maxEntries)
		}
		return tool.TextResult(out), nil
	})
}

func absDisplay(w *workspace, abs string) string {
	rel, err := filepath.Rel(w.root, abs)
	if err != nil {
		return abs
	}
	if rel == "." {
		return "."
	}
	return filepath.ToSlash(rel)
}
