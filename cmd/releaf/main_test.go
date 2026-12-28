package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/djhwyy/Releaf/pkg/tool/mcp"
)

func clearReleafEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{
		"RELEAF_CONFIG", "RELEAF_BASE_URL", "OPENAI_BASE_URL",
		"RELEAF_API_KEY", "OPENAI_API_KEY",
		"RELEAF_MODEL", "OPENAI_MODEL",
	} {
		t.Setenv(key, "")
	}
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolveRuntimeConfigPrecedence(t *testing.T) {
	clearReleafEnv(t)
	t.Setenv("CFG_KEY", "sk-from-env")

	configPath := writeTempFile(t, "config.toml", `
model = "cfg-model"
model_provider = "local"

[model_providers.local]
base_url = "http://cfg/v1"
wire_api = "responses"
api_key_env = "CFG_KEY"
max_tokens = 1024
temperature = 0.4
max_retries = 0
retry_backoff_ms = 300
reasoning_effort = "none"
http_headers = { agent-name = "aidev-check-agent", max-retries = "2" }

[agent]
workdir = "./cfgwork"
max_turns = 7
auto_compact_tokens = 4000
auto_compact_keep_recent = 2
stream = false
system_prompt = "cfg prompt"
skills_dir = "cfg-skills"
session = "cfg-sess"
session_dir = "cfg-sessions"

[mcp_servers.fs]
command = "npx"
args = ["-y", "server"]
deferred = true
startup_timeout_sec = 30
tool_timeout_sec = 60

[mcp_servers.fs.env]
A = "1"
`)

	flags := cliFlags{
		configPath:        configPath,
		baseURL:           "http://flag/v1",
		apiKey:            "sk-flag",
		model:             "flag-model",
		workdir:           "./flagwork",
		maxTurns:          3,
		autoCompactTokens: 100,
		stream:            true,
		system:            "flag prompt",
		mcpConfig:         "legacy.json",
		skillsDir:         "flag-skills",
		sessionID:         "flag-sess",
		sessionDir:        "flag-sessions",
	}
	set := map[string]bool{
		"config":  true,
		"model":   true,
		"stream":  true,
		"session": true,
	}
	rc, err := resolveRuntimeConfig(flags, set)
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	if rc.configPath != configPath {
		t.Fatalf("configPath = %q", rc.configPath)
	}
	// CLI 显式覆盖
	if rc.model != "flag-model" {
		t.Fatalf("model = %q, want flag-model", rc.model)
	}
	if !rc.streaming {
		t.Fatalf("stream 应被 CLI 覆盖为 true")
	}
	if rc.sessionID != "flag-sess" {
		t.Fatalf("sessionID = %q", rc.sessionID)
	}
	// 配置文件覆盖默认值，api_key_env 从环境变量解析
	if rc.baseURL != "http://cfg/v1" || rc.apiKey != "sk-from-env" || rc.wireAPI != "responses" {
		t.Fatalf("provider = %q / %q / %q", rc.baseURL, rc.apiKey, rc.wireAPI)
	}
	if rc.maxTokens != 1024 || rc.temperature == nil || *rc.temperature != 0.4 {
		t.Fatalf("llm numbers = token=%d temp=%v", rc.maxTokens, rc.temperature)
	}
	if rc.httpHeaders["agent-name"] != "aidev-check-agent" || rc.httpHeaders["max-retries"] != "2" {
		t.Fatalf("httpHeaders = %+v", rc.httpHeaders)
	}
	if rc.reasoningEffort != "none" {
		t.Fatalf("reasoningEffort = %q", rc.reasoningEffort)
	}
	// max_retries=0 映射为 -1（关闭重试）
	if rc.maxRetries != -1 || rc.retryBackoffMs != 300 {
		t.Fatalf("retry = %d / %d", rc.maxRetries, rc.retryBackoffMs)
	}
	if rc.workdir != "./cfgwork" || rc.maxTurns != 7 || rc.autoCompactTokens != 4000 || rc.autoCompactKeepRecent != 2 {
		t.Fatalf("agent = %+v", rc)
	}
	if rc.systemPrompt != "cfg prompt" || rc.skillsDir != "cfg-skills" || rc.sessionDir != "cfg-sessions" {
		t.Fatalf("agent strings = %+v", rc)
	}
	if len(rc.mcpServers) != 1 {
		t.Fatalf("mcp servers = %+v", rc.mcpServers)
	}
	fs := rc.mcpServers[0]
	if fs.config.Name != "fs" || fs.config.Command != "npx" || !fs.deferred || len(fs.config.Env) != 1 || fs.config.Env[0] != "A=1" || fs.startupTimeout != 30*time.Second || fs.toolTimeout != 60*time.Second {
		t.Fatalf("mcp entry = %+v", fs)
	}
	// 未显式传入的 flag 不应覆盖配置
	if rc.baseURL == "http://flag/v1" || rc.apiKey == "sk-flag" || rc.maxTurns == 3 || rc.workdir == "./flagwork" || rc.sessionDir == "flag-sessions" || rc.skillsDir == "flag-skills" || rc.mcpConfigPath == "legacy.json" || rc.systemPrompt == "flag prompt" {
		t.Fatalf("未显式设置的 flag 覆盖了配置: %+v", rc)
	}
}

