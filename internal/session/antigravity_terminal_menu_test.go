package session

import (
	"strings"
	"testing"
	"time"
)

const antigravityModelScreen = `Switch Model

  Search:
────────────────────

  Gemini 4 Neon
  Gemini 4 Carbon
  Gemini 4 Hydrogen
  Orchestrator
> Claude Opus 5.5   (current)
  Claude Sonnet 5.5

  Effort  ◂        ●━━━━━━━━━━━━━━◉──────────────○        ▸
                  low          medium          high
            Balanced speed and reasoning quality for most tasks

Keyboard: ↑/↓ Navigate  ←/→ Effort  enter Select  esc Go Back

                        Claude Opus 5.5 · medium`

const antigravityQuestionScreen = `Question
────────────────────

Question 1/2: 需要调研哪个产品？
 ┃ An older notice is still on the screen.
> 1. (Recommended) 产品甲
  2. 产品乙
  3. Write-in...

  ↑/↓ Navigate · → Next · enter Select · esc Skip`

func TestAntigravityTerminalMenuOptions(t *testing.T) {
	secondQuestion := strings.ReplaceAll(antigravityQuestionScreen, "Question 1/2", "Question 2/2")
	secondQuestion = strings.ReplaceAll(secondQuestion, "→ Next · enter Select", "← Back · enter Submit All")
	writeIn := strings.Split(secondQuestion, "  ↑/↓")[0] + "  Your answer:\n\n  enter Submit All · esc Back"
	for _, tc := range []struct {
		screen, title, id, input string
		submit                   bool
	}{
		{antigravityModelScreen, "切换模型", "opt_6", "\x1b[B", true},
		{antigravityModelScreen, "切换模型", "effort_left", "\x1b[D", false},
		{antigravityQuestionScreen, "Question 1/2: 需要调研哪个产品？", "opt_2", "\x1b[B", true},
		{antigravityQuestionScreen, "Question 1/2: 需要调研哪个产品？", "next", "\x1b[C", false},
		{secondQuestion, "Question 2/2: 需要调研哪个产品？", "back", "\x1b[D", false},
		{writeIn, "请在终端填写答案 · 需要调研哪个产品？", "cancel", "\x1b", false},
	} {
		menu := detectAgentTerminalMenu(tc.screen, "s", "antigravity", 1, 2)
		if menu == nil || menu.Title != tc.title {
			t.Fatalf("menu = %#v, want %q", menu, tc.title)
		}
		found := false
		for _, option := range menu.Options {
			if option.ID == tc.id && option.Input == tc.input && option.SubmitWithEnter == tc.submit {
				found = true
			}
		}
		if !found {
			t.Fatalf("action %q missing from %#v", tc.id, menu.Options)
		}
	}
	for _, screen := range []string{
		antigravityModelScreen + "\n> new prompt",
		strings.Replace(antigravityQuestionScreen, "2. 产品乙", "4. 产品乙", 1),
		strings.Replace(antigravityModelScreen, "> Claude", "  Claude", 1),
	} {
		if menu := detectAgentTerminalMenu(screen, "s", "antigravity", 1, 2); menu != nil {
			t.Fatalf("accepted stale, incomplete or unfocused options: %#v", menu)
		}
	}
}

func TestAntigravityTerminalMenuPublishesModelAndFollowupCards(t *testing.T) {
	for _, screen := range []string{antigravityModelScreen, antigravityQuestionScreen} {
		notifier := &recordingNotifier{createMessageIDs: []string{"card"}}
		manager := NewManager(nil, nil, WithNotifier(notifier), WithIsolatedMessageRegistry())
		rt := &RuntimeSession{manager: manager, session: Session{ID: "agy", Live: true, Status: StatusRunning, NotifyOnWaiting: true, LastMode: SessionModeAgent, LastAgentKind: "antigravity"}}
		rt.SetVisibleSnapshotWithSource(screen, aidenReadySource)
		deadline := time.Now().Add(time.Second)
		for notifier.count() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		notes := notifier.notes()
		if len(notes) != 1 || notes[0].Interaction == nil || rt.Snapshot().Status != StatusWaiting {
			t.Fatalf("menu did not publish a waiting card: %#v", notes)
		}
		card, err := larkNotificationCardContent(notes[0], "", false)
		if err != nil || !strings.Contains(card, `"tag":"select_static"`) {
			t.Fatalf("menu selector missing from card: %s, %v", card, err)
		}
		rt.Close()
	}
}
