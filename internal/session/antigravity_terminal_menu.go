package session

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var antigravityQuestionTitle = regexp.MustCompile(`(?i)^question(?: \d+/\d+)?:\s*(.+)$`)
var antigravityMenuStatus = regexp.MustCompile(`^ {20,}(?:\S|.+ · (?:minimal|low|medium|high|xhigh|max))\s*$`)

func detectAntigravityTerminalMenu(text, sessionID string, version, snapshotVersion int64) (*TerminalInteraction, bool) {
	lines := splitVisibleLines(trimVisibleText(text))
	footer := len(lines) - 1
	// The full-screen picker draws the model status below its keyboard hints.
	for footer >= 0 && (strings.TrimSpace(lines[footer]) == "" || antigravityMenuStatus.MatchString(lines[footer])) {
		footer--
	}
	if footer < 0 {
		return nil, false
	}
	hint := strings.ToLower(strings.Join(strings.Fields(lines[footer]), " "))
	if strings.HasPrefix(hint, "keyboard: ↑/↓ navigate") && strings.Contains(hint, "enter select") && strings.Contains(hint, "esc go back") {
		return antigravityModelMenu(lines[:footer], hint, sessionID, version, snapshotVersion), true
	}
	if strings.HasPrefix(hint, "↑/↓ navigate") && strings.Contains(hint, "enter ") && strings.Contains(hint, "skip") &&
		slices.ContainsFunc(lines[:footer], func(line string) bool { return antigravityQuestionTitle.MatchString(strings.TrimSpace(line)) }) {
		return antigravityQuestionMenu(lines[:footer], hint, sessionID, version, snapshotVersion), true
	}
	if strings.HasPrefix(hint, "enter ") && strings.Contains(hint, "esc back") {
		writeIn := false
		for i := footer - 1; i >= 0; i-- {
			line := strings.TrimSpace(lines[i])
			if line == "Your answer:" {
				writeIn = true
			}
			if heading := antigravityQuestionTitle.FindStringSubmatch(line); heading != nil {
				if writeIn {
					return newTerminalMenu(sessionID, "请在终端填写答案 · "+heading[1], version, snapshotVersion,
						[]TerminalInteractionOption{{ID: "cancel", Label: "返回选项", Input: "\x1b"}}), true
				}
				break
			}
		}
	}
	return nil, false
}

func antigravityModelMenu(lines []string, hint, sessionID string, version, snapshotVersion int64) *TerminalInteraction {
	title := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "Switch Model" {
			title = i
			break
		}
	}
	if title < 0 {
		return nil
	}
	start := title + 1
	for start < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[start]), "Search:") {
		start++
	}
	if start == len(lines) {
		return nil
	}
	start++
	for start < len(lines) && (strings.TrimSpace(lines[start]) == "" || isPureHorizontalRuleLine(strings.TrimSpace(lines[start]))) {
		start++
	}
	end := start
	for end < len(lines) {
		line := lines[end]
		label := strings.TrimSpace(line)
		if (!strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "> ")) || label == "" ||
			strings.HasPrefix(label, "Effort ") || strings.HasPrefix(label, "Executor ") || isPureHorizontalRuleLine(label) {
			break
		}
		end++
	}
	menu := DetectTerminalMenu("切换模型\n\n"+strings.Join(lines[start:end], "\n")+"\n↑/↓ Navigate · enter Select · esc Back", sessionID, version, snapshotVersion)
	if menu == nil {
		return nil
	}
	if strings.Contains(hint, "←/→ effort") {
		options := append(menu.Options,
			TerminalInteractionOption{ID: "effort_left", Label: "← 降低推理强度", Input: "\x1b[D"},
			TerminalInteractionOption{ID: "effort_right", Label: "→ 提高推理强度", Input: "\x1b[C"})
		return newTerminalMenu(sessionID, menu.Title, version, snapshotVersion, options)
	}
	return menu
}

func antigravityQuestionMenu(lines []string, hint, sessionID string, version, snapshotVersion int64) *TerminalInteraction {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := end
	for start > 0 && menuNumberRE.MatchString(strings.TrimPrefix(strings.TrimSpace(lines[start-1]), "> ")) {
		start--
	}
	if start == end {
		return nil
	}
	var title string
	for i := start - 1; i >= max(0, start-5); i-- {
		if heading := antigravityQuestionTitle.FindStringSubmatch(strings.TrimSpace(lines[i])); heading != nil {
			title = strings.TrimSpace(lines[i])
			break
		}
	}
	if title == "" {
		return nil
	}
	for i, line := range lines[start:end] {
		match := menuNumberRE.FindStringSubmatch(strings.TrimPrefix(strings.TrimSpace(line), "> "))
		number, _ := strconv.Atoi(match[1])
		if number != i+1 {
			return nil
		}
	}
	menu := DetectTerminalMenu(title+"\n\n"+strings.Join(lines[start:end], "\n")+"\n"+hint, sessionID, version, snapshotVersion)
	if menu == nil {
		return nil
	}
	options := menu.Options
	for i := range options {
		switch options[i].ID {
		case "back":
			options[i].Label = "上一题"
		case "cancel":
			options[i].Label = "跳过"
		}
	}
	if strings.Contains(hint, "→ next") {
		options = append(options, TerminalInteractionOption{ID: "next", Label: "下一题", Input: "\x1b[C"})
	}
	return newTerminalMenu(sessionID, title, version, snapshotVersion, options)
}
