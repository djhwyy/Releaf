package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/tool"
)

func TestMCPTimeoutPhases(t *testing.T) {
	for _, phase := range []string{"queued", "writing", "reply"} {
		t.Run(phase, func(t *testing.T) {
			rd, wr := io.Pipe()
			defer rd.Close()
			defer wr.Close()
			c := &Client{stdin: wr, closed: make(chan struct{}), writeGate: make(chan struct{}, 1), pending: make(map[int64]chan pendingResult)}
			var lines chan int
			switch phase {
			case "queued":
				c.writeGate <- struct{}{}
			case "reply":
				lines = make(chan int, 1)
				go func() {
					sc := bufio.NewScanner(rd)
					n := 0
					for sc.Scan() {
						n++
					}
					lines <- n
				}()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := c.call(ctx, "tools/call", nil)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if phase == "queued" && !strings.Contains(err.Error(), "未发送") {
				t.Fatal(err)
			}
			if phase != "queued" && !strings.Contains(err.Error(), "未知") {
				t.Fatal(err)
			}
			select {
			case <-c.closed:
				if phase != "writing" {
					t.Fatal("连接不应关闭")
				}
			default:
				if phase == "writing" {
					t.Fatal("应关闭阻塞写连接")
				}
			}
			if lines != nil {
				wr.Close()
				if n := <-lines; n != 1 {
					t.Fatalf("工具请求被发送 %d 次", n)
				}
			}
		})
	}
}

// TestMCPHelperProcess 在子进程中被拉起，充当一个最小 MCP stdio server。
func TestMCPHelperProcess(t *testing.T) {
	if os.Getenv("MCP_HELPER") != "1" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = writer.Write(b)
		_ = writer.WriteByte('\n')
		_ = writer.Flush()
	}
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue // 通知
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID)}
		switch req.Method {
		case "initialize":
			resp["result"] = map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "fake", "version": "1.0"},
			}
		case "tools/list":
			resp["result"] = map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo",
						"description": "回声工具",
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"text": map[string]any{"type": "string"}},
							"required":   []string{"text"},
						},
					},
					{
						"name":        "fail",
						"description": "总是失败",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
				},
			}
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Name == "echo" {
				var m map[string]any
				_ = json.Unmarshal(p.Arguments, &m)
				text, _ := m["text"].(string)
				resp["result"] = map[string]any{
					"content": []map[string]any{{"type": "text", "text": "echo:" + text}},
				}
			} else if p.Name == "raw_args" {
				resp["result"] = map[string]any{
					"content": []map[string]any{{"type": "text", "text": string(p.Arguments)}},
				}
			} else {
				resp["result"] = map[string]any{
					"content": []map[string]any{{"type": "text", "text": "boom"}},
					"isError": true,
				}
			}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "method not found"}
		}
		write(resp)
	}
}

func TestMCPClientAndRegisterTools(t *testing.T) {
	ctx := context.Background()
	client, err := Start(ctx, ServerConfig{
		Name:    "fake",
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestMCPHelperProcess$"},
		Env:     []string{"MCP_HELPER=1"},
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	defer client.Close()

	if client.ServerInfo().Name != "fake" {
		t.Fatalf("server info = %+v", client.ServerInfo())
	}
	infos, err := client.ListTools(ctx)
	if err != nil || len(infos) != 2 {
		t.Fatalf("ListTools = %+v, err=%v", infos, err)
	}

	reg := tool.NewRegistry()
	if err := RegisterTools(ctx, reg, client, "fake", false); err != nil {
		t.Fatalf("RegisterTools error: %v", err)
	}
	foundEcho := false
	for _, s := range reg.Specs() {
		if s.Name == "mcp__fake__echo" {
			foundEcho = true
			if !strings.Contains(s.Description, "回声工具") {
				t.Fatalf("description = %q", s.Description)
			}
		}
	}
	if !foundEcho {
		t.Fatalf("mcp__fake__echo 未注册: %+v", reg.Specs())
	}

	res := reg.Execute(ctx, "mcp__fake__echo", json.RawMessage(`{"text":"hi"}`))
	if res.IsError || res.Content != "echo:hi" {
		t.Fatalf("echo result = %+v", res)
	}
	res = reg.Execute(ctx, "mcp__fake__fail", json.RawMessage(`{}`))
	if !res.IsError || res.Content != "boom" {
		t.Fatalf("fail result = %+v", res)
	}

	// deferred 注册
	reg2 := tool.NewRegistry()
	if err := RegisterTools(ctx, reg2, client, "fake", true); err != nil {
		t.Fatalf("RegisterTools deferred error: %v", err)
	}
	hasEcho := false
	for _, s := range reg2.Specs() {
		if s.Name == "mcp__fake__echo" {
			hasEcho = true
		}
	}
	if hasEcho {
		t.Fatal("deferred MCP 工具不应直接出现在 specs 中")
	}
	if len(reg2.DeferredSpecs()) != 2 {
		t.Fatalf("deferred specs = %+v", reg2.DeferredSpecs())
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	// 幂等 Close
	if err := client.Close(); err != nil {
		t.Fatalf("second Close error: %v", err)
	}
}

func TestCallToolPreservesLargeIntegerID(t *testing.T) {
	ctx := context.Background()
	client, err := Start(ctx, ServerConfig{
		Name:    "fake",
		Command: os.Args[0],
		Args:    []string{"-test.run=^TestMCPHelperProcess$"},
		Env:     []string{"MCP_HELPER=1"},
	})
	if err != nil {
		t.Fatalf("Start error: %v", err)
	}
	defer client.Close()

	const exactID = "9007199254740993"
	res, err := client.CallTool(ctx, "raw_args", json.RawMessage(`{"order_id":`+exactID+`,"nested":{"uid":`+exactID+`}}`))
	if err != nil {
		t.Fatalf("CallTool error: %v", err)
	}
	got := res.Text()
	if !strings.Contains(got, exactID) || strings.Contains(got, "9007199254740992") {
		t.Fatalf("CallTool 篡改了大整数 ID: got=%s", got)
	}
}
