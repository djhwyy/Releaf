package subagent

import (
	"context"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/facts"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestMemoryRetrieverReturnsOnlyObservedEvidence(t *testing.T) {
	c := &fakeClient{}
	m, e := NewManager(Options{Client: c, Registry: tool.NewRegistry(), Facts: func(_ context.Context, q string) ([]facts.Hit, error) {
		if q != "对账" {
			t.Fatalf("query: %s", q)
		}
		return []facts.Hit{{Source: "test:1", Text: "对账样例是秋枫"}}, nil
	}})
	if e != nil {
		t.Fatal(e)
	}
	c.respond = func(req *llm.ChatRequest) (*llm.ChatResponse, error) {
		if len(req.Tools) != 1 || req.Tools[0].Name != "memory_lookup" {
			t.Fatal(req.Tools)
		}
		last := req.Messages[len(req.Messages)-2]
		if last.Role == llm.RoleTool {
			if strings.Contains(last.Content, "无关事实") || !strings.Contains(last.Content, "秋枫") {
				t.Fatal(last)
			}
			return textResponse(`{"refs":[1]}`), nil
		}
		if !strings.Contains(last.Content, "请沿用以前的样例") {
			t.Fatal(last)
		}
		return &llm.ChatResponse{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "lookup", Function: llm.FunctionCall{Name: "memory_lookup", Arguments: `{"kind":"fact","query":"对账"}`}}}}}, nil
	}
	es, e := m.Retrieve(context.Background(), "请沿用以前的样例", "对账", nil)
	if e != nil || len(es) != 1 || es[0].Kind != "fact" || es[0].Quote != "对账样例是秋枫" {
		t.Fatal(es, e)
	}
	c.respond = func(*llm.ChatRequest) (*llm.ChatResponse, error) { return textResponse(`{"refs":[99]}`), nil }
	if _, e = m.Retrieve(context.Background(), "任务", "", nil); e == nil {
		t.Fatal("accepted unseen evidence")
	}
}
