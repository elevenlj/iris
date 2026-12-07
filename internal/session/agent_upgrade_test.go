package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type recordingAgentUpgradeRunner struct {
	missing map[string]bool
	calls   []string
}

func (r *recordingAgentUpgradeRunner) LookPath(name string) (string, error) {
	if r.missing[name] {
		return "", errors.New("not found")
	}
	return "/bin/" + name, nil
}

func (r *recordingAgentUpgradeRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return "", errors.New("startup upgrade must not add a deadline")
	}
	r.calls = append(r.calls, name+" "+args[0])
	if args[0] == "--version" {
		return name + " 1.0", nil
	}
	return "updated", nil
}

func (r *recordingAgentUpgradeRunner) Update(ctx context.Context, _, executable, _ string) (string, error) {
	return r.Run(ctx, executable, "update")
}

func TestStartupAgentUpgradeKindsIncludesCodex(t *testing.T) {
	sessions := []Session{
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "codex", LastAgentStartCommand: "codex --yolo"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "custom", LastAgentStartCommand: "/opt/homebrew/bin/codex --yolo"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "custom", LastAgentStartCommand: "CLAUDE_CONFIG_DIR=/tmp/claude claude --continue"},
		{Live: false, LastMode: SessionModeAgent, LastAgentKind: "claude", LastAgentStartCommand: "claude"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "custom", LastAgentStartCommand: "other-agent"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "aiden", LastAgentStartCommand: AidenAgentCommand},
	}
	got := startupAgentUpgradeKinds(sessions, AgentConfig{Kind: "custom", Command: "other-agent"})
	if want := []string{"aiden", "claude", "codex"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("upgrade kinds = %#v, want %#v", got, want)
	}
}

func TestUpgradeAgentCLIsRunsOneUpgradePerInstalledAgent(t *testing.T) {
	runner := &recordingAgentUpgradeRunner{}
	results := upgradeAgentCLIs(context.Background(), []Session{
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "codex", LastAgentStartCommand: "codex"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "aiden", LastAgentStartCommand: AidenAgentCommand},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "claude", LastAgentStartCommand: "claude"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "claude", LastAgentStartCommand: "claude --continue"},
	}, AgentConfig{Kind: "codex", Command: "codex"}, runner)
	if len(results) != 3 {
		t.Fatalf("upgrade results = %#v", results)
	}
	wantCalls := []string{
		"/bin/aiden --version", "/bin/aiden update", "/bin/aiden --version",
		"/bin/claude --version", "/bin/claude update", "/bin/claude --version",
		"/bin/codex --version", "/bin/codex update", "/bin/codex --version",
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("upgrade calls = %#v, want %#v", runner.calls, wantCalls)
	}
}

func TestUpgradeAgentCLIsDoesNotBlockOtherAgentsWhenOneIsMissing(t *testing.T) {
	runner := &recordingAgentUpgradeRunner{missing: map[string]bool{"aiden": true}}
	results := upgradeAgentCLIs(context.Background(), []Session{
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "claude"},
		{Live: true, LastMode: SessionModeAgent, LastAgentKind: "aiden"},
	}, AgentConfig{}, runner)
	if len(results) != 2 || results[0].Kind != "aiden" || results[0].Err == nil || results[1].Kind != "claude" || results[1].Err != nil {
		t.Fatalf("upgrade results = %#v", results)
	}
}

func TestExecAgentUpgradeRunnerFindsUserLocalBinOutsideServicePath(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(binDir, "claude")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	got, err := (execAgentUpgradeRunner{}).LookPath("claude")
	if err != nil || got != executable {
		t.Fatalf("resolved executable = %q, err=%v", got, err)
	}
}

func TestExecAgentUpgradeRunnerFindsAidenDefaultInstall(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".aiden", "global-install", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(binDir, "aiden")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	got, err := (execAgentUpgradeRunner{}).LookPath("aiden")
	if err != nil || got != executable {
		t.Fatalf("resolved executable = %q, err=%v", got, err)
	}
}

func TestAgentUpgradeEnvironmentAddsCommonAgentAndNodePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	var got string
	for _, value := range agentUpgradeEnvironment() {
		if len(value) > 5 && value[:5] == "PATH=" {
			got = value[5:]
			break
		}
	}
	for _, want := range []string{filepath.Join(home, ".aiden", "global-install", "bin"), filepath.Join(home, ".local", "bin"), filepath.Join(home, ".node", "bin"), "/opt/homebrew/bin"} {
		if !strings.Contains(got, want) {
			t.Fatalf("upgrade PATH %q does not contain %q", got, want)
		}
	}
}
