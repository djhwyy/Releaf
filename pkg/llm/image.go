package llm

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"strings"
)

const (
	DefaultImageMaxEdge = 1600
	HighImageMaxEdge    = 2048
	MaxEncodedImageSize = 4 << 20 // 4 MiB
)

// PrepareImage 校验原始图片字节，按 maxEdge 做必要的等比缩放，并编码为可直接发给模型的 ImagePart。
// 支持 PNG、JPEG、GIF 与 WebP（WebP 原样透传，受 MaxEncodedImageSize 限制）。
func PrepareImage(raw []byte, label, mimeHint, detail string, maxEdge int) (ImagePart, int, error) {
	if len(raw) == 0 {
		return ImagePart{}, 0, fmt.Errorf("图片内容为空")
	}
	if maxEdge <= 0 {
		maxEdge = DefaultImageMaxEdge
	}
	mime := normalizeImageMIME(mimeHint, raw)
	if mime == "" {
		return ImagePart{}, 0, fmt.Errorf("不支持的图片格式（仅支持 png、jpeg、gif、webp）")
	}
	if detail != "" && detail != "auto" && detail != "low" && detail != "high" && detail != "original" {
		return ImagePart{}, 0, fmt.Errorf("无效的 detail 参数 %q（可选 auto、low、high、original）", detail)
	}

	if mime == "image/webp" {
		if len(raw) > MaxEncodedImageSize {
			return ImagePart{}, 0, fmt.Errorf("WebP 图片过大（%d 字节，上限 %d）", len(raw), MaxEncodedImageSize)
		}
		w, h := parseWebPDimensions(raw)
		return ImagePart{
			Label:    label,
			MimeType: mime,
			DataURL:  "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(raw),
			Detail:   detail,
			Width:    w,
			Height:   h,
		}, len(raw), nil
	}

	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return ImagePart{}, 0, fmt.Errorf("解码图片失败: %w", err)
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return ImagePart{}, 0, fmt.Errorf("图片尺寸无效: %dx%d", w, h)
	}

	outBytes := raw
	outMIME := mime
	needResize := max(w, h) > maxEdge
	if needResize || len(raw) > MaxEncodedImageSize {
		targetEdge := maxEdge
		for attempt := 0; attempt < 3; attempt++ {
			resized := img
			if max(w, h) > targetEdge {
				resized = resizeImageBilinear(img, targetEdge)
			}
			rw, rh := resized.Bounds().Dx(), resized.Bounds().Dy()
			encoded, encMIME, encErr := encodeCompactImage(resized, format)
			if encErr != nil {
				return ImagePart{}, 0, encErr
			}
			outBytes, outMIME, w, h = encoded, encMIME, rw, rh
			if len(outBytes) <= MaxEncodedImageSize {
				break
			}
			targetEdge = max(512, targetEdge*2/3)
		}
	}
	if len(outBytes) > MaxEncodedImageSize {
		return ImagePart{}, 0, fmt.Errorf("图片压缩后仍超过上限（%d 字节 > %d）", len(outBytes), MaxEncodedImageSize)
	}
	return ImagePart{
		Label:    label,
		MimeType: outMIME,
		DataURL:  "data:" + outMIME + ";base64," + base64.StdEncoding.EncodeToString(outBytes),
		Detail:   detail,
		Width:    w,
		Height:   h,
	}, len(outBytes), nil
}

func normalizeImageMIME(hint string, raw []byte) string {
	detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
	if idx := strings.Index(detected, ";"); idx >= 0 {
		detected = strings.TrimSpace(detected[:idx])
	}
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return detected
	}
	h := strings.ToLower(strings.TrimSpace(hint))
	if idx := strings.Index(h, ";"); idx >= 0 {
		h = strings.TrimSpace(h[:idx])
	}
	switch h {
	case "image/jpg":
		return "image/jpeg"
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return h
	default:
		return ""
	}
}

