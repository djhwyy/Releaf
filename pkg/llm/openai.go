package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// WireAPI 取值。
const (
	WireAPIChatCompletions = "chat_completions"
	WireAPIResponses       = "responses"
)

// OpenAIConfig 是 OpenAI 兼容接口的配置。
// WireAPI 为空或 "chat_completions" 时使用 Chat Completions；
// 设为 "responses" 时使用 Responses API。
type OpenAIConfig struct {
	BaseURL            string
	APIKey             string
	Model              string
	WireAPI            string
	HTTPClient         *http.Client
	MaxRetries         int
	RetryBackoff       time.Duration
	RequestTimeout     time.Duration
	ExtraHeaders       map[string]string
	DefaultTemperature *float64
	DefaultMaxTokens   int
	ReasoningEffort    string
}

// OpenAIClient 实现 OpenAI 兼容协议的模型调用，支持流式/非流式与失败重试。
type OpenAIClient struct {
	cfg                OpenAIConfig
	httpClient         *http.Client
	endpoint           string
	disableStreamUsage atomic.Bool
}

// NewOpenAIClient 创建客户端；BaseURL 既可传 "https://host/v1"，也可直接传完整的 ".../chat/completions"。
func NewOpenAIClient(cfg OpenAIConfig) *OpenAIClient {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = "gpt-4o-mini"
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 3
	} else if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = time.Second
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 5 * time.Minute
	}
	wire := strings.ToLower(strings.TrimSpace(cfg.WireAPI))
	if wire == "chat" || wire == "chat_completion" || wire == "chatcomp" {
		wire = WireAPIChatCompletions
	}
	if wire != WireAPIResponses {
		wire = WireAPIChatCompletions
	}
	cfg.WireAPI = wire
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	endpoint := base
	if wire == WireAPIResponses {
		if !strings.HasSuffix(base, "/responses") {
			endpoint = base + "/responses"
		}
	} else if !strings.HasSuffix(base, "/chat/completions") {
		endpoint = base + "/chat/completions"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &OpenAIClient{cfg: cfg, httpClient: hc, endpoint: endpoint}
}

func (c *OpenAIClient) Model() string { return c.cfg.Model }

// Chat 发起非流式模型调用。
func (c *OpenAIClient) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	return c.withRetries(ctx, func(attempt context.Context) (*ChatResponse, error) { return c.chatOnce(attempt, req) })
}

