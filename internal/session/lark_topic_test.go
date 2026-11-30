package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestExistingTopicStartsOnlyOnFirstAddressedRequest(t *testing.T) {
	for _, inherited := range []bool{false, true} {
		t.Run(fmt.Sprintf("inherit=%v", inherited), func(t *testing.T) {
			ctx := context.Background()
			launcher := &recordingLauncher{}
			st := newMemoryStore()
			m := NewManager(st, launcher, WithIsolatedMessageRegistry())
			m.SetDefaultWorkspaceDir(t.TempDir())
			m.SetAgentConfig(AgentConfig{Kind: "aiden"}, nil)
			b := NewLarkReplyBridge("topic-app", "secret", m, t.TempDir())
			b.fetchChatMetadata = func(context.Context, string) (LarkChatMetadata, error) {
				return LarkChatMetadata{ChatName: "研发群", ChatType: "topic"}, nil
			}
			b.fetchReferencedMessages = nil
			b.replyText = func(context.Context, string, string) error { t.Error("unexpected rejection"); return nil }
			event := &larkim.P2ChatMemberBotAddedV1{Event: &larkim.P2ChatMemberBotAddedV1Data{ChatId: strPtr("group"), Name: strPtr("研发群")}}
			if err := b.HandleP2ChatMemberBotAdded(ctx, event); err != nil || len(launcher.terminals) != 0 {
				t.Fatalf("bot-added started Agent: %v", err)
			}
			for _, input := range []struct {
				mentioned bool
				text      string
			}{{false, "群里其他人的消息"}, {true, ""}} {
				id, err := b.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: "ignored-" + input.text, RootID: "root", ThreadID: "thread", ChatID: "group", ChatType: "group", MentionedBot: input.mentioned}, larkIncomingMessage{Text: input.text})
				if err != nil || id != "" || len(launcher.terminals) != 0 {
					t.Fatalf("unaddressed/empty request started Agent: %s %v", id, err)
				}
			}
			parentID, parentKey := "", ""
			if inherited {
				parent, err := m.CreateSession(ctx, "main")
				if err != nil {
					t.Fatal(err)
				}
				defer m.DeleteSession(ctx, parent.ID)
				parentID, parentKey = parent.ID, parent.RecoveryKey
				rt, _ := m.GetRuntime(parent.ID)
				rt.RecordShellCommandForRecovery("/exit")
				rt.RecordShellCommandForRecovery("cd '/tmp/current project'")
				rt.ConfigureAgentForRecovery(AgentConfig{Kind: "codex"})
				if _, _, err := m.BindLarkChat(ctx, parent.ID, "group"); err != nil {
					t.Fatal(err)
				}
			}
			question := "修复登录问题并检查完整上下文"
			route := larkRouteContext{MessageID: "first", RootID: "root", ThreadID: "thread", ChatID: "group", ChatType: "group", SenderType: "user", SenderOpenID: "ou-user", MentionedBot: true}
			id, err := b.RouteIncomingWithContext(ctx, route, larkIncomingMessage{Text: question})
			if err != nil || id == "" || id == parentID {
				t.Fatalf("first request: %s %v", id, err)
			}
			defer m.DeleteSession(ctx, id)
			sess, _, _ := m.GetSession(ctx, id)
			if sess.Name != "[话题] 研发群 · 修复登录问题并检查完..." || sess.LarkThreadID != "thread" || sess.LarkTopicRootID != "root" || !sess.LarkMentionModeEnabled || sess.RecoveryKey == parentKey {
				t.Fatalf("topic identity/name: %#v", sess)
			}
			if inherited && (sess.LastAgentKind != "codex" || sess.LastCWD != "/tmp/current project") || !inherited && sess.LastAgentKind != "aiden" {
				t.Fatalf("wrong Agent/directory: %#v", sess)
			}
			pending := b.popPipeline(id)
			if !strings.Contains(pending.Text, question) || !strings.Contains(pending.Text, "scope=group") || pending.InputMessageID != "first" {
				t.Fatalf("first input lost: %#v", pending)
			}
			before := len(launcher.terminals)
			if _, err := b.RouteIncomingWithContext(ctx, route, larkIncomingMessage{Text: question}); err != nil || len(launcher.terminals) != before {
				t.Fatal("duplicate first request created another Agent", err)
			}
			route.MessageID = "next"
			if next, err := b.RouteIncomingWithContext(ctx, route, larkIncomingMessage{Text: "第二个问题"}); err != nil || next != id || len(launcher.terminals) != before {
				t.Fatalf("did not reuse topic: %s %v", next, err)
			}
			updated, _, _ := m.GetSession(ctx, id)
			if updated.Name != sess.Name {
				t.Fatal("follow-up renamed topic")
			}
			restarted := NewManager(st, &recordingLauncher{}, WithIsolatedMessageRegistry())
			bridge := NewLarkReplyBridge("topic-app", "secret", restarted, t.TempDir())
			if got := bridge.resolveSessionID(ctx, "hello", "", "", "group", "group", "thread"); got != id {
				t.Fatal("topic binding not persisted")
			}
			if main, found, err := m.FindSessionByLarkChatID(ctx, "group"); err != nil || found != inherited || found && main.ID != parentID {
				t.Fatal("topic damaged main group binding")
			}
		})
	}
}

