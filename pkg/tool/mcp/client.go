// Package mcp 提供一个轻量的 MCP（Model Context Protocol）stdio 客户端，
// 用于把外部 MCP server 暴露的工具接入 Releaf 的工具注册表。
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/tool"
)

const protocolVersion = "2024-11-05"

const defaultRestartMinInterval = 2 * time.Second

// ServerConfig 描述如何启动一个 stdio MCP server。
type ServerConfig struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Env     []string `json:"env,omitempty"`
	Dir     string   `json:"dir,omitempty"`
}

// ServerInfo 是 initialize 握手返回的服务端信息。
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// RPCError 是 JSON-RPC 错误对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("MCP 错误 %d: %s", e.Code, e.Message)
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *RPCError       `json:"error"`
}

type pendingResult struct {
	result json.RawMessage
	err    error
}

// Client 是一个运行中的 stdio MCP server 连接。
type Client struct {
	cfg       ServerConfig
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	writeGate chan struct{}

	mu      sync.Mutex
	pending map[int64]chan pendingResult
	nextID  int64

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error

	shutdownOnce sync.Once
	shutdownErr  error

	stderr *tailBuffer
	info   ServerInfo

	lifecycleMu        sync.Mutex
	active             *Client
	userClosed         bool
	restartMu          sync.Mutex
	lastRestart        time.Time
	restartMinInterval time.Duration
	restarts           int
}

// Start 启动 MCP server 并完成 initialize 握手。
func Start(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if strings.TrimSpace(cfg.Name) == "" {
		return nil, fmt.Errorf("MCP server 名称不能为空")
	}
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("MCP server %s 缺少 command", cfg.Name)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.WaitDelay = time.Second
	if cfg.Dir != "" {
		cmd.Dir = cfg.Dir
	}
	if len(cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), cfg.Env...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 MCP server %s 的标准输入失败: %w", cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 MCP server %s 的标准输出失败: %w", cfg.Name, err)
	}
	stderr := &tailBuffer{max: 8 << 10}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 MCP server %s 失败: %w", cfg.Name, err)
	}

	c := &Client{
		cfg:       cfg,
		cmd:       cmd,
		stdin:     stdin,
		stdout:    stdout,
		pending:   make(map[int64]chan pendingResult),
		closed:    make(chan struct{}),
		writeGate: make(chan struct{}, 1),
		stderr:    stderr,
	}
	go c.readLoop()

	initCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		initCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	if err := c.initialize(initCtx); err != nil {
		tail := summarizeStderr(c.StderrTail())
		_ = c.Close()
		if tail != "" {
			return nil, fmt.Errorf("MCP server %s 初始化失败: %w（stderr: %s）", cfg.Name, err, tail)
		}
		return nil, fmt.Errorf("MCP server %s 初始化失败: %w", cfg.Name, err)
	}
	return c, nil
}

func summarizeStderr(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	var hits []string
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "at ") {
			continue
		}
		low := strings.ToLower(t)
		if strings.Contains(low, "error") || strings.Contains(low, "401") || strings.Contains(low, "unauthorized") ||
			strings.Contains(low, "fatal") || strings.Contains(low, "failed") || strings.Contains(low, "missing") {
			hits = append(hits, t)
		}
	}
	if len(hits) > 4 {
		hits = hits[len(hits)-4:]
	}
	if len(hits) > 0 {
		return shorten(strings.Join(hits, " | "), 800)
	}
	return shorten(s, 800)
}

func shorten(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return "..." + string(r[len(r)-maxRunes:])
}

// ServerInfo 返回握手得到的服务端信息。
func (c *Client) ServerInfo() ServerInfo { return c.current().info }

func (c *Client) StderrTail() string { return c.current().stderr.String() }

func (c *Client) current() *Client {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.active != nil {
		return c.active
	}
	return c
}

func (c *Client) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *Client) restartInterval() time.Duration {
	if c.restartMinInterval < 0 {
		return 0
	}
	if c.restartMinInterval > 0 {
		return c.restartMinInterval
	}
	return defaultRestartMinInterval
}

