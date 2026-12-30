// Package config 加载 Releaf 的 TOML 配置文件（类似 Codex 的 config.toml）。
// 支持模型、provider、agent 运行参数、MCP server 与 session 等配置。
package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/djhwyy/Releaf/pkg/task"
)

// File 是 config.toml 的顶层结构。
type File struct {
	// Model 是默认模型名称。
	Model string `toml:"model"`
	// ModelProvider 指定使用 [model_providers] 下的哪个 provider；
	// 未指定且只定义了一个 provider 时自动选用它。
	ModelProvider  string               `toml:"model_provider"`
	ModelProviders map[string]Provider  `toml:"model_providers"`
	Agent          AgentConfig          `toml:"agent"`
	Memory         *MemoryConfig        `toml:"memory"`
	Task           *task.Policy         `toml:"task"`
	MCPServers     map[string]MCPServer `toml:"mcp_servers"`
}

type MemoryConfig struct {
	PreferencesFile string      `toml:"preferences_file"`
	Facts           *FactConfig `toml:"facts"`
}
type FactConfig struct {
	Backend   string `toml:"backend"`
	Server    string `toml:"server"`
	BaseURL   string `toml:"base_url"`
	UserID    string `toml:"user_id"`
	APIKeyEnv string `toml:"api_key_env"`
}

// Provider 描述一个 OpenAI 兼容模型服务配置。
type Provider struct {
	Name              string            `toml:"name"`
	BaseURL           string            `toml:"base_url"`
	WireAPI           string            `toml:"wire_api"`
	APIKey            string            `toml:"api_key"`
	APIKeyEnv         string            `toml:"api_key_env"`
	EnvKey            string            `toml:"env_key"` // Codex 风格别名，等价于 api_key_env
	APIKeyFile        string            `toml:"api_key_file"`
	APIKeyFileField   string            `toml:"api_key_file_field"`
	HTTPHeaders       map[string]string `toml:"http_headers"`
	ReasoningEffort   string            `toml:"reasoning_effort"`
	MaxTokens         int               `toml:"max_tokens"`
	Temperature       *float64          `toml:"temperature"`
	MaxRetries        *int              `toml:"max_retries"`
	RetryBackoffMs    *int              `toml:"retry_backoff_ms"`
	RequestTimeoutSec int               `toml:"request_timeout_sec"`
}

// LoadAPIKeyFromFile 从 api_key_file 读取 API Key。
// 支持纯文本、JSON 顶层字段，以及 TOML 中用点分隔的字段路径。
func (p Provider) LoadAPIKeyFromFile() (string, error) {
	path := strings.TrimSpace(p.APIKeyFile)
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 api_key_file %s 失败: %w", path, err)
	}
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return "", fmt.Errorf("api_key_file %s 内容为空", path)
	}
	field := strings.TrimSpace(p.APIKeyFileField)
	if strings.EqualFold(filepath.Ext(path), ".toml") {
		if field == "" {
			return "", fmt.Errorf("TOML 认证文件必须指定 api_key_file_field")
		}
		var obj map[string]any
		if _, err := toml.Decode(raw, &obj); err != nil {
			// 解析错误可能包含带有密钥的源行。
			return "", fmt.Errorf("无法解析 TOML 认证文件 %s", path)
		}
		var value any = obj
		for _, part := range strings.Split(field, ".") {
			table, _ := value.(map[string]any)
			value = table[part]
		}
		key, _ := value.(string)
		if strings.TrimSpace(key) == "" {
			return "", fmt.Errorf("TOML 认证文件的字段 %q 不存在或不是非空字符串", field)
		}
		return strings.TrimSpace(key), nil
	}
	if strings.HasPrefix(raw, "{") {
		if field == "" {
			return "", fmt.Errorf("api_key_file %s 是 JSON 文件，请同时设置 api_key_file_field", path)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			return "", fmt.Errorf("解析 api_key_file %s 失败: %w", path, err)
		}
		v, ok := obj[field]
		if !ok {
			return "", fmt.Errorf("api_key_file %s 中不存在字段 %q", path, field)
		}
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return "", fmt.Errorf("api_key_file %s 的字段 %q 不是非空字符串", path, field)
		}
		return strings.TrimSpace(s), nil
	}
	if field != "" {
		return "", fmt.Errorf("api_key_file %s 不是 JSON 文件，不能设置 api_key_file_field", path)
	}
	return raw, nil
}

// APIKeyEnvName 返回读取 API Key 的环境变量名（api_key_env 优先于 env_key）。
func (p Provider) APIKeyEnvName() string {
	if v := strings.TrimSpace(p.APIKeyEnv); v != "" {
		return v
	}
	return strings.TrimSpace(p.EnvKey)
}

