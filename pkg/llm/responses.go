package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

type responsesRequest struct {
	Model           string              `json:"model"`
	Instructions    string              `json:"instructions,omitempty"`
	Input           []any               `json:"input"`
	Tools           []responsesTool     `json:"tools,omitempty"`
	ToolChoice      any                 `json:"tool_choice,omitempty"`
	Temperature     *float64            `json:"temperature,omitempty"`
	MaxOutputTokens int                 `json:"max_output_tokens,omitempty"`
	Stream          bool                `json:"stream,omitempty"`
	Reasoning       *responsesReasoning `json:"reasoning,omitempty"`
}

type responsesReasoning struct {
	Effort string `json:"effort,omitempty"`
}

type responsesTool struct {
	// 必须序列化 false：Responses 的默认行为可能把工具的可选参数也当作必填。
	Strict      bool            `json:"strict"`
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

type responsesError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type responsesContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesOutputItem struct {
	ID               string                 `json:"id"`
	Type             string                 `json:"type"`
	Role             string                 `json:"role"`
	CallID           string                 `json:"call_id"`
	Name             string                 `json:"name"`
	Arguments        string                 `json:"arguments"`
	Content          []responsesContentPart `json:"content"`
	Summary          []responsesContentPart `json:"summary"`
	EncryptedContent string                 `json:"encrypted_content"`
}

type responsesResponse struct {
	ID                string                `json:"id"`
	Status            string                `json:"status"`
	Error             *responsesError       `json:"error"`
	IncompleteDetails *responsesIncomplete  `json:"incomplete_details"`
	Output            []responsesOutputItem `json:"output"`
	Usage             responsesUsage        `json:"usage"`
}

type responsesIncomplete struct {
	Reason string `json:"reason"`
}

type responsesStreamEvent struct {
	Type        string               `json:"type"`
	Delta       string               `json:"delta"`
	ItemID      string               `json:"item_id"`
	OutputIndex int                  `json:"output_index"`
	Arguments   string               `json:"arguments"`
	Item        *responsesOutputItem `json:"item"`
	Response    *responsesResponse   `json:"response"`
	Error       *responsesError      `json:"error"`
	Message     string               `json:"message"`
}

func (c *OpenAIClient) buildResponsesPayload(req *ChatRequest, stream bool) ([]byte, error) {
	if req == nil {
		return nil, errors.New("ChatRequest 不能为空")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("ChatRequest.Messages 不能为空")
	}
	var systemParts []string
	input := make([]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case RoleSystem:
			if m.Content != "" {
				systemParts = append(systemParts, m.Content)
			}
		case RoleAssistant:
			for _, ri := range m.ReasoningItems {
				if len(ri.Summary) == 0 && len(ri.Content) == 0 && ri.EncryptedContent == "" {
					continue
				}
				summary := normalizeReasoningParts(ri.Summary, "summary_text")
				item := map[string]any{
					"type":    "reasoning",
					"summary": summary,
				}
				if len(ri.Content) > 0 {
					item["content"] = normalizeReasoningParts(ri.Content, "reasoning_text")
				}
				if ri.EncryptedContent != "" {
					item["encrypted_content"] = ri.EncryptedContent
				}
				input = append(input, item)
			}
			if m.Content != "" {
				input = append(input, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": m.Content},
					},
				})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}
		case RoleTool:
			var output any = m.Content
			if len(m.Images) > 0 {
				parts := make([]any, 0, 1+len(m.Images))
				if m.Content != "" {
					parts = append(parts, map[string]any{"type": "input_text", "text": m.Content})
				}
				for _, img := range m.Images {
					if img.DataURL == "" {
						continue
					}
					item := map[string]any{"type": "input_image", "image_url": img.DataURL}
					if img.Detail != "" {
						item["detail"] = img.Detail
					}
					parts = append(parts, item)
				}
				if len(parts) > 0 {
					output = parts
				}
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  output,
			})
		default:
			if m.Content != "" || len(m.Images) > 0 {
				parts := make([]any, 0, 1+len(m.Images))
				if m.Content != "" {
					parts = append(parts, map[string]any{"type": "input_text", "text": m.Content})
				}
				for _, img := range m.Images {
					if img.DataURL == "" {
						continue
					}
					item := map[string]any{"type": "input_image", "image_url": img.DataURL}
					if img.Detail != "" {
						item["detail"] = img.Detail
					}
					parts = append(parts, item)
				}
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": parts,
				})
			}
		}
	}

	payload := responsesRequest{
		Model:           c.cfg.Model,
		Instructions:    strings.Join(systemParts, "\n\n"),
		Input:           input,
		ToolChoice:      req.ToolChoice,
		Temperature:     req.Temperature,
		MaxOutputTokens: req.MaxTokens,
		Stream:          stream,
	}
	if payload.Temperature == nil {
		payload.Temperature = c.cfg.DefaultTemperature
	}
	if payload.MaxOutputTokens == 0 {
		payload.MaxOutputTokens = c.cfg.DefaultMaxTokens
	}
	if effort := strings.TrimSpace(c.cfg.ReasoningEffort); effort != "" {
		payload.Reasoning = &responsesReasoning{Effort: effort}
	}
	if len(req.Tools) > 0 {
		payload.Tools = make([]responsesTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			payload.Tools = append(payload.Tools, responsesTool{
				Strict:      false,
				Type:        "function",
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			})
		}
	}
	return json.Marshal(payload)
}