// ensureAlive 仅在调用发起前检测到连接已意外断开时按需懒重启子进程，
// 带限频防止崩溃风暴；绝不盲目重试已发出的在途调用，且不重启已显式 Close 的客户端。
func (c *Client) ensureAlive(ctx context.Context) (*Client, error) {
	cur := c.current()
	if !cur.isClosed() {
		return cur, nil
	}
	c.restartMu.Lock()
	defer c.restartMu.Unlock()
	cur = c.current()
	if !cur.isClosed() {
		return cur, nil
	}
	c.lifecycleMu.Lock()
	closedByUser := c.userClosed
	c.lifecycleMu.Unlock()
	if closedByUser || strings.TrimSpace(c.cfg.Command) == "" {
		return nil, cur.closedError()
	}
	minInterval := c.restartInterval()
	if minInterval > 0 && !c.lastRestart.IsZero() && time.Since(c.lastRestart) < minInterval {
		return nil, fmt.Errorf("MCP server %s 已断开，距上次重启不足 %s，暂不频繁重启: %w", c.cfg.Name, minInterval, cur.closedError())
	}
	c.lastRestart = time.Now()
	fresh, err := Start(ctx, c.cfg)
	if err != nil {
		return nil, fmt.Errorf("MCP server %s 断开后懒重启失败: %w", c.cfg.Name, err)
	}
	c.lifecycleMu.Lock()
	if c.userClosed {
		c.lifecycleMu.Unlock()
		_ = fresh.Close()
		return nil, cur.closedError()
	}
	c.active = fresh
	c.restarts++
	c.lifecycleMu.Unlock()
	_ = cur.closeSelf()
	return fresh, nil
}

func (c *Client) initialize(ctx context.Context) error {
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "releaf",
			"version": "0.1.0",
		},
	}
	result, err := c.call(ctx, "initialize", params)
	if err != nil {
		return err
	}
	var initRes struct {
		ProtocolVersion string     `json:"protocolVersion"`
		ServerInfo      ServerInfo `json:"serverInfo"`
	}
	if err := json.Unmarshal(result, &initRes); err != nil {
		return fmt.Errorf("解析 initialize 响应失败: %w", err)
	}
	c.info = initRes.ServerInfo
	return c.notify(ctx, "notifications/initialized", nil)
}

// ToolInfo 是 MCP tools/list 返回的单个工具定义。
type ToolInfo struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// ListTools 获取 MCP server 暴露的全部工具（自动处理分页）。
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	target, err := c.ensureAlive(ctx)
	if err != nil {
		return nil, err
	}
	all := make([]ToolInfo, 0)
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		result, err := target.call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var res struct {
			Tools      []ToolInfo `json:"tools"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(result, &res); err != nil {
			return nil, fmt.Errorf("解析 tools/list 响应失败: %w", err)
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" || res.NextCursor == cursor {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

// ContentItem 是 MCP tools/call 返回的内容项。
type ContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
	Resource *struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
	} `json:"resource,omitempty"`
}

// CallToolResult 是 MCP tools/call 的返回值。
type CallToolResult struct {
	Content           []ContentItem   `json:"content"`
	IsError           bool            `json:"isError,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
}

// Text 把 MCP 返回的内容项合并成纯文本，方便回传给模型。
func (r *CallToolResult) Text() string {
	res := r.ToToolResult()
	return res.Content
}

