package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type larkTopicReplyKey struct{}

func (rt *RuntimeSession) nameUntitledTopic(ctx context.Context, question string) error {
	rt.mu.Lock()
	if rt.session.LarkTopicRootID == "" || !strings.HasSuffix(rt.session.Name, " · 新话题") || strings.TrimSpace(question) == "" {
		rt.mu.Unlock()
		return nil
	}
	rt.session.Name = strings.TrimSuffix(rt.session.Name, "新话题") + larkTopicTitle(question)
	rt.session.UpdatedAt = time.Now().UTC()
	sess := rt.session
	rt.mu.Unlock()
	return rt.manager.persist(ctx, sess)
}

func parseLarkTopicCommand(text string) (string, bool) {
	parts := strings.Fields(text)
	if len(parts) == 0 || (parts[0] != "/t" && parts[0] != "/topic") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), parts[0])), true
}

func larkTopicTitle(question string) string {
	title := strings.Join(strings.Fields(question), " ")
	if title == "" {
		return "新话题"
	}
	runes := []rune(title)
	if len(runes) > 10 {
		title = string(runes[:10]) + "..."
	}
	return title
}

func (b *LarkReplyBridge) findTopicSession(ctx context.Context, chatID, rootID, threadID string) (Session, bool) {
	if b == nil || b.manager == nil || chatID == "" || (rootID == "" && threadID == "") {
		return Session{}, false
	}
	// ponytail: use the existing session list; index bindings if session counts grow large.
	sessions, err := b.manager.ListSessions(ctx)
	if err != nil {
		return Session{}, false
	}
	for _, sess := range sessions {
		if threadID != "" && sess.LarkThreadID != threadID {
			continue
		}
		if sess.LarkChatID == chatID && sess.LarkTopicRootID != "" &&
			((rootID != "" && sess.LarkTopicRootID == rootID) || (threadID != "" && sess.LarkThreadID == threadID)) {
			return sess, true
		}
	}
	return Session{}, false
}

func (b *LarkReplyBridge) topicReplyContext(ctx context.Context, route larkRouteContext) context.Context {
	return context.WithValue(ctx, larkTopicReplyKey{}, route.ThreadID != "")
}