// AgentConfig 是 [agent] 表。
type AgentConfig struct {
	Workdir                 string `toml:"workdir"`
	MaxTurns                *int   `toml:"max_turns"`
	SubagentMaxTurns        *int   `toml:"subagent_max_turns"`
	SubagentMaxDepth        *int   `toml:"subagent_max_depth"`
	SubagentMaxConcurrent   *int   `toml:"subagent_max_concurrent"`
	SubagentReasoningEffort string `toml:"subagent_reasoning_effort"`
	AutoCompactTokens       *int   `toml:"auto_compact_tokens"`
	AutoCompactKeepRecent   *int   `toml:"auto_compact_keep_recent"`
	Stream                  *bool  `toml:"stream"`
	SystemPrompt            string `toml:"system_prompt"`
	SkillsDir               string `toml:"skills_dir"`
	Session                 string `toml:"session"`
	SessionDir              string `toml:"session_dir"`
}

// MCPServer 是 [mcp_servers.<name>] 表。
type MCPServer struct {
	Tools             map[string]MCPToolConfig `toml:"tools"`
	Command           string                   `toml:"command"`
	Args              []string                 `toml:"args"`
	Env               map[string]string        `toml:"env"`
	Dir               string                   `toml:"dir"`
	Deferred          bool                     `toml:"deferred"`
	StartupTimeoutSec int                      `toml:"startup_timeout_sec"`
	ToolTimeoutSec    int                      `toml:"tool_timeout_sec"`
}

type MCPToolConfig struct {
	HiddenParams map[string]string `toml:"hidden_params"`
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvList 把 env 映射转换为按 key 排序的 "K=V" 列表。
func (m MCPServer) EnvList() []string {
	if len(m.Env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m.Env))
	for k := range m.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m.Env[k])
	}
	return out
}

// LoadFile 加载并校验 TOML 配置文件；未知配置项会报错，便于发现拼写错误。
func LoadFile(path string) (*File, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("配置文件路径不能为空")
	}
	var f File
	md, err := toml.DecodeFile(path, &f)
	if err != nil {
		return nil, fmt.Errorf("解析 TOML 配置 %s 失败: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		return nil, fmt.Errorf("配置 %s 包含未知配置项: %s", path, strings.Join(keys, ", "))
	}
	expandConfigEnv(&f)
	if err := f.Validate(); err != nil {
		return nil, fmt.Errorf("配置 %s 校验失败: %w", path, err)
	}
	return &f, nil
}

// expandConfigEnv 把配置中形如 ${VAR} 的引用替换为宿主环境变量。
// 对 MCP env 而言，如果整个值是对未设置变量的引用，则直接省略该环境变量项，
// 便于把密钥留在宿主环境而不是写进配置文件。
func expandConfigEnv(f *File) {
	if f.Memory != nil {
		f.Memory.PreferencesFile = expandEnvRefs(f.Memory.PreferencesFile)
	}
	for name, p := range f.ModelProviders {
		p.APIKey = expandEnvRefs(p.APIKey)
		p.APIKeyFile = expandEnvRefs(p.APIKeyFile)
		for hk, hv := range p.HTTPHeaders {
			p.HTTPHeaders[hk] = expandEnvRefs(hv)
		}
		f.ModelProviders[name] = p
	}
	for name, s := range f.MCPServers {
		if len(s.Env) == 0 {
			continue
		}
		env := make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			if varName, ok := wholeEnvRef(v); ok {
				if val, exists := os.LookupEnv(varName); exists {
					env[k] = val
				}
				continue
			}
			env[k] = expandEnvRefs(v)
		}
		s.Env = env
		f.MCPServers[name] = s
	}
}

func wholeEnvRef(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) >= 4 && strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") {
		name := s[2 : len(s)-1]
		if name != "" && !strings.Contains(name, "}") && !strings.Contains(name, "{") {
			return name, true
		}
	}
	return "", false
}

func expandEnvRefs(s string) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
				b.WriteString(os.Getenv(s[i+2 : i+2+end]))
				i += 2 + end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// Validate 校验配置字段合法性。