func (c *OpenAIClient) chatOnce(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	if c.cfg.WireAPI == WireAPIResponses {
		return c.chatResponses(ctx, req)
	}
	payload, err := c.buildPayload(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := c.doPost(ctx, payload, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取模型响应失败: %w", err)
	}
	return parseChatResponse(body)
}

// StreamChat 发起流式模型调用，并在收到增量时回调 onDelta；最终返回组装完成的完整响应。
func (c *OpenAIClient) StreamChat(ctx context.Context, req *ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error) {
	return c.withRetries(ctx, func(attempt context.Context) (*ChatResponse, error) { return c.streamOnce(attempt, req, onDelta) })
}

func (c *OpenAIClient) streamOnce(ctx context.Context, req *ChatRequest, onDelta func(StreamDelta)) (*ChatResponse, error) {
	if c.cfg.WireAPI == WireAPIResponses {
		return c.streamChatResponses(ctx, req, onDelta)
	}
	sentStreamUsage := !c.disableStreamUsage.Load()
	payload, err := c.buildPayload(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := c.doPost(ctx, payload, true)
	if err != nil && sentStreamUsage && isStreamOptionsRejected(err) {
		c.disableStreamUsage.Store(true)
		payload, err = c.buildPayload(req, true)
		if err != nil {
			return nil, err
		}
		resp, err = c.doPost(ctx, payload, true)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		// 兼容不支持流式、直接返回完整 JSON 的网关。
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("读取模型响应失败: %w", err)
		}
		parsed, err := parseChatResponse(body)
		if err != nil {
			return nil, err
		}
		if onDelta != nil {
			if parsed.Message.ReasoningContent != "" {
				onDelta(StreamDelta{ReasoningContent: parsed.Message.ReasoningContent})
			}
			if parsed.Message.Content != "" {
				onDelta(StreamDelta{Content: parsed.Message.Content})
			}
		}
		return parsed, nil
	}

	acc := newStreamAccumulator()
	var usage Usage
	finishReason := ""
	done := false
	reader := bufio.NewReader(resp.Body)

	for !done {
		line, readErr := reader.ReadString('\n')
		if line != "" {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(trimmed[len("data:"):])
				if data == "[DONE]" {
					done = true
				} else if data != "" {
					chunkDone, err := c.handleStreamData(data, acc, &usage, &finishReason, onDelta)
					if err != nil {
						return nil, err
					}
					if chunkDone {
						done = true
					}
				}
			} else if strings.HasPrefix(strings.TrimSpace(trimmed), "{") {
				// 少数实现会在 SSE 中直接输出 JSON 行。
				chunkDone, err := c.handleStreamData(strings.TrimSpace(trimmed), acc, &usage, &finishReason, onDelta)
				if err != nil {
					return nil, err
				}
				if chunkDone {
					done = true
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("读取流式响应失败: %w", readErr)
		}
	}

	if !done && finishReason == "" {
		return nil, fmt.Errorf("模型流未收到结束标记: %w", io.ErrUnexpectedEOF)
	}
	return acc.response(finishReason, usage), nil
}

func (c *OpenAIClient) handleStreamData(data string, acc *streamAccumulator, usage *Usage, finishReason *string, onDelta func(StreamDelta)) (bool, error) {
	var chunk apiStreamChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false, fmt.Errorf("解析流式响应失败: %w (data=%s)", err, truncateString(data, 200))
	}
	if chunk.Error != nil {
		return false, &APIError{Message: chunk.Error.Message, Type: chunk.Error.Type, Code: formatAny(chunk.Error.Code), Body: data}
	}
	if chunk.Usage != nil {
		*usage = chunk.Usage.toUsage()
	}
	if len(chunk.Choices) == 0 {
		return false, nil
	}
	ch := chunk.Choices[0]
	delta := StreamDelta{
		Content:          ch.Delta.Content,
		ReasoningContent: ch.Delta.ReasoningContent,
	}
	if delta.ReasoningContent == "" {
		delta.ReasoningContent = ch.Delta.Reasoning
	}
	if delta.Content != "" || delta.ReasoningContent != "" {
		acc.addContent(delta.Content)
		acc.addReasoning(delta.ReasoningContent)
		if onDelta != nil {
			onDelta(delta)
		}
	}
	for _, tc := range ch.Delta.ToolCalls {
		acc.addToolCall(tc)
	}
	if ch.FinishReason != nil && *ch.FinishReason != "" {
		*finishReason = *ch.FinishReason
	}
	return false, nil
}

func (c *OpenAIClient) buildPayload(req *ChatRequest, stream bool) ([]byte, error) {
	if req == nil {
		return nil, errors.New("ChatRequest 不能为空")
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("ChatRequest.Messages 不能为空")
	}
	wireMsgs := make([]wireMessage, 0, len(req.Messages))
	var pendingToolImages []ImagePart
	flushToolImages := func() {
		if len(pendingToolImages) == 0 {
			return
		}
		parts := make([]any, 0, 1+len(pendingToolImages))
		parts = append(parts, map[string]any{"type": "text", "text": "[工具返回的图片内容，请结合上方工具回执查看]"})
		for _, img := range pendingToolImages {
			if img.DataURL == "" {
				continue
			}
			imgObj := map[string]any{"url": img.DataURL}
			if img.Detail != "" {
				imgObj["detail"] = img.Detail
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": imgObj})
		}
		if len(parts) > 1 {
			wireMsgs = append(wireMsgs, wireMessage{Role: string(RoleUser), Content: parts})
		}
		pendingToolImages = nil
	}
	for _, m := range req.Messages {
		if m.Role != RoleTool {
			flushToolImages()
		}
		// ReasoningContent 仅用于 Releaf 内部展示与归档，不回传给模型接口。
		wm := wireMessage{
			Role:       string(m.Role),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if m.Role == RoleUser && len(m.Images) > 0 {
			parts := make([]any, 0, 1+len(m.Images))
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			for _, img := range m.Images {
				if img.DataURL == "" {
					continue
				}
				imgObj := map[string]any{"url": img.DataURL}
				if img.Detail != "" {
					imgObj["detail"] = img.Detail
				}
				parts = append(parts, map[string]any{"type": "image_url", "image_url": imgObj})
			}
			if len(parts) > 0 {
				wm.Content = parts
			}
		} else if m.Role == RoleTool && len(m.Images) > 0 {
			// Chat Completions 的 tool 消息只支持纯文本；攒到整批 tool 回执后附带一条伴随 user 图片消息。
			pendingToolImages = append(pendingToolImages, m.Images...)
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				typ := tc.Type
				if typ == "" {
					typ = "function"
				}
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID:   tc.ID,
					Type: typ,
					Function: wireFunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
		}
		wireMsgs = append(wireMsgs, wm)
	}
	flushToolImages()

	payload := wireRequest{
		Model:           c.cfg.Model,
		Messages:        wireMsgs,
		ToolChoice:      req.ToolChoice,
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		Stream:          stream,
		ReasoningEffort: c.cfg.ReasoningEffort,
	}
	if stream && !c.disableStreamUsage.Load() {
		payload.StreamOptions = &wireStreamOptions{IncludeUsage: true}
	}
	if payload.Temperature == nil {
		payload.Temperature = c.cfg.DefaultTemperature
	}
	if payload.MaxTokens == 0 {
		payload.MaxTokens = c.cfg.DefaultMaxTokens
	}
	if len(req.Tools) > 0 {
		payload.Tools = make([]wireTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if len(bytes.TrimSpace(params)) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			payload.Tools = append(payload.Tools, wireTool{
				Type: "function",
				Function: wireToolFunction{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
	}
	return json.Marshal(payload)
}

func (c *OpenAIClient) doPost(ctx context.Context, payload []byte, stream bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	for k, v := range c.cfg.ExtraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求模型接口失败: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	apiErr := readAPIError(resp)
	_ = resp.Body.Close()
	return nil, apiErr
}

// The attempt context remains live through response decoding, not just receipt of headers.
func (c *OpenAIClient) withRetries(ctx context.Context, once func(context.Context) (*ChatResponse, error)) (*ChatResponse, error) {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, c.cfg.RequestTimeout)
		out, err := once(attemptCtx)
		expired := attemptCtx.Err() == context.DeadlineExceeded
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var apiErr *APIError
		var netErr net.Error
		httpError := errors.As(err, &apiErr)
		if expired && !httpError {
			err = fmt.Errorf("模型请求第 %d 次尝试超时（%s）: %w", attempt+1, c.cfg.RequestTimeout, context.DeadlineExceeded)
		}
		if err == nil {
			return out, nil
		}
		retry := expired || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
		if httpError {
			retry = retryableStatus(apiErr.StatusCode)
		}
		if !retry || attempt == c.cfg.MaxRetries {
			return nil, err
		}
		wait := c.backoff(attempt)
		if httpError && apiErr.RetryAfter > 0 {
			wait = apiErr.RetryAfter
			if wait > 30*time.Second {
				wait = 30 * time.Second
			}
		}
		if sleepErr := sleepCtx(ctx, wait); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (c *OpenAIClient) backoff(attempt int) time.Duration {
	d := c.cfg.RetryBackoff << attempt
	if d > 15*time.Second {
		d = 15 * time.Second
	}
	return d
}

func retryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func readAPIError(resp *http.Response) *APIError {
	e := &APIError{StatusCode: resp.StatusCode}
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e.Body = strings.TrimSpace(string(body))
	var parsed struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		switch {
		case parsed.Error != nil:
			e.Message = parsed.Error.Message
			e.Type = parsed.Error.Type
			e.Code = formatAny(parsed.Error.Code)
		case parsed.Message != "":
			e.Message = parsed.Message
		case parsed.Detail != "":
			e.Message = parsed.Detail
		}
	}
	if e.Message == "" {
		e.Message = e.Body
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	e.Message = truncateString(e.Message, 2000)
	return e
}

func parseChatResponse(body []byte) (*ChatResponse, error) {
	var parsed apiChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("解析模型响应失败: %w; body=%s", err, truncateString(string(body), 500))
	}
	if parsed.Error != nil {
		return nil, &APIError{Message: parsed.Error.Message, Type: parsed.Error.Type, Code: formatAny(parsed.Error.Code), Body: truncateString(string(body), 2000)}
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("模型响应中没有 choices; body=%s", truncateString(string(body), 500))
	}
	ch := parsed.Choices[0]
	msg := Message{
		Role:             RoleAssistant,
		Content:          ch.Message.Content.Text,
		ReasoningContent: ch.Message.ReasoningContent,
	}
	if msg.ReasoningContent == "" {
		msg.ReasoningContent = ch.Message.Reasoning
	}
	if len(ch.Message.ToolCalls) > 0 {
		msg.ToolCalls = make([]ToolCall, 0, len(ch.Message.ToolCalls))
		for _, tc := range ch.Message.ToolCalls {
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   tc.ID,
				Type: typ,
				Function: FunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
	}
	msg.Normalize()
	return &ChatResponse{
		Message:      msg,
		FinishReason: ch.FinishReason,
		Usage:        parsed.Usage.toUsage(),
	}, nil
}

func formatAny(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", t)
	}
}

func truncateString(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

// ---------- 请求侧 wire 结构 ----------

func isStreamOptionsRejected(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || (apiErr.StatusCode != http.StatusBadRequest && apiErr.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	text := strings.ToLower(apiErr.Message + " " + apiErr.Body)
	return strings.Contains(text, "stream_options") || strings.Contains(text, "include_usage")
}

type wireRequest struct {
	Model           string             `json:"model"`
	Messages        []wireMessage      `json:"messages"`
	Tools           []wireTool         `json:"tools,omitempty"`
	ToolChoice      any                `json:"tool_choice,omitempty"`
	Temperature     *float64           `json:"temperature,omitempty"`
	MaxTokens       int                `json:"max_tokens,omitempty"`
	Stream          bool               `json:"stream,omitempty"`
	StreamOptions   *wireStreamOptions `json:"stream_options,omitempty"`
	ReasoningEffort string             `json:"reasoning_effort,omitempty"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireFunctionCall `json:"function"`
}

type wireFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ---------- 响应侧 wire 结构 ----------

type apiErrorBody struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type apiUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	// 兼容 DeepSeek 及部分兼容网关的顶层缓存字段。
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	CachedTokens         int `json:"cached_tokens"`
}

func (u apiUsage) toUsage() Usage {
	cached := u.CachedTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cached = u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHitTokens > 0 {
		cached = u.PromptCacheHitTokens
	}
	return Usage{
		PromptTokens:     u.PromptTokens,
		CachedTokens:     cached,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
}

type apiChatResponse struct {
	Choices []struct {
		Message      apiMessage `json:"message"`
		FinishReason string     `json:"finish_reason"`
	} `json:"choices"`
	Usage apiUsage      `json:"usage"`
	Error *apiErrorBody `json:"error"`
}

type apiMessage struct {
	Role             string        `json:"role"`
	Content          wireContent   `json:"content"`
	ReasoningContent string        `json:"reasoning_content"`
	Reasoning        string        `json:"reasoning"`
	ToolCalls        []apiToolCall `json:"tool_calls"`
}

type apiToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// wireContent 兼容 content 为字符串、null 或数组分段（多模态文本）三种形态。
type wireContent struct {
	Text string
}

func (w *wireContent) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		w.Text = ""
		return nil
	}
	if data[0] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		w.Text = str
		return nil
	}
	if data[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(data, &parts); err != nil {
			return err
		}
		var texts []string
		for _, p := range parts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		w.Text = strings.Join(texts, "\n")
		return nil
	}
	w.Text = s
	return nil
}

type apiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Role             string              `json:"role"`
			Content          string              `json:"content"`
			ReasoningContent string              `json:"reasoning_content"`
			Reasoning        string              `json:"reasoning"`
			ToolCalls        []apiStreamToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *apiUsage     `json:"usage"`
	Error *apiErrorBody `json:"error"`
}

type apiStreamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolAccumulator struct {
	id   string
	typ  string
	name string
	args strings.Builder
}

type streamAccumulator struct {
	content   strings.Builder
	reasoning strings.Builder
	tools     map[int]*toolAccumulator
	order     []int
}

func newStreamAccumulator() *streamAccumulator {
	return &streamAccumulator{tools: make(map[int]*toolAccumulator)}
}

func (a *streamAccumulator) addContent(s string) {
	if s != "" {
		a.content.WriteString(s)
	}
}

func (a *streamAccumulator) addReasoning(s string) {
	if s != "" {
		a.reasoning.WriteString(s)
	}
}

func (a *streamAccumulator) addToolCall(tc apiStreamToolCall) {
	acc, ok := a.tools[tc.Index]
	if !ok {
		acc = &toolAccumulator{}
		a.tools[tc.Index] = acc
		a.order = append(a.order, tc.Index)
	}
	if tc.ID != "" {
		acc.id = tc.ID
	}
	if tc.Type != "" {
		acc.typ = tc.Type
	}
	if tc.Function.Name != "" {
		acc.name += tc.Function.Name
	}
	if tc.Function.Arguments != "" {
		acc.args.WriteString(tc.Function.Arguments)
	}
}

func (a *streamAccumulator) response(finishReason string, usage Usage) *ChatResponse {
	sort.Ints(a.order)
	calls := make([]ToolCall, 0, len(a.order))
	for _, idx := range a.order {
		acc := a.tools[idx]
		typ := acc.typ
		if typ == "" {
			typ = "function"
		}
		calls = append(calls, ToolCall{
			ID:   acc.id,
			Type: typ,
			Function: FunctionCall{
				Name:      acc.name,
				Arguments: acc.args.String(),
			},
		})
	}
	msg := Message{
		Role:             RoleAssistant,
		Content:          a.content.String(),
		ReasoningContent: a.reasoning.String(),
		ToolCalls:        calls,
	}
	msg.Normalize()
	return &ChatResponse{Message: msg, FinishReason: finishReason, Usage: usage}
}
