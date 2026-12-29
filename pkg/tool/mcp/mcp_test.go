package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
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

func TestMCPImageContentBlockToToolResult(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	img.SetRGBA(10, 10, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	res := (&CallToolResult{
		Content: []ContentItem{
			{Type: "text", Text: "飞书文档配图"},
			{Type: "image", Name: "fig1.png", MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(buf.Bytes())},
		},
	}).ToToolResult()
	if res.IsError || len(res.Images) != 1 {
		t.Fatalf("unexpected tool result: %+v", res)
	}
	if res.Images[0].Width != 120 || res.Images[0].Height != 80 || !strings.HasPrefix(res.Images[0].DataURL, "data:image/png;base64,") {
		t.Fatalf("unexpected image part: %+v", res.Images[0])
	}
	if !strings.Contains(res.Content, "飞书文档配图") || !strings.Contains(res.Content, "fig1.png") {
		t.Fatalf("unexpected content: %s", res.Content)
	}
}

func TestMCPLazyRestartAfterProcessCrashAndRateLimit(t *testing.T) {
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
	client.restartMinInterval = 500 * time.Millisecond

	res, err := client.CallTool(ctx, "echo", json.RawMessage(`{"text":"before"}`))
	if err != nil || res.Text() != "echo:before" {
		t.Fatalf("before crash: res=%+v err=%v", res, err)
	}

	// 模拟 MCP 子进程意外崩溃退出。
	if err := client.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill child: %v", err)
	}
	select {
	case <-client.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("等待子进程断开超时")
	}

	// 下一次调用应自动懒重启并成功返回。
	res, err = client.CallTool(ctx, "echo", json.RawMessage(`{"text":"after"}`))
	if err != nil || res.Text() != "echo:after" {
		t.Fatalf("after lazy restart: res=%+v err=%v", res, err)
	}
	if client.restarts != 1 {
		t.Fatalf("expected restarts=1, got %d", client.restarts)
	}

	// 在限频窗口内再次崩溃，应拒绝高频重启以防崩溃风暴。
	cur := client.current()
	if err := cur.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill restarted child: %v", err)
	}
	select {
	case <-cur.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("等待第二次子进程断开超时")
	}
	if _, err := client.CallTool(ctx, "echo", json.RawMessage(`{"text":"storm"}`)); err == nil || !strings.Contains(err.Error(), "暂不频繁重启") {
		t.Fatalf("限频期内应阻止频繁重启: err=%v", err)
	}

	// 显式 Close 后不再重启。
	if err := client.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}
	time.Sleep(550 * time.Millisecond)
	if _, err := client.CallTool(ctx, "echo", json.RawMessage(`{"text":"closed"}`)); err == nil {
		t.Fatal("显式 Close 后不应再懒重启")
	}
}
