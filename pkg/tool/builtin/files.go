package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// resolveRel 将模型传入路径归一化为工作目录内的相对路径（slash 分隔），拒绝越界路径。
// 实际文件访问统一经由 os.OpenRoot 执行，由内核在打开阶段强制约束符号链接与目录边界。
func (w *workspace) resolveRel(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("path 不能为空")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("path 包含非法字符")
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
	return filepath.ToSlash(rel), nil
}

func (w *workspace) openRoot() (*os.Root, error) {
	return os.OpenRoot(w.root)
}

func mkdirAllInRoot(root *os.Root, relDir string) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(relDir), "/")
	curr := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if curr == "" {
			curr = part
		} else {
			curr += "/" + part
		}
		if err := root.Mkdir(curr, 0o755); err != nil {
			if errors.Is(err, os.ErrExist) {
				info, statErr := root.Stat(curr)
				if statErr != nil {
					return statErr
				}
				if !info.IsDir() {
					return fmt.Errorf("%q 已存在且不是目录", curr)
				}
				continue
			}
			return err
		}
	}
	return nil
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
		newViewImageTool(w),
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
		rel, err := w.resolveRel(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		root, err := w.openRoot()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		defer root.Close()
		f, err := root.Open(rel)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，请使用 list_files", args.Path)
		}
		if info.Size() > maxReadFileSize {
			return tool.Result{}, fmt.Errorf("文件过大（%d 字节，上限 %d），请使用 bash 工具配合 head/sed 分段读取", info.Size(), maxReadFileSize)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxReadFileSize+1))
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if len(data) > maxReadFileSize {
			return tool.Result{}, fmt.Errorf("文件过大（超过上限 %d 字节），请使用 bash 工具配合 head/sed 分段读取", maxReadFileSize)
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
		rel, err := w.resolveRel(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		if rel == "." {
			return tool.Result{}, fmt.Errorf("%q 是目录，不能作为文件写入", args.Path)
		}
		root, err := w.openRoot()
		if err != nil {
			return tool.Result{}, fmt.Errorf("打开工作目录失败: %w", err)
		}
		defer root.Close()
		if info, statErr := root.Stat(rel); statErr == nil && info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，不能作为文件写入", args.Path)
		}
		parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
		if err := mkdirAllInRoot(root, parent); err != nil {
			return tool.Result{}, fmt.Errorf("创建父目录失败: %w", err)
		}
		f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", err)
		}
		_, writeErr := f.Write([]byte(*args.Content))
		closeErr := f.Close()
		if writeErr != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", writeErr)
		}
		if closeErr != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", closeErr)
		}
		return tool.TextResult(fmt.Sprintf("已写入 %s（%d 字节）", args.Path, len(*args.Content))), nil
	})
}

type editOperation struct {
	OldText    string  `json:"old_text"`
	NewText    *string `json:"new_text"`
	ReplaceAll bool    `json:"replace_all"`
}

type editFileArgs struct {
	Path       string          `json:"path"`
	OldText    string          `json:"old_text"`
	NewText    *string         `json:"new_text"`
	ReplaceAll bool            `json:"replace_all"`
	Edits      []editOperation `json:"edits"`
}

func newEditFileTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "edit_file",
		Description: "对工作目录内的文本文件做精确字符串替换。支持单处替换（old_text/new_text）或对同一文件按顺序原子应用多处替换（edits 数组，任一项失败则整文件不修改）；默认要求每项 old_text 只匹配一次，匹配多次时可提供更多上下文或设置 replace_all=true。修改多个不同文件时，可同轮并行发出多个 edit_file（勿对同一文件并发调用）。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":        tool.StringProp("文件路径"),
			"old_text":    tool.StringProp("单处替换时使用：要被替换的原始文本（必须在文件中精确匹配）"),
			"new_text":    tool.StringProp("单处替换时使用：替换后的新文本；如需删除内容请显式传入空字符串"),
			"replace_all": tool.BoolProp("单处替换时使用：是否替换所有匹配项，默认 false"),
			"edits": map[string]any{
				"type":        "array",
				"description": "多处替换时使用：对同一文件按顺序原子应用多组替换（任一项失败则整文件不修改）；不要与顶层 old_text/new_text 同时传入",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"old_text":    tool.StringProp("要被替换的原始文本（必须在文件中精确匹配）"),
						"new_text":    tool.StringProp("替换后的新文本；如需删除内容请显式传入空字符串"),
						"replace_all": tool.BoolProp("是否替换所有匹配项，默认 false"),
					},
					"required": []string{"old_text", "new_text"},
				},
			},
		}, "path"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args editFileArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		multiMode := len(args.Edits) > 0
		var ops []editOperation
		if multiMode {
			if args.OldText != "" || args.NewText != nil || args.ReplaceAll {
				return tool.Result{}, fmt.Errorf("不能同时传入 edits 与顶层 old_text/new_text/replace_all，请二选一")
			}
			for idx, op := range args.Edits {
				if op.OldText == "" {
					return tool.Result{}, fmt.Errorf("edits[%d] 的 old_text 不能为空", idx)
				}
				if op.NewText == nil {
					return tool.Result{}, fmt.Errorf("edits[%d] 缺少 new_text 参数（如需删除内容请显式传入空字符串）", idx)
				}
			}
			ops = args.Edits
		} else {
			if args.OldText == "" && args.NewText == nil {
				return tool.Result{}, fmt.Errorf("请提供 old_text/new_text（单处替换）或非空的 edits 数组（多处替换）")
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
			ops = []editOperation{{OldText: args.OldText, NewText: args.NewText, ReplaceAll: args.ReplaceAll}}
		}
		rel, err := w.resolveRel(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		root, err := w.openRoot()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		defer root.Close()
		f, err := root.Open(rel)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		if info.IsDir() {
			_ = f.Close()
			return tool.Result{}, fmt.Errorf("%q 是目录，不能编辑", args.Path)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取文件失败: %w", err)
		}
		updated := string(data)
		totalReplaced := 0
		appliedOps := 0
		for idx, op := range ops {
			if op.OldText == *op.NewText {
				continue
			}
			count := strings.Count(updated, op.OldText)
			if count == 0 {
				if multiMode {
					return tool.Result{}, fmt.Errorf("未在 %s 中找到第 %d 项（edits[%d]）的 old_text，整文件未修改，请先用 read_file 确认原文", args.Path, idx+1, idx)
				}
				return tool.Result{}, fmt.Errorf("未在 %s 中找到 old_text，请先用 read_file 确认原文", args.Path)
			}
			if count > 1 && !op.ReplaceAll {
				if multiMode {
					return tool.Result{}, fmt.Errorf("第 %d 项（edits[%d]）的 old_text 在 %s 中出现 %d 次，整文件未修改，请提供更多上下文或设置 replace_all=true", idx+1, idx, args.Path, count)
				}
				return tool.Result{}, fmt.Errorf("old_text 在 %s 中出现 %d 次，请提供更多上下文，或设置 replace_all=true 替换全部", args.Path, count)
			}
			replaced := 1
			if op.ReplaceAll {
				replaced = count
			}
			updated = strings.Replace(updated, op.OldText, *op.NewText, replaced)
			totalReplaced += replaced
			appliedOps++
		}
		if totalReplaced == 0 {
			return tool.TextResult("所有 edits 的 old_text 与 new_text 均相同，未做修改"), nil
		}
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		wf, err := root.OpenFile(rel, os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", err)
		}
		_, writeErr := wf.Write([]byte(updated))
		closeErr := wf.Close()
		if writeErr != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", writeErr)
		}
		if closeErr != nil {
			return tool.Result{}, fmt.Errorf("写入文件失败: %w", closeErr)
		}
		if multiMode {
			return tool.TextResult(fmt.Sprintf("已按顺序应用 %d 项编辑，共替换 %s 中 %d 处内容", appliedOps, args.Path, totalReplaced)), nil
		}
		return tool.TextResult(fmt.Sprintf("已替换 %s 中 %d 处内容", args.Path, totalReplaced)), nil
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
		rel, err := w.resolveRel(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		root, err := w.openRoot()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取目录失败: %w", err)
		}
		defer root.Close()
		info, err := root.Stat(rel)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取目录失败: %w", err)
		}
		if !info.IsDir() {
			return tool.TextResult(rel), nil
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
			_ = fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if p == rel {
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if _, statErr := root.Stat(p); statErr != nil {
						return nil
					}
				}
				if len(entries) >= maxEntries {
					truncated = true
					return fs.SkipAll
				}
				entry := p
				if d.IsDir() {
					entry += "/"
				}
				entries = append(entries, entry)
				return nil
			})
		} else {
			dirFile, err := root.Open(rel)
			if err != nil {
				return tool.Result{}, fmt.Errorf("读取目录失败: %w", err)
			}
			dirEntries, err := dirFile.ReadDir(-1)
			_ = dirFile.Close()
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
				childRel := name
				if rel != "." {
					childRel = rel + "/" + name
				}
				fi, statErr := root.Stat(childRel)
				if statErr != nil {
					continue
				}
				if fi.IsDir() {
					childRel += "/"
				}
				entries = append(entries, childRel)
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
