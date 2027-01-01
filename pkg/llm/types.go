package llm

import (
	"encoding/json"
	"slices"
	"strings"
)

// Role 是对话消息的角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ImagePart 表示附带在消息或工具结果中的图片，用于多模态模型输入。
type ImagePart struct {
	Label    string `json:"label,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	DataURL  string `json:"data_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// ReasoningPart 表示 Responses API reasoning item 中的单段思考正文或摘要文本。
type ReasoningPart struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text"`
}

// ReasoningItem 保存 Responses API 返回的完整 reasoning 项，用于在同用户轮次的多步工具调用间保真回传。
type ReasoningItem struct {
	ID               string          `json:"id,omitempty"`
	Summary          []ReasoningPart `json:"summary,omitempty"`
	Content          []ReasoningPart `json:"content,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
}

// Message 是 Releaf 内部统一的对话消息结构，字段语义与 OpenAI Chat Completions 对齐。
type Message struct {
	Role             Role            `json:"role"`
	Content          string          `json:"content,omitempty"`
	Images           []ImagePart     `json:"images,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ReasoningItems   []ReasoningItem `json:"-"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
}

// ToolCall 表示模型发起的一次工具调用。
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall 是工具调用里的函数名与参数（JSON 字符串）。
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolSpec 是暴露给模型的工具定义。
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Usage 记录一次模型调用的 token 消耗（部分流式实现可能为空）。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

// StreamDelta 是流式输出增量。
type StreamDelta struct {
	Content          string
	ReasoningContent string
}

// ChatRequest 是一次模型调用的输入。
type ChatRequest struct {
	Messages    []Message
	Tools       []ToolSpec
	ToolChoice  any
	Temperature *float64
	MaxTokens   int
	Stream      bool
}

// ChatResponse 是一次模型调用的归一化结果。
type ChatResponse struct {
	Message      Message
	FinishReason string
	Usage        Usage
}

// Clone 返回消息的深拷贝，避免归档与工作上下文共享可变状态。
func (m *Message) Clone() *Message {
	if m == nil {
		return nil
	}
	cp := *m
	if len(m.Images) > 0 {
		cp.Images = slices.Clone(m.Images)
	}
	if len(m.ReasoningItems) > 0 {
		cp.ReasoningItems = CloneReasoningItems(m.ReasoningItems)
	}
	if len(m.ToolCalls) > 0 {
		cp.ToolCalls = make([]ToolCall, len(m.ToolCalls))
		copy(cp.ToolCalls, m.ToolCalls)
	}
	return &cp
}

// CloneReasoningItems 深拷贝一组 Responses reasoning 项。
func CloneReasoningItems(items []ReasoningItem) []ReasoningItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]ReasoningItem, len(items))
	for i, item := range items {
		out[i] = ReasoningItem{
			ID:               item.ID,
			EncryptedContent: item.EncryptedContent,
		}
		if len(item.Summary) > 0 {
			out[i].Summary = slices.Clone(item.Summary)
		}
		if len(item.Content) > 0 {
			out[i].Content = slices.Clone(item.Content)
		}
	}
	return out
}
// CloneMessages 深拷贝一组消息。
func CloneMessages(msgs []*Message) []*Message {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]*Message, 0, len(msgs))
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		out = append(out, msg.Clone())
	}
	return out
}

// Normalize 补全消息中的默认字段。
func (m *Message) Normalize() {
	if m == nil {
		return
	}
	if m.Role == "" {
		m.Role = RoleAssistant
	}
	for i := range m.ToolCalls {
		if strings.TrimSpace(m.ToolCalls[i].Type) == "" {
			m.ToolCalls[i].Type = "function"
		}
	}
}
