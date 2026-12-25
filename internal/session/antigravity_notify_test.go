package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testAntigravityID = "ec33ebf9-0cba-4100-8142-c61503f6c587"

func TestAntigravityDiscoveryAndRecovery(t *testing.T) {
	options := detectAvailableAgentOptions(nil, fakeAgentExecutableFinder{"agy": true}, "")
	if len(options) != 1 || options[0].ID != "antigravity" || options[0].Command != AntigravityAgentCommand {
		t.Fatalf("discovery: %#v", options)
	}
	if got := normalizeAgentConfig(AgentConfig{Kind: "antigravity"}); got.Command != AntigravityAgentCommand || got.ID != "antigravity" {
		t.Fatalf("normalized: %#v", got)
	}
	for _, command := range []string{AntigravityAgentCommand, "FOO=bar /bin/agy --model test --conversation old"} {
		info, ok := agentLaunchInfo(shellFields(command))
		if !ok || info.Kind != "antigravity" {
			t.Fatalf("not recognized: %q", command)
		}
		fresh := Session{LastAgentKind: "antigravity", LastAgentStartCommand: command, LastAgentResumeCommand: info.ResumeCommand}
		if exactAgentResumeCommand(fresh) != "" {
			t.Fatal("must not recover without an exact valid conversation")
		}
		pinned, ok := pinAntigravityResumeCommand(command, testAntigravityID)
		if !ok || antigravityConversationID(pinned) != testAntigravityID || strings.Contains(pinned, "--continue") {
			t.Fatalf("not pinned: %q", pinned)
		}
		fresh.LastAgentResumeCommand = pinned
		if exactAgentResumeCommand(fresh) != pinned || !sessionSupportsWorkspaceSwitch(fresh) {
			t.Fatal("exact recovery or workspace switch unavailable")
		}
	}
	for _, command := range []string{"agy --help", "agy update", "agy acp", "agy -p hello"} {
		if _, ok := agentLaunchInfo(shellFields(command)); ok {
			t.Fatalf("noninteractive command recognized: %s", command)
		}
	}
	for _, resume := range []string{"", "agy --continue", "agy --conversation invalid"} {
		terminal := &recordingTerminal{}
		rt := &RuntimeSession{terminal: terminal, session: Session{LastMode: SessionModeAgent, LastAgentKind: "antigravity", LastAgentStartCommand: AntigravityAgentCommand, LastAgentResumeCommand: resume}}
		rt.runRecoveryCommand()
		if got := terminal.writes(); got != AntigravityAgentCommand+"\r" {
			t.Fatalf("recovered without exact conversation: %q", got)
		}
	}
}

func TestAntigravityLaunchUsesAlternateScreenUnlessSettingsAreExplicit(t *testing.T) {
	rt := &RuntimeSession{manager: NewManager(nil, nil)}
	resume, _ := pinAntigravityResumeCommand(AntigravityAgentCommand, testAntigravityID)
	for _, command := range []string{AntigravityAgentCommand, resume} {
		got, err := rt.agentLaunchCommand(command)
		if err != nil || got != command+` --settings '{"altScreenMode":"always"}'` {
			t.Fatalf("launch %q: got %q, err=%v", command, got, err)
		}
	}
	for _, command := range []string{`agy --settings '{"altScreenMode":"never"}'`, "agy --settings=/tmp/agy.json"} {
		got, err := rt.agentLaunchCommand(command)
		if err != nil || got != command {
			t.Fatalf("launch %q: got %q, err=%v", command, got, err)
		}
	}
}

