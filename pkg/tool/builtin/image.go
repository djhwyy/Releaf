package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

const maxImageFileSize = 16 << 20 // 读取原始图片文件的上限：16 MiB

type viewImageArgs struct {
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

func newViewImageTool(w *workspace) tool.Tool {
	spec := tool.Spec{
		Name:        "view_image",
		Description: "只读查看工作目录内的图片文件（支持 PNG、JPEG、GIF、WebP）。自动缩放超大图以控制多模态 token 消耗；查看 Markdown/PDF/文档中的配图时，先确认图片已落盘在工作目录内再调用此工具。",
		Parameters: tool.ObjectSchema(map[string]any{
			"path":   tool.StringProp("图片文件路径（相对于工作目录，或工作目录内的绝对路径）"),
			"detail": tool.StringEnumProp("可选：视觉清晰度提示；默认 auto（长边上限 1600px），需要看清密集文字或细小图表时可传 high 或 original（长边上限 2048px）", "auto", "low", "high", "original"),
		}, "path"),
	}
	return tool.NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (tool.Result, error) {
		var args viewImageArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return tool.Result{}, fmt.Errorf("参数解析失败: %w", err)
		}
		rel, err := w.resolveRel(args.Path)
		if err != nil {
			return tool.Result{}, err
		}
		detail := strings.TrimSpace(args.Detail)
		if detail == "" {
			detail = "auto"
		}
		maxEdge := llm.DefaultImageMaxEdge
		if detail == "high" || detail == "original" {
			maxEdge = llm.HighImageMaxEdge
		}
		root, err := w.openRoot()
		if err != nil {
			return tool.Result{}, fmt.Errorf("打开工作目录失败: %w", err)
		}
		defer root.Close()
		f, err := root.Open(rel)
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取图片失败: %w", err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取图片失败: %w", err)
		}
		if info.IsDir() {
			return tool.Result{}, fmt.Errorf("%q 是目录，请指定具体图片文件", args.Path)
		}
		if info.Size() > maxImageFileSize {
			return tool.Result{}, fmt.Errorf("图片文件过大（%d 字节，上限 %d）", info.Size(), maxImageFileSize)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxImageFileSize+1))
		if err != nil {
			return tool.Result{}, fmt.Errorf("读取图片失败: %w", err)
		}
		if len(data) > maxImageFileSize {
			return tool.Result{}, fmt.Errorf("图片文件过大（超过上限 %d 字节）", maxImageFileSize)
		}
		mimeHint := extToImageMIME(filepath.Ext(rel))
		part, sizeBytes, err := llm.PrepareImage(data, rel, mimeHint, detail, maxEdge)
		if err != nil {
			return tool.Result{}, fmt.Errorf("处理图片 %q 失败: %w", args.Path, err)
		}
		dim := ""
		if part.Width > 0 && part.Height > 0 {
			dim = fmt.Sprintf("%dx%d, ", part.Width, part.Height)
		}
		return tool.Result{
			Content: fmt.Sprintf("已加载图片 %s（%s%s, %d 字节, detail=%s）", rel, dim, part.MimeType, sizeBytes, detail),
			Images:  []llm.ImagePart{part},
		}, nil
	})
}

func extToImageMIME(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}
