package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elevenlj/iris/internal/httpapi"
	"github.com/elevenlj/iris/internal/session"
	"github.com/elevenlj/iris/internal/store"
)

var version = "dev"

const (
	defaultLarkDefaultSessionName          = "默认会话"
	defaultLarkSessionChatPrefix           = "Iris · "
	defaultLarkIgnoreMessagePrefix         = "/i"
	defaultLarkAutoSummaryPrompt           = session.DefaultLarkAutoSummaryPrompt
	defaultFastWaitingTransitionMs         = 5000
	defaultConservativeWaitingTransitionMs = 5000
	defaultLarkAutoRefreshIntervalMs       = 5000
	defaultHeadlessSnapshotTimeoutMs       = 10000
	defaultLarkNotifyMaxLines              = 200
	defaultLarkNotifyFallbackTailLines     = 100
	runtimeLogicVersion                    = "startup-fallback-ordinary-round-v1"
)

var defaultLarkNotifyDropLineRules = session.LarkNotifyDropLineRules{
	{Title: "空行", Pattern: `^\s*$`},
	{Title: "横线", Pattern: `^\s*[-‐-‒–—―─━═]{3,}\s*$`},
	{Title: "Codex 工具执行过程", Pattern: `^\s*[•⏺]\s+(?:Ran|Waited|Explored|Edited?|Wrote|Read|Searched|Listed|Fetched|Viewed|Inspected|Created|Deleted|Moved|Copied|Executed|Called|Opened|Downloaded|Uploaded|Patched|Applied|Bash)\b.*`, Kind: "block_head", Action: "drop_block"},
	{Pattern: `^(.*)Worked for.*?(─+)$`},
	{Pattern: `^─{1,}.*`},
	{Pattern: `^\s*✶\s+Generating\b.*`, Kind: "block_head", Action: "drop_block"},
	{Pattern: `^[╭╮╰╯│─▐▛▜▝▘ ]+$`},
	{Pattern: `^\s*[▐▛▜▝▘█▙▟▚▞]+\s*$`},
	{Pattern: `[╭╮╰╯│─]`},
	{Pattern: `^\s*$`},
	{Pattern: `^(Welcome back|Tips|What's new|Run |\/usage|\/diff|\/release-notes|deepseek-v4-pro|~\/)`},
	{Title: "Codex 启动提示与 MCP 错误", Pattern: `^\s*(?:Tip:|⚠ MCP (?:client.*failed to start|startup incomplete)).*`, Kind: "block_head", Action: "drop_block"},
}