func encodeCompactImage(img image.Image, origFormat string) ([]byte, string, error) {
	// 透明 PNG 优先保持 PNG；非透明大图优先转 JPEG(85) 以显著减小传输与快照体积。
	if origFormat == "png" && hasTransparency(img) {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, img); err != nil {
			return nil, "", fmt.Errorf("编码 PNG 失败: %w", err)
		}
		if buf.Len() <= MaxEncodedImageSize {
			return buf.Bytes(), "image/png", nil
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, flattenOpaque(img), &jpeg.Options{Quality: 85}); err != nil {
		return nil, "", fmt.Errorf("编码 JPEG 失败: %w", err)
	}
	return buf.Bytes(), "image/jpeg", nil
}

func hasTransparency(img image.Image) bool {
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return !op.Opaque()
	}
	return false
}

func flattenOpaque(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if a == 0xffff {
				dst.SetRGBA(x, y, color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(bl >> 8), A: 255})
				continue
			}
			// 在白底上合成透明像素，避免转 JPEG 时发黑。
			inv := 0xffff - a
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((r + inv) >> 8),
				G: uint8((g + inv) >> 8),
				B: uint8((bl + inv) >> 8),
				A: 255,
			})
		}
	}
	return dst
}

func resizeImageBilinear(src image.Image, maxEdge int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	var dw, dh int
	if sw >= sh {
		dw = maxEdge
		dh = max(1, sh*maxEdge/sw)
	} else {
		dh = maxEdge
		dw = max(1, sw*maxEdge/sh)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	xRatio := float64(sw) / float64(dw)
	yRatio := float64(sh) / float64(dh)
	for y := 0; y < dh; y++ {
		sy := (float64(y)+0.5)*yRatio - 0.5
		y0 := int(sy)
		if sy < 0 {
			y0 = 0
			sy = 0
		}
		y1 := min(y0+1, sh-1)
		fy := sy - float64(y0)
		for x := 0; x < dw; x++ {
			sx := (float64(x)+0.5)*xRatio - 0.5
			x0 := int(sx)
			if sx < 0 {
				x0 = 0
				sx = 0
			}
			x1 := min(x0+1, sw-1)
			fx := sx - float64(x0)

			r00, g00, b00, a00 := src.At(b.Min.X+x0, b.Min.Y+y0).RGBA()
			r10, g10, b10, a10 := src.At(b.Min.X+x1, b.Min.Y+y0).RGBA()
			r01, g01, b01, a01 := src.At(b.Min.X+x0, b.Min.Y+y1).RGBA()
			r11, g11, b11, a11 := src.At(b.Min.X+x1, b.Min.Y+y1).RGBA()

			blend := func(c00, c10, c01, c11 uint32) uint8 {
				top := float64(c00)*(1-fx) + float64(c10)*fx
				bot := float64(c01)*(1-fx) + float64(c11)*fx
				val := top*(1-fy) + bot*fy
				return uint8(int(val+128) >> 8)
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: blend(r00, r10, r01, r11),
				G: blend(g00, g10, g01, g11),
				B: blend(b00, b10, b01, b11),
				A: blend(a00, a10, a01, a11),
			})
		}
	}
	return dst
}

func parseWebPDimensions(raw []byte) (int, int) {
	if len(raw) < 30 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WEBP" {
		return 0, 0
	}
	chunk := string(raw[12:16])
	switch chunk {
	case "VP8X":
		w := 1 + (int(raw[24]) | int(raw[25])<<8 | int(raw[26])<<16)
		h := 1 + (int(raw[27]) | int(raw[28])<<8 | int(raw[29])<<16)
		return w, h
	case "VP8L":
		if raw[20] != 0x2f {
			return 0, 0
		}
		bits := uint32(raw[21]) | uint32(raw[22])<<8 | uint32(raw[23])<<16 | uint32(raw[24])<<24
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h
	}
	return 0, 0
}
