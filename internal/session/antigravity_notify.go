package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const antigravityStopModeFlag = "--antigravity-stop"

var errAntigravityNoUserRequest = errors.New("Antigravity conversation has no explicit user request")
var errAntigravityNoFinalReply = errors.New("Antigravity transcript has no final assistant reply for the current turn")

func IsAntigravityStopInvocation(args []string) bool {
	return len(args) > 0 && args[0] == antigravityStopModeFlag
}

func EnsureAntigravityStopHook(executable string) error {
	home := strings.TrimSpace(userHomeDir())
	if home == "" || home == "." || strings.TrimSpace(executable) == "" {
		return errors.New("cannot resolve Antigravity config directory or Iris executable")
	}
	executable, err := filepath.Abs(executable)
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	root := map[string]json.RawMessage{}
	content, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(content) > 0 {
		if err := json.Unmarshal(content, &root); err != nil {
			return fmt.Errorf("parse Antigravity hooks: %w", err)
		}
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}
	// Antigravity uses named hook definitions, not Claude's hooks.Stop schema.
	root["iris-antigravity-completion"], _ = json.Marshal(map[string]any{
		"Stop": []any{map[string]any{"type": "command", "command": shellQuote(executable) + " " + antigravityStopModeFlag, "timeout": 5}},
	})
	updated, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(content)) == string(updated) {
		return nil
	}
	return writeFileAtomically(path, append(updated, '\n'), 0o600)
}

func RunAntigravityStopHook(reader io.Reader) error {
	if reader == nil {
		return errors.New("missing Antigravity Stop input")
	}
	var event struct {
		ConversationID    string `json:"conversationId"`
		TranscriptPath    string `json:"transcriptPath"`
		FullyIdle         *bool  `json:"fullyIdle"`
		TerminationReason string `json:"terminationReason"`
		Error             string `json:"error"`
	}
	data, err := io.ReadAll(io.LimitReader(reader, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return errors.New("Antigravity Stop input exceeds 1 MiB")
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return err
	}
	if firstNonEmptyEnv("IRIS_SESSION_TOKEN") == "" || event.FullyIdle == nil || !*event.FullyIdle {
		return nil
	}
	if !validCodexThreadID(event.ConversationID) {
		return errors.New("invalid Antigravity conversation ID")
	}
	turn, err := readAntigravityTurn(event.TranscriptPath, event.ConversationID)
	if errors.Is(err, errAntigravityNoUserRequest) {
		return nil // Subagents inherit Iris's environment but cannot complete its user turn.
	}
	failure := strings.TrimSpace(event.Error)
	switch reason := strings.ToUpper(strings.TrimSpace(event.TerminationReason)); reason {
	case "ERROR", "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED":
		if failure == "" {
			failure = reason
		}
	}
	if err != nil && !(failure != "" && errors.Is(err, errAntigravityNoFinalReply)) {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"session_id": event.ConversationID, "last_assistant_message": turn.reply,
		"turn-id":    turn.submitted.Format(time.RFC3339Nano) + "/" + notifyContentHash(turn.input),
		"turn_error": failure,
	})
	if err != nil {
		return err
	}
	return postAgentTurnCompleted(payload)
}

type antigravityTurn struct {
	submitted time.Time
	input     string
	reply     string
}

