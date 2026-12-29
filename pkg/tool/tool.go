package tool

import (
	"context"
	"encoding/json"

	"github.com/djhwyy/Releaf/pkg/llm"
)

// Spec 是工具的元信息与参数 JSON Schema。
type Spec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// Result 是工具执行结果，Content 会作为 tool 消息回传给模型。
type Result struct {
	Content string          `json:"content"`
	Images  []llm.ImagePart `json:"images,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// Tool 是 Releaf 可接入的最小工具接口。
type Tool interface {
	Spec() Spec
	Execute(ctx context.Context, args json.RawMessage) (Result, error)
}

// Handler 是函数式工具的执行体。
type Handler func(ctx context.Context, args json.RawMessage) (Result, error)

type funcTool struct {
	spec    Spec
	handler Handler
}

func (f *funcTool) Spec() Spec { return f.spec }

func (f *funcTool) Execute(ctx context.Context, args json.RawMessage) (Result, error) {
	return f.handler(ctx, args)
}

// NewFuncTool 用函数快速构造一个工具。
func NewFuncTool(spec Spec, handler Handler) Tool {
	return &funcTool{spec: spec, handler: handler}
}

// ErrorResult 构造一个错误结果。
func ErrorResult(msg string) Result {
	return Result{Content: msg, IsError: true}
}

// TextResult 构造一个普通文本结果。
func TextResult(content string) Result {
	return Result{Content: content}
}
