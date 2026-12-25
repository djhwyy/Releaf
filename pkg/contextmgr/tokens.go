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
// ReasoningContent 不会回传模型接口，因此不计入。
func EstimateTokens(messages []*llm.Message) int {
	total := 0
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		total += 4
		total += EstimateTextTokens(msg.Content)
		if msg.ToolCallID != "" {
			total += EstimateTextTokens(msg.ToolCallID)
		}
		for _, tc := range msg.ToolCalls {
			total += 8 + EstimateTextTokens(tc.ID) + EstimateTextTokens(tc.Function.Name) + EstimateTextTokens(tc.Function.Arguments)
		}
	}
	return total
}

// EstimateToolTokens 使用和自动压缩预算一致的工具定义估算口径。
func EstimateToolTokens(tools []llm.ToolSpec) int {
	total := 0
	for _, s := range tools {
		total += 8 + EstimateTextTokens(s.Name) + EstimateTextTokens(s.Description) + EstimateTextTokens(string(s.Parameters))
	}
	return total
}