func readAntigravityTurn(path, conversationID string) (antigravityTurn, error) {
	path = filepath.Clean(path)
	logs := filepath.Dir(path)
	conversation := filepath.Dir(filepath.Dir(logs))
	name := filepath.Base(path)
	if !validCodexThreadID(conversationID) || !filepath.IsAbs(path) || (name != "transcript.jsonl" && name != "transcript_full.jsonl") || filepath.Base(logs) != "logs" || filepath.Base(filepath.Dir(logs)) != ".system_generated" || filepath.Base(conversation) != conversationID {
		return antigravityTurn{}, errors.New("Antigravity transcript does not match the event conversation")
	}
	// The compact transcript can truncate replies. Read the same conversation's
	// full transcript when present; never search another conversation or HOME.
	full := filepath.Join(logs, "transcript_full.jsonl")
	if _, err := os.Stat(full); err == nil {
		path = full
	} else if !errors.Is(err, os.ErrNotExist) {
		return antigravityTurn{}, err
	}
	f, err := os.Open(path)
	if err != nil {
		return antigravityTurn{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return antigravityTurn{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<20 {
		return antigravityTurn{}, errors.New("Antigravity transcript is not a regular file or exceeds 64 MiB")
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var turn antigravityTurn
	hasUserRequest := false
	for scanner.Scan() {
		var step struct {
			Type      string            `json:"type"`
			Source    string            `json:"source"`
			Status    string            `json:"status"`
			CreatedAt time.Time         `json:"created_at"`
			Content   json.RawMessage   `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &step); err != nil {
			return antigravityTurn{}, fmt.Errorf("parse Antigravity transcript: %w", err)
		}
		if step.Type == "USER_INPUT" {
			turn.reply = ""
			if step.Source == "USER_EXPLICIT" {
				hasUserRequest = true
				turn.submitted = step.CreatedAt
				turn.input = ""
				_ = json.Unmarshal(step.Content, &turn.input)
			}
		}
		if step.Type == "PLANNER_RESPONSE" && step.Source == "MODEL" {
			turn.reply = ""
			if step.Status == "DONE" && len(step.ToolCalls) == 0 {
				_ = json.Unmarshal(step.Content, &turn.reply)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return antigravityTurn{}, err
	}
	if !hasUserRequest {
		return antigravityTurn{}, errAntigravityNoUserRequest
	}
	if request, ok := strings.CutPrefix(turn.input, "<USER_REQUEST>\n"); ok {
		turn.input, _, _ = strings.Cut(request, "\n</USER_REQUEST>")
	}
	turn.input = strings.TrimSpace(turn.input)
	turn.reply = strings.TrimSpace(turn.reply)
	if turn.reply == "" {
		return turn, errAntigravityNoFinalReply
	}
	return turn, nil
}

func matchesAntigravityTurn(turnID string, submitted time.Time, input string) bool {
	stamp, digest, ok := strings.Cut(turnID, "/")
	started, err := time.Parse(time.RFC3339Nano, stamp)
	boundary := submitted.Truncate(time.Second)
	if !ok || err != nil || started.IsZero() || started.Before(boundary) {
		return false
	}
	// Antigravity transcripts can round to seconds. For a known Feishu prompt,
	// disambiguate starts in the submission second with the recorded request.
	if started.Equal(boundary) {
		return input == "" || digest == notifyContentHash(input)
	}
	return !started.Before(submitted)
}

func antigravityKnownSubagent(conversationID string) bool {
	if !validCodexThreadID(conversationID) {
		return false
	}
	path := filepath.Join(userHomeDir(), ".gemini", "antigravity-cli", "brain", conversationID, ".system_generated", "logs", "transcript_full.jsonl")
	_, err := readAntigravityTurn(path, conversationID)
	return errors.Is(err, errAntigravityNoUserRequest)
}

func antigravityCanReplaceSubagent(pinned, conversationID, input string) bool {
	if !antigravityKnownSubagent(pinned) || !validCodexThreadID(conversationID) {
		return false
	}
	path := filepath.Join(userHomeDir(), ".gemini", "antigravity-cli", "brain", conversationID, ".system_generated", "logs", "transcript_full.jsonl")
	turn, err := readAntigravityTurn(path, conversationID)
	return (err == nil || errors.Is(err, errAntigravityNoFinalReply)) && strings.TrimSpace(input) != "" && turn.input == strings.TrimSpace(input)
}

func antigravityTerminalCommand(command string) string {
	for _, arg := range shellFields(command) {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--settings" || flag == "-settings" || flag == "--" {
			return command
		}
	}
	// Inline redraws can leave duplicate rows when the browser terminal is resized.
	return strings.TrimSpace(command) + ` --settings '{"altScreenMode":"always"}'`
}

func antigravityConversationID(command string) string {
	argv := shellFields(command)
	for i, arg := range argv {
		if arg == "--conversation" && i+1 < len(argv) && validCodexThreadID(argv[i+1]) {
			return argv[i+1]
		}
		if id, ok := strings.CutPrefix(arg, "--conversation="); ok && validCodexThreadID(id) {
			return id
		}
	}
	return ""
}

func pinAntigravityResumeCommand(command, conversationID string) (string, bool) {
	if !validCodexThreadID(conversationID) {
		return command, false
	}
	argv := shellFields(command)
	start := 0
	for start < len(argv) && isShellEnvAssignment(argv[start]) {
		start++
	}
	if start >= len(argv) || shellCommandBase(argv[start]) != "agy" {
		return command, false
	}
	result := append([]string{}, argv[:start+1]...)
	for i := start + 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--continue" || arg == "-c" || strings.HasPrefix(arg, "--conversation=") {
			continue
		}
		if arg == "--conversation" {
			i++
			continue
		}
		result = append(result, arg)
	}
	result = append(result, "--conversation", conversationID)
	resume := joinShellCommand(result[start:])
	if start > 0 {
		resume = joinEnvAssignments(result[:start]) + " " + resume
	}
	return resume, true
}
