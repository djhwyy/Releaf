// Package facts supplies scoped, read-only sources of cross-session evidence.
package facts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/djhwyy/Releaf/pkg/tool/mcp"
)

type Hit struct{ Source, Text string }
type Search func(context.Context, string) ([]Hit, error)

type caller interface {
	CallTool(context.Context, string, json.RawMessage) (*mcp.CallToolResult, error)
}

func Official(c caller, server, user string, timeout time.Duration) Search {
	if user == "" {
		user = "current_user"
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	args, _ := json.Marshal(map[string]any{"names": []string{user}})
	return func(parent context.Context, query string) ([]Hit, error) {
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		res, e := c.CallTool(ctx, "open_nodes", args)
		if e != nil {
			return nil, e
		}
		if res == nil || res.IsError {
			return nil, fmt.Errorf("官方记忆服务读取失败")
		}
		var graph struct {
			Entities *[]struct {
				Name         string
				Observations []string
			}
		}
		if e = json.Unmarshal([]byte(res.Text()), &graph); e != nil || graph.Entities == nil {
			return nil, fmt.Errorf("官方记忆服务返回了无法解析的实体列表")
		}
		var hits []Hit
		for _, node := range *graph.Entities {
			if node.Name == user {
				for _, v := range node.Observations {
					if strings.Contains(strings.ToLower(v), strings.ToLower(query)) {
						hits = append(hits, Hit{server + ":" + user, v})
					}
				}
			}
		}
		return hits, nil
	}
}

// Mem0 targets the self-hosted OSS /search API, not the hosted Platform API.
func Mem0(baseURL, user, keyEnv string) Search {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, query string) ([]Hit, error) {
		b, _ := json.Marshal(map[string]any{"query": query, "filters": map[string]string{"user_id": user}, "top_k": 10})
		req, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/search", bytes.NewReader(b))
		if e != nil {
			return nil, e
		}
		req.Header.Set("Content-Type", "application/json")
		if keyEnv != "" {
			key := os.Getenv(keyEnv)
			if key == "" {
				return nil, fmt.Errorf("缺少 Mem0 认证环境变量 %s", keyEnv)
			}
			req.Header.Set("X-API-Key", key)
		}
		resp, e := client.Do(req)
		if e != nil {
			return nil, e
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Mem0 查询失败：HTTP %d", resp.StatusCode)
		}
		const limit = 1 << 20
		data, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if e != nil {
			return nil, e
		}
		if len(data) > limit {
			return nil, fmt.Errorf("Mem0 响应超过 1 MiB")
		}
		var rows []struct {
			ID, Memory string
			User       string `json:"user_id"`
		}
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			var env struct{ Results json.RawMessage }
			if json.Unmarshal(data, &env) != nil || json.Unmarshal(env.Results, &rows) != nil || rows == nil {
				return nil, fmt.Errorf("Mem0 响应缺少结果列表")
			}
		}
		var hits []Hit
		for _, r := range rows {
			if (r.User == "" || r.User == user) && strings.TrimSpace(r.Memory) != "" {
				hits = append(hits, Hit{"mem0:" + user + ":" + r.ID, r.Memory})
			}
		}
		return hits, nil
	}
}
