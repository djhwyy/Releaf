package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "harness.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFileFull(t *testing.T) {
	path := writeConfigFile(t, `
model = "gpt-test"
model_provider = "local"

[model_providers.local]
name = "Local"
base_url = "http://127.0.0.1:8000/v1"
wire_api = "responses"
api_key = "sk-direct"
api_key_env = "LOCAL_KEY"
max_tokens = 2048
temperature = 0.3
max_retries = 0
retry_backoff_ms = 250
http_headers = { agent-name = "test-agent", max-retries = "2" }

[model_providers.other]
base_url = "http://other/v1"
env_key = "OTHER_KEY"

[agent]
workdir = "./work"
max_turns = 12
auto_compact_tokens = 5000
auto_compact_keep_recent = 3
stream = false
system_prompt = """
你是测试助手。
"""
skills_dir = "skills"
session = "sess-1"
session_dir = "state"

[mcp_servers.fs]
command = "npx"
args = ["-y", "@modelcontextprotocol/server-filesystem", "."]
dir = "./mcp"
deferred = true
startup_timeout_sec = 30
tool_timeout_sec = 60

[mcp_servers.fs.env]
B = "two"
A = "one"
`)

	f, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile error: %v", err)
	}
	if f.Model != "gpt-test" || f.ModelProvider != "local" {
		t.Fatalf("model/provider = %q/%q", f.Model, f.ModelProvider)
	}
	p, name, err := f.SelectedProvider()
	if err != nil || name != "local" {
		t.Fatalf("SelectedProvider = %q, err=%v", name, err)
	}
	if p.BaseURL != "http://127.0.0.1:8000/v1" || p.WireAPI != "responses" || p.APIKey != "sk-direct" || p.APIKeyEnvName() != "LOCAL_KEY" {
		t.Fatalf("provider = %+v", p)
	}
	if p.MaxTokens != 2048 || p.Temperature == nil || *p.Temperature != 0.3 || p.MaxRetries == nil || *p.MaxRetries != 0 || p.RetryBackoffMs == nil || *p.RetryBackoffMs != 250 {
		t.Fatalf("provider numbers = %+v", p)
	}
	if p.HTTPHeaders["agent-name"] != "test-agent" || p.HTTPHeaders["max-retries"] != "2" {
		t.Fatalf("http_headers = %+v", p.HTTPHeaders)
	}
	if other := f.ModelProviders["other"]; other.APIKeyEnvName() != "OTHER_KEY" {
		t.Fatalf("env_key alias = %q", other.APIKeyEnvName())
	}

	a := f.Agent
	if a.Workdir != "./work" || a.MaxTurns == nil || *a.MaxTurns != 12 ||
		a.AutoCompactTokens == nil || *a.AutoCompactTokens != 5000 ||
		a.AutoCompactKeepRecent == nil || *a.AutoCompactKeepRecent != 3 ||
		a.Stream == nil || *a.Stream != false {
		t.Fatalf("agent = %+v", a)
	}
	if !strings.Contains(a.SystemPrompt, "你是测试助手") || a.SkillsDir != "skills" || a.Session != "sess-1" || a.SessionDir != "state" {
		t.Fatalf("agent strings = %+v", a)
	}

	fs, ok := f.MCPServers["fs"]
	if !ok {
		t.Fatalf("mcp fs missing: %+v", f.MCPServers)
	}
	if fs.Command != "npx" || len(fs.Args) != 3 || fs.Args[1] != "@modelcontextprotocol/server-filesystem" || fs.Dir != "./mcp" || !fs.Deferred || fs.StartupTimeoutSec != 30 || fs.ToolTimeoutSec != 60 {
		t.Fatalf("mcp fs = %+v", fs)
	}
	env := fs.EnvList()
	if len(env) != 2 || env[0] != "A=one" || env[1] != "B=two" {
		t.Fatalf("env list = %v", env)
	}
}

func TestExpandEnvRefs(t *testing.T) {
	t.Setenv("TEST_HARNESS_TOKEN", "secret-token")
	path := writeConfigFile(t, `
[model_providers.a]
base_url = "http://a/v1"
api_key = "${TEST_HARNESS_TOKEN}"

[mcp_servers.fs]
command = "npx"

[mcp_servers.fs.env]
TOKEN = "${TEST_HARNESS_TOKEN}"
PREFIX = "Bearer ${TEST_HARNESS_TOKEN}"
MISSING = "${TEST_HARNESS_UNSET_VAR}"
`)
	f, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile error: %v", err)
	}
	if f.ModelProviders["a"].APIKey != "secret-token" {
		t.Fatalf("provider api_key = %q", f.ModelProviders["a"].APIKey)
	}
	env := f.MCPServers["fs"].Env
	if env["TOKEN"] != "secret-token" || env["PREFIX"] != "Bearer secret-token" {
		t.Fatalf("expanded env = %+v", env)
	}
	if _, exists := env["MISSING"]; exists {
		t.Fatalf("未设置变量的整值引用应被省略，got %q", env["MISSING"])
	}
}

