package session

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeAgentExecutableFinder map[string]bool

func (f fakeAgentExecutableFinder) LookPath(name string) (string, error) {
	if f[name] {
		return "/bin/" + name, nil
	}
	return "", errors.New("not found")
}

func TestDetectAvailableAgentOptionsIncludesCompatibleAidenModesAndCustom(t *testing.T) {
	got := detectAvailableAgentOptions([]AgentConfig{
		{ID: "codex", Name: "Codex", Kind: "codex", Command: "codex --custom-flags"},
		{ID: "custom-plan", Name: "方案助手", Kind: "custom", Command: "my-agent --full-access"},
		{ID: "custom-review", Name: "审查助手", Kind: "custom", Command: "review-agent"},
	}, fakeAgentExecutableFinder{"codex": true, "claude": true, "aiden": true}, "")
	want := []AgentOption{
		{ID: "codex", Label: "Codex", Kind: "codex", Command: CodexAgentCommand},
		{ID: "claude", Label: "Claude Code", Kind: "claude", Command: ClaudeAgentCommand},
		{ID: "aiden", Label: "Aiden", Kind: "aiden", Command: AidenAgentCommand},
		{ID: "aiden-codex", Label: "Aiden X Codex", Kind: "aiden-codex", Command: AidenCodexAgentCommand},
		{ID: "aiden-claude", Label: "Aiden X Claude Code", Kind: "aiden-claude", Command: AidenClaudeAgentCommand},
		{ID: "custom-plan", Label: "方案助手", Kind: "custom", Command: "my-agent --full-access"},
		{ID: "custom-review", Label: "审查助手", Kind: "custom", Command: "review-agent"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options = %#v, want %#v", got, want)
	}
}

func TestDetectAvailableAgentOptionsExcludesMissingBuiltins(t *testing.T) {
	got := detectAvailableAgentOptions(nil, fakeAgentExecutableFinder{"claude": true}, "")
	if len(got) != 1 || got[0].ID != "claude" || got[0].Command != ClaudeAgentCommand {
		t.Fatalf("options = %#v", got)
	}
}

func TestDetectAvailableAgentOptionsRequiresAidenAndWrappedAgent(t *testing.T) {
	for _, test := range []struct {
		name      string
		installed fakeAgentExecutableFinder
		wantIDs   []string
	}{
		{name: "aiden only", installed: fakeAgentExecutableFinder{"aiden": true}, wantIDs: []string{"aiden"}},
		{name: "codex only", installed: fakeAgentExecutableFinder{"codex": true}, wantIDs: []string{"codex"}},
		{name: "claude only", installed: fakeAgentExecutableFinder{"claude": true}, wantIDs: []string{"claude"}},
		{name: "aiden and codex", installed: fakeAgentExecutableFinder{"aiden": true, "codex": true}, wantIDs: []string{"codex", "aiden", "aiden-codex"}},
		{name: "aiden and claude", installed: fakeAgentExecutableFinder{"aiden": true, "claude": true}, wantIDs: []string{"claude", "aiden", "aiden-claude"}},
		{name: "all", installed: fakeAgentExecutableFinder{"aiden": true, "codex": true, "claude": true}, wantIDs: []string{"codex", "claude", "aiden", "aiden-codex", "aiden-claude"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := detectAvailableAgentOptions(nil, test.installed, "")
			gotIDs := make([]string, 0, len(got))
			for _, option := range got {
				gotIDs = append(gotIDs, option.ID)
			}
			if !reflect.DeepEqual(gotIDs, test.wantIDs) {
				t.Fatalf("IDs = %#v, want %#v", gotIDs, test.wantIDs)
			}
		})
	}
}

func TestCodexArkProfileSelectionAndRecovery(t *testing.T) {
	home := t.TempDir()
	finder := fakeAgentExecutableFinder{"codex": true}
	if opts := detectAvailableAgentOptions(nil, finder, home); len(opts) != 1 || opts[0].ID != "codex" {
		t.Fatal(opts)
	}
	if err := os.WriteFile(filepath.Join(home, "ark-connector.config.toml"), []byte("model = \"test\""), 0600); err != nil {
		t.Fatal(err)
	}
	opts := detectAvailableAgentOptions(nil, finder, home)
	if len(opts) != 2 || opts[1].ID != "codex-ark" {
		t.Fatal(opts)
	}
	for _, opt := range opts {
		rt := &RuntimeSession{}
		rt.ConfigureAgentForRecovery(AgentConfig{ID: opt.ID, Kind: opt.Kind})
		s := rt.session
		if s.LastAgentID != opt.ID || s.LastAgentKind != "codex" || s.LastAgentStartCommand != opt.Command {
			t.Fatalf("wrong agent %s: %s", s.LastAgentID, s.LastAgentStartCommand)
		}
		pinned, ok := pinCodexResumeCommand(s.LastAgentResumeCommand, "01912345-6789-7000-8000-0123456789ab")
		if !ok {
			t.Fatal(s.LastAgentResumeCommand)
		}
		for _, cmd := range []string{s.LastAgentStartCommand, pinned} {
			if strings.Contains(strings.Join(shellFields(cmd), " "), "--profile ark-connector") != (opt.ID == "codex-ark") {
				t.Fatal(cmd)
			}
		}
	}
}