func TestExistingTopicsRemainIsolatedAndPreserveSlashInput(t *testing.T) {
	ctx := context.Background()
	launcher := &recordingLauncher{}
	m := NewManager(newMemoryStore(), launcher, WithIsolatedMessageRegistry())
	m.SetDefaultWorkspaceDir(t.TempDir())
	m.SetAgentConfig(AgentConfig{Kind: "codex"}, nil)
	b := NewLarkReplyBridge("app", "secret", m, t.TempDir())
	b.fetchChatMetadata = nil
	b.fetchReferencedMessages = nil
	var ids []string
	for _, thread := range []string{"thread-one", "thread-two"} {
		id, err := b.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: "first-" + thread, ThreadID: thread, ChatID: "group", ChatType: "group", MentionedBot: true}, larkIncomingMessage{Text: "/model"})
		if err != nil || id == "" {
			t.Fatalf("join: %s %v", id, err)
		}
		defer m.DeleteSession(ctx, id)
		ids = append(ids, id)
		pending := b.popPipeline(id)
		if pending.Text != "/model" {
			t.Fatal("slash command wrapped as natural language")
		}
		sess, _, _ := m.GetSession(ctx, id)
		if sess.LarkTopicRootID != "first-"+thread {
			t.Fatal("missing-root event has no safe reply anchor")
		}
	}
	if ids[0] == ids[1] {
		t.Fatal("topics shared a session")
	}
}

func TestBotAddedWithUnreadableChatDefersSession(t *testing.T) {
	launcher := &recordingLauncher{}
	m := NewManager(nil, launcher, WithIsolatedMessageRegistry())
	b := NewLarkReplyBridge("app", "secret", m, t.TempDir())
	b.fetchChatMetadata = func(context.Context, string) (LarkChatMetadata, error) {
		return LarkChatMetadata{}, errors.New("missing permission")
	}
	if err := b.HandleP2ChatMemberBotAdded(context.Background(), &larkim.P2ChatMemberBotAddedV1{Event: &larkim.P2ChatMemberBotAddedV1Data{ChatId: strPtr("group"), Name: strPtr("unknown")}}); err != nil || len(launcher.terminals) != 0 {
		t.Fatal("unverified group started an Agent", err)
	}
}

func TestConcurrentFirstTopicRequestsCreateOneSession(t *testing.T) {
	m := NewManager(nil, &recordingLauncher{}, WithIsolatedMessageRegistry())
	m.SetDefaultWorkspaceDir(t.TempDir())
	m.SetAgentConfig(AgentConfig{Kind: "codex"}, nil)
	b := NewLarkReplyBridge("app", "secret", m, t.TempDir())
	b.fetchChatMetadata = nil
	type result struct {
		id      string
		created bool
		err     error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			id, created, err := b.joinTopicSession(context.Background(), larkRouteContext{MessageID: fmt.Sprint(i), RootID: "root", ThreadID: "thread", ChatID: "group", ChatType: "group", MentionedBot: true}, larkIncomingMessage{Text: "first question"})
			results <- result{id, created, err}
		}(i)
	}
	a, c := <-results, <-results
	if a.err != nil || c.err != nil || a.id == "" || a.id != c.id || a.created == c.created {
		t.Fatalf("concurrent first requests: %#v %#v", a, c)
	}
	defer m.DeleteSession(context.Background(), a.id)
	list, err := m.ListSessions(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatal("duplicate sessions", err)
	}
}