// ToToolResult 将 MCP 返回的文本与图片块一并转换为 Releaf 的 tool.Result。
func (r *CallToolResult) ToToolResult() tool.Result {
	parts := make([]string, 0, len(r.Content))
	var images []llm.ImagePart
	const maxMCPImages = 8
	for _, item := range r.Content {
		switch item.Type {
		case "text":
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		case "image":
			if len(images) >= maxMCPImages {
				parts = append(parts, fmt.Sprintf("[超出单次图片数量上限(%d)，后续图片已省略]", maxMCPImages))
				continue
			}
			raw, err := decodeBase64Flexible(item.Data)
			if err != nil {
				parts = append(parts, fmt.Sprintf("[MCP 图片解码失败：%v]", err))
				continue
			}
			label := strings.TrimSpace(item.Name)
			if label == "" {
				label = fmt.Sprintf("mcp_image_%d", len(images)+1)
			}
			part, sizeBytes, err := llm.PrepareImage(raw, label, item.MimeType, "auto", llm.DefaultImageMaxEdge)
			if err != nil {
				parts = append(parts, fmt.Sprintf("[MCP 图片不可用（%s）：%v]", label, err))
				continue
			}
			images = append(images, part)
			dim := ""
			if part.Width > 0 && part.Height > 0 {
				dim = fmt.Sprintf("%dx%d, ", part.Width, part.Height)
			}
			parts = append(parts, fmt.Sprintf("[已附带图片：%s（%s%s, %d 字节）]", label, dim, part.MimeType, sizeBytes))
		case "resource":
			if item.Resource != nil {
				if item.Resource.Text != "" {
					parts = append(parts, item.Resource.Text)
				} else if item.Resource.URI != "" {
					parts = append(parts, fmt.Sprintf("[resource] %s", item.Resource.URI))
				}
				continue
			}
			if item.Text != "" {
				parts = append(parts, item.Text)
			} else if item.URI != "" {
				parts = append(parts, fmt.Sprintf("[resource] %s", item.URI))
			}
		default:
			label := item.Type
			if label == "" {
				label = "unknown"
			}
			desc := label
			if item.MimeType != "" {
				desc += " " + item.MimeType
			}
			if item.URI != "" {
				desc += " " + item.URI
			}
			if item.Name != "" {
				desc += " " + item.Name
			}
			parts = append(parts, fmt.Sprintf("[%s 内容已省略]", desc))
		}
	}
	content := strings.Join(parts, "\n")
	if content == "" && len(r.StructuredContent) > 0 {
		content = string(r.StructuredContent)
	}
	return tool.Result{
		Content: content,
		Images:  images,
		IsError: r.IsError,
	}
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "data:") {
		if _, after, ok := strings.Cut(s, ","); ok {
			s = after
		}
	}
	s = strings.Join(strings.Fields(s), "")
	if s == "" {
		return nil, fmt.Errorf("图片数据为空")
	}
	if data, err := base64.StdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// CallTool 调用 MCP server 上的指定工具。
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (*CallToolResult, error) {
	trimmed := bytes.TrimSpace(arguments)
	if len(trimmed) == 0 {
		trimmed = json.RawMessage(`{}`)
	} else {
		// 校验合法 JSON 且不经 any/float64 重编码，避免 64 位大整数 ID 精度丢失。
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil || !json.Valid(trimmed) {
			return nil, fmt.Errorf("MCP 工具参数必须是合法 JSON: %w", err)
		}
	}
	target, err := c.ensureAlive(ctx)
	if err != nil {
		return nil, err
	}
	result, err := target.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": json.RawMessage(trimmed),
	})
	if err != nil {
		return nil, err
	}
	var res CallToolResult
	if err := json.Unmarshal(result, &res); err != nil {
		return nil, fmt.Errorf("解析 tools/call 响应失败: %w", err)
	}
	return &res, nil
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan pendingResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	msg := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := c.writeLine(ctx, data); err != nil {
		return nil, err
	}

	// 优先读取已经到达的响应，避免与关闭事件同时就绪时随机选中。
	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.result, nil
	default:
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.result, nil
	case <-c.closed:
		return nil, c.closedError()
	case <-ctx.Done():
		return nil, fmt.Errorf("MCP %s 已发送，等待回包中止，远端执行结果未知: %w", method, ctx.Err())
	}
}

