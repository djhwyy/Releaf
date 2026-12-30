package agent

import (
	"context"
	"sync"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/preference"
	"github.com/djhwyy/Releaf/pkg/tool"
)

const batchGuidance = `同一轮发出的工具调用默认并行，harness 不设固定并发数；整批返回后才进入下一轮。为压缩总耗时，尽量减少不必要的模型往返：相互独立的读文件、搜索、只读命令与小改动优先合并到同一轮并行发出，避免逐个串行单发；大段写文件则按单轮输出容量适度合批，避免单轮超长被截断。回执按请求顺序展示，不代表执行顺序。模型负责判断依赖：独立调用放同一轮；B 依赖 A 的输出、成功或副作用，就先发 A，看到回执后下一轮再发 B。例如先加载工具再使用、先改文件再测试、同一 Node REPL 中先定义再引用，都要分轮。不要让多个工具或子 Agent 同时修改同一资源。context_edit（包括预览和恢复）必须是该轮唯一的工具调用，不能一次调用两次，否则整批拒绝。计划与验收清单更新可与工作工具同轮发出，由运行时单独串行执行。`

const editBatchRejection = "上一轮生成已被拒绝，未执行任何工具。context_edit 必须是该轮唯一的工具调用。请重新生成：单独调用一次 context_edit，或本轮只做其他工作。"

func mixesContextEdit(calls []llm.ToolCall) bool {
	if len(calls) > 1 {
		for _, c := range calls {
			if c.Function.Name == "context_edit" {
				return true
			}
		}
	}
	return false
}

func exclusiveCall(c llm.ToolCall) bool {
	return c.Function.Name == "context_edit" || c.Function.Name == checklistTool || c.Function.Name == planTool || preference.Handles(c.Function.Name)
}

// Execute independent groups concurrently, committing replies only after all
// readers of the current working view have returned.
func (a *Agent) runToolBatch(ctx context.Context, calls []llm.ToolCall, execute func(llm.ToolCall) tool.Result) error {
	for len(calls) > 0 {
		n := 1
		if !exclusiveCall(calls[0]) {
			for n < len(calls) && !exclusiveCall(calls[n]) {
				n++
			}
		}
		group := calls[:n]
		results := make([]tool.Result, n)
		var workers sync.WaitGroup
		workers.Add(n)
		for i, tc := range group {
			go func() {
				defer workers.Done()
				if err := ctx.Err(); err != nil {
					results[i] = tool.ErrorResult("调用未启动：" + err.Error())
					return
				}
				results[i] = execute(tc)
			}()
		}
		workers.Wait()
		for i, tc := range group {
			if err := a.ctxmgr.AppendToolResultWithImages(tc.ID, tc.Function.Name, results[i].Content, results[i].Images); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		calls = calls[n:]
	}
	return nil
}