type topicHTTPClient struct {
	mu         sync.Mutex
	requests   []string
	replyTexts []string
}

func (c *topicHTTPClient) Do(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	data := `{"code":0,"tenant_access_token":"topic-token","expire":7200,"data":{}}`
	if strings.HasSuffix(req.URL.Path, "/reply") {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		if body["reply_in_thread"] != true {
			panic("topic reply escaped to group")
		}
		var content struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(body["content"].(string)), &content); err != nil {
			return nil, err
		}
		c.replyTexts = append(c.replyTexts, content.Text)
		root := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
		data = `{"code":0,"data":{"message_id":"reply-` + root + `","root_id":"` + root + `","thread_id":"omt-` + root + `"}}`
		if uuid, _ := body["uuid"].(string); uuid == "" || len(uuid) > 50 {
			data = `{"code":99992402,"msg":"field validation failed: uuid exceeds 50 characters"}`
		}
	}
	c.requests = append(c.requests, req.URL.String())
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
}

func TestTopicCommandsCreateIsolatedInheritedSessions(t *testing.T) {
	ctx := context.Background()
	launcher := &recordingLauncher{}
	st := newMemoryStore()
	notifier := &recordingNotifier{messageIDs: []string{"startup-one", "startup-two", "running-one", "running-two"}}
	m := NewManager(st, launcher, WithIsolatedMessageRegistry(), WithNotifier(notifier))
	b := NewLarkReplyBridge("topic-app", "secret", m, t.TempDir())
	client := &topicHTTPClient{}
	b.apiClient = newLarkReplyAPIClient("topic-app", "secret", lark.WithHttpClient(client))
	b.fetchChatMetadata = func(context.Context, string) (LarkChatMetadata, error) {
		return LarkChatMetadata{ChatName: "研发群"}, nil
	}
	b.fetchReferencedMessages = func(_ context.Context, id string) ([]larkReferencedMessage, error) {
		return []larkReferencedMessage{{MessageID: id, MessageType: "text", Content: `{"text":"成都的天气回复"}`}}, nil
	}
	b.replyText = func(context.Context, string, string) error { return nil }
	main, err := m.CreateSession(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteSession(ctx, main.ID)
	rt, _ := m.GetRuntime(main.ID)
	rt.RecordShellCommandForRecovery("cd '/tmp/current project'")
	rt.ConfigureAgentForRecovery(AgentConfig{Kind: "codex"})
	if _, _, err := m.BindLarkChat(ctx, main.ID, "oc-group"); err != nil {
		t.Fatal(err)
	}
	parent := rt.Snapshot()
	// The topic inherits the running main session, not this different default.
	m.SetAgentConfig(AgentConfig{Kind: "aiden"}, nil)
	var topics []Session
	messageIDs := []string{"om_x100b6556a82398a0b28d6babbdf407e", "om_x100b6556a82398a0b28d6babbdf407f"}
	question := "修复登录问题并检查完整上下文"
	for i, command := range []string{"/t " + question, "/topic"} {
		messageID := messageIDs[i]
		// A normal group quote has parent/root IDs, but no thread ID.
		id, err := b.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: messageID, ParentID: "om-quoted-card", RootID: "om-quoted-root", ChatID: "oc-group", ChatType: "group", SenderType: "user", SenderOpenID: "ou-user"}, larkIncomingMessage{Text: command})
		if err != nil {
			t.Fatal(err)
		}
		if id == "" {
			t.Fatal("group quote must be allowed to create an independent topic")
		}
		defer m.DeleteSession(ctx, id)
		sess, _, _ := m.GetSession(ctx, id)
		topics = append(topics, sess)
		if !sess.LarkMentionModeEnabled {
			t.Fatal("new topic must enable mention mode even when parent mode is off")
		}
		if id == main.ID || sess.LarkTopicRootID != messageID || sess.LarkThreadID != "omt-"+messageID || sess.LastCWD != parent.LastCWD || sess.LastAgentKind != parent.LastAgentKind || sess.LastAgentID != parent.LastAgentID || sess.RecoveryKey == parent.RecoveryKey {
			t.Fatalf("incorrect topic inheritance: %#v parent=%#v", sess, parent)
		}
		if !strings.HasPrefix(sess.Name, "[话题] 研发群 · ") {
			t.Fatal(sess.Name)
		}
		if got := launcher.terminals[i+1].writes(); !strings.Contains(got, "cd '/tmp/current project'") || strings.Contains(got, "aiden") {
			t.Fatalf("topic launch: %s", got)
		}
		queued := b.popPipeline(id)
		if !strings.Contains(queued.Text, "成都的天气回复") {
			t.Fatal("quoted context must reach the new Agent")
		}
		if !strings.Contains(queued.Text, "scope=group") || !strings.Contains(queued.Text, "不要恢复或执行历史任务") || queued.InputMessageID != messageID {
			t.Fatalf("context prompt missing: %#v", queued)
		}
		if i == 0 && (!strings.Contains(queued.Text, question) || sess.Name != "[话题] 研发群 · 修复登录问题并检查完...") {
			t.Fatal("title must be shortened without truncating the Agent input")
		}
		if i == 1 && !strings.Contains(queued.Text, "等待用户") {
			t.Fatal("bare topic must await input")
		}
		wantText := question
		if i == 1 {
			wantText = "新话题"
		}
		client.mu.Lock()
		gotText := client.replyTexts[i]
		client.mu.Unlock()
		if gotText != wantText {
			t.Fatalf("topic message = %q, want full question %q", gotText, wantText)
		}
	}
	if topics[0].ID == topics[1].ID || topics[0].RecoveryKey == topics[1].RecoveryKey {
		t.Fatal("topics share identity")
	}
	// Actual topic replies remain blocked, including events that omit root_id.
	for _, root := range []string{"", topics[0].LarkTopicRootID} {
		var reply string
		b.replyText = func(_ context.Context, _ string, text string) error { reply = text; return nil }
		id, err := b.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: "nested-" + root, ChatID: "oc-group", ChatType: "group", RootID: root, ThreadID: topics[0].LarkThreadID, MentionedBot: true}, larkIncomingMessage{Text: "/t 北京呢"})
		if err != nil || id != "" || !strings.Contains(reply, "请回到群里") || len(launcher.terminals) != 3 {
			t.Fatalf("nested topic was not blocked: id=%s err=%v reply=%q", id, err, reply)
		}
	}
	for _, note := range notifier.notes() {
		if note.Startup && (note.TopicRootID == "" || note.ChatID != "oc-group") {
			t.Fatalf("startup escaped topic: %#v", note)
		}
	}
	b.addReaction = nil
	b.fetchReferencedMessages = nil
	b.botIdentity = larkBotIdentity{OpenID: "ou-self"}
	for i, topic := range topics {
		question := []string{"followup-one", "followup-two"}[i]
		event := p2MessageWithChat("input-"+question, topic.LarkTopicRootID, topic.LarkTopicRootID, "text", `{"text":"`+question+`"}`, "group", "oc-group", "ou-user")
		event.Event.Message.ThreadId = strPtr(topic.LarkThreadID)
		before := launcher.terminals[i+1].writes()
		if err := b.HandleP2MessageReceive(ctx, event); err != nil {
			t.Fatal(err)
		}
		if got := launcher.terminals[i+1].writes(); got != before {
			t.Fatal("unmentioned topic message was delivered")
		}
		event.Event.Message.Mentions = []*larkim.MentionEvent{{Id: &larkim.UserId{OpenId: strPtr("ou-self")}}}
		if err := b.HandleP2MessageReceive(ctx, event); err != nil {
			t.Fatal(err)
		}
		b.OnNotificationSent(topic.ID)
		if !strings.Contains(launcher.terminals[i+1].writes(), question) {
			t.Fatal("topic input was not delivered")
		}
		if strings.Contains(launcher.terminals[0].writes(), question) {
			t.Fatal("topic input reached main terminal")
		}
	}
	if _, err := b.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: messageIDs[0], ChatID: "oc-group", ChatType: "group"}, larkIncomingMessage{Text: "/t duplicate"}); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 3 {
		t.Fatal("duplicate command created a session")
	}
	// Restart loses all in-memory bindings; persisted topic identity must still win.
	restarted := NewManager(st, &recordingLauncher{}, WithIsolatedMessageRegistry())
	bridge := NewLarkReplyBridge("topic-app", "secret", restarted, t.TempDir())
	if id, err := bridge.RouteIncomingWithContext(ctx, larkRouteContext{MessageID: messageIDs[0], ChatID: "oc-group", ChatType: "group"}, larkIncomingMessage{Text: "/t replay after restart"}); err != nil || id != topics[0].ID {
		t.Fatalf("duplicate after restart: %s %v", id, err)
	}
	for _, topic := range topics {
		if got := bridge.resolveSessionID(ctx, "hello", "", topic.LarkTopicRootID, "oc-group", "group", topic.LarkThreadID); got != topic.ID {
			t.Fatalf("restored topic=%s want %s", got, topic.ID)
		}
		if got := bridge.resolveSessionID(ctx, "hello", "", "", "oc-group", "group", topic.LarkThreadID); got != topic.ID {
			t.Fatalf("thread-only route=%s", got)
		}
		if got := bridge.resolveSessionID(ctx, "hello", "", topic.LarkTopicRootID, "other-group", "group", topic.LarkThreadID); got != "" {
			t.Fatal("cross-group route")
		}
	}
	if got := bridge.resolveSessionID(ctx, "hello", "", topics[0].LarkTopicRootID, "oc-group", "group", ""); got != main.ID {
		t.Fatal("ordinary quote escaped main group")
	}
	if got := bridge.resolveSessionID(ctx, main.ID, "", "unknown-root", "oc-group", "group", "unknown-thread"); got != "" {
		t.Fatal("unknown topic fell back to main")
	}
	if got := bridge.resolveSessionID(ctx, "hello", "", "", "oc-group", "group", ""); got != main.ID {
		t.Fatalf("main binding overwritten: %s", got)
	}
	otherBot := NewLarkReplyBridge("other-app", "secret", NewManager(nil, nil, WithIsolatedMessageRegistry()), t.TempDir())
	if got := otherBot.resolveSessionID(ctx, "hello", "", topics[0].LarkTopicRootID, "oc-group", "group", topics[0].LarkThreadID); got != "" {
		t.Fatal("cross-bot topic route")
	}
	untitled, _ := m.GetRuntime(topics[1].ID)
	if err := untitled.nameUntitledTopic(ctx, "测试目录切换"); err != nil {
		t.Fatal(err)
	}
	if got := untitled.Snapshot().Name; got != "[话题] 研发群 · followup-t..." {
		t.Fatal(got)
	}
	removedBot := false
	b.removeBotFromChat = func(context.Context, string) error { removedBot = true; return nil }
	if _, err := b.handleCardDeleteSession(ctx, map[string]interface{}{"session_id": topics[0].ID}, "", "oc-group"); err != nil {
		t.Fatal(err)
	}
	if removedBot {
		t.Fatal("deleting topic removed the group bot")
	}
	if _, exists, _ := m.GetSession(ctx, topics[0].ID); exists {
		t.Fatal("topic was not deleted")
	}
	if got := b.resolveSessionID(ctx, "hello", "", "", "oc-group", "group", ""); got != main.ID {
		t.Fatal("deleting topic damaged main binding")
	}
	if err := m.DeleteSession(ctx, main.ID); err != nil {
		t.Fatal(err)
	}
	if got := b.resolveSessionID(ctx, "hello", "", topics[1].LarkTopicRootID, "oc-group", "group", ""); got != "" {
		t.Fatal("main quote routed to topic after main deletion")
	}
	if got := b.resolveSessionID(ctx, topics[1].ID, "", "", "oc-group", "group", ""); got != "" {
		t.Fatal("topic ID in ordinary group text bypassed isolation")
	}
}