func (c *Client) notify(ctx context.Context, method string, params any) error {
	msg := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if params != nil {
		msg["params"] = params
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.writeLine(ctx, data)
}

func (c *Client) writeLine(ctx context.Context, data []byte) error {
	select {
	case c.writeGate <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("MCP 请求未发送: %w", ctx.Err())
	case <-c.closed:
		return c.closedError()
	}
	defer func() { <-c.writeGate }()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("MCP 请求未发送: %w", err)
	}
	select {
	case <-c.closed:
		return c.closedError()
	default:
	}
	data = append(data, '\n')
	// A partial JSON line cannot be resumed safely. Invalidate the transport
	// before releasing the gate if cancellation intersects an active write.
	abort := func(err error) error {
		err = fmt.Errorf("写入 MCP server %s 中止，连接关闭，远端执行结果未知: %w", c.cfg.Name, err)
		c.markClosed(err)
		_ = c.stdin.Close()
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		return err
	}
	written := make(chan error, 1)
	go func() { _, err := c.stdin.Write(data); written <- err }()
	select {
	case err := <-written:
		if err != nil {
			return abort(err)
		}
		return nil
	case <-ctx.Done():
		return abort(ctx.Err())
	case <-c.closed:
		_ = c.stdin.Close()
		return c.closedError()
	}
}

func (c *Client) readLoop() {
	reader := bufio.NewReader(c.stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				c.handleLine(trimmed)
			}
		}
		if err != nil {
			if err == io.EOF {
				c.markClosed(fmt.Errorf("MCP server %s 已关闭连接", c.cfg.Name))
			} else {
				c.markClosed(fmt.Errorf("读取 MCP server %s 输出失败: %w", c.cfg.Name, err))
			}
			return
		}
	}
}

func (c *Client) handleLine(line []byte) {
	var msg rpcResponse
	if err := json.Unmarshal(line, &msg); err != nil {
		// 部分 server 可能把日志写到 stdout，忽略非 JSON 行。
		return
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	if msg.Method != "" {
		// 服务端主动发起的请求：回复 method not found；通知直接忽略。
		if hasID {
			resp := struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Error   map[string]any  `json:"error"`
			}{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   map[string]any{"code": -32601, "message": "method not found"},
			}
			if data, err := json.Marshal(resp); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = c.writeLine(ctx, data)
				cancel()
			}
		}
		return
	}
	if !hasID {
		return
	}
	var id int64
	if err := json.Unmarshal(msg.ID, &id); err != nil {
		var sid string
		if err2 := json.Unmarshal(msg.ID, &sid); err2 != nil {
			return
		}
		parsed, err2 := strconv.ParseInt(sid, 10, 64)
		if err2 != nil {
			return
		}
		id = parsed
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	var resErr error
	if msg.Error != nil {
		resErr = msg.Error
	}
	ch <- pendingResult{result: msg.Result, err: resErr}
}

func (c *Client) markClosed(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closeErr = err
		for id, ch := range c.pending {
			delete(c.pending, id)
			ch <- pendingResult{err: err}
		}
		c.mu.Unlock()
		close(c.closed)
	})
}

func (c *Client) closedError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr != nil {
		return c.closeErr
	}
	return fmt.Errorf("MCP server %s 连接已关闭", c.cfg.Name)
}

// Close 关闭 stdin 并等待子进程退出，超时后强制终止。
func (c *Client) Close() error {
	c.lifecycleMu.Lock()
	c.userClosed = true
	active := c.active
	c.lifecycleMu.Unlock()
	var activeErr error
	if active != nil {
		activeErr = active.closeSelf()
	}
	selfErr := c.closeSelf()
	if selfErr != nil {
		return selfErr
	}
	if activeErr != nil {
		return activeErr
	}
	return nil
}

func (c *Client) closeSelf() error {
	c.shutdownOnce.Do(func() {
		c.shutdownErr = c.shutdown()
	})
	return c.shutdownErr
}

func (c *Client) shutdown() error {
	if c.cmd == nil || c.cmd.Process == nil {
		return nil
	}
	_ = c.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case <-done:
		c.markClosed(nil)
		return nil
	case <-time.After(2 * time.Second):
		_ = c.cmd.Process.Kill()
		<-done
		c.markClosed(fmt.Errorf("MCP server %s 未在超时时间内退出，已强制终止", c.cfg.Name))
		return nil
	}
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
