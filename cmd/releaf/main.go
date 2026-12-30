package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/djhwyy/Releaf/pkg/agent"
	"github.com/djhwyy/Releaf/pkg/config"
	"github.com/djhwyy/Releaf/pkg/contextmgr"
	"github.com/djhwyy/Releaf/pkg/facts"
	"github.com/djhwyy/Releaf/pkg/llm"
	"github.com/djhwyy/Releaf/pkg/preference"
	"github.com/djhwyy/Releaf/pkg/session"
	"github.com/djhwyy/Releaf/pkg/skill"
	"github.com/djhwyy/Releaf/pkg/subagent"
	"github.com/djhwyy/Releaf/pkg/task"
	"github.com/djhwyy/Releaf/pkg/tool"
	"github.com/djhwyy/Releaf/pkg/tool/builtin"
	"github.com/djhwyy/Releaf/pkg/tool/mcp"
)

// cliFlags 保存命令行显式传入的参数；未显式传入的字段由 默认值 < 环境变量 < 配置文件 决定。
type cliFlags struct {
	configPath        string
	baseURL           string
	apiKey            string
	model             string
	workdir           string
	maxTurns          int
	autoCompactTokens int
	stream            bool
	system            string
	mcpConfig         string
	skillsDir         string
	sessionID         string
	sessionDir        string
}

type mcpServerEntry struct {
	hiddenParams   map[string]map[string]string
	config         mcp.ServerConfig
	deferred       bool
	startupTimeout time.Duration
	toolTimeout    time.Duration
}

// runtimeConfig 是合并配置文件、环境变量与 CLI 参数后的最终运行配置。
type runtimeConfig struct {
	memory                *config.MemoryConfig
	task                  *task.Policy
	configPath            string
	baseURL               string
	apiKey                string
	model                 string
	maxTokens             int
	temperature           *float64
	httpHeaders           map[string]string
	wireAPI               string
	reasoningEffort       string
	maxRetries            int // 透传给 llm.OpenAIConfig；0 使用客户端默认值，负值关闭重试
	retryBackoffMs        int
	requestTimeoutSec     int
	workdir               string
	maxTurns              int
	subagentMaxTurns      int
	subagentMaxDepth      int
	subagentMaxConcurrent int
	subagentReasoning     string
	autoCompactTokens     int
	autoCompactKeepRecent int
	streaming             bool
	systemPrompt          string
	skillsDir             string
	sessionID             string
	sessionDir            string
	mcpConfigPath         string
	mcpServers            []mcpServerEntry
}