func TestUnboundTopicIgnoresMessagesForOtherBots(t *testing.T) {
	for _, sender := range []string{"user", "app"} {
		t.Run(sender, func(t *testing.T) {
			bridge := NewLarkReplyBridge("app", "secret", NewManager(nil, nil, WithIsolatedMessageRegistry()), t.TempDir())
			bridge.botIdentity = larkBotIdentity{OpenID: "ou-self"}
			replies, reactions := 0, 0
			bridge.replyText = func(context.Context, string, string) error { replies++; return nil }
			bridge.addReaction = func(context.Context, string, string) error { reactions++; return nil }
			for _, mention := range []string{"", "ou-other"} {
				event := p2MessageWithChat("input-"+mention, "om-root", "om-root", "text", `{"text":"查到了吗"}`, "group", "oc-group", "ou-sender")
				event.Event.Sender.SenderType = strPtr(sender)
				event.Event.Message.ThreadId = strPtr("omt-other")
				if mention != "" {
					event.Event.Message.Mentions = []*larkim.MentionEvent{{Id: &larkim.UserId{OpenId: strPtr(mention)}}}
				}
				if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
					t.Fatal(err)
				}
			}
			if replies != 0 || reactions != 0 {
				t.Fatal("unaddressed bot replied or reacted in another topic")
			}
			if _, ignored := bridge.shouldIgnoreForMentionMode(context.Background(), larkRouteContext{ChatType: "group", ThreadID: "omt-other", MentionedBot: true}, larkIncomingMessage{}); ignored {
				t.Fatal("explicit bot mention must still be handled")
			}
		})
	}
}

