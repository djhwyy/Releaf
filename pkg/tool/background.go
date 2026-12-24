package tool

import (
	"context"
	"encoding/json"
	"fmt"
)

// Prepare runs before a receipt can be returned: capture any mutable parent
// state here. Work receives the job's cancellable context, not the parent's view.
type Work func(context.Context) (Result, error)
type Prepare func(context.Context, json.RawMessage) (Work, error)
type Starter func(context.Context, string, Work) Result
type starterKey struct{}

func WithStarter(ctx context.Context, start Starter) context.Context {
	return context.WithValue(ctx, starterKey{}, start)
}

// NewBackgroundTool opts a tool into asynchronous execution. Other tools'
// arguments (including MCP fields named "background") remain untouched.
func NewBackgroundTool(spec Spec, prepare Prepare) Tool {
	return NewFuncTool(spec, func(ctx context.Context, raw json.RawMessage) (Result, error) {
		var opts struct {
			Background bool `json:"background"`
		}
		if err := json.Unmarshal(raw, &opts); err != nil {
			return Result{}, err
		}
		start, _ := ctx.Value(starterKey{}).(Starter)
		if opts.Background && start == nil {
			return Result{}, fmt.Errorf("当前调用不支持后台执行")
		}
		work, err := prepare(ctx, raw)
		if err != nil {
			return Result{}, err
		}
		if opts.Background {
			return start(ctx, spec.Name, work), nil
		}
		return work(ctx)
	})
}
