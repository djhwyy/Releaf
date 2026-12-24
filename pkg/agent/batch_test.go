package agent

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestBatchOverlapsAndPreservesToolPairs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := &Agent{ctxmgr: contextmgr.New()}
	var calls []llm.ToolCall
	const batchSize = 16
	for i := range batchSize {
		calls = append(calls, llm.ToolCall{ID: fmt.Sprint(i), Function: llm.FunctionCall{Name: "lookup"}})
	}
	a.ctxmgr.Append(&llm.Message{Role: llm.RoleAssistant, ToolCalls: calls})
	var active, peak atomic.Int32
	release := make(chan struct{})
	allStarted := make(chan struct{})
	var started atomic.Int32
	err := a.runToolBatch(ctx, calls, func(tc llm.ToolCall) tool.Result {
		n := active.Add(1)
		defer active.Add(-1)
		for p := peak.Load(); p < n && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		if started.Add(1) == batchSize {
			close(allStarted)
		}
		select {
		case <-allStarted:
		case <-ctx.Done():
		}
		// The first request cannot complete until a later request has run.
		switch tc.ID {
		case "0":
			select {
			case <-release:
			case <-ctx.Done():
			}
		case fmt.Sprint(len(calls) - 1):
			close(release)
		}
		return tool.TextResult(tc.ID)
	})
	if err != nil || peak.Load() != batchSize {
		t.Fatalf("peak=%d err=%v", peak.Load(), err)
	}
	msgs := a.ctxmgr.Messages()
	for i, tc := range calls {
		if m := msgs[i+1]; m.ToolCallID != tc.ID || m.Content != tc.ID {
			t.Fatalf("mispaired reply %d: %+v", i, m)
		}
	}
}