func TestLarkTopicTitle(t *testing.T) {
	for question, want := range map[string]string{
		" \n ":        "新话题",
		"成都今天天气怎样":    "成都今天天气怎样",
		"一二三四五六七八九十":  "一二三四五六七八九十",
		"一二三四五六七八九十甲": "一二三四五六七八九十...",
		"  a\n b  ":   "a b",
		"😀一二三四五六七八九十": "😀一二三四五六七八九...",
	} {
		if got := larkTopicTitle(question); got != want {
			t.Errorf("title(%q) = %q, want %q", question, got, want)
		}
	}
}

func TestTopicParserAndHistoryScope(t *testing.T) {
	for _, value := range []string{"/tmp", "/topical x", "hi /t", "/topicx"} {
		if _, ok := parseLarkTopicCommand(value); ok {
			t.Fatal(value)
		}
	}
	for _, value := range []string{"/t", "/topic", " /t\n问题 "} {
		if _, ok := parseLarkTopicCommand(value); !ok {
			t.Fatal(value)
		}
	}
	ctx := context.Background()
	m := NewManager(nil, &recordingLauncher{}, WithIsolatedMessageRegistry())
	sess, err := m.createSession(ctx, "[话题] 群 · 问题", Session{LastCWD: t.TempDir(), LarkChatID: "oc-group", LarkTopicRootID: "om-root", LarkThreadID: "omt-thread"}, AgentConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteSession(ctx, sess.ID)
	httpClient := &topicHTTPClient{}
	b := NewLarkReplyBridge("history-topic", "secret", m, t.TempDir())
	b.apiClient = newLarkReplyAPIClient("history-topic", "secret", lark.WithHttpClient(httpClient))
	for _, scope := range []string{"", "group"} {
		page, ok, err := m.AgentLarkMessages(ctx, sess.ID, sess.RecoveryKey, 100, scope)
		if err != nil || !ok || page.Context.ThreadID != "omt-thread" {
			t.Fatalf("context %#v %v", page, err)
		}
		query := httpClient.requests[len(httpClient.requests)-1]
		if scope == "" && (!strings.Contains(query, "container_id_type=thread") || !strings.Contains(query, "container_id=omt-thread") || !strings.Contains(query, "page_size=50")) {
			t.Fatal(query)
		}
		if scope == "group" && (!strings.Contains(query, "container_id_type=chat") || !strings.Contains(query, "container_id=oc-group")) {
			t.Fatal(query)
		}
	}
}