func main() {
	var flags cliFlags
	printModel := flag.Bool("print-model", false, "输出当前配置解析出的模型名并退出，不运行任务")
	printRuntime := flag.Bool("print-runtime", false, "输出当前模型名和单次运行轮数上限（JSON），不运行任务")
	printCatalog := flag.Bool("print-capabilities", false, "列出当前 Skills 和 MCP 配置（JSON），不启动任务或服务")
	flag.StringVar(&flags.configPath, "config", "", "TOML 配置文件路径（默认 ~/.releaf/config.toml；也可用 RELEAF_CONFIG 指定）")
	flag.StringVar(&flags.baseURL, "base-url", envOr("https://api.openai.com/v1", "RELEAF_BASE_URL", "OPENAI_BASE_URL"), "OpenAI 兼容接口的 Base URL（覆盖配置文件）")
	flag.StringVar(&flags.apiKey, "api-key", "", "API Key（覆盖配置文件，也可用 RELEAF_API_KEY 或 OPENAI_API_KEY）")
	flag.StringVar(&flags.model, "model", envOr("gpt-4o-mini", "RELEAF_MODEL", "OPENAI_MODEL"), "模型名称（覆盖配置文件）")
	flag.StringVar(&flags.workdir, "workdir", "", "会话工作目录的父目录（默认 ~/.releaf/workspaces；实际工作目录为 <父目录>/<session>）")
	flag.IntVar(&flags.maxTurns, "max-turns", agent.DefaultMaxTurns, "单次任务最大 agent loop 轮数（覆盖配置文件）")
	flag.IntVar(&flags.autoCompactTokens, "auto-compact-tokens", agent.DefaultAutoCompactTokens, "自动压缩触发阈值（估算 token，负数关闭，0 使用默认值；覆盖配置文件）")
	flag.BoolVar(&flags.stream, "stream", true, "是否使用流式模型调用（覆盖配置文件）")
	flag.StringVar(&flags.system, "system", "", "自定义 system prompt（留空使用默认或配置文件中的设置）")
	flag.StringVar(&flags.mcpConfig, "mcp-config", "", "兼容旧版的 MCP JSON 配置路径（JSON: {\"servers\":[...]}）；推荐使用 TOML 的 [mcp_servers]")
	flag.StringVar(&flags.skillsDir, "skills-dir", "", "共享 skill 根目录（默认 ~/.releaf/skills）")
	flag.StringVar(&flags.sessionID, "session", "", "会话 ID；同名恢复，未指定时随机生成并持久化")
	flag.StringVar(&flags.sessionDir, "session-dir", "", "会话持久化目录（默认 ~/.releaf/sessions）")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, "Releaf · 原文留存，按需翻页。\n用法: releaf [选项] [任务描述]\n\n示例: releaf -session notes \"继续上次的整理\"\n未提供任务描述时：终端进入交互模式，否则读取标准输入。\n\n参数（显式选项优先于配置文件）：\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	setFlags := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	cfg, err := resolveRuntimeConfig(flags, setFlags)
	if err != nil {
		fmt.Fprintln(os.Stderr, "配置错误:", err)
		os.Exit(1)
	}

	if *printModel {
		fmt.Println(cfg.model)
		return
	}
	if *printRuntime {
		limit := cfg.maxTurns
		if limit <= 0 {
			limit = agent.DefaultMaxTurns
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"model": cfg.model, "maxTurns": limit}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *printCatalog {
		if err := printCapabilities(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	prompt := strings.Join(flag.Args(), " ")
	if err := run(cfg, prompt); err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func envOr(def string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return def
}

// resolveRuntimeConfig 合并配置：环境变量/内置默认值 < TOML 配置文件 < 显式 CLI 参数。
func resolveRuntimeConfig(flags cliFlags, setFlags map[string]bool) (*runtimeConfig, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	home := config.HomeDir(userHome)
	rc := &runtimeConfig{
		baseURL:               envOr("https://api.openai.com/v1", "RELEAF_BASE_URL", "OPENAI_BASE_URL"),
		apiKey:                envOr("", "RELEAF_API_KEY", "OPENAI_API_KEY"),
		model:                 envOr("gpt-4o-mini", "RELEAF_MODEL", "OPENAI_MODEL"),
		workdir:               filepath.Join(home, "workspaces"),
		skillsDir:             filepath.Join(home, "skills"),
		maxTurns:              agent.DefaultMaxTurns,
		autoCompactTokens:     agent.DefaultAutoCompactTokens,
		autoCompactKeepRecent: agent.DefaultAutoCompactKeepRecent,
		streaming:             true,
		sessionDir:            filepath.Join(home, "sessions"),
	}

	// 配置文件路径：显式 -config > RELEAF_CONFIG > 用户配置。
	configPath := ""
	if setFlags["config"] {
		configPath = strings.TrimSpace(flags.configPath)
	}
	if configPath == "" {
		configPath = strings.TrimSpace(os.Getenv("RELEAF_CONFIG"))
	}
	if configPath == "" {
		configPath = filepath.Join(home, "config.toml")
		if _, err := os.Stat(configPath); os.IsNotExist(err) {
			configPath = ""
		} else if err != nil {
			return nil, err
		}
	}

	if configPath != "" {
		fileCfg, err := config.LoadFile(configPath)
		if err != nil {
			return nil, err
		}
		rc.configPath = configPath
		if err := applyFileConfig(rc, fileCfg); err != nil {
			return nil, err
		}
	}

	// 显式 CLI 参数覆盖配置文件。
	if setFlags["base-url"] {
		rc.baseURL = flags.baseURL
	}
	if setFlags["api-key"] {
		rc.apiKey = flags.apiKey
	}
	if setFlags["model"] {
		rc.model = flags.model
	}
	if setFlags["workdir"] {
		rc.workdir = flags.workdir
	}
	if setFlags["max-turns"] {
		rc.maxTurns = flags.maxTurns
	}
	if setFlags["auto-compact-tokens"] {
		rc.autoCompactTokens = flags.autoCompactTokens
	}
	if setFlags["stream"] {
		rc.streaming = flags.stream
	}
	if setFlags["system"] {
		rc.systemPrompt = flags.system
	}
	if setFlags["mcp-config"] {
		rc.mcpConfigPath = flags.mcpConfig
	}
	if setFlags["skills-dir"] {
		rc.skillsDir = flags.skillsDir
	}
	if setFlags["session"] {
		rc.sessionID = flags.sessionID
	}
	if setFlags["session-dir"] {
		rc.sessionDir = flags.sessionDir
	}
	if rc.sessionID == "" {
		rc.sessionID = strings.ToLower(rand.Text())
	}
	if err := session.ValidateID(rc.sessionID); err != nil {
		return nil, err
	}
	return rc, nil
}

func applyFileConfig(rc *runtimeConfig, fileCfg *config.File) error {
	rc.memory = fileCfg.Memory
	if strings.TrimSpace(fileCfg.Model) != "" {
		rc.model = strings.TrimSpace(fileCfg.Model)
	}

	provider, _, err := fileCfg.SelectedProvider()
	if err != nil {
		return err
	}
	if v := strings.TrimSpace(provider.BaseURL); v != "" {
		rc.baseURL = v
	}
	if v := strings.TrimSpace(provider.WireAPI); v != "" {
		rc.wireAPI = v
	}
	if provider.APIKey != "" {
		rc.apiKey = provider.APIKey
	} else if envName := provider.APIKeyEnvName(); envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			rc.apiKey = v
		}
	} else if strings.TrimSpace(provider.APIKeyFile) != "" {
		key, err := provider.LoadAPIKeyFromFile()
		if err != nil {
			return err
		}
		rc.apiKey = key
	}
	if provider.MaxTokens > 0 {
		rc.maxTokens = provider.MaxTokens
	}
	rc.temperature = provider.Temperature
	if len(provider.HTTPHeaders) > 0 {
		headers := make(map[string]string, len(provider.HTTPHeaders))
		for k, v := range provider.HTTPHeaders {
			headers[k] = v
		}
		rc.httpHeaders = headers
	}
	if v := strings.TrimSpace(provider.ReasoningEffort); v != "" {
		rc.reasoningEffort = v
	}
	if provider.MaxRetries != nil {
		if *provider.MaxRetries == 0 {
			// llm.OpenAIConfig 中 0 表示使用默认重试；负值表示关闭重试。
			rc.maxRetries = -1
		} else {
			rc.maxRetries = *provider.MaxRetries
		}
	}
	if provider.RetryBackoffMs != nil {
		rc.retryBackoffMs = *provider.RetryBackoffMs
	}
	rc.requestTimeoutSec = provider.RequestTimeoutSec

	a := fileCfg.Agent
	rc.task = fileCfg.Task
	if v := strings.TrimSpace(a.Workdir); v != "" {
		rc.workdir = v
	}
	if a.MaxTurns != nil {
		rc.maxTurns = *a.MaxTurns
	}
	if a.SubagentMaxTurns != nil {
		rc.subagentMaxTurns = *a.SubagentMaxTurns
	}
	if a.SubagentMaxDepth != nil {
		rc.subagentMaxDepth = *a.SubagentMaxDepth
	}
	if a.SubagentMaxConcurrent != nil {
		rc.subagentMaxConcurrent = *a.SubagentMaxConcurrent
	}
	if v := strings.TrimSpace(a.SubagentReasoningEffort); v != "" {
		rc.subagentReasoning = v
	}
	if a.AutoCompactTokens != nil {
		rc.autoCompactTokens = *a.AutoCompactTokens
	}
	if a.AutoCompactKeepRecent != nil {
		rc.autoCompactKeepRecent = *a.AutoCompactKeepRecent
	}
	if a.Stream != nil {
		rc.streaming = *a.Stream
	}
	if strings.TrimSpace(a.SystemPrompt) != "" {
		rc.systemPrompt = a.SystemPrompt
	}
	if v := strings.TrimSpace(a.SkillsDir); v != "" {
		rc.skillsDir = v
	}
	if v := strings.TrimSpace(a.Session); v != "" {
		rc.sessionID = v
	}
	if v := strings.TrimSpace(a.SessionDir); v != "" {
		rc.sessionDir = v
	}

	names := make([]string, 0, len(fileCfg.MCPServers))
	for name := range fileCfg.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := fileCfg.MCPServers[name]
		hidden := make(map[string]map[string]string, len(s.Tools))
		for n, t := range s.Tools {
			hidden[n] = t.HiddenParams
		}
		rc.mcpServers = append(rc.mcpServers, mcpServerEntry{
			hiddenParams: hidden,
			config: mcp.ServerConfig{
				Name:    name,
				Command: s.Command,
				Args:    s.Args,
				Env:     s.EnvList(),
				Dir:     s.Dir,
			},
			deferred:       s.Deferred,
			startupTimeout: time.Duration(s.StartupTimeoutSec) * time.Second,
			toolTimeout:    time.Duration(s.ToolTimeoutSec) * time.Second,
		})
	}
	return nil
}

func prepareWorkspace(root, id string) (string, error) {
	if err := session.ValidateID(id); err != nil {
		return "", err
	}
	dir, err := filepath.Abs(filepath.Join(root, id))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("会话工作目录 %q 不是独立目录", dir)
	}
	return dir, nil
}