func (b *LarkReplyBridge) createTopicSession(ctx context.Context, route larkRouteContext, question string, incoming larkIncomingMessage) (sessionID string, err error) {
	defer func() {
		if err != nil {
			_ = b.replyLarkText(ctx, route.MessageID, "创建话题会话失败："+err.Error())
		}
	}()
	if !isLarkGroupChatType(route.ChatType) || route.ChatID == "" || route.MessageID == "" {
		return "", b.replyLarkText(ctx, route.MessageID, "请在群里使用 /t 问题 或 /topic 问题 创建话题。")
	}
	// Ordinary group quotes also have root_id; only thread_id identifies a topic.
	if route.ThreadID != "" {
		return "", b.replyLarkText(ctx, route.MessageID, "请回到群里发送 /t 问题，创建一个新的独立话题。")
	}
	b.groupSessionMu.Lock()
	defer b.groupSessionMu.Unlock()
	if existing, found := b.findTopicSession(ctx, route.ChatID, route.MessageID, ""); found {
		return existing.ID, nil
	}
	parent, found, err := b.manager.FindSessionByLarkChatID(ctx, route.ChatID)
	if err != nil {
		return "", err
	}
	if !found || parent.LastAgentStartCommand == "" || parent.LastCWD == "" {
		return "", b.replyLarkText(ctx, route.MessageID, "请先在群主会话中启动 Agent，再创建话题；话题会继承当前 Agent 和目录。")
	}
	if b.apiClient == nil {
		return "", fmt.Errorf("Feishu topic API unavailable")
	}
	text := question
	if strings.TrimSpace(text) == "" {
		text = "新话题"
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	// Keep retries stable and below Feishu's 50-character message UUID limit.
	uuid := fmt.Sprintf("%x", sha256.Sum256([]byte("topic:"+b.appID+":"+route.MessageID)))[:32]
	req := larkim.NewReplyMessageReqBuilder().MessageId(route.MessageID).Body(
		larkim.NewReplyMessageReqBodyBuilder().MsgType("text").Content(string(content)).ReplyInThread(true).Uuid(uuid).Build(),
	).Build()
	resp, err := b.apiClient.Im.V1.Message.Reply(ctx, req)
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", fmt.Errorf("创建话题失败 code %d: %s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || valueOf(resp.Data.MessageId) == "" || valueOf(resp.Data.ThreadId) == "" {
		return "", fmt.Errorf("飞书未返回新话题 ID")
	}
	route.RootID, route.ThreadID = valueOf(resp.Data.RootId), valueOf(resp.Data.ThreadId)
	if route.RootID == "" {
		route.RootID = route.MessageID
	}
	id, err := b.startTopicSession(ctx, route, parent, question, incoming)
	if id != "" {
		b.manager.messageRegistry().remember(id, valueOf(resp.Data.MessageId))
	}
	return id, err
}

// An existing Feishu topic starts an Agent only on its first addressed request.
func (b *LarkReplyBridge) joinTopicSession(ctx context.Context, route larkRouteContext, incoming larkIncomingMessage) (string, bool, error) {
	if !isLarkGroupChatType(route.ChatType) || route.ChatID == "" || route.ThreadID == "" || !b.routeContextMentionsBot(ctx, route) {
		return "", false, nil
	}
	question := cleanLarkText(incoming.Text)
	if question == "" && len(incoming.Attachments) == 0 && incoming.Referenced == nil {
		return "", false, nil
	}
	if isStopCommand(question) || isCurrentRoundCommand(question) {
		return "", false, nil
	}
	b.groupSessionMu.Lock()
	defer b.groupSessionMu.Unlock()
	if existing, found := b.findTopicSession(ctx, route.ChatID, route.RootID, route.ThreadID); found {
		return existing.ID, false, nil
	}
	parent, found, err := b.manager.FindSessionByLarkChatID(ctx, route.ChatID)
	if err != nil {
		return "", false, err
	}
	if !found {
		agent, _ := b.manager.AgentConfig()
		parent = Session{Name: "飞书群", LastCWD: b.manager.defaultSessionWorkspaceDir(), LastAgentID: agent.ID, LastAgentKind: agent.Kind, LastAgentStartCommand: agent.Command}
	}
	// Without root_id, the first request is a safe reply anchor in this thread;
	// routing and history remain isolated by the authoritative thread_id.
	if route.RootID == "" {
		route.RootID = route.MessageID
	}
	id, err := b.startTopicSession(ctx, route, parent, question, incoming)
	return id, true, err
}

func (b *LarkReplyBridge) startTopicSession(ctx context.Context, route larkRouteContext, parent Session, question string, incoming larkIncomingMessage) (string, error) {
	ctx = context.WithValue(ctx, larkTopicReplyKey{}, true)
	groupName := parent.Name
	if b.fetchChatMetadata != nil {
		if meta, err := b.fetchChatMetadata(ctx, route.ChatID); err == nil && strings.TrimSpace(meta.ChatName) != "" {
			groupName = meta.ChatName
		}
	}
	name := "[话题] " + groupName + " · " + larkTopicTitle(question)
	seed := Session{LastCWD: parent.LastCWD, LarkChatID: route.ChatID, LarkTopicRootID: route.RootID, LarkThreadID: route.ThreadID, DeveloperModeEnabled: parent.DeveloperModeEnabled, LarkMentionModeEnabled: true}
	// Only copy the launch command. Recovery identity and Agent home are new.
	agent := AgentConfig{ID: parent.LastAgentID, Kind: parent.LastAgentKind, Command: parent.LastAgentStartCommand}
	sess, err := b.manager.createSession(ctx, name, seed, agent)
	if err != nil {
		return "", err
	}
	b.manager.messageRegistry().remember(sess.ID, route.MessageID, route.RootID)
	b.recordAgentLarkContext(sess, route)
	rt, _ := b.manager.GetRuntime(sess.ID)
	rt.SetNotificationMentionOpenID(route.notificationMentionOpenID())
	prompt := "请使用 iris-feishu-context，以 scope=group 读取来源飞书群最近的消息，仅用于了解背景。当前是独立的话题会话；不要恢复或执行历史任务。"
	if question == "" && len(incoming.Attachments) == 0 {
		prompt += "了解背景后等待用户的新输入。"
	} else {
		prompt += "然后只回答下面这条新问题：\n\n" + question
	}
	if incoming.Referenced != nil {
		prompt = formatLarkReferencedInput(incoming.Referenced, prompt)
	}
	if larkAgentSlashCommandRE.MatchString(question) {
		prompt = question
	}
	if len(incoming.Attachments) > 0 {
		// Reuse attachment delivery after startup; never send file paths before download.
		_, err = b.enableLarkSessionNotifications(ctx, sess)
		if err != nil {
			return sess.ID, err
		}
		return b.routeAttachments(ctx, route, prompt, []string{prompt}, incoming.Attachments, route.MessageID)
	}
	b.enqueuePipelineWithFirstMode(sess.ID, []string{prompt}, route.notificationMentionOpenID(), true, route)
	_, err = b.enableLarkSessionNotifications(ctx, sess)
	if err == nil {
		rt.beginStartupNotification(route.notificationMentionOpenID())
	}
	return sess.ID, err
}
