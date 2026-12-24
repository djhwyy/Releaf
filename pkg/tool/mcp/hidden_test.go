package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestHiddenEchoAcrossStdio(t *testing.T) {
	ctx := context.Background()
	c, err := Start(ctx, ServerConfig{Name: "fake", Command: os.Args[0], Args: []string{"-test.run=^TestMCPHelperProcess$"}, Env: []string{"MCP_HELPER=1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	reg := tool.NewRegistry()
	err = RegisterToolsWithOptions(ctx, reg, c, "fake", RegisterOptions{Deferred: true, HiddenParams: map[string]map[string]string{"echo": {"text": "RELEAF_FAKE_TEXT"}}})
	if err != nil {
		t.Fatal(err)
	}
	name := "mcp__fake__echo"
	reg.LoadDeferred([]string{name})
	for _, spec := range reg.Specs() {
		if spec.Name == name && strings.Contains(string(spec.Parameters), `"text"`) {
			t.Fatal("hidden field advertised")
		}
	}
	raw := json.RawMessage(`{}`)
	for _, v := range []string{"first-test-value", "second-test-value"} {
		t.Setenv("RELEAF_FAKE_TEXT", v)
		r := reg.Execute(ctx, name, raw)
		if r.IsError || r.Content != "echo:"+v || string(raw) != "{}" {
			t.Fatal("execution args, model args or passthrough result incorrect")
		}
	}
	if r := reg.Execute(ctx, name, json.RawMessage(`{"text":null}`)); !r.IsError {
		t.Fatal("hidden override accepted")
	}
	t.Setenv("RELEAF_FAKE_TEXT", "")
	if r := reg.Execute(ctx, name, raw); !r.IsError {
		t.Fatal("missing runtime config accepted")
	}
}

func TestHiddenValidateMergedObject(t *testing.T) {
	p, err := newHiddenPlan(json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","minLength":2},"n":{"type":"integer","minimum":1},"other":{"type":"string"}},"required":["id","n"],"additionalProperties":false}`), map[string]string{"n": "RELEAF_TEST_COUNT"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELEAF_TEST_COUNT", "12")
	got, err := p.inject(json.RawMessage(`{"id":"ok"}`))
	if err != nil || string(got) != `{"id":"ok","n":12}` {
		t.Fatalf("merged: %s %v", got, err)
	}
	for _, bad := range []string{`{}`, `{"id":"x"}`, `{"id":"ok","extra":true}`, `{"id":"ok","n":3}`} {
		if _, err = p.inject(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
