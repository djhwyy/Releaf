package contextmgr

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

type exportArgs struct {
	Ref    recordRef
	Result *int
	Path   string
}

// ToolsInWorkdir 返回全部上下文管理工具；当 workdir 非空时附带受工作目录隔离的 context_export。
func ToolsInWorkdir(m *Manager, workdir string) []tool.Tool {
	out := Tools(m)
	if strings.TrimSpace(workdir) != "" {
		out = append(out, ExportTool(m, workdir))
	}
	return out
}

// ExportTool 创建将归档记录原文导出到工作目录内文件的工具，供模型用 python3/jq/grep 离线分析超大回执。
func ExportTool(m *Manager, workdir string) tool.Tool {
	return bind(tool.Spec{
		Name:        "context_export",
		Description: "将已归档的原始记录或指定工具结果全文导出到工作目录内的文件（不会修改工作视图），便于用 python3、jq、grep 等脚本分析超大 JSON 或长日志。只读分析场景应导出到独立临时路径，避免覆盖或混入正式产物。",
		Parameters: tool.ObjectSchema(map[string]any{
			"ref":    tool.StringProp("记录号，例如 r18"),
			"result": tool.IntProp("可选：回执给出的组内工具结果序号，从 1 开始；单工具轮省略时默认导出该工具原始正文，多工具轮省略时导出整组转写"),
			"path":   tool.StringProp("工作目录内的目标文件路径，例如 _tmp/result.json"),
		}, "ref", "path"),
	}, func(args exportArgs) (string, error) {
		return m.exportToWorkdir(workdir, args)
	})
}

func (m *Manager) exportToWorkdir(workdir string, args exportArgs) (string, error) {
	if args.Ref < 1 || int(args.Ref) > len(m.records) || int(args.Ref) == m.open() {
		return "", fmt.Errorf("引用不存在或尚未闭合")
	}
	rel, absRoot, err := resolveExportRelPath(workdir, args.Path)
	if err != nil {
		return "", err
	}
	msgs := m.records[args.Ref-1].Messages
	var raw string
	var sourceLabel string
	if args.Result != nil {
		slot := *args.Result
		if slot < 1 || slot >= len(msgs) {
			if len(msgs) <= 1 {
				return "", fmt.Errorf("r%d 不包含工具结果", args.Ref)
			}
			return "", fmt.Errorf("r%d 没有第 %d 个工具结果（有效范围 1..%d）", args.Ref, slot, len(msgs)-1)
		}
		raw = msgs[slot].Content
		sourceLabel = fmt.Sprintf("r%d 第 %d 个工具结果（%s）", args.Ref, slot, msgs[slot].Name)
	} else if len(msgs) == 2 && msgs[1] != nil && msgs[1].Role == llm.RoleTool {
		raw = msgs[1].Content
		sourceLabel = fmt.Sprintf("r%d 第 1 个工具结果（%s）", args.Ref, msgs[1].Name)
	} else {
		raw = FormatTranscript(msgs)
		sourceLabel = fmt.Sprintf("r%d 完整转写", args.Ref)
		if len(msgs) > 2 {
			sourceLabel += fmt.Sprintf("（含 %d 个工具结果；导出单条原始正文请传 result）", len(msgs)-1)
		}
	}

	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return "", fmt.Errorf("打开工作目录失败: %w", err)
	}
	defer root.Close()
	if dir := path.Dir(rel); dir != "" && dir != "." {
		if err := mkdirAllInExportRoot(root, dir); err != nil {
			return "", fmt.Errorf("创建目标目录失败: %w", err)
		}
	}
	if info, statErr := root.Stat(rel); statErr == nil && info.IsDir() {
		return "", fmt.Errorf("目标路径 %q 是目录", rel)
	}
	file, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("写入导出文件失败: %w", err)
	}
	if _, err := file.WriteString(raw); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("写入导出文件失败: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("关闭导出文件失败: %w", err)
	}
	return fmt.Sprintf("已导出 %s 到 %s（共 %d 字节 / %d 字符）；可在工作目录内使用 read_file、grep 或 python3/jq 分析。", sourceLabel, rel, len(raw), utf8.RuneCountInString(raw)), nil
}

func resolveExportRelPath(workdir, rawPath string) (relPath, absRoot string, err error) {
	workdir = strings.TrimSpace(workdir)
	if workdir == "" {
		return "", "", fmt.Errorf("未配置工作目录，无法导出")
	}
	absRoot, err = filepath.Abs(workdir)
	if err != nil {
		return "", "", fmt.Errorf("解析工作目录失败: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	target := strings.TrimSpace(rawPath)
	if target == "" {
		return "", "", fmt.Errorf("path 不能为空")
	}
	if strings.ContainsRune(target, 0) {
		return "", "", fmt.Errorf("path 包含非法字符")
	}
	var absTarget string
	if filepath.IsAbs(target) {
		absTarget = filepath.Clean(target)
	} else {
		absTarget = filepath.Join(absRoot, target)
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("路径 %q 超出工作目录 %s", rawPath, absRoot)
	}
	return filepath.ToSlash(rel), absRoot, nil
}

func mkdirAllInExportRoot(root *os.Root, relDir string) error {
	curr := ""
	for _, part := range strings.Split(filepath.ToSlash(relDir), "/") {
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