func TestProviderAPIKeyFile(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "auth.json")
	if err := os.WriteFile(jsonPath, []byte(`{"OPENAI_API_KEY":"sk-from-json"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plainPath := filepath.Join(dir, "key.txt")
	if err := os.WriteFile(plainPath, []byte("sk-plain\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := Provider{APIKeyFile: jsonPath, APIKeyFileField: "OPENAI_API_KEY"}
	key, err := p.LoadAPIKeyFromFile()
	if err != nil || key != "sk-from-json" {
		t.Fatalf("json key = %q err=%v", key, err)
	}
	key, err = (Provider{APIKeyFile: plainPath}).LoadAPIKeyFromFile()
	if err != nil || key != "sk-plain" {
		t.Fatalf("plain key = %q err=%v", key, err)
	}
	if _, err := (Provider{APIKeyFile: jsonPath}).LoadAPIKeyFromFile(); err == nil || !strings.Contains(err.Error(), "api_key_file_field") {
		t.Fatalf("expected field required error, got %v", err)
	}
	if _, err := (Provider{APIKeyFile: jsonPath, APIKeyFileField: "MISSING"}).LoadAPIKeyFromFile(); err == nil || !strings.Contains(err.Error(), "不存在字段") {
		t.Fatalf("expected missing field error, got %v", err)
	}
	if _, err := (Provider{APIKeyFile: plainPath, APIKeyFileField: "X"}).LoadAPIKeyFromFile(); err == nil || !strings.Contains(err.Error(), "不是 JSON") {
		t.Fatalf("expected non-json error, got %v", err)
	}
	if _, err := (Provider{APIKeyFile: filepath.Join(dir, "missing.json")}).LoadAPIKeyFromFile(); err == nil {
		t.Fatal("missing file should error")
	}
	if key, err := (Provider{}).LoadAPIKeyFromFile(); err != nil || key != "" {
		t.Fatalf("empty provider = %q err=%v", key, err)
	}
}

func TestSelectedProviderAutoAndErrors(t *testing.T) {
	f, err := LoadFile(writeConfigFile(t, `
[model_providers.only]
base_url = "http://only/v1"
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	p, name, err := f.SelectedProvider()
	if err != nil || name != "only" || p.BaseURL != "http://only/v1" {
		t.Fatalf("auto select = %q %+v err=%v", name, p, err)
	}

	if _, err := LoadFile(writeConfigFile(t, `
[model_providers.a]
base_url = "http://a/v1"
[model_providers.b]
base_url = "http://b/v1"
`)); err == nil || !strings.Contains(err.Error(), "多个 model_providers") {
		t.Fatalf("expected multiple providers error, got %v", err)
	}

	if _, err := LoadFile(writeConfigFile(t, `
model_provider = "missing"
[model_providers.a]
base_url = "http://a/v1"
`)); err == nil || !strings.Contains(err.Error(), "未找到 model_provider") {
		t.Fatalf("expected missing provider error, got %v", err)
	}

	empty := &File{}
	p, name, err = empty.SelectedProvider()
	if err != nil || name != "" || p.BaseURL != "" {
		t.Fatalf("empty selected = %q %+v err=%v", name, p, err)
	}
}

func TestLoadFileValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name:    "未知顶层配置项",
			content: "typo = 1\n",
			wantErr: "未知配置项",
		},
		{
			name:    "未知 agent 配置项",
			content: "[agent]\nunknown_key = true\n",
			wantErr: "未知配置项",
		},
		{
			name:    "mcp 缺少 command",
			content: "[mcp_servers.fs]\nargs = [\"x\"]\n",
			wantErr: "缺少 command",
		},
		{
			name:    "max_turns 非正",
			content: "[agent]\nmax_turns = 0\n",
			wantErr: "max_turns",
		},
		{
			name:    "keep_recent 非正",
			content: "[agent]\nauto_compact_keep_recent = 0\n",
			wantErr: "auto_compact_keep_recent",
		},
		{
			name:    "max_retries 为负",
			content: "[model_providers.a]\nmax_retries = -1\n",
			wantErr: "max_retries",
		},
		{
			name:    "max_tokens 为负",
			content: "[model_providers.a]\nmax_tokens = -5\n",
			wantErr: "max_tokens",
		},
		{
			name:    "wire_api 非法",
			content: "[model_providers.a]\nwire_api = \"grpc\"\n",
			wantErr: "wire_api",
		},
		{
			name:    "startup_timeout_sec 为负",
			content: "[mcp_servers.fs]\ncommand = \"npx\"\nstartup_timeout_sec = -1\n",
			wantErr: "startup_timeout_sec",
		},
		{
			name:    "tool_timeout_sec 为负",
			content: "[mcp_servers.fs]\ncommand = \"npx\"\ntool_timeout_sec = -1\n",
			wantErr: "tool_timeout_sec",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFile(writeConfigFile(t, tc.content))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadFileMissingAndBadTOML(t *testing.T) {
	if _, err := LoadFile(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("missing file should error")
	}
	if _, err := LoadFile(writeConfigFile(t, "model = [\n")); err == nil {
		t.Fatal("invalid toml should error")
	}
	if _, err := LoadFile(""); err == nil {
		t.Fatal("empty path should error")
	}
}

func TestFindDefaultPath(t *testing.T) {
	dir := t.TempDir()
	if got := FindDefaultPath(dir); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
	nested := filepath.Join(dir, ".harness", "config.toml")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := FindDefaultPath(dir); got != nested {
		t.Fatalf("got %q, want %q", got, nested)
	}
	top := filepath.Join(dir, "harness.toml")
	if err := os.WriteFile(top, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := FindDefaultPath(dir); got != top {
		t.Fatalf("harness.toml 应优先，got %q", got)
	}
}