func (f *File) Validate() error {
	if f == nil {
		return nil
	}
	if f.Task != nil {
		if err := f.Task.Validate(); err != nil {
			return err
		}
	}
	if m := f.Memory; m != nil {
		if m.PreferencesFile != "" && !filepath.IsAbs(m.PreferencesFile) {
			return fmt.Errorf("memory.preferences_file 需要绝对路径")
		}
		if b := m.Facts; b != nil {
			switch b.Backend {
			case "official_mcp":
				if b.Server == "" || b.BaseURL != "" || b.APIKeyEnv != "" {
					return fmt.Errorf("official_mcp 需要 memory.facts.server，不使用 base_url 或 api_key_env")
				}
			case "mem0":
				u, e := url.Parse(b.BaseURL)
				if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(b.UserID) == "" || b.Server != "" {
					return fmt.Errorf("mem0 需要有效的 HTTP(S) base_url 和固定的 user_id，不使用 server")
				}
				if b.APIKeyEnv != "" && !envNamePattern.MatchString(b.APIKeyEnv) {
					return fmt.Errorf("memory.facts.api_key_env 不是有效环境变量名")
				}
			default:
				return fmt.Errorf("memory.facts.backend 仅支持 official_mcp 或 mem0")
			}
		}
	}
	for name, p := range f.ModelProviders {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("model_providers 中存在空名称")
		}
		if p.MaxTokens < 0 {
			return fmt.Errorf("model_providers.%s.max_tokens 不能为负数", name)
		}
		switch strings.ToLower(strings.TrimSpace(p.WireAPI)) {
		case "", "responses", "chat_completions", "chat":
		default:
			return fmt.Errorf("model_providers.%s.wire_api 仅支持 responses 或 chat_completions", name)
		}
		if p.Temperature != nil && (math.IsNaN(*p.Temperature) || math.IsInf(*p.Temperature, 0)) {
			return fmt.Errorf("model_providers.%s.temperature 必须是有限数值", name)
		}
		if p.MaxRetries != nil && *p.MaxRetries < 0 {
			return fmt.Errorf("model_providers.%s.max_retries 不能为负数（0 表示关闭重试）", name)
		}
		if p.RequestTimeoutSec < 0 || uint64(p.RequestTimeoutSec) > uint64(math.MaxInt64/1_000_000_000) {
			return fmt.Errorf("model_providers.%s.request_timeout_sec 超出有效范围", name)
		}
		if p.RetryBackoffMs != nil && *p.RetryBackoffMs < 0 {
			return fmt.Errorf("model_providers.%s.retry_backoff_ms 不能为负数", name)
		}
		for hk, hv := range p.HTTPHeaders {
			if strings.TrimSpace(hk) == "" {
				return fmt.Errorf("model_providers.%s.http_headers 存在空 header 名", name)
			}
			if strings.ContainsAny(hk, "\r\n") || strings.ContainsAny(hv, "\r\n") {
				return fmt.Errorf("model_providers.%s.http_headers 中 %q 包含非法换行", name, hk)
			}
		}
	}
	if _, _, err := f.SelectedProvider(); err != nil {
		return err
	}
	if f.Agent.MaxTurns != nil && *f.Agent.MaxTurns <= 0 {
		return fmt.Errorf("agent.max_turns 必须为正整数")
	}
	if f.Agent.SubagentMaxTurns != nil && *f.Agent.SubagentMaxTurns <= 0 {
		return fmt.Errorf("agent.subagent_max_turns 必须为正整数")
	}
	if f.Agent.SubagentMaxDepth != nil && *f.Agent.SubagentMaxDepth <= 0 {
		return fmt.Errorf("agent.subagent_max_depth 必须为正整数")
	}
	if f.Agent.SubagentMaxConcurrent != nil && *f.Agent.SubagentMaxConcurrent <= 0 {
		return fmt.Errorf("agent.subagent_max_concurrent 必须为正整数")
	}
	if f.Agent.AutoCompactKeepRecent != nil && *f.Agent.AutoCompactKeepRecent <= 0 {
		return fmt.Errorf("agent.auto_compact_keep_recent 必须为正整数")
	}
	for name, s := range f.MCPServers {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("mcp_servers 中存在空名称")
		}
		for toolName, t := range s.Tools {
			if strings.TrimSpace(toolName) == "" || len(t.HiddenParams) == 0 {
				return fmt.Errorf("mcp_servers.%s.tools 需要工具名和非空 hidden_params", name)
			}
			for field, env := range t.HiddenParams {
				if strings.TrimSpace(field) == "" || !envNamePattern.MatchString(env) {
					return fmt.Errorf("mcp_servers.%s.tools.%s.hidden_params 的字段或环境变量名无效", name, toolName)
				}
			}
		}
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("mcp_servers.%s 缺少 command", name)
		}
		if s.StartupTimeoutSec < 0 {
			return fmt.Errorf("mcp_servers.%s.startup_timeout_sec 不能为负数", name)
		}
		if s.ToolTimeoutSec < 0 {
			return fmt.Errorf("mcp_servers.%s.tool_timeout_sec 不能为负数", name)
		}
		for k := range s.Env {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("mcp_servers.%s.env 存在空的环境变量名", name)
			}
		}
	}
	return nil
}

// SelectedProvider 根据 model_provider 选出模型服务配置。
func (f *File) SelectedProvider() (Provider, string, error) {
	if f == nil {
		return Provider{}, "", nil
	}
	name := strings.TrimSpace(f.ModelProvider)
	if name == "" {
		switch len(f.ModelProviders) {
		case 0:
			return Provider{}, "", nil
		case 1:
			for k, p := range f.ModelProviders {
				return p, k, nil
			}
		default:
			return Provider{}, "", fmt.Errorf("配置了多个 model_providers（%s），请通过 model_provider 指定使用哪一个", strings.Join(providerNames(f.ModelProviders), ", "))
		}
	}
	p, ok := f.ModelProviders[name]
	if !ok {
		names := providerNames(f.ModelProviders)
		if len(names) == 0 {
			return Provider{}, "", fmt.Errorf("model_provider = %q，但配置中没有定义任何 [model_providers.%s]", name, name)
		}
		return Provider{}, "", fmt.Errorf("未找到 model_provider %q，可用: %s", name, strings.Join(names, ", "))
	}
	return p, name, nil
}

func providerNames(m map[string]Provider) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// HomeDir 返回 Releaf 专用的用户数据目录。
func HomeDir(userHome string) string { return filepath.Join(userHome, ".releaf") }