type Config struct {
	BotSystemPrompt                 string                                `json:"-"`
	DashboardURL                    string                                `json:"dashboard_url,omitempty"`
	Bots                            []httpapi.BotConfig                   `json:"bots"`
	Port                            string                                `json:"port"`
	AutoStartEnabled                bool                                  `json:"auto_start_enabled"`
	LarkAppID                       string                                `json:"lark_app_id"`
	LarkAppSecret                   string                                `json:"lark_app_secret"`
	LarkNotifyReceiveID             string                                `json:"lark_notify_receive_id"`
	LarkMentionEnabled              bool                                  `json:"lark_mention_enabled"`
	LarkDefaultSessionName          string                                `json:"lark_default_session_name"`
	LarkSessionChatPrefix           string                                `json:"lark_session_chat_prefix"`
	LarkIgnoreMessagePrefix         string                                `json:"lark_ignore_message_prefix"`
	LarkAutoSummaryPrompt           string                                `json:"lark_auto_summary_prompt"`
	FastWaitingTransitionMs         int                                   `json:"fast_waiting_transition_ms"`
	ConservativeWaitingTransitionMs int                                   `json:"conservative_waiting_transition_ms"`
	LarkAutoRefreshIntervalMs       int                                   `json:"lark_auto_refresh_interval_ms"`
	HeadlessSnapshotTimeoutMs       int                                   `json:"headless_snapshot_timeout_ms"`
	LarkNotifyMaxLines              int                                   `json:"lark_notify_max_lines"`
	LarkNotifyFallbackTailLines     int                                   `json:"lark_notify_fallback_tail_lines"`
	LarkNotifyMergeWrappedLines     bool                                  `json:"lark_notify_merge_wrapped_lines"`
	LarkNotifyDropLineRules         session.LarkNotifyDropLineRules       `json:"lark_notify_drop_line_patterns"`
	SessionPreStartCommand          string                                `json:"session_pre_start_command"`
	SessionStartPresets             map[string]session.SessionStartPreset `json:"session_start_presets"`
	SessionNamePresets              map[string]session.SessionStartPreset `json:"session_name_presets"`
	LarkCustomShortcuts             []session.LarkCustomShortcut          `json:"lark_custom_shortcuts"`
	OnboardingCompleted             bool                                  `json:"onboarding_completed"`
	Agents                          []session.AgentConfig                 `json:"agents,omitempty"`
	DefaultAgentID                  string                                `json:"default_agent_id,omitempty"`
	AgentName                       string                                `json:"agent_name"`
	AgentKind                       string                                `json:"agent_kind"`
	AgentCommand                    string                                `json:"agent_command"`
	DefaultWorkspaceDir             string                                `json:"default_workspace_dir"`
	WorkspaceOptions                []session.WorkspaceOption             `json:"workspace_options"`
	SettingsPasswordHash            string                                `json:"settings_password_hash,omitempty"`
	SettingsPasswordSkipped         bool                                  `json:"settings_password_skipped,omitempty"`
	SettingsAuthVersion             int64                                 `json:"settings_auth_version,omitempty"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if session.IsAntigravityStopInvocation(os.Args[1:]) {
		if err := session.RunAntigravityStopHook(os.Stdin); err != nil {
			log.Printf("Antigravity Stop callback failed: %v", err)
		}
		fmt.Println("{}")
		return nil
	}
	if session.IsCodexNotifyInvocation(os.Args[1:]) {
		if err := session.RunCodexNotify(os.Args[2:]); err != nil {
			log.Printf("Codex notify callback failed: %v", err)
		}
		return nil
	}
	if session.IsClaudeStopInvocation(os.Args[1:]) {
		if err := session.RunClaudeStopHook(os.Stdin); err != nil {
			log.Printf("Claude Stop callback failed: %v", err)
		}
		return nil
	}
	interactive := false
	if info, err := os.Stdin.Stat(); err == nil {
		interactive = info.Mode()&os.ModeCharDevice != 0
	}
	if handled, err := handleServiceCommand(os.Args[1:], os.Stdin, os.Stdout, defaultDataDir(), interactive); handled {
		return err
	}
	opts, err := parseStartupOptions(os.Args[1:])
	if err != nil {
		return err
	}
	if opts.Version {
		fmt.Printf("iris %s\n", version)
		return nil
	}
	if opts.InstallAgentHooks {
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		if err := session.EnsureAgentCompletionHooks(executable); err != nil {
			return err
		}
		fmt.Println("Iris Agent hooks and Feishu context skills installed.")
		return nil
	}
	controlDir := defaultDataDir()
	requestedPort := opts.Port
	if requestedPort == "" {
		requestedPort = strings.TrimSpace(os.Getenv("PORT"))
	}
	dataDir := instanceDataDir(controlDir, requestedPort)
	if _, err := enterRuntimeDir(dataDir); err != nil {
		return err
	}
	configPath := configPathForDataDir(opts.ConfigDir, dataDir)
	if err := ensureConfigFile(configPath); err != nil {
		return err
	}
	cfg := loadConfig(configPath)
	cfg, waitingTransitionChanged := migrateWaitingTransitionDefaults(cfg)
	cfg, agentConfigChanged := migrateAgentDefinitions(cfg)
	updated, autoSelected := autoSelectFirstUseAgent(cfg, session.DetectAvailableAgentOptions(cfg.Agents...))
	if autoSelected {
		cfg = updated
	}
	if waitingTransitionChanged || agentConfigChanged || autoSelected {
		if err := writeConfigFile(configPath, cfg); err != nil {
			return err
		}
	}
	if opts.ResetSettingsPassword {
		cfg.SettingsPasswordHash = ""
		cfg.SettingsPasswordSkipped = false
		cfg.SettingsAuthVersion++
		if err := writeConfigFile(configPath, cfg); err != nil {
			return err
		}
		fmt.Println("Iris 设置密码已重置，请重新打开设置页完成安全初始化。")
		return nil
	}
	if opts.Port != "" {
		cfg.Port = opts.Port
	}
	dbPath := env("AGENT_MONITOR_DB", dbPathInDataDir(dataDir))
	uploadsDir := env("AGENT_MONITOR_UPLOADS_DIR", uploadsDirInDataDir(dataDir))
	logDir := env("AGENT_MONITOR_LOG_DIR", logDirInDataDir(dataDir))
	_ = os.MkdirAll(filepath.Dir(dbPath), 0o755)
	_ = os.MkdirAll(uploadsDir, 0o755)
	_ = os.MkdirAll(logDir, 0o755)
	logFile, err := os.OpenFile(filepath.Join(logDir, "iris.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Printf("failed to open log file: %v", err)
	} else {
		defer logFile.Close()
		log.SetOutput(io.MultiWriter(os.Stderr, logFile))
		log.Printf("logging to %s", filepath.Join(logDir, "iris.log"))
	}
	wd, _ := os.Getwd()
	log.Printf("iris runtime_logic=%s pid=%d cwd=%s", runtimeLogicVersion, os.Getpid(), wd)
	executable, executableErr := os.Executable()
	if executableErr != nil {
		log.Printf("failed to resolve Iris executable for Codex notify: %v", executableErr)
	} else if err := session.EnsureAgentCompletionHooks(executable); err != nil {
		log.Printf("failed to install Agent completion hooks: %v", err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if sessions, listErr := st.ListSessions(context.Background()); listErr != nil {
		log.Printf("startup Agent upgrade skipped: cannot list sessions: %v", listErr)
	} else {
		configuredAgent := defaultAgentConfig(cfg)
		for _, result := range session.UpgradeAgentCLIsOnStartup(context.Background(), sessions, configuredAgent) {
			if result.Err != nil {
				log.Printf("startup Agent upgrade failed agent=%s: %v output=%q", result.Kind, result.Err, result.Output)
				continue
			}
			log.Printf("startup Agent upgrade completed agent=%s before=%q after=%q", result.Kind, result.BeforeVersion, result.AfterVersion)
		}
	}

	notifier := session.NewLarkAppNotifier(cfg.LarkAppID, cfg.LarkAppSecret, cfg.LarkNotifyReceiveID, cfg.LarkMentionEnabled)
	notifier.SetCustomShortcuts(cfg.LarkCustomShortcuts)
	headless := newHeadlessBrowserManager(cfg.Port)
	defer headless.StopAll()
	mgr := session.NewManager(
		st,
		session.ShellLauncher{},
		session.WithNotifier(notifier),
		session.WithIsolatedMessageRegistry(),
		session.WithWaitingTransitionDelays(
			time.Duration(cfg.FastWaitingTransitionMs)*time.Millisecond,
			time.Duration(cfg.ConservativeWaitingTransitionMs)*time.Millisecond,
		),
		session.WithAutoRefreshInterval(time.Duration(cfg.LarkAutoRefreshIntervalMs)*time.Millisecond),
		session.WithHeadlessSnapshotTimeout(time.Duration(cfg.HeadlessSnapshotTimeoutMs)*time.Millisecond),
		session.WithBrowserNeeded(headless.Ensure),
		session.WithBrowserActive(headless.Stop),
		session.WithBrowserStopped(headless.Stop),
		session.WithPreStartCommand(cfg.SessionPreStartCommand),
		session.WithRecoveryBaseDir(filepath.Join(dataDir, "data", "sessions")),
		session.WithAgentTurnHookURL("http://127.0.0.1:"+cfg.Port),
		session.WithSessionEnded(func(sessionID string) {
			headless.Stop(sessionID)
			_ = os.RemoveAll(filepath.Join(uploadsDir, sessionID))
		}),
	)
	mgr.SetDefaultWorkspaceDir(cfg.DefaultWorkspaceDir)
	applyAgentLarkIdentity(cfg, mgr)
	dashboardPort := cfg.Port
	if err := mgr.SetDashboardURL(cfg.DashboardURL, func() string { return detectedDashboardURL(Config{Port: dashboardPort}) }); err != nil {
		return err
	}
	mgr.SetAgentConfig(defaultAgentConfig(cfg), cfg.WorkspaceOptions)
	mgr.SetAvailableAgentOptions(session.DetectAvailableAgentOptions(cfg.Agents...))

	bridge := session.NewLarkReplyBridge(cfg.LarkAppID, cfg.LarkAppSecret, mgr, uploadsDir)
	bridge.SetDefaultStartSessionName(cfg.LarkDefaultSessionName)
	bridge.SetSessionChatPrefix(cfg.LarkSessionChatPrefix)
	bridge.SetIgnoreMessagePrefix(cfg.LarkIgnoreMessagePrefix)
	bridge.SetAutoSummaryPrompt(cfg.LarkAutoSummaryPrompt)
	bridge.SetStartPresets(cfg.SessionStartPresets)
	bridge.SetNamePresets(cfg.SessionNamePresets)
	bridge.SetCustomShortcuts(cfg.LarkCustomShortcuts)
	bridge.SetDeveloperOpenID(cfg.LarkNotifyReceiveID)
	bridge.SetWorkspaceOptions(cfg.WorkspaceOptions)
	if bridge.Available() {
		go func() {
			if err := bridge.Start(context.Background()); err != nil {
				log.Printf("lark reply bridge stopped: %v", err)
			}
		}()
	}

	configSvc := &appConfigService{path: configPath, cfg: &cfg, manager: mgr, bridge: bridge}
	srv := httpapi.NewServer(mgr, uploadsDir, configSvc)
	headless.authToken = srv.HeadlessToken()
	bots := newBotService(configSvc, srv, dataDir)
	bots.defaultStore, bots.defaultUploads = st, uploadsDir
	if err := bots.Start(); err != nil {
		return err
	}
	defer bots.Close()
	srv.SetBotService(bots)
	configSvc.bots = bots
	addr := ":" + cfg.Port
	httpSrv := &http.Server{Addr: addr, Handler: srv.Handler()}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	actualPort := listenerPort(listener.Addr(), cfg.Port)
	pageURL := startupBrowserURL(listener.Addr(), cfg)
	log.Printf("iris listening on %s", pageURL)
	record, err := newRuntimeRecord(actualPort, filepath.Dir(configPath))
	if err != nil {
		_ = listener.Close()
		return err
	}
	shutdownCh := make(chan struct{}, 1)
	srv.SetRuntimeControl(record.InstanceID, record.Token, record.Version, record.PID, func() {
		select {
		case shutdownCh <- struct{}{}:
		default:
		}
	}, bots.ConnectionStatuses)
	if err := registerRuntimeRecord(controlDir, record); err != nil {
		_ = listener.Close()
		return err
	}
	defer unregisterRuntimeRecord(controlDir, record)
	autoStart := autoStartSpec{Binary: record.Executable, Port: actualPort, ConfigDir: filepath.Dir(configPath), DataDir: controlDir}
	configSvc.autoStart = func(enabled bool) error { return setAutoStart(controlDir, enabled, autoStart) }
	if cfg.AutoStartEnabled {
		if err := ensureAutoStart(controlDir, autoStart); err != nil {
			log.Printf("failed to enable automatic startup: %v", err)
		}
	} else if err := setAutoStart(controlDir, false, autoStart); err != nil {
		log.Printf("failed to disable automatic startup: %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(listener)
	}()
	if !opts.NoOpen && !envBool("IRIS_NO_OPEN", false) {
		go func() {
			if err := openBrowserURL(pageURL); err != nil {
				log.Printf("failed to open Iris page: %v", err)
			}
		}()
	}
	go bots.refreshAppNames()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, interruptSignals()...)
	defer signal.Stop(sigCh)
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case sig := <-sigCh:
		log.Printf("iris stopping on signal %s", sig)
	case <-shutdownCh:
		log.Printf("iris stopping on local command")
	}
	headless.StopAll()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		return err
	}
	return nil
}

func migrateWaitingTransitionDefaults(cfg Config) (Config, bool) {
	if cfg.FastWaitingTransitionMs != 500 || cfg.ConservativeWaitingTransitionMs != 500 {
		return cfg, false
	}
	cfg.FastWaitingTransitionMs = defaultFastWaitingTransitionMs
	cfg.ConservativeWaitingTransitionMs = defaultConservativeWaitingTransitionMs
	return cfg, true
}

func listenerPort(addr net.Addr, fallback string) string {
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.Port > 0 {
		return strconv.Itoa(tcp.Port)
	}
	return strings.TrimSpace(fallback)
}

func startupBrowserURL(addr net.Addr, cfg Config) string {
	cfg.Port = listenerPort(addr, cfg.Port)
	if target := dashboardURLForConfig(cfg); target != "" {
		return strings.TrimRight(target, "/") + "/"
	}
	return "http://localhost:" + cfg.Port + "/"
}

func openBrowserURL(target string) error {
	name, args, err := browserOpenCommand(runtime.GOOS, target)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func browserOpenCommand(goos, target string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "open", []string{target}, nil
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", target}, nil
	case "linux":
		return "xdg-open", []string{target}, nil
	default:
		return "", nil, fmt.Errorf("browser auto-open is unsupported on %s", goos)
	}
}

type startupOptions struct {
	Port                  string
	ConfigDir             string
	Version               bool
	ResetSettingsPassword bool
	InstallAgentHooks     bool
	NoOpen                bool
}

func parseStartupOptions(args []string) (startupOptions, error) {
	var opts startupOptions
	fs := flag.NewFlagSet("iris", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.Port, "port", "", "HTTP listen port")
	fs.StringVar(&opts.Port, "p", "", "HTTP listen port")
	fs.StringVar(&opts.ConfigDir, "config-dir", "", "config file directory")
	fs.BoolVar(&opts.Version, "version", false, "print version")
	fs.BoolVar(&opts.Version, "v", false, "print version")
	fs.BoolVar(&opts.ResetSettingsPassword, "reset-settings-password", false, "reset the local settings password")
	fs.BoolVar(&opts.InstallAgentHooks, "install-agent-hooks", false, "install Codex and Claude completion hooks")
	fs.BoolVar(&opts.NoOpen, "no-open", false, "do not open the browser")
	if err := fs.Parse(args); err != nil {
		return startupOptions{}, err
	}
	opts.ConfigDir = strings.TrimSpace(opts.ConfigDir)
	if opts.ConfigDir != "" {
		abs, err := filepath.Abs(opts.ConfigDir)
		if err != nil {
			return startupOptions{}, err
		}
		opts.ConfigDir = abs
	}
	if fs.NArg() > 0 {
		return startupOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	return opts, nil
}

func loadConfig(path string) Config {
	cfg := defaultConfig()
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	cfg.Port = env("PORT", cfg.Port)
	if cfg.Bots != nil {
		// The saved default bot owns the root bridge, not legacy fields or Agent env.
		cfg.LarkAppID, cfg.LarkAppSecret, cfg.LarkNotifyReceiveID = "", "", ""
		for _, bot := range cfg.Bots {
			if bot.ID == "default" {
				cfg.LarkAppID, cfg.LarkAppSecret, cfg.LarkNotifyReceiveID = bot.AppID, bot.AppSecret, bot.ReceiveID
				break
			}
		}
	} else if cfg.LarkAppID == "" && cfg.LarkAppSecret == "" {
		// Legacy environment bootstrap only; never mix or overwrite saved credentials.
		cfg.LarkAppID = os.Getenv("LARK_APP_ID")
		cfg.LarkAppSecret = os.Getenv("LARK_APP_SECRET")
		cfg.LarkNotifyReceiveID = env("LARK_NOTIFY_RECEIVE_ID", cfg.LarkNotifyReceiveID)
	}
	cfg.LarkDefaultSessionName = env("LARK_DEFAULT_SESSION_NAME", cfg.LarkDefaultSessionName)
	cfg.LarkSessionChatPrefix = env("LARK_SESSION_CHAT_PREFIX", cfg.LarkSessionChatPrefix)
	cfg.LarkIgnoreMessagePrefix = env("LARK_IGNORE_MESSAGE_PREFIX", cfg.LarkIgnoreMessagePrefix)
	cfg.LarkAutoSummaryPrompt = env("LARK_AUTO_SUMMARY_PROMPT", cfg.LarkAutoSummaryPrompt)
	cfg.SessionPreStartCommand = env("SESSION_PRE_START_COMMAND", cfg.SessionPreStartCommand)
	if v := os.Getenv("LARK_MENTION_ENABLED"); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			cfg.LarkMentionEnabled = parsed
		}
	}
	if v := os.Getenv("LARK_NOTIFY_MERGE_WRAPPED_LINES"); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			cfg.LarkNotifyMergeWrappedLines = parsed
		}
	}
	if v := os.Getenv("HEADLESS_SNAPSHOT_TIMEOUT_MS"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			cfg.HeadlessSnapshotTimeoutMs = parsed
		}
	}
	if cfg.FastWaitingTransitionMs <= 0 {
		cfg.FastWaitingTransitionMs = defaultFastWaitingTransitionMs
	}
	if cfg.ConservativeWaitingTransitionMs <= 0 {
		cfg.ConservativeWaitingTransitionMs = defaultConservativeWaitingTransitionMs
	}
	if cfg.LarkAutoRefreshIntervalMs <= 0 {
		cfg.LarkAutoRefreshIntervalMs = defaultLarkAutoRefreshIntervalMs
	}
	if cfg.HeadlessSnapshotTimeoutMs <= 0 {
		cfg.HeadlessSnapshotTimeoutMs = defaultHeadlessSnapshotTimeoutMs
	}
	if cfg.LarkNotifyMaxLines <= 0 {
		cfg.LarkNotifyMaxLines = defaultLarkNotifyMaxLines
	}
	if cfg.LarkNotifyFallbackTailLines <= 0 {
		cfg.LarkNotifyFallbackTailLines = defaultLarkNotifyFallbackTailLines
	}
	if strings.TrimSpace(cfg.LarkAutoSummaryPrompt) == "" {
		cfg.LarkAutoSummaryPrompt = defaultLarkAutoSummaryPrompt
	}
	if strings.TrimSpace(cfg.AgentKind) == "" || strings.TrimSpace(cfg.AgentCommand) == "" {
		if preset, ok := cfg.SessionStartPresets["999999"]; ok && len(preset.Commands) > 0 {
			cfg.AgentCommand = strings.TrimSpace(preset.Commands[len(preset.Commands)-1])
			if strings.Contains(strings.ToLower(cfg.AgentCommand), "codex") {
				cfg.AgentKind = "codex"
			} else if cfg.AgentCommand != "" {
				cfg.AgentKind = "custom"
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(cfg.AgentKind)) {
	case "codex":
		cfg.AgentName = "Codex"
		if cfg.DefaultAgentID == "codex-ark" {
			cfg.AgentName = session.CodexArkAgent().Name
		}
	case "claude":
		cfg.AgentName = "Claude Code"
	case "aiden":
		cfg.AgentName = "Aiden"
	case "aiden-codex":
		cfg.AgentName = "Aiden X Codex"
	case "aiden-claude":
		cfg.AgentName = "Aiden X Claude Code"
	case "traecli":
		cfg.AgentName = "TRAE CLI"
	case "antigravity":
		cfg.AgentName = "Antigravity CLI"
	case "custom":
		if strings.TrimSpace(cfg.AgentName) == "" {
			cfg.AgentName = "自定义 Agent"
		}
	}
	if cfg.SettingsAuthVersion <= 0 {
		cfg.SettingsAuthVersion = 1
	}
	if dir, err := validateDefaultWorkspaceDir(cfg.DefaultWorkspaceDir); err != nil {
		log.Printf("invalid default_workspace_dir: %v", err)
		cfg.DefaultWorkspaceDir = ""
	} else {
		cfg.DefaultWorkspaceDir = dir
	}
	cfg.LarkNotifyDropLineRules = mergeRequiredLarkNotifyDropLineRules(cfg.LarkNotifyDropLineRules)
	cfg.LarkSessionChatPrefix = normalizeLarkSessionChatPrefix(cfg.LarkSessionChatPrefix)
	session.SetLarkNotifyMaxLines(cfg.LarkNotifyMaxLines)
	session.SetLarkNotifyFallbackTailLines(cfg.LarkNotifyFallbackTailLines)
	session.SetLarkNotifyMergeWrappedLines(cfg.LarkNotifyMergeWrappedLines)
	if err := session.SetLarkNotifyDropLineRules(cfg.LarkNotifyDropLineRules.Rules()); err != nil {
		log.Printf("invalid lark_notify_drop_line_patterns: %v", err)
	}
	return cfg
}

func migrateAgentDefinitions(cfg Config) (Config, bool) {
	original, _ := json.Marshal(struct {
		Agents         []session.AgentConfig
		DefaultAgentID string
		AgentName      string
		AgentKind      string
		AgentCommand   string
	}{cfg.Agents, cfg.DefaultAgentID, cfg.AgentName, cfg.AgentKind, cfg.AgentCommand})

	agents := append([]session.AgentConfig(nil), cfg.Agents...)
	legacyKind := strings.ToLower(strings.TrimSpace(cfg.AgentKind))
	legacyCommand := strings.TrimSpace(cfg.AgentCommand)
	legacyCustomID := "custom"
	legacyCustomPresent := false
	for _, agent := range agents {
		if strings.EqualFold(agent.Kind, "custom") && strings.TrimSpace(agent.Command) == legacyCommand {
			legacyCustomID, legacyCustomPresent = agent.ID, true
			break
		}
	}
	if legacyKind == "custom" && legacyCommand != "" && !legacyCustomPresent && agentConfigByID(agents, "custom").Command == "" {
		agents = append(agents, session.AgentConfig{ID: "custom", Name: strings.TrimSpace(cfg.AgentName), Kind: "custom", Command: legacyCommand})
	}
	if agentConfigByID(agents, "codex").ID == "" {
		agents = append([]session.AgentConfig{{ID: "codex", Name: "Codex", Kind: "codex", Command: session.CodexAgentCommand}}, agents...)
	}
	if agentConfigByID(agents, "claude").ID == "" {
		insertAt := 1
		if len(agents) < insertAt {
			insertAt = len(agents)
		}
		agents = append(agents, session.AgentConfig{})
		copy(agents[insertAt+1:], agents[insertAt:])
		agents[insertAt] = session.AgentConfig{ID: "claude", Name: "Claude Code", Kind: "claude", Command: session.ClaudeAgentCommand}
	}
	if agentConfigByID(agents, "aiden").ID == "" {
		insertAt := 2
		if len(agents) < insertAt {
			insertAt = len(agents)
		}
		agents = append(agents, session.AgentConfig{})
		copy(agents[insertAt+1:], agents[insertAt:])
		agents[insertAt] = session.AgentConfig{ID: "aiden", Name: "Aiden", Kind: "aiden", Command: session.AidenAgentCommand}
	}
	if agentConfigByID(agents, "aiden-codex").ID == "" {
		insertAt := 3
		if len(agents) < insertAt {
			insertAt = len(agents)
		}
		agents = append(agents, session.AgentConfig{})
		copy(agents[insertAt+1:], agents[insertAt:])
		agents[insertAt] = session.AgentConfig{ID: "aiden-codex", Name: "Aiden X Codex", Kind: "aiden-codex", Command: session.AidenCodexAgentCommand}
	}
	if agentConfigByID(agents, "aiden-claude").ID == "" {
		insertAt := 4
		if len(agents) < insertAt {
			insertAt = len(agents)
		}
		agents = append(agents, session.AgentConfig{})
		copy(agents[insertAt+1:], agents[insertAt:])
		agents[insertAt] = session.AgentConfig{ID: "aiden-claude", Name: "Aiden X Claude Code", Kind: "aiden-claude", Command: session.AidenClaudeAgentCommand}
	}
	if agentConfigByID(agents, "codex-ark").ID == "" {
		for i, agent := range agents {
			if strings.EqualFold(strings.TrimSpace(agent.ID), "codex") {
				agents = slices.Insert(agents, i+1, session.CodexArkAgent())
				break
			}
		}
	}
	if agentConfigByID(agents, "traecli").ID == "" {
		agents = append(agents, session.AgentConfig{ID: "traecli", Name: "TRAE CLI", Kind: "traecli", Command: session.TraeAgentCommand})
	}
	if agentConfigByID(agents, "antigravity").ID == "" {
		agents = append(agents, session.AgentConfig{ID: "antigravity", Name: "Antigravity CLI", Kind: "antigravity", Command: session.AntigravityAgentCommand})
	}
	normalized := make([]session.AgentConfig, 0, len(agents))
	seen := map[string]bool{}
	for _, agent := range agents {
		agent.ID = strings.ToLower(strings.TrimSpace(agent.ID))
		agent.Name = strings.TrimSpace(agent.Name)
		agent.Kind = strings.ToLower(strings.TrimSpace(agent.Kind))
		agent.Command = strings.TrimSpace(agent.Command)
		if agent.ID == "codex-ark" {
			agent = session.CodexArkAgent()
		} else if agent.ID == "codex" {
			agent.Name, agent.Kind, agent.Command = "Codex", "codex", session.CodexAgentCommand
		}
		if agent.ID == "claude" {
			agent.Name, agent.Kind, agent.Command = "Claude Code", "claude", session.ClaudeAgentCommand
		}
		if agent.ID == "aiden" {
			agent.Name, agent.Kind, agent.Command = "Aiden", "aiden", session.AidenAgentCommand
		}
		if agent.ID == "aiden-codex" {
			agent.Name, agent.Kind, agent.Command = "Aiden X Codex", "aiden-codex", session.AidenCodexAgentCommand
		}
		if agent.ID == "aiden-claude" {
			agent.Name, agent.Kind, agent.Command = "Aiden X Claude Code", "aiden-claude", session.AidenClaudeAgentCommand
		}
		if agent.ID == "traecli" {
			agent.Name, agent.Kind, agent.Command = "TRAE CLI", "traecli", session.TraeAgentCommand
		}
		if agent.ID == "antigravity" {
			agent.Name, agent.Kind, agent.Command = "Antigravity CLI", "antigravity", session.AntigravityAgentCommand
		}
		if agent.ID == "" || seen[agent.ID] || agent.Name == "" || agent.Command == "" {
			continue
		}
		if agent.Kind != "codex" && agent.Kind != "claude" && agent.Kind != "aiden" && agent.Kind != "aiden-codex" && agent.Kind != "aiden-claude" && agent.Kind != "traecli" && agent.Kind != "antigravity" && agent.Kind != "custom" {
			continue
		}
		seen[agent.ID] = true
		normalized = append(normalized, agent)
	}
	cfg.Agents = normalized
	cfg.DefaultAgentID = strings.ToLower(strings.TrimSpace(cfg.DefaultAgentID))
	if cfg.DefaultAgentID == "" {
		switch legacyKind {
		case "codex", "claude", "aiden", "aiden-codex", "aiden-claude", "traecli", "antigravity":
			cfg.DefaultAgentID = legacyKind
		case "custom":
			cfg.DefaultAgentID = legacyCustomID
		}
	}
	cfg = syncLegacyDefaultAgent(cfg)

	updated, _ := json.Marshal(struct {
		Agents         []session.AgentConfig
		DefaultAgentID string
		AgentName      string
		AgentKind      string
		AgentCommand   string
	}{cfg.Agents, cfg.DefaultAgentID, cfg.AgentName, cfg.AgentKind, cfg.AgentCommand})
	return cfg, string(original) != string(updated)
}

func validateAgentList(agents []session.AgentConfig) ([]session.AgentConfig, error) {
	normalized := make([]session.AgentConfig, 0, len(agents))
	seenIDs := map[string]bool{}
	seenNames := map[string]bool{}
	for _, agent := range agents {
		agent.ID = strings.ToLower(strings.TrimSpace(agent.ID))
		agent.Name = strings.TrimSpace(agent.Name)
		agent.Kind = strings.ToLower(strings.TrimSpace(agent.Kind))
		agent.Command = strings.TrimSpace(agent.Command)
		if agent.ID == "codex-ark" {
			agent = session.CodexArkAgent()
		} else if agent.ID == "codex" {
			agent.Name, agent.Kind, agent.Command = "Codex", "codex", session.CodexAgentCommand
		} else if agent.ID == "claude" {
			agent.Name, agent.Kind, agent.Command = "Claude Code", "claude", session.ClaudeAgentCommand
		} else if agent.ID == "aiden" {
			agent.Name, agent.Kind, agent.Command = "Aiden", "aiden", session.AidenAgentCommand
		} else if agent.ID == "aiden-codex" {
			agent.Name, agent.Kind, agent.Command = "Aiden X Codex", "aiden-codex", session.AidenCodexAgentCommand
		} else if agent.ID == "aiden-claude" {
			agent.Name, agent.Kind, agent.Command = "Aiden X Claude Code", "aiden-claude", session.AidenClaudeAgentCommand
		} else if agent.ID == "traecli" {
			agent.Name, agent.Kind, agent.Command = "TRAE CLI", "traecli", session.TraeAgentCommand
		} else if agent.ID == "antigravity" {
			agent.Name, agent.Kind, agent.Command = "Antigravity CLI", "antigravity", session.AntigravityAgentCommand
		} else if agent.Kind != "custom" {
			return nil, errors.New("自定义 Agent 类型无效")
		}
		if agent.ID == "" || agent.Name == "" || agent.Command == "" {
			return nil, errors.New("Agent 名称和启动命令不能为空")
		}
		if len([]rune(agent.Name)) > 40 {
			return nil, errors.New("Agent 名称不能超过 40 个字符")
		}
		nameKey := strings.ToLower(agent.Name)
		if seenIDs[agent.ID] || seenNames[nameKey] {
			return nil, errors.New("Agent 名称不能重复")
		}
		seenIDs[agent.ID], seenNames[nameKey] = true, true
		normalized = append(normalized, agent)
	}
	return normalized, nil
}

// A bot selects an existing Agent by ID; it does not edit the global definitions.
func validateDefaultAgent(agents []session.AgentConfig, defaultID string) (session.AgentConfig, error) {
	selected := agentConfigByID(agents, defaultID)
	if selected.ID == "" {
		return session.AgentConfig{}, errors.New("必须选择一个可用的默认 Agent")
	}
	available := session.DetectAvailableAgentOptions(selected)
	availableDefault := false
	for _, option := range available {
		if option.ID == selected.ID {
			availableDefault = true
			break
		}
	}
	if !availableDefault {
		return session.AgentConfig{}, errors.New("默认 Agent 当前不可用")
	}
	return selected, nil
}

func agentConfigByID(agents []session.AgentConfig, id string) session.AgentConfig {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, agent := range agents {
		if strings.ToLower(strings.TrimSpace(agent.ID)) == id {
			return agent
		}
	}
	return session.AgentConfig{}
}

func syncLegacyDefaultAgent(cfg Config) Config {
	selected := agentConfigByID(cfg.Agents, cfg.DefaultAgentID)
	if selected.ID == "" {
		cfg.AgentName, cfg.AgentKind, cfg.AgentCommand = "", "", ""
		return cfg
	}
	cfg.AgentName, cfg.AgentKind, cfg.AgentCommand = selected.Name, selected.Kind, selected.Command
	return cfg
}

func defaultAgentConfig(cfg Config) session.AgentConfig {
	return agentConfigByID(cfg.Agents, cfg.DefaultAgentID)
}

func autoSelectFirstUseAgent(cfg Config, options []session.AgentOption) (Config, bool) {
	if strings.TrimSpace(cfg.AgentKind) != "" && strings.TrimSpace(cfg.AgentCommand) != "" {
		return cfg, false
	}
	for _, option := range options {
		if option.Kind != "codex" && option.Kind != "claude" && option.Kind != "aiden" && option.Kind != "aiden-codex" && option.Kind != "aiden-claude" && option.Kind != "traecli" && option.Kind != "antigravity" {
			continue
		}
		cfg.AgentKind = option.Kind
		cfg.AgentName = option.Label
		cfg.AgentCommand = option.Command
		cfg.DefaultAgentID = option.ID
		cfg.OnboardingCompleted = true
		return cfg, true
	}
	return cfg, false
}

// mergeRequiredLarkNotifyDropLineRules keeps existing user rules while making
// the Codex tool-output filters available to installations that already had a
// config.local.json before those defaults were introduced. Required rules are
// prepended so obsolete keep_head variants cannot override them.
func mergeRequiredLarkNotifyDropLineRules(current session.LarkNotifyDropLineRules) session.LarkNotifyDropLineRules {
	required := []session.LarkNotifyDropLineRule{
		defaultLarkNotifyDropLineRules[2],
		defaultLarkNotifyDropLineRules[5],
		defaultLarkNotifyDropLineRules[11],
	}
	merged := make([]session.LarkNotifyDropLineRule, 0, len(current)+len(required))
	existing := current.Rules()
	for _, requiredRule := range required {
		found := false
		for _, rule := range existing {
			if sameLarkNotifyDropLineRule(rule, requiredRule) {
				found = true
				break
			}
		}
		if !found {
			merged = append(merged, requiredRule)
		}
	}
	merged = append(merged, existing...)
	return session.LarkNotifyDropLineRules(merged)
}

func sameLarkNotifyDropLineRule(left, right session.LarkNotifyDropLineRule) bool {
	leftRules := session.NormalizeLarkNotifyDropLineRules([]session.LarkNotifyDropLineRule{left})
	rightRules := session.NormalizeLarkNotifyDropLineRules([]session.LarkNotifyDropLineRule{right})
	if len(leftRules) != 1 || len(rightRules) != 1 {
		return false
	}
	left, right = leftRules[0], rightRules[0]
	return left.Pattern == right.Pattern && left.Kind == right.Kind && left.Action == right.Action
}

func defaultConfig() Config {
	return Config{
		Port:                            "8080",
		AutoStartEnabled:                true,
		LarkMentionEnabled:              true,
		LarkDefaultSessionName:          defaultLarkDefaultSessionName,
		LarkSessionChatPrefix:           defaultLarkSessionChatPrefix,
		LarkIgnoreMessagePrefix:         defaultLarkIgnoreMessagePrefix,
		LarkAutoSummaryPrompt:           defaultLarkAutoSummaryPrompt,
		FastWaitingTransitionMs:         defaultFastWaitingTransitionMs,
		ConservativeWaitingTransitionMs: defaultConservativeWaitingTransitionMs,
		LarkAutoRefreshIntervalMs:       defaultLarkAutoRefreshIntervalMs,
		HeadlessSnapshotTimeoutMs:       defaultHeadlessSnapshotTimeoutMs,
		LarkNotifyMaxLines:              defaultLarkNotifyMaxLines,
		LarkNotifyFallbackTailLines:     defaultLarkNotifyFallbackTailLines,
		LarkNotifyMergeWrappedLines:     true,
		LarkNotifyDropLineRules:         defaultLarkNotifyDropLineRules.Rules(),
	}
}

func ensureConfigFile(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeConfigFile(path, defaultConfig())
}

func defaultConfigPath() string {
	return filepath.Join(defaultConfigDir(), "config.local.json")
}

func configPathFromDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return defaultConfigPath()
	}
	return filepath.Join(dir, "config.local.json")
}

func configPathForDataDir(dir, dataDir string) string {
	if strings.TrimSpace(dir) != "" || strings.TrimSpace(os.Getenv("IRIS_CONFIG_DIR")) != "" || strings.TrimSpace(os.Getenv("EASY_TERMINAL_CONFIG_DIR")) != "" {
		return configPathFromDir(dir)
	}
	return filepath.Join(dataDir, "conf", "config.local.json")
}

func defaultConfigDir() string {
	if dir := strings.TrimSpace(os.Getenv("IRIS_CONFIG_DIR")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("EASY_TERMINAL_CONFIG_DIR")); dir != "" {
		return dir
	}
	return filepath.Join(defaultDataDir(), "conf")
}

func defaultDBPath() string {
	return dbPathInDataDir(defaultDataDir())
}

func defaultUploadsDir() string {
	return uploadsDirInDataDir(defaultDataDir())
}

func defaultLogDir() string {
	return logDirInDataDir(defaultDataDir())
}

func dbPathInDataDir(dir string) string {
	return filepath.Join(dir, "iris.db")
}

func uploadsDirInDataDir(dir string) string {
	return filepath.Join(dir, "data", "uploads")
}

func logDirInDataDir(dir string) string {
	return filepath.Join(dir, "log")
}

func instanceDataDir(baseDir, port string) string {
	port = strings.TrimSpace(port)
	if port == "" || port == "8080" {
		return baseDir
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return baseDir
	}
	return filepath.Join(baseDir, "instances", port)
}

func defaultDataDir() string {
	if dir := strings.TrimSpace(os.Getenv("IRIS_HOME")); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(os.Getenv("EASY_TERMINAL_HOME")); dir != "" {
		return dir
	}
	if dir, err := os.UserHomeDir(); err == nil && dir != "" {
		return filepath.Join(dir, ".iris")
	}
	return ".iris"
}

func enterRuntimeDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", fmt.Errorf("无法创建 Iris 固定运行目录 %s: %w", abs, err)
	}
	if err := os.Chdir(abs); err != nil {
		return "", fmt.Errorf("无法进入 Iris 固定运行目录 %s: %w", abs, err)
	}
	return abs, nil
}

type appConfigService struct {
	bots      *botService
	mu        sync.Mutex
	path      string
	cfg       *Config
	manager   *session.Manager
	bridge    *session.LarkReplyBridge
	autoStart func(bool) error
}

func (s *appConfigService) RuntimeConfig() httpapi.RuntimeConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return runtimeConfigFromConfig(*s.cfg)
}

func (s *appConfigService) SettingsSecurity() httpapi.SettingsSecurity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return httpapi.SettingsSecurity{
		PasswordHash: s.cfg.SettingsPasswordHash,
		Skipped:      s.cfg.SettingsPasswordSkipped,
		AuthVersion:  s.cfg.SettingsAuthVersion,
	}
}

func (s *appConfigService) UpdateSettingsSecurity(security httpapi.SettingsSecurity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := *s.cfg
	cfg.SettingsPasswordHash = strings.TrimSpace(security.PasswordHash)
	cfg.SettingsPasswordSkipped = security.Skipped
	cfg.SettingsAuthVersion = security.AuthVersion
	if cfg.SettingsAuthVersion <= 0 {
		cfg.SettingsAuthVersion = 1
	}
	if err := writeConfigFile(s.path, cfg); err != nil {
		return err
	}
	*s.cfg = cfg
	return nil
}

func (s *appConfigService) UpdateRuntimeConfig(req httpapi.RuntimeConfig) (httpapi.RuntimeConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldCfg := *s.cfg
	cfg := *s.cfg
	if req.HeadlessSnapshotTimeoutMs <= 0 {
		req.HeadlessSnapshotTimeoutMs = cfg.HeadlessSnapshotTimeoutMs
		if req.HeadlessSnapshotTimeoutMs <= 0 {
			req.HeadlessSnapshotTimeoutMs = defaultHeadlessSnapshotTimeoutMs
		}
	}
	if req.FastWaitingTransitionMs <= 0 || req.ConservativeWaitingTransitionMs <= 0 || req.LarkAutoRefreshIntervalMs <= 0 || req.HeadlessSnapshotTimeoutMs <= 0 || req.LarkNotifyMaxLines <= 0 || req.LarkNotifyFallbackTailLines <= 0 {
		return httpapi.RuntimeConfig{}, errors.New("numeric settings must be greater than zero")
	}
	if req.SessionStartPresets == nil {
		req.SessionStartPresets = map[string]session.SessionStartPreset{}
	}
	if req.SessionNamePresets == nil {
		req.SessionNamePresets = map[string]session.SessionStartPreset{}
	}
	if len(req.Agents) == 0 {
		if strings.EqualFold(strings.TrimSpace(req.AgentKind), "custom") {
			req.Agents = []session.AgentConfig{
				{ID: "codex", Name: "Codex", Kind: "codex", Command: session.CodexAgentCommand},
				session.CodexArkAgent(),
				{ID: "claude", Name: "Claude Code", Kind: "claude", Command: session.ClaudeAgentCommand},
				{ID: "aiden", Name: "Aiden", Kind: "aiden", Command: session.AidenAgentCommand},
				{ID: "aiden-codex", Name: "Aiden X Codex", Kind: "aiden-codex", Command: session.AidenCodexAgentCommand},
				{ID: "aiden-claude", Name: "Aiden X Claude Code", Kind: "aiden-claude", Command: session.AidenClaudeAgentCommand},
				{ID: "traecli", Name: "TRAE CLI", Kind: "traecli", Command: session.TraeAgentCommand},
				{ID: "antigravity", Name: "Antigravity CLI", Kind: "antigravity", Command: session.AntigravityAgentCommand},
				{ID: "custom", Name: req.AgentName, Kind: "custom", Command: req.AgentCommand},
			}
			req.DefaultAgentID = "custom"
		} else {
			legacy, _ := migrateAgentDefinitions(Config{
				AgentName:      req.AgentName,
				AgentKind:      req.AgentKind,
				AgentCommand:   req.AgentCommand,
				DefaultAgentID: req.DefaultAgentID,
			})
			req.Agents = legacy.Agents
			req.DefaultAgentID = legacy.DefaultAgentID
		}
	}
	agents := append([]session.AgentConfig(nil), req.Agents...)
	var err error
	if !slices.Equal(agents, cfg.Agents) {
		agents, err = validateAgentList(agents)
	}
	if err != nil {
		return httpapi.RuntimeConfig{}, err
	}
	// Legacy fields are only a template; each bot owns its default Agent.
	selectedAgent := agentConfigByID(agents, req.DefaultAgentID)
	if len(cfg.Bots) > 0 {
		selectedAgent = agentConfigByID(agents, cfg.Bots[0].DefaultAgentID)
	}
	workspaces, err := validateWorkspaceOptions(req.WorkspaceOptions)
	if err != nil {
		return httpapi.RuntimeConfig{}, err
	}
	defaultWorkspaceDir, err := validateDefaultWorkspaceDir(req.DefaultWorkspaceDir)
	if err != nil {
		return httpapi.RuntimeConfig{}, err
	}
	cfg.LarkAppID = req.LarkAppID
	cfg.LarkAppSecret = req.LarkAppSecret
	cfg.LarkNotifyReceiveID = req.LarkNotifyReceiveID
	cfg.LarkMentionEnabled = req.LarkMentionEnabled
	cfg.LarkDefaultSessionName = req.LarkDefaultSessionName
	cfg.LarkSessionChatPrefix = normalizeLarkSessionChatPrefix(req.LarkSessionChatPrefix)
	cfg.LarkIgnoreMessagePrefix = strings.TrimSpace(req.LarkIgnoreMessagePrefix)
	cfg.LarkAutoSummaryPrompt = normalizeLarkAutoSummaryPrompt(req.LarkAutoSummaryPrompt)
	cfg.FastWaitingTransitionMs = req.FastWaitingTransitionMs
	cfg.ConservativeWaitingTransitionMs = req.ConservativeWaitingTransitionMs
	cfg.LarkAutoRefreshIntervalMs = req.LarkAutoRefreshIntervalMs
	cfg.HeadlessSnapshotTimeoutMs = req.HeadlessSnapshotTimeoutMs
	cfg.LarkNotifyMaxLines = req.LarkNotifyMaxLines
	cfg.LarkNotifyFallbackTailLines = req.LarkNotifyFallbackTailLines
	cfg.LarkNotifyMergeWrappedLines = req.LarkNotifyMergeWrappedLines
	cfg.LarkNotifyDropLineRules = req.LarkNotifyDropLineRules
	cfg.SessionPreStartCommand = req.SessionPreStartCommand
	cfg.SessionStartPresets = req.SessionStartPresets
	cfg.SessionNamePresets = req.SessionNamePresets
	cfg.LarkCustomShortcuts = req.LarkCustomShortcuts
	cfg.OnboardingCompleted = req.OnboardingCompleted
	cfg.Agents = agents
	cfg.DefaultAgentID = selectedAgent.ID
	cfg.AgentName = selectedAgent.Name
	cfg.AgentKind = selectedAgent.Kind
	cfg.AgentCommand = selectedAgent.Command
	cfg.DefaultWorkspaceDir = defaultWorkspaceDir
	cfg.WorkspaceOptions = workspaces
	cfg.AutoStartEnabled = req.AutoStartEnabled
	cfg.DashboardURL = strings.TrimRight(strings.TrimSpace(req.DashboardURL), "/")
	// Bot credentials are edited and validated through /api/bots, not a stale
	// global-settings form that another tab may have opened before that edit.
	if cfg.Bots != nil {
		cfg.LarkAppID, cfg.LarkAppSecret, cfg.LarkNotifyReceiveID = oldCfg.LarkAppID, oldCfg.LarkAppSecret, oldCfg.LarkNotifyReceiveID
	}
	for _, bot := range cfg.Bots {
		if agentConfigByID(cfg.Agents, bot.DefaultAgentID).ID == "" {
			return httpapi.RuntimeConfig{}, fmt.Errorf("不能删除机器人「%s」正在使用的 Agent，请先到该机器人的设置中切换默认 Agent", bot.Name)
		}
		if _, err := validateDefaultAgent(cfg.Agents, bot.DefaultAgentID); err != nil {
			return httpapi.RuntimeConfig{}, fmt.Errorf("机器人「%s」的 Agent 不可用，请到该机器人的设置中切换：%w", bot.Name, err)
		}
	}
	reconnectLark := oldCfg.LarkAppID != cfg.LarkAppID || oldCfg.LarkAppSecret != cfg.LarkAppSecret
	if oldCfg.AutoStartEnabled != cfg.AutoStartEnabled && s.autoStart != nil {
		if err := s.autoStart(cfg.AutoStartEnabled); err != nil {
			return httpapi.RuntimeConfig{}, err
		}
	}
	if err := applyRuntimeConfig(cfg, s.manager, s.bridge, reconnectLark); err != nil {
		if oldCfg.AutoStartEnabled != cfg.AutoStartEnabled && s.autoStart != nil {
			_ = s.autoStart(oldCfg.AutoStartEnabled)
		}
		return httpapi.RuntimeConfig{}, err
	}
	if err := writeConfigFile(s.path, cfg); err != nil {
		if oldCfg.AutoStartEnabled != cfg.AutoStartEnabled && s.autoStart != nil {
			_ = s.autoStart(oldCfg.AutoStartEnabled)
		}
		return httpapi.RuntimeConfig{}, err
	}
	*s.cfg = cfg
	if s.bots != nil {
		if err := s.bots.applyGlobal(cfg); err != nil {
			return httpapi.RuntimeConfig{}, err
		}
	}
	return runtimeConfigFromConfig(cfg), nil
}

func validateWorkspaceOptions(options []session.WorkspaceOption) ([]session.WorkspaceOption, error) {
	out := make([]session.WorkspaceOption, 0, len(options))
	labels := map[string]bool{}
	paths := map[string]bool{}
	for _, option := range options {
		option.Label = strings.TrimSpace(option.Label)
		option.Value = strings.TrimSpace(option.Value)
		if option.Label == "" || option.Value == "" {
			return nil, errors.New("工作目录名称和路径不能为空")
		}
		if !filepath.IsAbs(option.Value) {
			return nil, errors.New("工作目录必须使用绝对路径")
		}
		info, statErr := os.Stat(option.Value)
		if statErr != nil || !info.IsDir() {
			return nil, fmt.Errorf("工作目录不存在或不可访问：%s", option.Value)
		}
		if labels[option.Label] || paths[option.Value] {
			return nil, errors.New("工作目录名称和路径不能重复")
		}
		labels[option.Label] = true
		paths[option.Value] = true
		option.Default = false
		out = append(out, option)
	}
	return out, nil
}

func validateDefaultWorkspaceDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("默认目录必须使用绝对路径")
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("默认目录无法创建：%s", dir)
	}
	return dir, nil
}

func applyRuntimeConfig(cfg Config, manager *session.Manager, bridge *session.LarkReplyBridge, reconnectLark bool) error {
	if err := manager.SetDashboardURL(cfg.DashboardURL, func() string { return detectedDashboardURL(cfg) }); err != nil {
		return err
	}
	manager.SetWaitingTransitionDelays(time.Duration(cfg.FastWaitingTransitionMs)*time.Millisecond, time.Duration(cfg.ConservativeWaitingTransitionMs)*time.Millisecond)
	applyAgentLarkIdentity(cfg, manager)
	manager.SetAutoRefreshInterval(time.Duration(cfg.LarkAutoRefreshIntervalMs) * time.Millisecond)
	manager.SetHeadlessSnapshotTimeout(time.Duration(cfg.HeadlessSnapshotTimeoutMs) * time.Millisecond)
	manager.SetPreStartCommand(cfg.SessionPreStartCommand)
	manager.SetDefaultWorkspaceDir(cfg.DefaultWorkspaceDir)
	manager.SetSystemPrompt(cfg.BotSystemPrompt)
	manager.SetAgentConfig(defaultAgentConfig(cfg), cfg.WorkspaceOptions)
	manager.SetAvailableAgentOptions(session.DetectAvailableAgentOptions(cfg.Agents...))
	notifier := session.NewLarkAppNotifier(cfg.LarkAppID, cfg.LarkAppSecret, cfg.LarkNotifyReceiveID, cfg.LarkMentionEnabled)
	notifier.SetCustomShortcuts(cfg.LarkCustomShortcuts)
	manager.SetNotifier(notifier)
	session.SetLarkNotifyMaxLines(cfg.LarkNotifyMaxLines)
	session.SetLarkNotifyFallbackTailLines(cfg.LarkNotifyFallbackTailLines)
	session.SetLarkNotifyMergeWrappedLines(cfg.LarkNotifyMergeWrappedLines)
	if err := session.SetLarkNotifyDropLineRules(cfg.LarkNotifyDropLineRules.Rules()); err != nil {
		return err
	}
	if bridge != nil {
		if reconnectLark {
			bridge.Stop()
			bridge.SetAppCredentials(cfg.LarkAppID, cfg.LarkAppSecret)
		}
		bridge.SetDefaultStartSessionName(cfg.LarkDefaultSessionName)
		bridge.SetSessionChatPrefix(cfg.LarkSessionChatPrefix)
		bridge.SetIgnoreMessagePrefix(cfg.LarkIgnoreMessagePrefix)
		bridge.SetAutoSummaryPrompt(cfg.LarkAutoSummaryPrompt)
		bridge.SetStartPresets(cfg.SessionStartPresets)
		bridge.SetNamePresets(cfg.SessionNamePresets)
		bridge.SetCustomShortcuts(cfg.LarkCustomShortcuts)
		bridge.SetDeveloperOpenID(cfg.LarkNotifyReceiveID)
		bridge.SetWorkspaceOptions(cfg.WorkspaceOptions)
		if reconnectLark && bridge.Available() {
			go func() {
				if err := bridge.Start(context.Background()); err != nil {
					log.Printf("lark reply bridge stopped: %v", err)
				}
			}()
		}
	}
	return nil
}

func runtimeConfigFromConfig(cfg Config) httpapi.RuntimeConfig {
	cfg, _ = migrateAgentDefinitions(cfg)
	return httpapi.RuntimeConfig{
		DashboardURL:                    cfg.DashboardURL,
		DetectedDashboardURL:            detectedDashboardURL(cfg),
		AutoStartEnabled:                cfg.AutoStartEnabled,
		FastWaitingTransitionMs:         cfg.FastWaitingTransitionMs,
		ConservativeWaitingTransitionMs: cfg.ConservativeWaitingTransitionMs,
		LarkAutoRefreshIntervalMs:       cfg.LarkAutoRefreshIntervalMs,
		HeadlessSnapshotTimeoutMs:       cfg.HeadlessSnapshotTimeoutMs,
		LarkNotifyMaxLines:              cfg.LarkNotifyMaxLines,
		LarkNotifyFallbackTailLines:     cfg.LarkNotifyFallbackTailLines,
		LarkNotifyMergeWrappedLines:     cfg.LarkNotifyMergeWrappedLines,
		LarkNotifyDropLineRules:         cfg.LarkNotifyDropLineRules.Rules(),
		SessionPreStartCommand:          cfg.SessionPreStartCommand,
		LarkAppID:                       cfg.LarkAppID,
		LarkAppSecret:                   cfg.LarkAppSecret,
		LarkNotifyReceiveID:             cfg.LarkNotifyReceiveID,
		LarkMentionEnabled:              cfg.LarkMentionEnabled,
		LarkDefaultSessionName:          cfg.LarkDefaultSessionName,
		LarkSessionChatPrefix:           cfg.LarkSessionChatPrefix,
		LarkIgnoreMessagePrefix:         cfg.LarkIgnoreMessagePrefix,
		LarkAutoSummaryPrompt:           cfg.LarkAutoSummaryPrompt,
		SessionStartPresets:             cfg.SessionStartPresets,
		SessionNamePresets:              cfg.SessionNamePresets,
		LarkCustomShortcuts:             cfg.LarkCustomShortcuts,
		OnboardingCompleted:             cfg.OnboardingCompleted,
		Agents:                          append([]session.AgentConfig(nil), cfg.Agents...),
		DefaultAgentID:                  cfg.DefaultAgentID,
		AvailableAgents:                 session.DetectAvailableAgentOptions(cfg.Agents...),
		AgentName:                       cfg.AgentName,
		AgentKind:                       cfg.AgentKind,
		AgentCommand:                    cfg.AgentCommand,
		DefaultWorkspaceDir:             cfg.DefaultWorkspaceDir,
		WorkspaceOptions:                append([]session.WorkspaceOption(nil), cfg.WorkspaceOptions...),
	}
}

func normalizeLarkSessionChatPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return defaultLarkSessionChatPrefix
	}
	return prefix
}

func normalizeLarkAutoSummaryPrompt(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return defaultLarkAutoSummaryPrompt
	}
	return prompt
}

func writeConfigFile(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(path, b, 0o600)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

type headlessBrowserManager struct {
	authToken  string
	pathPrefix string
	port       string
	mu         sync.Mutex
	sessions   map[string]*headlessBrowserSession
	starting   map[string]chan struct{}
}

type headlessBrowserSession struct {
	cmd     *exec.Cmd
	profile string
	started time.Time
	done    chan struct{}
}

func newHeadlessBrowserManager(port string) *headlessBrowserManager {
	return &headlessBrowserManager{
		port:     port,
		sessions: make(map[string]*headlessBrowserSession),
		starting: make(map[string]chan struct{}),
	}
}

func (m *headlessBrowserManager) Ensure(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	if sess := m.sessions[sessionID]; sess != nil && sess.cmd != nil {
		m.mu.Unlock()
		return
	}
	if _, ok := m.starting[sessionID]; ok {
		m.mu.Unlock()
		return
	}
	done := make(chan struct{})
	m.starting[sessionID] = done
	m.mu.Unlock()
	started := false
	defer func() {
		if started {
			return
		}
		m.mu.Lock()
		if m.starting[sessionID] == done {
			delete(m.starting, sessionID)
		}
		m.mu.Unlock()
	}()

	chrome := findChrome()
	if chrome == "" {
		log.Printf("headless browser unavailable: Chrome/Chromium not found")
		return
	}
	profile, err := os.MkdirTemp("", "iris-headless-*")
	if err != nil {
		log.Printf("headless browser profile setup failed: %v", err)
		return
	}
	pageURL := "http://localhost:" + m.port + m.pathPrefix + "/?session=" + url.QueryEscape(sessionID) + "&headless=1"
	pageURL += "&headless_token=" + url.QueryEscape(m.authToken)
	cmd := exec.Command(chrome, headlessChromeArgs(profile, pageURL)...)
	cmd.Stderr = log.Writer()
	configureDetachedCommand(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(profile)
		log.Printf("headless browser start failed: %v", err)
		return
	}
	m.mu.Lock()
	if m.starting[sessionID] != done || m.sessions[sessionID] != nil {
		m.mu.Unlock()
		go func() { _ = cmd.Wait(); close(done); _ = os.RemoveAll(profile) }()
		terminateHeadlessProcess(cmd, done)
		return
	}
	delete(m.starting, sessionID)
	m.sessions[sessionID] = &headlessBrowserSession{cmd: cmd, profile: profile, started: time.Now(), done: done}
	m.mu.Unlock()
	started = true
	log.Printf("headless browser started for terminal snapshots (pid=%d, session=%s)", cmd.Process.Pid, sessionID)
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("headless browser exited: %v", err)
		}
		close(done)
		m.mu.Lock()
		if sess := m.sessions[sessionID]; sess != nil && sess.cmd == cmd {
			delete(m.sessions, sessionID)
		}
		m.mu.Unlock()
		_ = os.RemoveAll(profile)
	}()
}

func (m *headlessBrowserManager) Stop(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	delete(m.starting, sessionID)
	sess := m.sessions[sessionID]
	if sess != nil {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if sess == nil || sess.cmd == nil || sess.cmd.Process == nil {
		return
	}
	log.Printf("headless browser stopped (pid=%d, session=%s)", sess.cmd.Process.Pid, sessionID)
	terminateHeadlessProcess(sess.cmd, sess.done)
}

func (m *headlessBrowserManager) StopAll() {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = make(map[string]*headlessBrowserSession)
	m.starting = make(map[string]chan struct{})
	m.mu.Unlock()
	for sessionID, sess := range sessions {
		if sess == nil || sess.cmd == nil || sess.cmd.Process == nil {
			continue
		}
		log.Printf("headless browser stopped (pid=%d, session=%s)", sess.cmd.Process.Pid, sessionID)
		terminateHeadlessProcess(sess.cmd, sess.done)
	}
}

func headlessChromeArgs(profile, pageURL string) []string {
	return headlessChromeArgsForUID(profile, pageURL, os.Geteuid())
}

func headlessChromeArgsForUID(profile, pageURL string, uid int) []string {
	args := []string{
		"--headless=new",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-dev-shm-usage",
		"--window-size=1440,1000",
		"--force-device-scale-factor=1",
		"--hide-scrollbars",
		"--user-data-dir=" + profile,
	}
	if uid == 0 {
		args = append(args, "--no-sandbox")
	}
	return append(args, pageURL)
}

func findChrome() string {
	candidates := []string{
		os.Getenv("CHROME_BIN"),
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}