func (c *OpenAIClient) chatResponses(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	payload, err := c.buildResponsesPayload(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := c.doPost(ctx, payload, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取模型响应失败: %w", err)
	}
	var parsed responsesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析模型响应失败: %w; body=%s", err, truncateString(string(body), 500))
	}
	return parseResponsesResponse(&parsed, body)
}

func (c *OpenAIClient) streamChatResponses(ctx context.Context, req *ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error) {
	payload, err := c.buildResponsesPayload(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := c.doPost(ctx, payload, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("读取模型响应失败: %w", err)
		}
		var parsed responsesResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("解析模型响应失败: %w; body=%s", err, truncateString(string(body), 500))
		}
		out, err := parseResponsesResponse(&parsed, body)
		if err == nil && onDelta != nil {
			if out.Message.ReasoningContent != "" {
				onDelta(StreamDelta{ReasoningContent: out.Message.ReasoningContent})
			}
			if out.Message.Content != "" {
				onDelta(StreamDelta{Content: out.Message.Content})
			}
		}
		return out, err
	}

	type partialCall struct {
		id     string
		callID string
		name   string
		args   string
	}
	calls := make(map[string]*partialCall)
	var order []string
	upsert := func(key, itemID string) *partialCall {
		if key == "" {
			key = itemID
		}
		if pc, ok := calls[key]; ok {
			return pc
		}
		pc := &partialCall{id: itemID}
		calls[key] = pc
		order = append(order, key)
		return pc
	}
	keyFor := func(itemID string, outputIndex int) string {
		if itemID != "" {
			return itemID
		}
		return fmt.Sprintf("idx:%d", outputIndex)
	}

	var completed *responsesResponse
	var collectedText, collectedReasoning strings.Builder
	var streamReasoningItems []ReasoningItem
	reader := bufio.NewReader(resp.Body)
	done := false
	for !done {
		line, readErr := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(trimmed[len("data:"):])
			if data == "[DONE]" {
				done = true
			} else if data != "" {
				var ev responsesStreamEvent
				if err := json.Unmarshal([]byte(data), &ev); err != nil {
					return nil, fmt.Errorf("解析流式响应失败: %w; data=%s", err, truncateString(data, 300))
				}
				switch ev.Type {
				case "response.output_text.delta":
					if ev.Delta != "" {
						collectedText.WriteString(ev.Delta)
						if onDelta != nil {
							onDelta(StreamDelta{Content: ev.Delta})
						}
					}
				case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
					if ev.Delta != "" {
						collectedReasoning.WriteString(ev.Delta)
						if onDelta != nil {
							onDelta(StreamDelta{ReasoningContent: ev.Delta})
						}
					}
				case "response.output_item.added":
					if ev.Item != nil && ev.Item.Type == "function_call" {
						pc := upsert(keyFor(ev.Item.ID, ev.OutputIndex), ev.Item.ID)
						if ev.Item.CallID != "" {
							pc.callID = ev.Item.CallID
						}
						if ev.Item.Name != "" {
							pc.name = ev.Item.Name
						}
						if ev.Item.Arguments != "" {
							pc.args = ev.Item.Arguments
						}
					}
				case "response.function_call_arguments.delta":
					pc := upsert(keyFor(ev.ItemID, ev.OutputIndex), ev.ItemID)
					pc.args += ev.Delta
				case "response.function_call_arguments.done":
					pc := upsert(keyFor(ev.ItemID, ev.OutputIndex), ev.ItemID)
					if ev.Arguments != "" {
						pc.args = ev.Arguments
					}
				case "response.output_item.done":
					if ev.Item != nil {
						switch ev.Item.Type {
						case "function_call":
							pc := upsert(keyFor(ev.Item.ID, ev.OutputIndex), ev.Item.ID)
							if ev.Item.CallID != "" {
								pc.callID = ev.Item.CallID
							}
							if ev.Item.Name != "" {
								pc.name = ev.Item.Name
							}
							if ev.Item.Arguments != "" {
								pc.args = ev.Item.Arguments
							}
						case "reasoning":
							if ri, ok := toReasoningItem(*ev.Item); ok {
								streamReasoningItems = append(streamReasoningItems, ri)
							}
						}
					}
				case "response.completed":
					done = true
					if ev.Response != nil {
						completed = ev.Response
					}
				case "response.failed":
					if ev.Response != nil && ev.Response.Error != nil {
						return nil, &APIError{
							Message: ev.Response.Error.Message,
							Type:    ev.Response.Error.Type,
							Code:    formatAny(ev.Response.Error.Code),
						}
					}
					return nil, fmt.Errorf("模型响应失败")
				case "response.incomplete":
					return nil, fmt.Errorf("服务端报告模型响应不完整，未提交本轮输出")
				case "error":
					msg := ev.Message
					if ev.Error != nil && ev.Error.Message != "" {
						msg = ev.Error.Message
					}
					if msg == "" {
						msg = "模型流式响应返回错误"
					}
					return nil, &APIError{Message: msg}
				default:
					if strings.HasSuffix(ev.Type, ".delta") && strings.Contains(ev.Type, "reasoning") && ev.Delta != "" {
						collectedReasoning.WriteString(ev.Delta)
						if onDelta != nil {
							onDelta(StreamDelta{ReasoningContent: ev.Delta})
						}
					}
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("读取模型流式响应失败: %w", readErr)
		}
	}

	if !done {
		return nil, fmt.Errorf("模型流未收到结束标记: %w", io.ErrUnexpectedEOF)
	}
	if completed != nil {
		out, err := parseResponsesResponse(completed, nil)
		if err != nil {
			return nil, err
		}
		if out.Message.Content == "" && collectedText.Len() > 0 {
			out.Message.Content = collectedText.String()
		}
		if out.Message.ReasoningContent == "" && collectedReasoning.Len() > 0 {
			out.Message.ReasoningContent = collectedReasoning.String()
		}
		if len(out.Message.ReasoningItems) == 0 && len(streamReasoningItems) > 0 {
			out.Message.ReasoningItems = streamReasoningItems
		}
		if len(out.Message.ToolCalls) == 0 && len(order) > 0 {
			for _, key := range order {
				pc := calls[key]
				args := pc.args
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				id := pc.callID
				if id == "" {
					id = pc.id
				}
				out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
					ID:   id,
					Type: "function",
					Function: FunctionCall{
						Name:      pc.name,
						Arguments: args,
					},
				})
			}
			out.Message.Normalize()
			if out.FinishReason == "" || out.FinishReason == "stop" {
				out.FinishReason = "tool_calls"
			}
		}
		return out, nil
	}

	msg := Message{
		Role:             RoleAssistant,
		Content:          collectedText.String(),
		ReasoningContent: collectedReasoning.String(),
	}
	if len(streamReasoningItems) > 0 {
		msg.ReasoningItems = streamReasoningItems
	}
	for _, key := range order {
		pc := calls[key]
		args := pc.args
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		id := pc.callID
		if id == "" {
			id = pc.id
		}
		msg.ToolCalls = append(msg.ToolCalls, ToolCall{
			ID:   id,
			Type: "function",
			Function: FunctionCall{
				Name:      pc.name,
				Arguments: args,
			},
		})
	}
	msg.Normalize()
	finish := "stop"
	if len(msg.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	return &ChatResponse{Message: msg, FinishReason: finish}, nil
}