func run(cfg *runtimeConfig, prompt string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := session.Open(cfg.sessionDir)
	if err != nil {
		return err
	}
	defer store.Close()
	lease, err := store.TryAcquire(cfg.sessionID)
	if err != nil {
		return err
	}
	defer lease.Close()
	absWorkdir, err := prepareWorkspace(cfg.workdir, cfg.sessionID)
	if err != nil {
		return fmt.Errorf("创建工作目录失败: %w", err)
	}
	fmt.Fprintf(os.Stderr, "[会话] %s；工作目录: %s\n", cfg.sessionID, absWorkdir)
	if cfg.configPath != "" {
		fmt.Fprintf(os.Stderr, "[配置] 已加载 %s（模型: %s）\n", cfg.configPath, cfg.model)
	}

	systemPrompt := cfg.systemPrompt
	if strings.TrimSpace(systemPrompt) == "" {
		systemPrompt = agent.DefaultSystemPrompt(absWorkdir)
	}

	llmCfg := llm.OpenAIConfig{
		BaseURL:            cfg.baseURL,
		APIKey:             cfg.apiKey,
		Model:              cfg.model,
		WireAPI:            cfg.wireAPI,
		ExtraHeaders:       cfg.httpHeaders,
		DefaultMaxTokens:   cfg.maxTokens,
		DefaultTemperature: cfg.temperature,
		ReasoningEffort:    cfg.reasoningEffort,
		MaxRetries:         cfg.maxRetries,
		RequestTimeout:     time.Duration(cfg.requestTimeoutSec) * time.Second,
	}
	if cfg.retryBackoffMs > 0 {
		llmCfg.RetryBackoff = time.Duration(cfg.retryBackoffMs) * time.Millisecond
	}
	client := llm.NewOpenAIClient(llmCfg)

	reg := tool.NewRegistry()
	if err := builtin.RegisterAll(reg, absWorkdir); err != nil {
		return err
	}
	mgr := contextmgr.New()
	if blobDir, err := store.BlobDir(cfg.sessionID); err == nil {
		mgr.SetBlobDir(blobDir)
	}
	for _, t := range contextmgr.ToolsInWorkdir(mgr, absWorkdir) {
		if err := reg.Register(t); err != nil {
			return err
		}
	}

	// 发现并按需加载 skills
	skillsRoot := strings.TrimSpace(cfg.skillsDir)
	skillSet, err := skill.Discover(skillsRoot)
	if err != nil {
		return fmt.Errorf("加载 skills 失败: %w", err)
	}
	if skillSet.Len() > 0 {
		if section := skillSet.PromptSection(); section != "" {
			systemPrompt = strings.TrimRight(systemPrompt, "\n") + "\n\n" + section
		}
		if err := skill.RegisterTools(reg, skillSet); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "[Skills] 已发现 %d 个 skill: %s（目录: %s）\n", skillSet.Len(), strings.Join(skillSet.Names(), ", "), skillsRoot)
	}

	// 接入 MCP server（TOML [mcp_servers] 与兼容旧版 JSON 配置合并）
	mcpEntries, err := loadAllMCPServers(cfg)
	if err != nil {
		return err
	}
	var mcpClients []*mcp.Client
	var prefs *preference.Store
	memory := resolveMemory(cfg.memory, mcpEntries)
	if memory.PreferencesFile != "" {
		prefs = &preference.Store{Path: memory.PreferencesFile, Project: strings.TrimSpace(os.Getenv("RELEAF_MEMORY_PROJECT"))}
	}
	var readFacts facts.Search
	if b := memory.Facts; b != nil && b.Backend == "mem0" {
		readFacts = facts.Mem0(b.BaseURL, b.UserID, b.APIKeyEnv)
	}
	memoryMode := strings.TrimSpace(os.Getenv("RELEAF_MEMORY_MODE"))
	switch memoryMode {
	case "", "hybrid", "direct", "recent":
	default:
		return fmt.Errorf("未知 RELEAF_MEMORY_MODE %q", memoryMode)
	}
	defer func() {
		for _, c := range mcpClients {
			_ = c.Close()
		}
	}()
	started := startMCPServers(ctx, mcpEntries, absWorkdir)
	for _, res := range started {
		if res.client != nil {
			mcpClients = append(mcpClients, res.client)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, res := range started {
		entry := res.entry
		if res.startErr != nil {
			fmt.Fprintf(os.Stderr, "[MCP] server %s 连接失败，已跳过：%v\n", entry.config.Name, res.startErr)
			continue
		}
		if res.listErr != nil {
			fmt.Fprintf(os.Stderr, "[MCP] server %s 获取工具列表失败，已跳过：%v\n", entry.config.Name, res.listErr)
			continue
		}
		before := len(reg.Specs())
		opts := mcp.RegisterOptions{Deferred: entry.deferred, ToolTimeout: entry.toolTimeout, HiddenParams: entry.hiddenParams}
		if err := mcp.RegisterToolInfos(reg, res.client, entry.config.Name, res.tools, opts); err != nil {
			_ = res.client.Close()
			fmt.Fprintf(os.Stderr, "[MCP] server %s 注册工具失败，已跳过：%v\n", entry.config.Name, err)
			continue
		}
		if b := memory.Facts; b != nil && b.Backend == "official_mcp" && b.Server == entry.config.Name && reg.Has(mcp.ToolPrefix(b.Server)+"open_nodes") {
			readFacts = facts.Official(res.client, b.Server, b.UserID, entry.toolTimeout)
		}
		if entry.deferred {
			fmt.Fprintf(os.Stderr, "[MCP] 已连接 server %s（工具按需加载）\n", entry.config.Name)
		} else {
			fmt.Fprintf(os.Stderr, "[MCP] 已连接 server %s（%d 个工具）\n", entry.config.Name, len(reg.Specs())-before)
		}
	}

	// 启用子 Agent 下发能力（delegate_task）：子 Agent 默认共享主 Agent 的工具与 skill 范围
	if memory.Facts != nil && readFacts == nil {
		fmt.Fprintln(os.Stderr, "[记忆] 配置的事实查询服务不可用，本地偏好仍按独立配置加载。")
	}
	var subagentEventSink func(agent.Event)
	subClient := client
	if cfg.subagentReasoning != "" && cfg.subagentReasoning != cfg.reasoningEffort {
		subLLMCfg := llmCfg
		subLLMCfg.ReasoningEffort = cfg.subagentReasoning
		subClient = llm.NewOpenAIClient(subLLMCfg)
	}
	subMaxTurns := cfg.subagentMaxTurns
	if subMaxTurns <= 0 {
		subMaxTurns = min(cfg.maxTurns, subagent.DefaultSubagentMaxTurns)
	}
	subMgr, err := subagent.NewManager(subagent.Options{
		Preferences: prefs, Facts: readFacts,
		Client:                subClient,
		Registry:              reg,
		SkillPrompt:           skillSet.PromptSection(),
		Workdir:               absWorkdir,
		MaxTurns:              subMaxTurns,
		MaxDepth:              cfg.subagentMaxDepth,
		MaxConcurrent:         cfg.subagentMaxConcurrent,
		AutoCompactTokens:     cfg.autoCompactTokens,
		AutoCompactKeepRecent: cfg.autoCompactKeepRecent,
		Streaming:             cfg.streaming,
		OnEvent: func(ev agent.Event) {
			if subagentEventSink != nil {
				subagentEventSink(ev)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("初始化子 Agent 管理器失败: %w", err)
	}
	if err := subMgr.Register(reg); err != nil {
		return err
	}
	if section := subMgr.PromptSection(); section != "" {
		systemPrompt = strings.TrimRight(systemPrompt, "\n") + "\n\n" + section
	}
	fmt.Fprintf(os.Stderr, "[Subagent] 已启用子 Agent 下发：%s\n", strings.Join(subMgr.TypeNames(), ", "))

	// 会话持久化
	saved, _, err := store.LoadState(cfg.sessionID)
	if err != nil {
		return fmt.Errorf("读取会话状态失败: %w", err)
	}

	printer := &eventPrinter{out: os.Stdout, errOut: os.Stderr}
	onEvent := func(ev agent.Event) {
		if ev.Type == agent.EventUserMessage && ev.AgentID == "" {
			ev.Model = cfg.model
		}
		// 子 Agent 的内部事件只写入会话轨迹，不直接混入主 Agent 的终端输出。
		if ev.AgentID == "" {
			printer.handle(ev)
		}
		// 流式逐字增量仅用于终端实时显示，完整正文与思考内容由 assistant_message 统一落盘，避免日志暴涨与高频写盘。
		if ev.Type == agent.EventReasoningDelta || ev.Type == agent.EventTextDelta {
			return
		}
		if err := store.AppendEvent(cfg.sessionID, ev); err != nil {
			fmt.Fprintln(os.Stderr, "写入会话事件失败:", err)
		}
	}
	subagentEventSink = onEvent
	var ag *agent.Agent
	save := func() error {
		data, err := ag.Snapshot()
		if err != nil {
			return err
		}
		return store.SaveState(cfg.sessionID, data)
	}
	var taskOpts *agent.TaskOptions
	if cfg.task != nil {
		taskOpts = &agent.TaskOptions{}
	}
	ag = agent.New(client, reg, mgr, agent.Options{
		Preferences: prefs,
		MemoryMode:  memoryMode, RetrieveMemory: subMgr.Retrieve, HasFactSource: readFacts != nil,
		Checkpoint:            save,
		Task:                  taskOpts,
		SystemPrompt:          systemPrompt,
		MaxTurns:              cfg.maxTurns,
		AutoCompactTokens:     cfg.autoCompactTokens,
		AutoCompactKeepRecent: cfg.autoCompactKeepRecent,
		Streaming:             cfg.streaming,
		OnEvent:               onEvent,
	})
	if saved != nil {
		if err := ag.Restore(saved); err != nil {
			return fmt.Errorf("恢复会话状态失败: %w", err)
		}
		fmt.Fprintf(os.Stderr, "[会话] 已恢复 %s（当前上下文 %d 条消息）\n", cfg.sessionID, mgr.Stats().Messages)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// 交互模式
	if prompt == "" && isTerminal(os.Stdin) {
		fmt.Printf("Releaf 交互模式（模型: %s，工作目录: %s）。输入 exit 或 Ctrl+D 退出。\n", cfg.model, absWorkdir)
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for {
			fmt.Print("\n你> ")
			if !scanner.Scan() {
				fmt.Println()
				break
			}
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if line == "exit" || line == "quit" {
				break
			}
			if _, err := ag.Run(ctx, line); err != nil {
				if ctx.Err() != nil {
					break
				}
				fmt.Fprintln(os.Stderr, "执行出错:", err)
			}
			if err := save(); err != nil {
				return err
			}
		}
		return save()
	}

	if prompt == "" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = strings.TrimSpace(string(data))
	}
	if prompt == "" {
		return fmt.Errorf("没有输入任务内容：请通过命令行参数或标准输入提供 prompt")
	}
	_, runErr := ag.Run(ctx, prompt)
	if err := save(); err != nil {
		return err
	}
	return runErr
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func loadAllMCPServers(cfg *runtimeConfig) ([]mcpServerEntry, error) {
	entries := append([]mcpServerEntry(nil), cfg.mcpServers...)
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := strings.TrimSpace(e.config.Name)
		if name == "" {
			return nil, fmt.Errorf("MCP server 名称不能为空")
		}
		if seen[name] {
			return nil, fmt.Errorf("MCP server 名称 %q 重复", name)
		}
		seen[name] = true
	}
	if strings.TrimSpace(cfg.mcpConfigPath) != "" {
		legacy, err := loadMCPConfig(cfg.mcpConfigPath)
		if err != nil {
			return nil, err
		}
		for _, s := range legacy {
			name := strings.TrimSpace(s.Name)
			if name == "" {
				return nil, fmt.Errorf("MCP 配置 %s 中存在空的 server name", cfg.mcpConfigPath)
			}
			if seen[name] {
				return nil, fmt.Errorf("MCP server 名称 %q 在配置文件与 -mcp-config 中重复", name)
			}
			seen[name] = true
			s.Name = name
			entries = append(entries, mcpServerEntry{config: s})
		}
	}
	return entries, nil
}

func loadMCPConfig(path string) ([]mcp.ServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 MCP 配置失败: %w", err)
	}
	var cfg struct {
		Servers []mcp.ServerConfig `json:"servers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("解析 MCP 配置失败: %w", err)
	}
	return cfg.Servers, nil
}

type eventPrinter struct {
	streaming      bool
	out            io.Writer
	errOut         io.Writer
	reasoningShown bool
	textShown      bool
	lineOpen       bool
}

func (p *eventPrinter) closeLine() {
	if p.lineOpen {
		fmt.Fprintln(p.out)
		p.lineOpen = false
	}
}

func (p *eventPrinter) handle(ev agent.Event) {
	switch ev.Type {
	case agent.EventTaskState:
		p.closeLine()
		fmt.Fprintf(p.out, "[任务] %s；累计 %d 轮；%s\n", ev.Task.Status, ev.Task.Turns, ev.Task.Reason)
	case agent.EventTurnStart:
		p.closeLine()
		p.reasoningShown = false
		p.textShown = false
		fmt.Fprintf(p.out, "\n[轮次 %d]\n", ev.Turn)
	case agent.EventReasoningDelta:
		if !p.reasoningShown {
			fmt.Fprint(p.out, "[思考] ")
			p.reasoningShown = true
			p.lineOpen = true
		}
		fmt.Fprint(p.out, ev.Text)
	case agent.EventTextDelta:
		if p.reasoningShown && !p.textShown {
			p.closeLine()
		}
		if !p.textShown {
			fmt.Fprint(p.out, "[助手] ")
			p.textShown = true
			p.lineOpen = true
		}
		fmt.Fprint(p.out, ev.Text)
	case agent.EventAssistantMessage:
		if !p.streaming && ev.Text != "" {
			p.closeLine()
			fmt.Fprintf(p.out, "[助手] %s\n", ev.Text)
		}
	case agent.EventBatchRejected:
		p.closeLine()
		fmt.Fprintf(p.errOut, "[工具批次被拒绝] %s\n", ev.Reason)
	case agent.EventToolStart:
		p.closeLine()
		p.reasoningShown = false
		p.textShown = false
		fmt.Fprintf(p.out, "[工具调用] %s %s\n", ev.ToolName, truncateDisplay(ev.Arguments, 400))
	case agent.EventToolEnd:
		p.closeLine()
		flag := ""
		if ev.IsError {
			flag = " [失败]"
		}
		fmt.Fprintf(p.out, "[工具结果] %s (%dms)%s %s\n", ev.ToolName, ev.DurationMs, flag, truncateDisplay(ev.Result, 800))
	case agent.EventContextChanged:
		p.closeLine()
		p.printContextEvent(ev)
	case agent.EventAutoCompactFailed:
		p.closeLine()
		fmt.Fprintf(p.errOut, "[自动压缩失败] %s\n", ev.Error)
	case agent.EventDone:
		p.closeLine()
		usage := "tokens 未知"
		if ev.Usage != nil && (ev.Usage.TotalTokens > 0 || ev.Usage.PromptTokens > 0 || ev.Usage.CompletionTokens > 0) {
			if ev.Usage.CachedTokens > 0 {
				usage = fmt.Sprintf("tokens prompt=%d (cached=%d) completion=%d total=%d", ev.Usage.PromptTokens, ev.Usage.CachedTokens, ev.Usage.CompletionTokens, ev.Usage.TotalTokens)
			} else {
				usage = fmt.Sprintf("tokens prompt=%d completion=%d total=%d", ev.Usage.PromptTokens, ev.Usage.CompletionTokens, ev.Usage.TotalTokens)
			}
		}
		fmt.Fprintf(p.out, "[完成] 共 %d 轮，%s\n", ev.Turns, usage)
	}
}

type mcpStartResult struct {
	entry    mcpServerEntry
	client   *mcp.Client
	tools    []mcp.ToolInfo
	startErr error
	listErr  error
}

// startMCPServers 并发启动所有配置的 MCP server 并拉取工具清单，返回顺序与 entries 一致以保持工具注册顺序确定。
func startMCPServers(ctx context.Context, entries []mcpServerEntry, absWorkdir string) []mcpStartResult {
	results := make([]mcpStartResult, len(entries))
	if len(entries) == 0 {
		return results
	}
	var wg sync.WaitGroup
	wg.Add(len(entries))
	for i, entry := range entries {
		if entry.config.Dir == "" {
			entry.config.Dir = absWorkdir
		}
		results[i].entry = entry
		go func(idx int, e mcpServerEntry) {
			defer wg.Done()
			timeout := e.startupTimeout
			if timeout <= 0 {
				timeout = 15 * time.Second
			}
			startCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			c, err := mcp.Start(startCtx, e.config)
			if err != nil {
				results[idx].startErr = err
				return
			}
			infos, err := c.ListTools(startCtx)
			if err != nil {
				_ = c.Close()
				results[idx].listErr = err
				return
			}
			results[idx].client = c
			results[idx].tools = infos
		}(i, entry)
	}
	wg.Wait()
	return results
}

func (p *eventPrinter) printContextEvent(ev agent.Event) {
	fmt.Fprintf(p.out, "[上下文] %s：工作消息 %d → %d，估算 token %d → %d（可恢复版本 %d）\n", ev.Action, ev.MessagesBefore, ev.MessagesAfter, ev.TokensBefore, ev.TokensAfter, ev.ViewVersion)
}

func truncateDisplay(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", "\\n")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
