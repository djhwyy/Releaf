package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/djhwyy/Releaf/pkg/tool"
)

// ToolPrefix 返回给定 MCP server 的工具名统一前缀。
func ToolPrefix(serverName string) string {
	return "mcp__" + sanitizeName(serverName) + "__"
}

func sanitizeName(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "server"
	}
	return b.String()
}

func sanitizeToolName(s string) string {
	name := sanitizeName(s)
	if name == "server" && strings.TrimSpace(s) == "" {
		return "tool"
	}
	return name
}

// RegisterOptions 控制 MCP 工具注册方式与单次工具调用超时。
type RegisterOptions struct {
	HiddenParams map[string]map[string]string // MCP 原始工具名 -> 顶层字段 -> 宿主环境变量
	Deferred     bool
	ToolTimeout  time.Duration
}

// RegisterTools 把 MCP server 暴露的工具注册进 registry；deferred=true 时作为按需加载工具注册。
func RegisterTools(ctx context.Context, reg *tool.Registry, client *Client, serverName string, deferred bool) error {
	return RegisterToolsWithOptions(ctx, reg, client, serverName, RegisterOptions{Deferred: deferred})
}

// RegisterToolsWithOptions 按指定选项注册 MCP 工具。
func RegisterToolsWithOptions(ctx context.Context, reg *tool.Registry, client *Client, serverName string, opts RegisterOptions) error {
	infos, err := client.ListTools(ctx)
	if err != nil {
		return fmt.Errorf("获取 MCP server %s 的工具列表失败: %w", serverName, err)
	}
	return RegisterToolInfos(reg, client, serverName, infos, opts)
}

// RegisterToolInfos 把预先获取到的 MCP 工具列表按顺序注册进 registry，便于多服务并发启动后确定性注册。
func RegisterToolInfos(reg *tool.Registry, client *Client, serverName string, infos []ToolInfo, opts RegisterOptions) error {
	if opts.ToolTimeout <= 0 {
		opts.ToolTimeout = 2 * time.Minute
	}
	prefix := ToolPrefix(serverName)
	plans := make(map[string]*hiddenPlan, len(opts.HiddenParams))
	for _, info := range infos {
		if fields, ok := opts.HiddenParams[info.Name]; ok {
			plan, err := newHiddenPlan(info.InputSchema, fields)
			if err != nil {
				return fmt.Errorf("MCP %s.%s hidden_params: %w", serverName, info.Name, err)
			}
			plans[info.Name] = plan
		}
	}
	for name := range opts.HiddenParams {
		if plans[name] == nil {
			return fmt.Errorf("MCP %s 没有配置 hidden_params 的工具 %q", serverName, name)
		}
	}
	for _, info := range infos {
		info := info
		name := prefix + sanitizeToolName(info.Name)
		schema := info.InputSchema
		if len(schema) == 0 || strings.TrimSpace(string(schema)) == "null" {
			schema = tool.ObjectSchema(map[string]any{})
		}
		plan := plans[info.Name]
		if plan != nil {
			schema = plan.public
		}
		desc := strings.TrimSpace(info.Description)
		if desc == "" {
			desc = fmt.Sprintf("MCP server %s 提供的工具 %s", serverName, info.Name)
		} else {
			desc = fmt.Sprintf("[MCP:%s] %s", serverName, desc)
		}
		t := tool.NewFuncTool(tool.Spec{
			Name:        name,
			Description: desc,
			Parameters:  schema,
		}, func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
			if plan != nil {
				executionArgs, err := plan.inject(args)
				if err != nil {
					return tool.Result{}, err
				}
				args = executionArgs
			}
			ctx, cancel := context.WithTimeout(ctx, opts.ToolTimeout)
			defer cancel()
			res, err := client.CallTool(ctx, info.Name, args)
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Result{Content: res.Text(), IsError: res.IsError}, nil
		})
		if opts.Deferred {
			if err := reg.RegisterDeferred(t); err != nil {
				return fmt.Errorf("注册 MCP 工具 %s 失败: %w", name, err)
			}
		} else {
			if err := reg.Register(t); err != nil {
				return fmt.Errorf("注册 MCP 工具 %s 失败: %w", name, err)
			}
		}
	}
	return nil
}
