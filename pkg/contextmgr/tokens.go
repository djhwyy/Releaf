package contextmgr

import "github.com/djhwyy/Releaf/pkg/llm"

// EstimateTextTokens 粗略估算一段文本的 token 数。
// 英文按约 4 字符/token，非 ASCII（中文等）按约 1.3 token/字符保守估算。
func EstimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	ascii, nonASCII := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	tokens := ascii/4 + int(float64(nonASCII)*1.3+0.5)
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}

// EstimateTokens 估算一组工作消息在下次请求中的 token 消耗。
// ReasoningContent 仅用于展示与归档不回传，不计入；Responses API 同轮会回传的 ReasoningItems 需计入估算。
func EstimateTokens(messages []*llm.Message) int {
	total := 0
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		total += 4
		total += EstimateTextTokens(msg.Content)
		for _, ri := range msg.ReasoningItems {
			total += 4
			hasText := false
			for _, p := range ri.Summary {
				if p.Text != "" {
					hasText = true
					total += EstimateTextTokens(p.Text)
				}
			}
			for _, p := range ri.Content {
				if p.Text != "" {
					hasText = true
					total += EstimateTextTokens(p.Text)
				}
			}
			if !hasText && ri.EncryptedContent != "" {
				total += EstimateTextTokens(ri.EncryptedContent)
			}
		}
		if msg.ToolCallID != "" {
			total += EstimateTextTokens(msg.ToolCallID)
		}
		for _, tc := range msg.ToolCalls {
			total += 8 + EstimateTextTokens(tc.ID) + EstimateTextTokens(tc.Function.Name) + EstimateTextTokens(tc.Function.Arguments)
		}
		for _, img := range msg.Images {
			total += estimateImageTokens(img)
		}
	}
	return total
}

func estimateImageTokens(img llm.ImagePart) int {
	if img.Detail == "low" {
		return 256
	}
	if img.Width <= 0 || img.Height <= 0 {
		return 1000
	}
	tilesX := (img.Width + 511) / 512
	tilesY := (img.Height + 511) / 512
	tokens := 85 + 170*tilesX*tilesY
	if tokens < 256 {
		return 256
	}
	if tokens > 2000 {
		return 2000
	}
	return tokens
}

// EstimateToolTokens 使用和自动压缩预算一致的工具定义估算口径。
func EstimateToolTokens(tools []llm.ToolSpec) int {
	total := 0
	for _, s := range tools {
		total += 8 + EstimateTextTokens(s.Name) + EstimateTextTokens(s.Description) + EstimateTextTokens(string(s.Parameters))
	}
	return total
}