func TestResolveHiddenMCPParams(t *testing.T) {
	path := writeTempFile(t, "config.toml", `[mcp_servers.tickets]
command = "test-server"
[mcp_servers.tickets.tools.get_ticket.hidden_params]
token = "TICKETS_API_TOKEN"
`)
	cfg, err := resolveRuntimeConfig(cliFlags{configPath: path}, map[string]bool{"config": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.mcpServers) != 1 || cfg.mcpServers[0].hiddenParams["get_ticket"]["token"] != "TICKETS_API_TOKEN" {
		t.Fatal("hidden parameter mapping did not reach MCP runtime")
	}
}

func TestResolveRuntimeConfigEnvAndDefaults(t *testing.T) {
	clearReleafEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-openai-env")
	t.Setenv("RELEAF_MODEL", "env-model")

	rc, err := resolveRuntimeConfig(cliFlags{}, map[string]bool{})
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	if rc.model != "env-model" || rc.apiKey != "sk-openai-env" {
		t.Fatalf("env fallback = %q %q", rc.model, rc.apiKey)
	}
	home := filepath.Join(os.Getenv("HOME"), ".releaf")
	if rc.workdir != filepath.Join(home, "workspaces") || rc.maxTurns == 0 || rc.autoCompactTokens == 0 || rc.sessionDir != filepath.Join(home, "sessions") || rc.skillsDir != filepath.Join(home, "skills") || !rc.streaming {
		t.Fatalf("defaults = %+v", rc)
	}
}

func TestSessionWorkspaceIsolationAndResume(t *testing.T) {
	clearReleafEnv(t)
	resolve := func(id string) (*runtimeConfig, string) {
		t.Helper()
		cfg, err := resolveRuntimeConfig(cliFlags{sessionID: id}, map[string]bool{"session": id != ""})
		if err != nil {
			t.Fatal(err)
		}
		dir, err := prepareWorkspace(cfg.workdir, cfg.sessionID)
		if err != nil {
			t.Fatal(err)
		}
		return cfg, dir
	}
	a, first := resolve("")
	if err := os.WriteFile(filepath.Join(first, "artifact"), []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	_, second := resolve("")
	if _, err := os.Stat(filepath.Join(second, "artifact")); !os.IsNotExist(err) {
		t.Fatalf("unexpected shared artifact: %v", err)
	}
	_, resumed := resolve(a.sessionID)
	if data, err := os.ReadFile(filepath.Join(resumed, "artifact")); err != nil || string(data) != "saved" {
		t.Fatalf("resume: %q, %v", data, err)
	}
	for _, id := range []string{".", "../escape", "nested/task"} {
		if _, err := prepareWorkspace(a.workdir, id); err == nil {
			t.Fatalf("accepted invalid session %q", id)
		}
	}
}

func TestResolveRuntimeConfigExplicitMissingFile(t *testing.T) {
	clearReleafEnv(t)
	_, err := resolveRuntimeConfig(cliFlags{configPath: filepath.Join(t.TempDir(), "missing.toml")}, map[string]bool{"config": true})
	if err == nil {
		t.Fatal("显式指定不存在的配置文件应报错")
	}
}

func TestResolveRuntimeConfigViaEnvPath(t *testing.T) {
	clearReleafEnv(t)
	path := writeTempFile(t, "custom.toml", "model = \"env-file-model\"\n")
	t.Setenv("RELEAF_CONFIG", path)

	rc, err := resolveRuntimeConfig(cliFlags{}, map[string]bool{})
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	if rc.configPath != path || rc.model != "env-file-model" {
		t.Fatalf("rc = %+v", rc)
	}
}

func TestResolveAPIKeyDirectOverride(t *testing.T) {
	clearReleafEnv(t)
	t.Setenv("CFG_KEY", "sk-from-env")
	path := writeTempFile(t, "config.toml", `
[model_providers.local]
base_url = "http://cfg/v1"
api_key = "sk-direct"
api_key_env = "CFG_KEY"
`)
	rc, err := resolveRuntimeConfig(cliFlags{configPath: path}, map[string]bool{"config": true})
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	if rc.apiKey != "sk-direct" {
		t.Fatalf("apiKey = %q, want direct value", rc.apiKey)
	}
}

func TestResolveAPIKeyFile(t *testing.T) {
	clearReleafEnv(t)
	authPath := writeTempFile(t, "auth.json", `{"OPENAI_API_KEY":"sk-file-key"}`)
	path := writeTempFile(t, "config.toml", `
[model_providers.local]
base_url = "http://cfg/v1"
api_key_file = "`+authPath+`"
api_key_file_field = "OPENAI_API_KEY"
`)
	rc, err := resolveRuntimeConfig(cliFlags{configPath: path}, map[string]bool{"config": true})
	if err != nil {
		t.Fatalf("resolve error: %v", err)
	}
	if rc.apiKey != "sk-file-key" {
		t.Fatalf("apiKey = %q, want key from file", rc.apiKey)
	}

	badPath := writeTempFile(t, "bad.toml", `
[model_providers.local]
base_url = "http://cfg/v1"
api_key_file = "`+authPath+`"
`)
	if _, err := resolveRuntimeConfig(cliFlags{configPath: badPath}, map[string]bool{"config": true}); err == nil || !strings.Contains(err.Error(), "api_key_file_field") {
		t.Fatalf("expected api_key_file_field error, got %v", err)
	}
}

func TestLoadAllMCPServersMergesLegacyJSON(t *testing.T) {
	legacyPath := writeTempFile(t, "mcp.json", `{"servers":[{"name":"legacy","command":"echo","args":["hi"],"env":["K=V"]}]}`)
	rc := &runtimeConfig{
		mcpConfigPath: legacyPath,
		mcpServers: []mcpServerEntry{
			{config: mcp.ServerConfig{Name: "from-toml", Command: "cat"}, deferred: true},
		},
	}
	entries, err := loadAllMCPServers(rc)
	if err != nil {
		t.Fatalf("load error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].config.Name != "from-toml" || !entries[0].deferred || entries[1].config.Name != "legacy" || entries[1].deferred {
		t.Fatalf("entries = %+v", entries)
	}

	// 重名应报错
	dup := &runtimeConfig{
		mcpConfigPath: legacyPath,
		mcpServers:    []mcpServerEntry{{config: mcp.ServerConfig{Name: "legacy", Command: "cat"}}},
	}
	if _, err := loadAllMCPServers(dup); err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}

func TestStartMCPServersConcurrentlyPreservesOrder(t *testing.T) {
	entries := []mcpServerEntry{
		{config: mcp.ServerConfig{Name: "srv-a", Command: "sh", Args: []string{"-c", "sleep 0.25; exit 1"}}, startupTimeout: 2 * time.Second},
		{config: mcp.ServerConfig{Name: "srv-b", Command: "sh", Args: []string{"-c", "sleep 0.25; exit 1"}}, startupTimeout: 2 * time.Second},
		{config: mcp.ServerConfig{Name: "srv-c", Command: "sh", Args: []string{"-c", "sleep 0.25; exit 1"}}, startupTimeout: 2 * time.Second},
	}
	start := time.Now()
	results := startMCPServers(context.Background(), entries, t.TempDir())
	elapsed := time.Since(start)
	if len(results) != 3 {
		t.Fatalf("results len = %d", len(results))
	}
	for i, want := range []string{"srv-a", "srv-b", "srv-c"} {
		if results[i].entry.config.Name != want || results[i].startErr == nil {
			t.Fatalf("results[%d] = %+v, want %s with error", i, results[i], want)
		}
	}
	// 3 个各休眠 250ms 的服务若串行需 >=750ms，并发应在 ~250ms 完成（留宽松阈值防 CI 抖动）
	if elapsed >= 650*time.Millisecond {
		t.Fatalf("MCP 服务未并发启动，耗时 %v", elapsed)
	}
}
