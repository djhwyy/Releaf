package llm

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Client 抽象模型调用，方便接入不同供应商或在测试中替换。
type Client interface {
	Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
	StreamChat(ctx context.Context, req *ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error)
	Model() string
}

// APIError 表示模型接口返回的错误（HTTP 状态码或响应体内的 error）。
type APIError struct {
	StatusCode int
	Message    string
	Type       string
	Code       string
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	var b strings.Builder
	if e.StatusCode > 0 {
		fmt.Fprintf(&b, "模型接口错误 (HTTP %d)", e.StatusCode)
	} else {
		b.WriteString("模型接口错误")
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Type != "" || e.Code != "" {
		b.WriteString(" [")
		parts := make([]string, 0, 2)
		if e.Type != "" {
			parts = append(parts, "type="+e.Type)
		}
		if e.Code != "" {
			parts = append(parts, "code="+e.Code)
		}
		b.WriteString(strings.Join(parts, ", "))
		b.WriteString("]")
	}
	return b.String()
}