func parseResponsesResponse(parsed *responsesResponse, raw []byte) (*ChatResponse, error) {
	if parsed == nil {
		return nil, fmt.Errorf("模型响应为空")
	}
	if parsed.Error != nil {
		return nil, &APIError{
			Message: parsed.Error.Message,
			Type:    parsed.Error.Type,
			Code:    formatAny(parsed.Error.Code),
			Body:    truncateString(string(raw), 2000),
		}
	}
	if parsed.Status == "failed" {
		return nil, fmt.Errorf("模型响应状态为 failed; body=%s", truncateString(string(raw), 500))
	}
	if parsed.Status == "incomplete" {
		reason := "unknown"
		if parsed.IncompleteDetails != nil && parsed.IncompleteDetails.Reason != "" {
			reason = parsed.IncompleteDetails.Reason
		}
		return nil, fmt.Errorf("服务端报告模型响应不完整（reason=%s），未提交本轮输出", reason)
	}

	var text, reasoning strings.Builder
	var calls []ToolCall
	var reasoningItems []ReasoningItem
	for _, item := range parsed.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if part.Type == "" || part.Type == "output_text" || part.Type == "text" {
					text.WriteString(part.Text)
				}
			}
		case "function_call":
			id := item.CallID
			if id == "" {
				id = item.ID
			}
			args := item.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			calls = append(calls, ToolCall{
				ID:   id,
				Type: "function",
				Function: FunctionCall{
					Name:      item.Name,
					Arguments: args,
				},
			})
		case "reasoning":
			if ri, ok := toReasoningItem(item); ok {
				reasoningItems = append(reasoningItems, ri)
			}
			appendText := func(s string) {
				if s == "" {
					return
				}
				if reasoning.Len() > 0 {
					reasoning.WriteString("\n")
				}
				reasoning.WriteString(s)
			}
			for _, part := range item.Summary {
				appendText(part.Text)
			}
			for _, part := range item.Content {
				appendText(part.Text)
			}
		}
	}

	msg := Message{
		Role:             RoleAssistant,
		Content:          text.String(),
		ReasoningContent: reasoning.String(),
		ReasoningItems:   reasoningItems,
		ToolCalls:        calls,
	}
	msg.Normalize()

	finish := "stop"
	if len(msg.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	if parsed.Status == "incomplete" && parsed.IncompleteDetails != nil && parsed.IncompleteDetails.Reason != "" {
		finish = parsed.IncompleteDetails.Reason
	}
	cached := 0
	if parsed.Usage.InputTokensDetails != nil {
		cached = parsed.Usage.InputTokensDetails.CachedTokens
	}
	usage := Usage{
		PromptTokens:     parsed.Usage.InputTokens,
		CachedTokens:     cached,
		CompletionTokens: parsed.Usage.OutputTokens,
		TotalTokens:      parsed.Usage.TotalTokens,
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return &ChatResponse{
		Message:      msg,
		FinishReason: finish,
		Usage:        usage,
	}, nil
}

func toReasoningItem(item responsesOutputItem) (ReasoningItem, bool) {
	var ri ReasoningItem
	ri.ID = item.ID
	ri.EncryptedContent = item.EncryptedContent
	for _, part := range item.Summary {
		if part.Text == "" {
			continue
		}
		partType := part.Type
		if partType == "" {
			partType = "summary_text"
		}
		ri.Summary = append(ri.Summary, ReasoningPart{Type: partType, Text: part.Text})
	}
	for _, part := range item.Content {
		if part.Text == "" {
			continue
		}
		partType := part.Type
		if partType == "" {
			partType = "reasoning_text"
		}
		ri.Content = append(ri.Content, ReasoningPart{Type: partType, Text: part.Text})
	}
	if len(ri.Summary) == 0 && len(ri.Content) == 0 && ri.EncryptedContent == "" {
		return ReasoningItem{}, false
	}
	return ri, true
}

func normalizeReasoningParts(parts []ReasoningPart, defaultType string) []ReasoningPart {
	if len(parts) == 0 {
		return []ReasoningPart{}
	}
	out := make([]ReasoningPart, 0, len(parts))
	for _, p := range parts {
		if p.Text == "" {
			continue
		}
		pt := p.Type
		if pt == "" {
			pt = defaultType
		}
		out = append(out, ReasoningPart{Type: pt, Text: p.Text})
	}
	return out
}