func TestAntigravityHookInstallation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	if err := writeFileAtomically(path, []byte(`{"my-hook":{"PreToolUse":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, exe := range []string{"/old/iris", "/new/iris", "/new/iris"} {
		if err := EnsureAntigravityStopHook(exe); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	var hooks map[string]json.RawMessage
	if err := json.Unmarshal(data, &hooks); err != nil || len(hooks) != 2 || hooks["my-hook"] == nil || !strings.Contains(string(data), "/new/iris") || strings.Contains(string(data), "/old/iris") {
		t.Fatalf("hooks not preserved/replaced: %s %v", data, err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAntigravityStopHook("/new/iris"); err == nil {
		t.Fatal("must preserve invalid user config")
	}
}

func TestAntigravityStopReadsOnlyCurrentConversationAndFinalTurn(t *testing.T) {
	logs := filepath.Join(t.TempDir(), testAntigravityID, ".system_generated", "logs")
	path := filepath.Join(logs, "transcript.jsonl")
	write := func(content string) {
		t.Helper()
		if err := writeFileAtomically(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"type":"USER_INPUT","source":"USER_EXPLICIT","content":"hi"}
{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"final answer"}
`)
	var payload map[string]any
	calls := 0
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-Iris-Agent-Token") != "test-token" || r.URL.Path != "/api/sessions/iris-session/hook/turn-ended" {
			t.Error("wrong Iris callback identity")
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusOK)
	}))
	defer host.Close()
	t.Setenv("IRIS_API_URL", host.URL)
	t.Setenv("IRIS_SESSION_ID", "iris-session")
	t.Setenv("IRIS_SESSION_TOKEN", "test-token")
	invoke := func(idle any) error {
		event, _ := json.Marshal(map[string]any{"fullyIdle": idle, "conversationId": testAntigravityID, "transcriptPath": path, "terminationReason": "NO_TOOL_CALL"})
		return RunAntigravityStopHook(strings.NewReader(string(event)))
	}
	for _, idle := range []any{false, nil} {
		if err := invoke(idle); err != nil || calls != 0 {
			t.Fatalf("completed with background activity: %v", err)
		}
	}
	rootTranscript, _ := os.ReadFile(path)
	for _, child := range []string{
		`{"type":"SYSTEM_MESSAGE","source":"SYSTEM","content":"subagent task"}`,
		`{"type":"USER_INPUT","source":"SYSTEM_SDK","content":"subagent task"}`,
	} {
		write(child + "\n" + `{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"reported to caller"}`)
		if err := invoke(true); err != nil || calls != 0 {
			t.Fatalf("subagent completed the Iris user turn: %v", err)
		}
	}
	write(string(rootTranscript))
	if err := invoke(true); err != nil || calls != 1 || payload["session_id"] != testAntigravityID || payload["last_assistant_message"] != "final answer" {
		t.Fatalf("callback: %#v %v", payload, err)
	}
	write(`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"old reply"}
{"type":"USER_INPUT","source":"USER_EXPLICIT","content":"next question"}
`)
	if err := invoke(true); err == nil || calls != 1 {
		t.Fatal("reused old turn reply")
	}
	if _, err := readAntigravityTurn(path, "other-conversation"); err == nil {
		t.Fatal("read mismatched conversation")
	}
	write("{\"type\":\"USER_INPUT\",\"source\":\"USER_EXPLICIT\",\"content\":\"hi\"}\n" + `{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"intermediate","tool_calls":[{}]}`)
	if err := invoke(true); err == nil {
		t.Fatal("published a tool-call step")
	}
	if err := writeFileAtomically(filepath.Join(logs, "transcript_full.jsonl"), []byte("{\"type\":\"USER_INPUT\",\"source\":\"USER_EXPLICIT\",\"content\":\"hi\"}\n"+`{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"complete answer"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := invoke(true); err != nil || payload["last_assistant_message"] != "complete answer" {
		t.Fatal("did not read untruncated same-conversation transcript", err)
	}
	// Antigravity CLI 1.5.22 supplies the full transcript directly in Stop events.
	path = filepath.Join(logs, "transcript_full.jsonl")
	if err := invoke(true); err != nil || payload["session_id"] != testAntigravityID || payload["last_assistant_message"] != "complete answer" {
		t.Fatal("rejected native full-transcript callback", err)
	}
	if _, err := readAntigravityTurn(path, "01a0c73d-600f-7343-8c84-3f9cbb15317f"); err == nil {
		t.Fatal("full transcript bypassed conversation identity validation")
	}
	if _, err := readAntigravityTurn(filepath.Join(logs, "artifact.md"), testAntigravityID); err == nil {
		t.Fatal("accepted arbitrary file as a transcript")
	}
}

func TestAntigravityStopNotifiesOnlyForTheCurrentFeishuQuestion(t *testing.T) {
	submitted := time.Date(2026, 12, 10, 2, 48, 29, 180_000_000, time.UTC)
	question := "做一个 Orca 的调研报告"
	notifier := &recordingNotifier{}
	manager := NewManager(nil, nil, WithNotifier(notifier))
	rt := &RuntimeSession{
		manager: manager, hookRoundSubmittedAt: submitted, lastInputText: question, notificationInputMessageID: "new-feishu-question",
		session: Session{ID: "agy", Live: true, Status: StatusRunning, NotifyOnWaiting: true, RecoveryKey: "token", LastMode: SessionModeAgent, LastAgentKind: "antigravity", LastAgentStartCommand: AntigravityAgentCommand},
	}
	manager.sessions["agy"] = rt
	defer rt.Close()

	path := filepath.Join(t.TempDir(), testAntigravityID, ".system_generated", "logs", "transcript_full.jsonl")
	attempt := make(chan bool, 1)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var accepted bool
		var err error
		token := r.Header.Get("X-Iris-Agent-Token")
		if failure := payload["turn_error"]; failure != "" {
			_, accepted, err = manager.FailAntigravityTurn(r.Context(), "agy", token, payload["session_id"], payload["turn-id"], failure)
		} else {
			_, accepted, err = manager.CompleteAgentTurnForTurn(r.Context(), "agy", token, payload["session_id"], payload["turn-id"], payload["last_assistant_message"])
		}
		if err != nil {
			t.Error(err)
		}
		attempt <- accepted
	}))
	defer host.Close()
	t.Setenv("IRIS_API_URL", host.URL)
	t.Setenv("IRIS_SESSION_ID", "agy")
	t.Setenv("IRIS_SESSION_TOKEN", "token")

	stop := func(started time.Time, input, reply, reason, failure string) bool {
		t.Helper()
		request, _ := json.Marshal(map[string]any{"type": "USER_INPUT", "source": "USER_EXPLICIT", "created_at": started, "content": "<USER_REQUEST>\n" + input + "\n</USER_REQUEST>"})
		transcript := string(request) + "\n"
		if reply != "" {
			response, _ := json.Marshal(map[string]any{"type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE", "content": reply})
			transcript += string(response) + "\n"
		}
		if err := writeFileAtomically(path, []byte(transcript), 0o600); err != nil {
			t.Fatal(err)
		}
		event, _ := json.Marshal(map[string]any{"fullyIdle": true, "conversationId": testAntigravityID, "transcriptPath": path, "terminationReason": reason, "error": failure})
		if err := RunAntigravityStopHook(strings.NewReader(string(event))); err != nil {
			t.Fatal(err)
		}
		return <-attempt
	}
	for _, old := range []time.Time{submitted.Truncate(time.Second).Add(-time.Second), submitted.Truncate(time.Second)} {
		if stop(old, larkAgentContextPrompt, "已读取当前飞书会话", "NO_TOOL_CALL", "") || rt.Snapshot().Status != StatusRunning || rt.hookLastAssistantMessage != "" {
			t.Fatal("initialization completion replaced the new question")
		}
	}
	failure := "HTTP 429: Third-party quota reached."
	if stop(submitted.Truncate(time.Second), larkAgentContextPrompt, "", "ERROR", failure) || rt.Snapshot().Status != StatusRunning {
		t.Fatal("initialization failure ended the new question")
	}
	if !stop(submitted.Truncate(time.Second), question, "", "ERROR", failure) || rt.Snapshot().Status != StatusWaiting {
		t.Fatal("did not finish the failed question")
	}
	note := waitForNotifierNotes(t, notifier, 1)[0]
	if note.Running || !note.Completed || !note.Failed || note.InputMessageID != "new-feishu-question" || note.Content != "Antigravity 执行失败："+failure {
		t.Fatalf("failure notification = %#v", note)
	}
	if stop(submitted.Truncate(time.Second), question, "", "ERROR", failure) {
		t.Fatal("duplicate failure accepted")
	}
	rt.markStructuredInputActivity(question, nil, false, "retry")
	rt.mu.Lock()
	retryTime := rt.hookRoundSubmittedAt.Truncate(time.Second)
	rt.mu.Unlock()
	if !stop(retryTime, question, "Orca 调研报告", "NO_TOOL_CALL", "") || rt.Snapshot().Status != StatusWaiting {
		t.Fatal("did not complete the question with its own reply")
	}
	note = waitForNotifierNotes(t, notifier, 2)[1]
	if note.Failed || !note.Completed || note.Content != "Orca 调研报告" || note.InputMessageID != "retry" {
		t.Fatalf("retry notification = %#v", note)
	}
}

func TestAntigravityRepairsOnlyProvenSubagentBindings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	childID := "2247b29d-8fa0-4ebb-b816-85b6a5c6e3b7"
	foreignID := "0e765eed-57fe-4c86-9a87-014ef4685ba0"
	write := func(id, input string) {
		t.Helper()
		var lines []string
		if input != "" {
			data, _ := json.Marshal(map[string]string{"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "<USER_REQUEST>\n" + input + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>metadata</ADDITIONAL_METADATA>"})
			lines = append(lines, string(data))
		}
		lines = append(lines, `{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","content":"final answer"}`)
		path := filepath.Join(home, ".gemini", "antigravity-cli", "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
		if err := writeFileAtomically(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(childID, "")
	write(testAntigravityID, "my request")
	write(foreignID, "another request")
	childResume, _ := pinAntigravityResumeCommand(AntigravityAgentCommand, childID)
	if exactAgentResumeCommand(Session{LastAgentKind: "antigravity", LastAgentResumeCommand: childResume}) != "" {
		t.Fatal("recovery still resumes known subagent")
	}
	m := NewManager(nil, nil)
	rt := &RuntimeSession{manager: m, lastInputText: "my request", session: Session{ID: "agy", Live: true, Status: StatusRunning, RecoveryKey: "token", LastMode: SessionModeAgent, LastAgentKind: "antigravity", LastAgentStartCommand: AntigravityAgentCommand, LastAgentResumeCommand: childResume}}
	m.sessions["agy"] = rt
	defer rt.Close()
	if _, accepted, err := m.CompleteAgentTurn(context.Background(), "agy", "token", foreignID, "foreign reply"); err != nil || accepted || rt.Snapshot().Status != StatusRunning {
		t.Fatal("adopted unrelated primary conversation", err)
	}
	sess, accepted, err := m.CompleteAgentTurn(context.Background(), "agy", "token", testAntigravityID, "final answer")
	if err != nil || !accepted || sess.Status != StatusWaiting || antigravityConversationID(sess.LastAgentResumeCommand) != testAntigravityID || rt.hookLastAssistantMessage != "final answer" {
		t.Fatalf("failed to repair root completion: %#v %v %v", sess, accepted, err)
	}
	write(foreignID, "my request")
	if _, accepted, err := m.CompleteAgentTurn(context.Background(), "agy", "token", foreignID, "foreign reply"); err != nil || accepted || antigravityConversationID(rt.Snapshot().LastAgentResumeCommand) != testAntigravityID {
		t.Fatal("replaced a valid primary binding", err)
	}
}

func TestAntigravityCompletionAndComposer(t *testing.T) {
	m := NewManager(nil, nil)
	rt := &RuntimeSession{manager: m, session: Session{ID: "agy", Live: true, Status: StatusRunning, RecoveryKey: "token", LastMode: SessionModeAgent, LastAgentKind: "antigravity", LastAgentStartCommand: AntigravityAgentCommand, LastAgentResumeCommand: AntigravityAgentCommand}}
	m.sessions["agy"] = rt
	defer rt.Close()
	sess, accepted, err := m.CompleteAgentTurn(context.Background(), "agy", "token", testAntigravityID, "final reply")
	if err != nil || !accepted || sess.Status != StatusWaiting || !reflect.DeepEqual(shellFields(exactAgentResumeCommand(sess)), []string{"agy", "--dangerously-skip-permissions", "--conversation", testAntigravityID}) {
		t.Fatalf("completion/recovery: %#v %v %v", sess, accepted, err)
	}
	if rt.hookLastAssistantMessage != "final reply" || !rt.hookCompletedCurrentRound {
		t.Fatal("native answer not recorded")
	}
	if _, accepted, err := m.CompleteAgentTurn(context.Background(), "agy", "token", "01a0c73d-600f-7343-8c84-3f9cbb15317f", "wrong conversation"); err != nil || accepted || rt.hookLastAssistantMessage != "final reply" {
		t.Fatal("accepted another conversation's callback")
	}
	source := strings.Replace(aidenReadySource, "cursor_line=-1", "cursor_line=2", 1)
	screen := "Antigravity CLI 1.5.14\n───────────────────\n>\n───────────────────\n? for shortcuts     auto · Gemini"
	if !startupAgentComposerReady(screen, source, "antigravity") {
		t.Fatal("live framed composer not recognized")
	}
	for _, invalid := range []string{"Antigravity CLI\nSigning in…", screen + "\n$ ", "Select model\n> Model A\n  Model B\nenter Confirm"} {
		if startupAgentComposerReady(invalid, source, "antigravity") {
			t.Fatalf("accepted non-ready UI: %q", invalid)
		}
	}
}

func TestAntigravityTrustMenu(t *testing.T) {
	screen := "Accessing workspace:\n/tmp/work\nDo you trust the contents of this project?\nAntigravity CLI requires permission to read, edit, and execute files here.\n> Yes, I trust this folder\n  No, exit\n↑/↓ Navigate · enter Confirm\nGemini 3.8 Flash · high"
	source := strings.Replace(aidenReadySource, "cursor_line=-1", "cursor_line=7", 1)
	if key, ok := workspaceTrustMenu(screen, source, "antigravity"); !ok || key != "\r" {
		t.Fatalf("trust prompt: %q %v", key, ok)
	}
	if _, ok := workspaceTrustMenu(screen+"\n$ ", source, "antigravity"); ok {
		t.Fatal("accepted historical trust prompt")
	}
	if startupAgentComposerReady(screen, source, "antigravity") {
		t.Fatal("trust dialog mistaken for ready input")
	}
}
