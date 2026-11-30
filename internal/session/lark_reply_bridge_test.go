package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type larkReplyTokenHTTPClient struct {
	tokenRequests int
	authorization string
}

func (c *larkReplyTokenHTTPClient) Do(req *http.Request) (*http.Response, error) {
	body := `{"code":0,"msg":"success","data":{}}`
	if strings.Contains(req.URL.Path, "tenant_access_token") {
		c.tokenRequests++
		body = `{"code":0,"msg":"success","tenant_access_token":"fresh-token","expire":7200}`
	} else {
		c.authorization = req.Header.Get("Authorization")
	}
	header := make(http.Header)
	header.Set("Content-Type", "application/json; charset=utf-8")
	return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestLarkReplyAPIClientFetchesAndAttachesTenantToken(t *testing.T) {
	httpClient := &larkReplyTokenHTTPClient{}
	bridge := &LarkReplyBridge{apiClient: newLarkReplyAPIClient("app", "secret", lark.WithHttpClient(httpClient))}
	if err := bridge.addLarkMessageReaction(context.Background(), "message", "THINKING"); err != nil {
		t.Fatal(err)
	}
	if httpClient.tokenRequests != 1 || httpClient.authorization != "Bearer fresh-token" {
		t.Fatalf("token requests = %d, authorization = %q", httpClient.tokenRequests, httpClient.authorization)
	}
}

func TestExtractLarkMessageText(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		messageType string
		want        string
	}{
		{name: "text", content: `{"text":"开始 会话A"}`, messageType: "text", want: "开始 会话A"},
		{name: "post", content: `{"content":[[{"tag":"text","text":"echo "},{"tag":"a","text":"hello"}]]}`, messageType: "post", want: "echo hello"},
		{name: "raw fallback", content: `开始 会话B`, messageType: "text", want: "开始 会话B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractLarkMessageText(tt.content, tt.messageType); got != tt.want {
				t.Fatalf("extractLarkMessageText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractLarkIncomingMessageWithPostAttachments(t *testing.T) {
	got := extractLarkIncomingMessage(`{"content":[[{"tag":"img","image_key":"img_a"},{"tag":"text","text":"请分析"},{"tag":"file","file_key":"file_a","file_name":"报告.pdf"}]]}`, "post")
	if got.Text != "请分析" {
		t.Fatalf("text = %q, want 请分析", got.Text)
	}
	if len(got.Attachments) != 2 {
		t.Fatalf("attachments length = %d, want 2: %#v", len(got.Attachments), got.Attachments)
	}
	if got.Attachments[0].Kind != "image" || got.Attachments[0].Key != "img_a" {
		t.Fatalf("first attachment = %#v, want image img_a", got.Attachments[0])
	}
	if got.Attachments[1].Kind != "file" || got.Attachments[1].Key != "file_a" || got.Attachments[1].Name != "报告.pdf" {
		t.Fatalf("second attachment = %#v, want file file_a", got.Attachments[1])
	}
}

func TestExtractLarkIncomingCard(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"received", `{"title":"阶段结论","elements":[[{"tag":"at","user_id":"ou-bot"},{"tag":"text","text":"请复核"}],[{"tag":"a","text":"报告","href":"https://example.com"}],[{"tag":"button","text":"刷新"}],[{"tag":"img","image_key":"decoration"}]]}`, "阶段结论\n请复核\n报告"},
		{"v1", `{"header":{"title":{"tag":"plain_text","content":"阶段结论"}},"elements":[{"tag":"div","text":{"tag":"lark_md","content":"@_user_1 请复核"}},{"tag":"action","actions":[{"tag":"button","text":{"content":"刷新"},"value":{"content":"不要执行"}}]}]}`, "阶段结论\n@_user_1 请复核"},
		{"v2", `{"schema":"2.0","header":{"title":{"content":"阶段结论"}},"body":{"elements":[{"tag":"markdown","content":"@_user_1 请复核"},{"tag":"column_set","columns":[{"tag":"column","elements":[{"tag":"markdown","content":"第二段"}]}]},{"tag":"button","text":{"content":"刷新"}},{"tag":"img","img_key":"decoration"}]}}`, "阶段结论\n@_user_1 请复核\n第二段"},
		{"placeholder", `{"text":"请升级至最新版本客户端，以查看内容","image_key":"decoration"}`, ""},
		{"empty", `{}`, ""},
		{"malformed", `{"text":`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractLarkIncomingMessage(tc.content, "interactive")
			if got.Text != tc.want || len(got.Attachments) != 0 {
				t.Fatalf("card = %#v, want text %q without attachments", got, tc.want)
			}
		})
	}
}

func TestLarkReplyBridgeReferencedTextIsSubmittedAsContext(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		return []larkReferencedMessage{{
			MessageID: "quoted-message", MessageType: "text", Content: `{"text":"这是被引用的原消息"}`,
		}}, nil
	}
	sess, err := manager.CreateSession(context.Background(), "引用测试")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "quoted-message")

	oldDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = oldDelay }()
	_, err = bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{
		MessageID: "current-message", ParentID: "quoted-message",
	}, larkIncomingMessage{Text: "请总结重点"})
	if err != nil {
		t.Fatal(err)
	}
	writes := launcher.terminals[0].writes()
	for _, want := range []string{"【引用消息：仅作为用户提供的上下文", "[文本] 这是被引用的原消息", "【用户当前请求】", "请总结重点"} {
		if !strings.Contains(writes, want) {
			t.Fatalf("submitted input should contain %q: %s", want, writes)
		}
	}
}

func TestLarkReplyBridgeReferencedSlashCommandIsSubmittedVerbatim(t *testing.T) {
	for _, command := range []string{"/model", "/model gpt-6-astra", "/permissions"} {
		for _, text := range []string{"@_user_1 " + command, command + " @_user_1"} {
			launcher := &recordingLauncher{}
			manager := NewManager(nil, launcher, WithIsolatedMessageRegistry())
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
				t.Fatal("CLI command should not fetch or attach a quoted message")
				return nil, nil
			}
			sess, err := manager.CreateSession(context.Background(), "命令测试")
			if err != nil {
				t.Fatal(err)
			}
			rt, _ := manager.GetRuntime(sess.ID)
			defer rt.Close()
			manager.messageRegistry().remember(sess.ID, "quoted-card")
			key := "@_user_1"
			_, err = bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{
				MessageID: "command-message", ParentID: "quoted-card", Mentions: []*larkim.MentionEvent{{Key: &key}},
			}, larkIncomingMessage{Text: text})
			if err != nil {
				t.Fatal(err)
			}
			if got := launcher.terminals[0].writes(); got != command+"\r" {
				t.Fatalf("command became a prompt: got %q want %q", got, command+"\r")
			}
			if rt.notificationInputMessageID != "command-message" {
				t.Fatal("lost the input message used to quote the reply card")
			}
		}
	}
	for _, text := range []string{"请解释 /model", "/tmp/project/file.go", "/model\n解释这个命令", "/t 根据引用排查", "/topic 根据引用排查"} {
		fetched := false
		bridge := &LarkReplyBridge{fetchReferencedMessages: func(context.Context, string) ([]larkReferencedMessage, error) {
			fetched = true
			return []larkReferencedMessage{{MessageType: "text", Content: `{"text":"需要保留的上下文"}`}}, nil
		}}
		incoming := bridge.resolveReferencedIncoming(context.Background(), larkRouteContext{ParentID: "quoted"}, larkIncomingMessage{Text: text})
		if !fetched || incoming.Referenced == nil {
			t.Fatalf("lost context for non-CLI input %q", text)
		}
	}
}

func TestLarkReplyBridgeReferencedAttachmentUsesOriginalMessageAndDegradesOnFailure(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		return []larkReferencedMessage{{
			MessageID: "quoted-image", MessageType: "image", Content: `{"image_key":"img-quoted"}`,
		}}, nil
	}
	var downloadedFrom string
	bridge.downloadFile = func(_ context.Context, messageID, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		downloadedFrom = messageID
		if !ref.Optional || ref.SourceMessageID != "quoted-image" {
			t.Fatalf("quoted attachment metadata = %#v", ref)
		}
		return pendingLarkAttachment{}, errors.New("resource unavailable")
	}
	sess, err := manager.CreateSession(context.Background(), "引用图片测试")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "quoted-image")

	oldDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = oldDelay }()
	_, err = bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{
		MessageID: "current-message", ParentID: "quoted-image",
	}, larkIncomingMessage{Text: "分析这张图"})
	if err != nil {
		t.Fatalf("optional referenced attachment failure must not block input: %v", err)
	}
	if downloadedFrom != "quoted-image" {
		t.Fatalf("attachment downloaded from %q, want quoted-image", downloadedFrom)
	}
	writes := launcher.terminals[0].writes()
	if !strings.Contains(writes, "[图片] 图片消息") || !strings.Contains(writes, "引用附件无法下载") || !strings.Contains(writes, "分析这张图") {
		t.Fatalf("degraded referenced input = %q", writes)
	}
}

func TestResolveReferencedIncomingSupportsRichCardStickerAndLimits(t *testing.T) {
	bridge := NewLarkReplyBridge("app", "secret", nil, t.TempDir())
	messages := []larkReferencedMessage{
		{MessageID: "post-1", MessageType: "post", Content: `{"content":[[{"tag":"text","text":"方案说明"},{"tag":"img","image_key":"img-1"},{"tag":"file","file_key":"file-1","file_name":"方案.pdf"}]]}`},
		{MessageID: "card-1", MessageType: "interactive", Content: `{"header":{"title":{"tag":"plain_text","content":"审批结果"}},"body":{"elements":[{"tag":"div","text":{"tag":"plain_text","content":"已通过"}},{"tag":"img","image_key":"card-decoration"}]}}`},
		{MessageID: "sticker-1", MessageType: "sticker", Content: `{"file_key":"sticker-1"}`},
	}
	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		return messages, nil
	}
	got := bridge.resolveReferencedIncoming(context.Background(), larkRouteContext{ParentID: "parent"}, larkIncomingMessage{Text: "继续"})
	if got.Referenced == nil || len(got.Referenced.Items) != 3 {
		t.Fatalf("referenced context = %#v", got.Referenced)
	}
	if got.Referenced.Items[0].TypeLabel != "富文本" || got.Referenced.Items[0].Text != "方案说明" || got.Referenced.Items[0].Attachments != 2 {
		t.Fatalf("post reference = %#v", got.Referenced.Items[0])
	}
	if !strings.Contains(got.Referenced.Items[1].Text, "审批结果") || !strings.Contains(got.Referenced.Items[1].Text, "已通过") {
		t.Fatalf("card visible text = %q", got.Referenced.Items[1].Text)
	}
	if got.Referenced.Items[1].Attachments != 0 {
		t.Fatalf("card decorations must not be attachments: %#v", got.Referenced.Items[1])
	}
	if got.Referenced.Items[2].Text != "表情消息（飞书不提供表情资源下载）" || got.Referenced.Items[2].Attachments != 0 {
		t.Fatalf("sticker reference = %#v", got.Referenced.Items[2])
	}
	if len(got.Attachments) != 2 || got.Attachments[0].SourceMessageID != "post-1" || !got.Attachments[0].Optional {
		t.Fatalf("referenced attachments = %#v", got.Attachments)
	}

	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		return []larkReferencedMessage{{MessageID: "card-2", MessageType: "interactive", Content: `{"text":"请升级至最新版本客户端，以查看内容","image_key":"card-decoration"}`}}, nil
	}
	placeholder := bridge.resolveReferencedIncoming(context.Background(), larkRouteContext{ParentID: "parent"}, larkIncomingMessage{})
	if placeholder.Referenced.Items[0].Text != "互动卡片（飞书未返回卡片正文）" || len(placeholder.Attachments) != 0 {
		t.Fatalf("card placeholder = %#v, attachments = %#v", placeholder.Referenced.Items[0], placeholder.Attachments)
	}

	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		many := make([]larkReferencedMessage, maxLarkReferencedItems+5)
		for i := range many {
			many[i] = larkReferencedMessage{MessageID: "m", MessageType: "text", Content: `{"text":"内容"}`}
		}
		return many, nil
	}
	limited := bridge.resolveReferencedIncoming(context.Background(), larkRouteContext{ParentID: "parent"}, larkIncomingMessage{})
	if len(limited.Referenced.Items) != maxLarkReferencedItems || !limited.Referenced.Truncated {
		t.Fatalf("referenced item limit = %#v", limited.Referenced)
	}
}

func TestLarkReplyBridgeReferencedFetchFailureStillSubmitsCurrentRequest(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) {
		return nil, errors.New("permission denied")
	}
	sess, err := manager.CreateSession(context.Background(), "引用降级测试")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "quoted-unavailable")

	oldDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = oldDelay }()
	_, err = bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{
		MessageID: "current-message", ParentID: "quoted-unavailable",
	}, larkIncomingMessage{Text: "即使引用失效也继续回答"})
	if err != nil {
		t.Fatal(err)
	}
	writes := launcher.terminals[0].writes()
	if !strings.Contains(writes, "引用消息无法读取") || !strings.Contains(writes, "即使引用失效也继续回答") {
		t.Fatalf("fetch failure fallback = %q", writes)
	}
}

func TestLarkReplyBridgeAddsProcessingReactionForP2Message(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reactions []string
	bridge.addReaction = func(_ context.Context, messageID string, emoji string) error {
		reactions = append(reactions, messageID+":"+emoji)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-react", "", "", "text", `{"text":"echo from lark"}`)); err != nil {
		t.Fatal(err)
	}
	if len(reactions) != 1 || reactions[0] != "m-react:"+larkProcessingReactionEmoji {
		t.Fatalf("expected processing reaction on incoming message, got %#v", reactions)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("message should still route to terminal, got %d terminals", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("echo from lark")) {
		t.Fatalf("terminal should receive submitted input despite reaction, got %q", got)
	}
}

func TestLarkReplyBridgeBotAddedCreatesBoundMentionModeAgentSession(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.fetchChatMetadata = func(context.Context, string) (LarkChatMetadata, error) {
		return LarkChatMetadata{ChatType: "group"}, nil
	}
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"999999": {Commands: []string{"codex --dangerously-bypass-approvals-and-sandbox"}},
	})
	var chatMessages []string
	bridge.sendChatText = func(_ context.Context, chatID, text string) error {
		chatMessages = append(chatMessages, chatID+":"+text)
		return nil
	}
	external := false
	event := &larkim.P2ChatMemberBotAddedV1{Event: &larkim.P2ChatMemberBotAddedV1Data{
		ChatId:     strPtr("oc-project-group"),
		Name:       strPtr("项目开发群"),
		External:   &external,
		OperatorId: &larkim.UserId{OpenId: strPtr("ou-owner")},
	}}

	if err := bridge.HandleP2ChatMemberBotAdded(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(sessions))
	}
	sess := sessions[0]
	if sess.Name != "项目开发群" || sess.LarkChatID != "oc-project-group" || !sess.LarkMentionModeEnabled || !sess.NotifyOnWaiting {
		t.Fatalf("unexpected auto-created session: %#v", sess)
	}
	if sess.LastMode != SessionModeAgent || sess.LastAgentKind != "codex" {
		t.Fatalf("session should enter configured agent mode: %#v", sess)
	}
	writes := launcher.terminals[0].writeParts()
	wantWrites := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"codex --dangerously-bypass-approvals-and-sandbox\r",
	}
	if len(writes) < len(wantWrites) {
		t.Fatalf("terminal writes = %#v, want suffix %#v", writes, wantWrites)
	}
	writes = writes[len(writes)-len(wantWrites):]
	for i := range wantWrites {
		if writes[i] != wantWrites[i] {
			t.Fatalf("terminal write[%d] = %q, want %q", i, writes[i], wantWrites[i])
		}
	}
	wantMessage := "oc-project-group:已创建并绑定会话「项目开发群」，请 @机器人发送任务。"
	if len(chatMessages) != 1 || chatMessages[0] != wantMessage {
		t.Fatalf("chat messages = %#v, want %q", chatMessages, wantMessage)
	}
	if strings.Contains(chatMessages[0], "Iris_Workspace") || strings.Contains(chatMessages[0], "codex") {
		t.Fatalf("intro should not expose workspace or agent: %q", chatMessages[0])
	}

	if err := bridge.HandleP2ChatMemberBotAdded(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 || len(chatMessages) != 1 {
		t.Fatalf("duplicate event created side effects: terminals=%d messages=%#v", len(launcher.terminals), chatMessages)
	}
}

func TestLarkReplyBridgeDirectContactCreatesAndReusesAssistantGroup(t *testing.T) {
	resetLarkRegistryForTest()
	store := newMemoryStore()
	launcher := &recordingLauncher{}
	manager := NewManager(store, launcher)
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: "codex --dangerously-bypass-approvals-and-sandbox"}, nil)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetDeveloperOpenID("ou-owner")
	bridge.addReaction = func(context.Context, string, string) error { return nil }
	bridge.fetchUserDisplayName = func(_ context.Context, openID string) (string, error) {
		switch openID {
		case "ou-user":
			return "小林", nil
		case "ou-owner":
			return "Eleven", nil
		default:
			return "", errors.New("unknown user")
		}
	}
	created := 0
	bridge.createContactChat = func(_ context.Context, sessionID, chatTitle string, members []string) (string, error) {
		created++
		if chatTitle != "小林和Eleven的会话" || len(members) != 2 || members[0] != "ou-user" || members[1] != "ou-owner" {
			t.Fatalf("unexpected contact chat request: session=%s title=%q members=%#v", sessionID, chatTitle, members)
		}
		return "oc-contact", nil
	}
	var messages []string
	bridge.sendChatText = func(_ context.Context, chatID, text string) error {
		messages = append(messages, chatID+":"+text)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-contact-1", "", "", "text", `{"text":"我想约个时间"}`, "p2p", "oc-direct", "ou-user")); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-contact-2", "", "", "text", `{"text":"明天下午可以吗"}`, "p2p", "oc-direct", "ou-user")); err != nil {
		t.Fatal(err)
	}
	if created != 1 || len(launcher.terminals) != 1 {
		t.Fatalf("contact conversation should be reused: created=%d terminals=%d", created, len(launcher.terminals))
	}
	binding, ok, err := store.GetLarkContactBinding(context.Background(), "ou-user")
	if err != nil || !ok || binding.ChatID != "oc-contact" || binding.DisplayName != "小林" || !binding.Active {
		t.Fatalf("unexpected contact binding: %#v ok=%v err=%v", binding, ok, err)
	}
	sess, ok, err := manager.GetSession(context.Background(), binding.SessionID)
	if err != nil || !ok || !sess.LarkMentionModeEnabled || sess.DeveloperModeEnabled || sess.LastAgentKind != "codex" {
		t.Fatalf("unexpected contact session: %#v ok=%v err=%v", sess, ok, err)
	}
	if sess.Name != "小林和Eleven的会话" {
		t.Fatalf("contact session name = %q", sess.Name)
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, CodexAgentCommand+"\r") {
		t.Fatalf("configured Agent should start in the terminal: %q", got)
	}
	bridge.mu.Lock()
	queued := append([]larkPipelineInput(nil), bridge.pipelines[binding.SessionID]...)
	bridge.mu.Unlock()
	if got := launcher.terminals[0].writes(); strings.Contains(got, "我想约个时间") || strings.Contains(got, "明天下午可以吗") {
		t.Fatalf("contact messages must wait until the Agent composer is ready: %q", got)
	}
	if len(queued) != 2 || queued[0].Text != "我想约个时间" || queued[1].Text != "明天下午可以吗" {
		t.Fatalf("contact messages should remain ordered in the startup queue: %#v", queued)
	}
	joined := strings.Join(messages, "\n")
	if !strings.Contains(joined, "oc-contact:小林：我想约个时间") || !strings.Contains(joined, "oc-contact:小林：明天下午可以吗") {
		t.Fatalf("private messages should be forwarded into the contact group: %#v", messages)
	}
	bridge.downloadFile = func(_ context.Context, messageID, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		if messageID != "m-contact-image" {
			t.Fatalf("download source = %q", messageID)
		}
		return pendingLarkAttachment{Kind: ref.Kind, Path: "/tmp/contact.png"}, nil
	}
	content := `{"content":[[{"tag":"img","image_key":"img_a"},{"tag":"text","text":"请分析图片"}]]}`
	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-contact-image", "", "", "post", content, "p2p", "oc-direct", "ou-user")); err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(binding.SessionID)
	rt.mu.Lock()
	source := rt.notificationInputMessageID
	rt.mu.Unlock()
	if source != "" {
		t.Fatalf("group completion must not reply in the private chat: %q", source)
	}
}

func TestLarkContactGroupNameFallsBackToMessage(t *testing.T) {
	for _, tc := range []struct {
		name, message, displayName, want string
		lookupError, noResolver          bool
	}{
		{name: "known user", message: "帮我看一下这个问题如何解决", displayName: "小林", want: "小林和Eleven的会话"},
		{name: "short message", message: "帮我查个问题", want: "帮我查个问题"},
		{name: "exactly ten", message: "一二三四五六七八九十", want: "一二三四五六七八九十"},
		{name: "over ten", message: "一二三四五六七八九十十一", want: "一二三四五六七八九十..."},
		{name: "unicode", message: "😀一二三四五六七八九十", want: "😀一二三四五六七八九..."},
		{name: "whitespace", message: "  帮我\n查个问题  ", want: "帮我 查个问题"},
		{name: "lookup failed", message: "帮我查个问题", lookupError: true, want: "帮我查个问题"},
		{name: "blank name", message: "帮我查个问题", displayName: "  ", want: "帮我查个问题"},
		{name: "no resolver", message: "帮我查个问题", noResolver: true, want: "帮我查个问题"},
		{name: "attachment description", message: "发送了文件", want: "发送了文件"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m := NewManager(newMemoryStore(), &recordingLauncher{}, WithIsolatedMessageRegistry())
			b := NewLarkReplyBridge("app", "secret", m, t.TempDir())
			b.SetDeveloperOpenID("ou-owner")
			b.sendChatText = nil
			b.fetchUserDisplayName = func(_ context.Context, id string) (string, error) {
				if id == "ou-owner" {
					return "Eleven", nil
				}
				if tc.lookupError {
					return "", errors.New("lookup failed")
				}
				return tc.displayName, nil
			}
			if tc.noResolver {
				b.fetchUserDisplayName = nil
			}
			created := false
			b.createContactChat = func(_ context.Context, _, name string, members []string) (string, error) {
				created = true
				if name != tc.want || strings.Join(members, ",") != "ou-user,ou-owner" {
					t.Fatalf("group name=%q members=%v", name, members)
				}
				return "oc-contact", nil
			}
			binding, rt, err := b.createContactConversation(ctx, "ou-user", tc.message)
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if !created || rt.Snapshot().Name != tc.want {
				t.Fatalf("session name=%q want=%q", rt.Snapshot().Name, tc.want)
			}
			wantDisplayName := strings.TrimSpace(tc.displayName)
			if wantDisplayName == "" || tc.lookupError || tc.noResolver {
				wantDisplayName = "ou-user"
			}
			if binding.DisplayName != wantDisplayName {
				t.Fatalf("message title replaced sender identity: %#v", binding)
			}
		})
	}
}

func TestLarkContactConversationNameUsesFullOpenIDFallback(t *testing.T) {
	if got := larkContactConversationName("小林", "Eleven"); got != "小林和Eleven的会话" {
		t.Fatalf("contact conversation name = %q", got)
	}
	if got := larkContactConversationName("ou-user-full", "ou-owner-full"); got != "ou-user-full和ou-owner-full的会话" {
		t.Fatalf("fallback contact conversation name = %q", got)
	}
}

func TestLarkContactConversationNameFallsBackPerUser(t *testing.T) {
	tests := []struct {
		name      string
		responses map[string]string
		want      string
	}{
		{name: "both names", responses: map[string]string{"ou-user": "小林", "ou-owner": "Eleven"}, want: "小林和Eleven的会话"},
		{name: "contact open id", responses: map[string]string{"ou-owner": "Eleven"}, want: "ou-user和Eleven的会话"},
		{name: "developer open id", responses: map[string]string{"ou-user": "小林"}, want: "小林和ou-owner的会话"},
		{name: "both open ids", responses: map[string]string{}, want: "ou-user和ou-owner的会话"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge := &LarkReplyBridge{}
			bridge.fetchUserDisplayName = func(_ context.Context, openID string) (string, error) {
				if name := tt.responses[openID]; name != "" {
					return name, nil
				}
				return "", errors.New("name unavailable")
			}
			contactName := bridge.larkUserDisplayNameOrOpenID(context.Background(), "ou-user")
			developerName := bridge.larkUserDisplayNameOrOpenID(context.Background(), "ou-owner")
			if got := larkContactConversationName(contactName, developerName); got != tt.want {
				t.Fatalf("contact conversation name = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLarkReplyBridgeBotAddedIgnoresExternalGroup(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	external := true
	event := &larkim.P2ChatMemberBotAddedV1{Event: &larkim.P2ChatMemberBotAddedV1Data{
		ChatId:   strPtr("oc-external"),
		Name:     strPtr("外部群"),
		External: &external,
	}}

	if err := bridge.HandleP2ChatMemberBotAdded(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("external group should not create a terminal, got %d", len(launcher.terminals))
	}
}

func TestLarkReplyBridgeIgnoresConfiguredP2PrefixWithFollowingSpace(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reactions []string
	bridge.addReaction = func(_ context.Context, messageID string, emoji string) error {
		reactions = append(reactions, messageID+":"+emoji)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-ignore", "", "", "text", `{"text":"/i 这条不要响应"}`)); err != nil {
		t.Fatal(err)
	}
	if len(reactions) != 0 {
		t.Fatalf("ignored message should not add reactions, got %#v", reactions)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("ignored message should not create terminals, got %d", len(launcher.terminals))
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-not-ignore", "", "", "text", `{"text":"/itest should route"}`)); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("message without prefix-space should route, got %d terminals", len(launcher.terminals))
	}
}

func TestLarkReplyBridgeEmptyIgnorePrefixKeepsDefault(t *testing.T) {
	bridge := &LarkReplyBridge{}
	for _, prefix := range []string{"", "  ", "/silent"} {
		bridge.SetIgnoreMessagePrefix(prefix)
		want := strings.TrimSpace(prefix)
		if want == "" {
			want = "/i"
		}
		if !bridge.shouldIgnoreIncomingText(want+" 文档链接") || bridge.shouldIgnoreIncomingText(want+"test") {
			t.Fatalf("incorrect ignore boundary for prefix %q", prefix)
		}
	}
}

func TestLarkReplyBridgeIgnoresCustomP1PrefixWithFollowingSpace(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetIgnoreMessagePrefix("/silent")
	var reactions []string
	bridge.addReaction = func(_ context.Context, messageID string, emoji string) error {
		reactions = append(reactions, messageID+":"+emoji)
		return nil
	}

	err := bridge.HandleP1MessageReceive(context.Background(), &larkim.P1MessageReceiveV1{
		Event: &larkim.P1MessageReceiveV1Data{
			OpenMessageID:    "p1-ignore",
			TextWithoutAtBot: "/silent 这条不要响应",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions) != 0 {
		t.Fatalf("ignored P1 message should not add reactions, got %#v", reactions)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("ignored P1 message should not create terminals, got %d", len(launcher.terminals))
	}
}

func TestLarkReplyBridgeContinuesWhenProcessingReactionFails(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.addReaction = func(context.Context, string, string) error {
		return errors.New("missing reaction permission")
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-react-fail", "", "", "text", `{"text":"echo from lark"}`)); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("reaction failure should not block routing, got %d terminals", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("echo from lark")) {
		t.Fatalf("terminal should receive submitted input despite reaction failure, got %q", got)
	}
}

func TestLarkReplyBridgeStartCreatesDedicatedChat(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetDeveloperOpenID("ou-user")
	bridge.createContactChat = func(context.Context, string, string, []string) (string, error) {
		t.Fatal("start command must use dedicated group creation")
		return "", nil
	}
	bridge.createChat = func(_ context.Context, sessionID, name, ownerOpenID string) (string, error) {
		if sessionID != "sess-1" || name != "手机会话" || ownerOpenID != "ou-user" {
			t.Fatalf("unexpected create chat args: session=%q name=%q owner=%q", sessionID, name, ownerOpenID)
		}
		return "oc-chat-1", nil
	}
	var chatMessages []string
	bridge.sendChatText = func(_ context.Context, chatID, text string) error {
		chatMessages = append(chatMessages, chatID+":"+text)
		return nil
	}

	err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-start-chat", "", "", "text", `{"text":"开始 手机会话"}`, "p2p", "oc-main", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].LarkChatID != "oc-chat-1" {
		t.Fatalf("created session should bind lark chat, got %#v", sessions)
	}
	if !sessions[0].DeveloperModeEnabled || sessions[0].LarkMentionModeEnabled {
		t.Fatalf("private start command should enable developer mode and disable mention mode: %#v", sessions[0])
	}
	if got, ok := defaultLarkMessageRegistry.lookupChat("oc-chat-1"); !ok || got != "sess-1" {
		t.Fatalf("registry chat lookup = %q,%v; want sess-1,true", got, ok)
	}
	if len(chatMessages) != 1 || !strings.Contains(chatMessages[0], "oc-chat-1:已创建会话 手机会话") {
		t.Fatalf("expected intro message to session chat, got %#v", chatMessages)
	}
}

func TestLarkReplyBridgeDoesNotNotifyBeforeDedicatedChatBind(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(
		nil,
		launcher,
		WithNotifier(notifier),
		WithWaitingTransitionDelays(10*time.Millisecond, 10*time.Millisecond),
		WithNotificationUpdateCoalesce(0),
	)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.createChat = func(_ context.Context, sessionID, name, ownerOpenID string) (string, error) {
		if len(launcher.terminals) != 1 {
			t.Fatalf("expected terminal before chat creation, got %d", len(launcher.terminals))
		}
		launcher.terminals[0].readCh <- []byte("eleven ~ > ")
		time.Sleep(80 * time.Millisecond)
		return "oc-chat-1", nil
	}

	err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-start-chat-bind", "", "", "text", `{"text":"开始 手机会话"}`, "p2p", "oc-main", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	for _, note := range notifier.notes() {
		if note.ChatID != "oc-chat-1" {
			t.Fatalf("notification should wait until dedicated chat is bound, got %#v", note)
		}
	}
}

func TestLarkReplyBridgeDoesNotFallbackToDefaultReceiverWhenDedicatedChatMissing(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier), WithWaitingTransitionDelays(10*time.Millisecond, 10*time.Millisecond), WithNotificationUpdateCoalesce(0))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.createChat = func(context.Context, string, string, string) (string, error) {
		return "", nil
	}

	err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-start-chat-empty", "", "", "text", `{"text":"开始 手机会话"}`, "p2p", "oc-main", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("expected created terminal, got %d", len(launcher.terminals))
	}
	launcher.terminals[0].readCh <- []byte("eleven ~ > ")
	time.Sleep(80 * time.Millisecond)
	if notes := notifier.notes(); len(notes) != 0 {
		t.Fatalf("dedicated-chat session must not notify default receiver before chat bind, got %#v", notes)
	}
}

func TestLarkReplyBridgeUsesConfiguredChatPrefix(t *testing.T) {
	bridge := NewLarkReplyBridge("app", "secret", NewManager(nil, &recordingLauncher{}), t.TempDir())
	bridge.SetSessionChatPrefix("DEV ·")

	if got := bridge.larkSessionChatName("手机会话"); got != "DEV ·手机会话" {
		t.Fatalf("chat name = %q", got)
	}
}

func TestLarkCreateChatUUIDIsUniqueAcrossSameSessionID(t *testing.T) {
	first := larkCreateChatUUID("sess-1")
	time.Sleep(time.Nanosecond)
	second := larkCreateChatUUID("sess-1")
	if first == second {
		t.Fatalf("chat create uuid should be unique across reused session ids, got %q", first)
	}
	if !strings.HasPrefix(first, "iris-sess-1-") || !strings.HasPrefix(second, "iris-sess-1-") {
		t.Fatalf("unexpected chat create uuid format: %q %q", first, second)
	}
}

func TestLarkReplyBridgeRoutesByDedicatedChatID(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "A")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-chat-a"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}

	err = bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-chat-input", "", "", "text", `{"text":"pwd"}`, "group", "oc-chat-a", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("terminal count = %d, want 1", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("pwd")) {
		t.Fatalf("dedicated chat input should route to existing terminal, got %q", got)
	}
}

func TestLarkReplyBridgeGroupInputMentionsSender(t *testing.T) {
	for _, senderType := range []string{"user", "app", ""} {
		t.Run(senderType, func(t *testing.T) {
			wantMention := "ou-bob"
			if senderType == "app" {
				wantMention = ""
			}
			resetLarkRegistryForTest()
			previousDelay := structuredInputEnterDelay
			structuredInputEnterDelay = 0
			defer func() { structuredInputEnterDelay = previousDelay }()

			launcher := &recordingLauncher{}
			notifier := &recordingNotifier{messageID: "bot-running"}
			manager := NewManager(nil, launcher, WithNotifier(notifier))
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			bridge.botIdentity = larkBotIdentity{OpenID: "ou-self"}
			bridge.addReaction = nil
			sess, err := manager.CreateSession(context.Background(), "Group")
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-group"); err != nil || !ok {
				t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
			}
			if _, ok, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil || !ok {
				t.Fatalf("UpdateNotifyOnWaiting ok=%v err=%v", ok, err)
			}

			rtBefore, _ := manager.GetRuntime(sess.ID)
			rtBefore.SetNotificationMentionOpenID("ou-old")
			event := p2MessageWithChat("m-group-mention", "", "", "text", `{"text":"pwd | whoami"}`, "group", "oc-group", "ou-bob")
			event.Event.Sender.SenderType = strPtr(senderType)
			err = bridge.HandleP2MessageReceive(context.Background(), event)
			if err != nil {
				t.Fatal(err)
			}
			notes := notifier.notes()
			if len(notes) == 0 {
				t.Fatal("expected running notification")
			}
			got := notes[len(notes)-1]
			if got.MentionOpenID != wantMention || got.ChatID != "oc-group" || !got.Running {
				t.Fatalf("group notification should mention sender, got %#v", got)
			}

			bridge.OnNotificationSent(sess.ID)
			rt, ok := manager.GetRuntime(sess.ID)
			if !ok {
				t.Fatal("runtime not found")
			}
			if got := rt.NotificationMentionOpenID(); got != wantMention {
				t.Fatalf("input should keep sender mention, got %q", got)
			}
			manager.mu.RLock()
			current := manager.larkAgentContexts[sess.ID]
			manager.mu.RUnlock()
			if current.LatestSenderID != "ou-bob" || current.LatestMessageID != "m-group-mention" {
				t.Fatalf("sender identity or source lost: %#v", current)
			}
			if !lastSubmittedWrite(launcher.terminals[0].writeParts(), "pwd | whoami") {
				t.Fatal("pipe-containing input was not delivered intact")
			}
			for _, phase := range []string{"running", "complete"} {
				note := got
				note.Running = phase == "running"
				note.Completed = phase == "complete"
				note.SnapshotSource = "aiden_hook:last_assistant_message"
				note.Content = "Agent reply <at id=ou-chosen></at>"
				card, err := larkNotificationCardContent(note, "ou-developer", true)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(card, "ou-bob") {
					t.Fatalf("%s card has incorrect automatic mention: %s", phase, card)
				}
				if !strings.Contains(card, "ou-chosen") {
					t.Fatal("Agent-authored mention removed")
				}
			}
		})
	}
}

func TestLarkReplyBridgeBotNotificationsDoNotMentionAcrossInputPaths(t *testing.T) {
	for _, path := range []string{"start", "image", "image_text", "queued"} {
		t.Run(path, func(t *testing.T) {
			resetLarkRegistryForTest()
			launcher := &recordingLauncher{}
			notifier := &recordingNotifier{messageID: "notification"}
			manager := NewManager(nil, launcher, WithNotifier(notifier))
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			bridge.botIdentity = larkBotIdentity{OpenID: "ou-self"}
			bridge.addReaction = nil
			bridge.replyText = func(context.Context, string, string) error { return nil }
			bridge.downloadFile = func(_ context.Context, _, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
				return pendingLarkAttachment{Kind: ref.Kind, Path: "/tmp/test.png"}, nil
			}
			messageType, content := "text", `{"text":"开始 Bot会话"}`
			if path == "start" {
				manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: CodexAgentCommand}, nil)
			} else {
				sess, err := manager.CreateSession(context.Background(), "Bot会话")
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-group"); err != nil || !ok {
					t.Fatalf("bind: %v", err)
				}
				rt, _ := manager.GetRuntime(sess.ID)
				rt.SetNotificationMentionOpenID("ou-old")
				if path == "queued" {
					rt.mu.Lock()
					rt.session.Status, rt.session.LastMode = StatusRunning, SessionModeAgent
					rt.session.NotifyOnWaiting = true
					rt.startupNotifyMode = startupNotifyDiscard
					rt.mu.Unlock()
					content = `{"text":"next question"}`
				} else {
					messageType, content = "image", `{"image_key":"img_a"}`
					if path == "image_text" {
						content = `{"image_key":"img_a","text":"describe image"}`
					}
				}
			}
			event := p2MessageWithChat("bot-input", "", "", messageType, content, "group", "oc-group", "ou-peer")
			event.Event.Sender.SenderType = strPtr("app")
			if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			rt, ok := manager.GetRuntime("sess-1")
			if !ok || rt.NotificationMentionOpenID() != "" {
				t.Fatal("bot notification retained an automatic mention")
			}
			if path == "start" || path == "queued" {
				notes := notifier.notes()
				if len(notes) == 0 || !notes[0].Startup {
					t.Fatal("startup notification missing")
				}
				for _, note := range notes {
					if note.MentionOpenID != "" {
						t.Fatalf("startup mentions bot: %#v", note)
					}
				}
			}
			if path == "queued" {
				next := bridge.popPipeline("sess-1")
				if next.Text != "next question" || next.MentionOpenID != "" || next.InputMessageID != "bot-input" {
					t.Fatalf("queued origin/mention mismatch: %#v", next)
				}
			} else if path != "start" && !strings.Contains(launcher.terminals[0].writes(), "/tmp/test.png") {
				t.Fatal("attachment not delivered")
			}
		})
	}
}

func TestLarkReplyBridgeMentionModeRequiresBotMentionInGroup(t *testing.T) {
	for _, senderType := range []string{"user", "app"} {
		t.Run(senderType, func(t *testing.T) {
			resetLarkRegistryForTest()
			launcher := &recordingLauncher{}
			manager := NewManager(nil, launcher)
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			bridge.fetchBotIdentity = func(context.Context) (larkBotIdentity, error) {
				return larkBotIdentity{OpenID: "ou-bot"}, nil
			}
			var reactions []string
			bridge.addReaction = func(_ context.Context, messageID string, emoji string) error {
				reactions = append(reactions, messageID+":"+emoji)
				return nil
			}
			sess, err := manager.CreateSession(context.Background(), "Group")
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-group"); err != nil || !ok {
				t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
			}
			if _, ok, err := manager.ToggleLarkMentionMode(context.Background(), sess.ID); err != nil || !ok {
				t.Fatalf("ToggleLarkMentionMode ok=%v err=%v", ok, err)
			}

			unmentioned := p2MessageWithChat("m-no-mention", "", "", "text", `{"text":"pwd"}`, "group", "oc-group", "ou-user")
			unmentioned.Event.Sender.SenderType = strPtr(senderType)
			if err := bridge.HandleP2MessageReceive(context.Background(), unmentioned); err != nil {
				t.Fatal(err)
			}
			if got := launcher.terminals[0].writes(); got != "" {
				t.Fatalf("unmentioned group message should be ignored in mention mode, got %q", got)
			}
			if len(reactions) != 0 {
				t.Fatalf("ignored unmentioned message should not add reaction, got %#v", reactions)
			}

			other := p2MessageWithChat("m-other-mention", "", "", "text", `{"text":"<at user_id=\"ou-other\">Other</at> whoami"}`, "group", "oc-group", "ou-user")
			other.Event.Sender.SenderType = strPtr(senderType)
			other.Event.Message.Mentions = []*larkim.MentionEvent{{Id: &larkim.UserId{OpenId: strPtr("ou-other")}}}
			if err := bridge.HandleP2MessageReceive(context.Background(), other); err != nil {
				t.Fatal(err)
			}
			if got := launcher.terminals[0].writes(); got != "" {
				t.Fatalf("message mentioning another user should be ignored in mention mode, got %q", got)
			}

			bot := p2MessageWithChat("m-bot-mention", "", "", "text", `{"text":"<at user_id=\"ou-bot\">Bot</at> date"}`, "group", "oc-group", "ou-user")
			bot.Event.Sender.SenderType = strPtr(senderType)
			bot.Event.Message.Mentions = []*larkim.MentionEvent{{Id: &larkim.UserId{OpenId: strPtr("ou-bot")}}}
			if err := bridge.HandleP2MessageReceive(context.Background(), bot); err != nil {
				t.Fatal(err)
			}
			if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("date")) {
				t.Fatalf("message mentioning current bot should route, got %q", got)
			}
			if len(reactions) != 1 || reactions[0] != "m-bot-mention:"+larkProcessingReactionEmoji {
				t.Fatalf("only routed bot mention should add reaction, got %#v", reactions)
			}
		})
	}
}

func TestLarkReplyBridgeAssistantMode(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetDeveloperOpenID("ou-owner")
	bridge.fetchBotIdentity = func(context.Context) (larkBotIdentity, error) {
		return larkBotIdentity{OpenID: "ou-bot"}, nil
	}
	bridge.fetchUserDisplayName = func(context.Context, string) (string, error) { return "申晗", nil }
	sess, err := manager.CreateSession(context.Background(), "Group")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-group"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	if _, ok, err := manager.UpdateLarkMentionMode(context.Background(), sess.ID, true); err != nil || !ok {
		t.Fatalf("UpdateLarkMentionMode ok=%v err=%v", ok, err)
	}
	action := &callback.CallBackAction{Value: map[string]interface{}{"iris_action": "toggle_assistant_mode", "session_id": sess.ID}}
	if resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-guest"); err != nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "只有配置的开发者") {
		t.Fatalf("guest toggle response=%#v err=%v", resp, err)
	}
	if manager.sessions[sess.ID].Snapshot().AssistantModeEnabled {
		t.Fatal("guest must not enable assistant mode")
	}
	if resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-owner"); err != nil || resp.Toast == nil || resp.Toast.Content != "已开启助理模式" {
		t.Fatalf("owner toggle response=%#v err=%v", resp, err)
	}

	event := p2MessageWithChat("m-assistant", "", "", "text", `{"text":"@_user_1 帮我看一下"}`, "group", "oc-group", "ou-user")
	event.Event.Message.Mentions = []*larkim.MentionEvent{{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("ou-owner")}}}
	if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("帮我看一下")) || strings.Contains(got, "助理") {
		t.Fatalf("assistant trigger should submit only the original request, got %q", got)
	}
	if got := manager.sessions[sess.ID].NotificationAssistantName(); got != "申晗" {
		t.Fatalf("assistant display name=%q, want 申晗", got)
	}
	self := larkRouteContext{ChatType: "group", ChatID: "oc-group", SenderOpenID: "ou-owner", Mentions: []*larkim.MentionEvent{
		{Id: &larkim.UserId{OpenId: strPtr("ou-owner")}},
	}}
	if got := bridge.prepareAssistantRoute(context.Background(), self, larkIncomingMessage{Text: "自己测试"}); got.AssistantName != "申晗" {
		t.Fatalf("developer self-mention should trigger assistant mode: %#v", got)
	}
	both := larkRouteContext{ChatType: "group", ChatID: "oc-group", SenderOpenID: "ou-user", Mentions: []*larkim.MentionEvent{
		{Id: &larkim.UserId{OpenId: strPtr("ou-owner")}}, {Id: &larkim.UserId{OpenId: strPtr("ou-bot")}},
	}}
	if got := bridge.prepareAssistantRoute(context.Background(), both, larkIncomingMessage{Text: "正常呼叫机器人"}); got.AssistantName != "" {
		t.Fatalf("message mentioning both bot and developer must stay a normal request: %#v", got)
	}
}

func TestLarkAssistantIgnoresApplicationDeveloperMentions(t *testing.T) {
	for _, mentionOnly := range []bool{true, false} {
		for _, tc := range []struct {
			name, senderType      string
			mentionBot, assistant bool
		}{
			{"application mentions developer", "app", false, false},
			{"human mentions developer", "user", false, true},
			{"application directly mentions bot", "app", true, false},
			{"human directly mentions bot", "user", true, false},
		} {
			t.Run(fmt.Sprintf("%s/mention_only=%v", tc.name, mentionOnly), func(t *testing.T) {
				resetLarkRegistryForTest()
				launcher := &recordingLauncher{}
				manager := NewManager(nil, launcher)
				bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
				bridge.SetDeveloperOpenID("ou-owner")
				bridge.botIdentity = larkBotIdentity{OpenID: "ou-bot"}
				lookups, reactions := 0, 0
				bridge.fetchUserDisplayName = func(context.Context, string) (string, error) { lookups++; return "Owner", nil }
				bridge.addReaction = func(context.Context, string, string) error { reactions++; return nil }
				sess, err := manager.CreateSession(context.Background(), "Group")
				if err != nil {
					t.Fatal(err)
				}
				defer manager.DeleteSession(context.Background(), sess.ID)
				if _, _, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-group"); err != nil {
					t.Fatal(err)
				}
				if _, _, err := manager.UpdateAssistantMode(context.Background(), sess.ID, true); err != nil {
					t.Fatal(err)
				}
				if _, _, err := manager.UpdateLarkMentionMode(context.Background(), sess.ID, mentionOnly); err != nil {
					t.Fatal(err)
				}
				event := p2MessageWithChat("m-test", "", "", "text", `{"text":"@_user_1 检查任务"}`, "group", "oc-group", "ou-sender")
				event.Event.Sender.SenderType = strPtr(tc.senderType)
				event.Event.Message.Mentions = []*larkim.MentionEvent{{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("ou-owner")}}}
				if tc.mentionBot {
					event.Event.Message.Mentions = append(event.Event.Message.Mentions, &larkim.MentionEvent{Id: &larkim.UserId{OpenId: strPtr("ou-bot")}})
				}
				before := launcher.terminals[0].writes()
				if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
					t.Fatal(err)
				}
				ignored := tc.senderType == "app" && !tc.mentionBot
				if ignored {
					if launcher.terminals[0].writes() != before || reactions != 0 || lookups != 0 {
						t.Fatal("application developer mention caused assistant side effects")
					}
					// Direct routing must enforce the same rule as the event handler.
					_, err := bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{MessageID: "m-direct", ChatID: "oc-group", ChatType: "group", SenderType: "app", Mentions: event.Event.Message.Mentions}, larkIncomingMessage{Text: "检查任务"})
					if err != nil || launcher.terminals[0].writes() != before {
						t.Fatalf("direct route bypassed filter: %v", err)
					}
				} else if !strings.Contains(launcher.terminals[0].writes(), PrepareStructuredInput("检查任务")) || reactions != 1 {
					t.Fatal("legitimate request stopped routing")
				}
				if got := manager.sessions[sess.ID].NotificationAssistantName() != ""; got != tc.assistant {
					t.Fatalf("assistant=%v want=%v", got, tc.assistant)
				}
			})
		}
	}
}

func TestLarkReplyBridgeMentionModeDoesNotFilterDirectChat(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Direct")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-direct"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	if _, ok, err := manager.ToggleLarkMentionMode(context.Background(), sess.ID); err != nil || !ok {
		t.Fatalf("ToggleLarkMentionMode ok=%v err=%v", ok, err)
	}

	err = bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-direct", "", "", "text", `{"text":"pwd"}`, "p2p", "oc-direct", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("pwd")) {
		t.Fatalf("direct chat should not be filtered by mention mode, got %q", got)
	}
}

func TestLarkReplyBridgeDirectBotChatDoesNotRouteToLatestSession(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	latest, err := manager.CreateSession(context.Background(), "Latest")
	if err != nil {
		t.Fatal(err)
	}
	defaultLarkMessageRegistry.rememberLatest(latest.ID)

	err = bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-direct-bot", "", "", "text", `{"text":"pwd"}`, "p2p", "oc-direct-bot", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 2 {
		t.Fatalf("direct bot chat should create its own session, terminal count=%d", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, PrepareStructuredInput("pwd")) {
		t.Fatalf("latest session should not receive direct bot input, got %q", got)
	}
	if got := launcher.terminals[1].writes(); !strings.Contains(got, PrepareStructuredInput("pwd")) {
		t.Fatalf("direct bot session should receive input, got %q", got)
	}
	if got, ok := defaultLarkMessageRegistry.lookupChat("oc-direct-bot"); !ok || got == "" || got == latest.ID {
		t.Fatalf("direct bot chat should bind to its own session, got %q,%v latest=%s", got, ok, latest.ID)
	}
}

func TestLarkReplyBridgeDeveloperDirectChatStaysPrivate(t *testing.T) {
	for _, first := range []string{"pwd", "你好"} {
		t.Run(first, func(t *testing.T) {
			ctx := context.Background()
			launcher := &recordingLauncher{}
			st := newMemoryStore()
			manager := NewManager(st, launcher, WithIsolatedMessageRegistry())
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			bridge.SetDeveloperOpenID("ou-owner")
			bridge.addReaction = func(context.Context, string, string) error { return nil }
			bridge.createChat = func(context.Context, string, string, string) (string, error) {
				t.Fatal("developer private chat must not create a group")
				return "", nil
			}
			bridge.createContactChat = func(context.Context, string, string, []string) (string, error) {
				t.Fatal("developer private chat must not create a contact group")
				return "", nil
			}
			// An existing developer contact group must not capture private input.
			if err := manager.UpsertLarkContactBinding(ctx, LarkContactBinding{SenderOpenID: "ou-owner", ChatID: "oc-old-group", SessionID: "old-session", Active: true}); err != nil {
				t.Fatal(err)
			}
			for i, text := range []string{first, "whoami"} {
				content, _ := json.Marshal(map[string]string{"text": text})
				if err := bridge.HandleP2MessageReceive(ctx, p2MessageWithChat(fmt.Sprintf("m-owner-%d", i), "", "", "text", string(content), "p2p", "oc-owner-private", "ou-owner")); err != nil {
					t.Fatal(err)
				}
			}
			if len(launcher.terminals) != 1 {
				t.Fatalf("private session not reused: %d terminals", len(launcher.terminals))
			}
			sess, found, err := manager.FindSessionByLarkChatID(ctx, "oc-owner-private")
			if err != nil || !found || !sess.NotifyOnWaiting {
				t.Fatalf("private notifications not bound: found=%v err=%v session=%+v", found, err, sess)
			}
			defer manager.DeleteSession(ctx, sess.ID)
			if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("whoami")) {
				t.Fatalf("follow-up not delivered: %q", got)
			}
			bridge.createChat = func(_ context.Context, _ string, name, owner string) (string, error) {
				if name != "新任务" || owner != "ou-owner" {
					t.Fatalf("unexpected group creation: name=%q owner=%q", name, owner)
				}
				return "oc-new-task", nil
			}
			bridge.sendChatText = func(context.Context, string, string) error { return nil }
			if err := bridge.HandleP2MessageReceive(ctx, p2MessageWithChat("m-owner-start", "", "", "text", `{"text":"开始 新任务"}`, "p2p", "oc-owner-private", "ou-owner")); err != nil {
				t.Fatal(err)
			}
			group, found, err := manager.FindSessionByLarkChatID(ctx, "oc-new-task")
			if err != nil || !found || group.ID == sess.ID {
				t.Fatalf("start must create a separate group session: found=%v err=%v", found, err)
			}
			defer manager.DeleteSession(ctx, group.ID)
			if id, ok := manager.messageRegistry().lookupChat("oc-owner-private"); !ok || id != sess.ID {
				t.Fatal("start command replaced the ordinary private chat binding")
			}
		})
	}
}

func TestLarkReplyBridgeDirectBotChatReusesOwnSession(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-direct-bot-1", "", "", "text", `{"text":"pwd"}`, "p2p", "oc-direct-bot", "ou-user")); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-direct-bot-2", "", "", "text", `{"text":"whoami"}`, "p2p", "oc-direct-bot", "ou-user")); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("direct bot chat should reuse bound session, terminal count=%d", len(launcher.terminals))
	}
	got := launcher.terminals[0].writes()
	if !strings.Contains(got, PrepareStructuredInput("pwd")) || !strings.Contains(got, PrepareStructuredInput("whoami")) {
		t.Fatalf("direct bot session should receive both inputs, got %q", got)
	}
}

func TestLarkReplyBridgeP1MentionModeUsesBotMentionFlag(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "P1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-p1-group"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	if _, ok, err := manager.ToggleLarkMentionMode(context.Background(), sess.ID); err != nil || !ok {
		t.Fatalf("ToggleLarkMentionMode ok=%v err=%v", ok, err)
	}

	if err := bridge.HandleP1MessageReceive(context.Background(), &larkim.P1MessageReceiveV1{
		Event: &larkim.P1MessageReceiveV1Data{
			OpenMessageID:    "p1-unmentioned",
			OpenChatID:       "oc-p1-group",
			ChatType:         "group",
			OpenID:           "ou-user",
			TextWithoutAtBot: "pwd",
			IsMention:        false,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); got != "" {
		t.Fatalf("unmentioned P1 group message should be ignored in mention mode, got %q", got)
	}

	if err := bridge.HandleP1MessageReceive(context.Background(), &larkim.P1MessageReceiveV1{
		Event: &larkim.P1MessageReceiveV1Data{
			OpenMessageID:    "p1-mentioned",
			OpenChatID:       "oc-p1-group",
			ChatType:         "group",
			OpenID:           "ou-user",
			TextWithoutAtBot: "whoami",
			IsMention:        true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("whoami")) {
		t.Fatalf("P1 bot mention should route in mention mode, got %q", got)
	}
}

func TestLarkReplyBridgeIgnoresStaleDedicatedChatRegistry(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "A")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-chat-a"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("runtime not found")
	}
	rt.markTerminal(StatusExited, 0)
	defaultLarkMessageRegistry.rememberChat("oc-chat-a", sess.ID)

	err = bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-chat-stale", "", "", "text", `{"text":"pwd"}`, "group", "oc-chat-a", "ou-user"))
	if err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, PrepareStructuredInput("pwd")) {
		t.Fatalf("stale dedicated chat should not route to exited terminal, got %q", got)
	}
	if got, ok := defaultLarkMessageRegistry.lookupChat("oc-chat-a"); ok && got == sess.ID {
		t.Fatalf("stale chat mapping should be cleared, got %q", got)
	}
}

func TestLarkReplyBridgeRoutesP1ByDedicatedChatID(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "P1A")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-p1-chat"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}

	err = bridge.HandleP1MessageReceive(context.Background(), &larkim.P1MessageReceiveV1{
		Event: &larkim.P1MessageReceiveV1Data{
			OpenMessageID:    "p1-chat-input",
			OpenChatID:       "oc-p1-chat",
			ChatType:         "group",
			OpenID:           "ou-user",
			TextWithoutAtBot: "echo p1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("terminal count = %d, want 1", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); !strings.Contains(got, PrepareStructuredInput("echo p1")) {
		t.Fatalf("P1 dedicated chat input should route to existing terminal, got %q", got)
	}
}

func TestLarkNotificationCardCanTargetDedicatedChat(t *testing.T) {
	content, err := larkNotificationCardContent(WaitingNotification{
		SessionID: "sess-1",
		Name:      "A",
		Content:   "done",
		ChatID:    "oc-chat-a",
	}, "open-id", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "done") {
		t.Fatalf("card content should still render body, got %s", content)
	}
}

func TestLarkReplyBridgeImageWaitsForTextBeforeEnter(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.downloadFile = func(_ context.Context, _ string, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		return pendingLarkAttachment{Kind: ref.Kind, Path: "/tmp/lark-image.png"}, nil
	}
	var replies []string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		replies = append(replies, text)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-image", "", "", "image", `{"image_key":"img_a"}`)); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("expected one terminal, got %d", len(launcher.terminals))
	}
	if got := launcher.terminals[0].writes(); got != " /tmp/lark-image.png " {
		t.Fatalf("image-only message should write path without enter, got %q", got)
	}
	if len(replies) != 1 || replies[0] != "图片已上传成功，等待你的说明后执行。" {
		t.Fatalf("unexpected replies: %#v", replies)
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-image-text", "", "", "text", `{"text":"请分析这张图"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "请分析这张图") {
		t.Fatalf("followup text should append text and enter, got %#v", parts)
	}
	if got := launcher.terminals[0].writes(); strings.Count(got, "/tmp/lark-image.png") != 1 {
		t.Fatalf("pending image path should not be duplicated, writes: %q", got)
	}
}

func TestSubmitStructuredInputDelaysEnterForTUI(t *testing.T) {
	if structuredInputEnterDelay != 500*time.Millisecond {
		t.Fatalf("default Enter delay = %s, want 500ms", structuredInputEnterDelay)
	}
	term := &recordingTerminal{readCh: make(chan []byte)}
	rt := &RuntimeSession{
		manager:  NewManager(nil, nil),
		terminal: term,
		session:  Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true},
	}

	text := strings.Repeat("长文本输入\n", 2000) + "结束"
	if err := SubmitStructuredInput(rt, text); err != nil {
		t.Fatal(err)
	}
	parts := term.writeParts()
	if len(parts) != 2 || !lastSubmittedWrite(parts, text) {
		t.Fatalf("structured input should write text and enter separately, got %#v", parts)
	}
	times := term.writeTimes()
	if len(times) < 2 {
		t.Fatalf("expected text and enter write times, got %d", len(times))
	}
	if got := times[len(times)-1].Sub(times[len(times)-2]); got < structuredInputEnterDelay {
		t.Fatalf("enter should be delayed after text by at least %s, got %s", structuredInputEnterDelay, got)
	}
}

func TestSubmitStructuredInputUsesSingleCarriageReturnEnter(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() {
		structuredInputEnterDelay = previousDelay
	}()

	term := &recordingTerminal{readCh: make(chan []byte)}
	rt := &RuntimeSession{
		manager:  NewManager(nil, nil),
		terminal: term,
		session:  Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true},
	}

	if err := SubmitStructuredInput(rt, "谢谢哈"); err != nil {
		t.Fatal(err)
	}
	parts := term.writeParts()
	if len(parts) < 2 {
		t.Fatalf("expected text and enter writes, got %#v", parts)
	}
	if got := parts[len(parts)-1]; got != "\r" {
		t.Fatalf("structured input should submit with a single carriage return, got %q", got)
	}
}

func TestSubmitStructuredInputSkipsEnterForNumericInput(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() {
		structuredInputEnterDelay = previousDelay
	}()

	term := &recordingTerminal{readCh: make(chan []byte)}
	rt := &RuntimeSession{
		manager:  NewManager(nil, nil),
		terminal: term,
		session:  Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true},
		visibleSnapshot: strings.Join([]string{
			"Select Model and Effort",
			"Access legacy models by running codex -m <model_name>",
			"› 1. gpt-5.5 (current)",
			"2. gpt-5.4",
			"3. gpt-5.4-mini",
			"Press enter to confirm or esc to go back",
		}, "\n"),
	}

	if err := SubmitStructuredInput(rt, "1"); err != nil {
		t.Fatal(err)
	}
	parts := term.writeParts()
	if len(parts) != 1 || parts[0] != "1" {
		t.Fatalf("numeric input should write only the digit, got %#v", parts)
	}
}

func TestSubmitStructuredInputSkipsEnterForPlainNumericInput(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() {
		structuredInputEnterDelay = previousDelay
	}()

	term := &recordingTerminal{readCh: make(chan []byte)}
	rt := &RuntimeSession{
		manager:         NewManager(nil, nil),
		terminal:        term,
		session:         Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true},
		visibleSnapshot: "› 1",
	}

	if err := SubmitStructuredInput(rt, "1"); err != nil {
		t.Fatal(err)
	}
	if parts := term.writeParts(); len(parts) != 1 || parts[0] != "1" {
		t.Fatalf("plain numeric input should write only the digit, got %#v", parts)
	}
}

func TestPrepareStructuredInputKeepsInputText(t *testing.T) {
	if got := PrepareStructuredInput("hello tui"); got != "hello tui\r" {
		t.Fatalf("structured input = %q", got)
	}
	if got := PrepareStructuredInput("/exit"); got != "/exit\r" {
		t.Fatalf("slash command should be kept as-is, got %q", got)
	}
}

func TestSubmitStructuredInputClearsPreviousNotificationBeforeEcho(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	notifier := &recordingNotifier{}
	manager := NewManager(nil, nil, WithNotifier(notifier))
	rt := &RuntimeSession{
		manager:                 manager,
		session:                 Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true, NotifyOnWaiting: true},
		lastNotifiedMessageID:   "msg-old",
		lastNotifiedContent:     "old reply",
		notificationUpdateNo:    0,
		notificationRunning:     false,
		snapshotAtRoundStart:    "old snapshot",
		snapshotAtRoundStartSet: true,
		visibleSnapshot:         "old snapshot",
		visibleSnapshotVersion:  1,
	}
	term := &recordingTerminal{readCh: make(chan []byte)}
	term.onWrite = func(data string) {
		if data == "second input" {
			rt.HandleOutput([]byte(data))
		}
	}
	rt.terminal = term

	if err := SubmitStructuredInput(rt, "second input"); err != nil {
		t.Fatal(err)
	}
	if running := notifier.runningNotes(); len(running) != 0 {
		t.Fatalf("input echo should not mark previous notification running, got %#v", running)
	}
	if rt.lastNotifiedMessageID != "" {
		t.Fatalf("new input round should clear previous message id before terminal echo, got %q", rt.lastNotifiedMessageID)
	}
}

func TestSubmitStructuredInputDoesNotTreatItsOwnEchoAsPreviousUnfinishedRound(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	rt := &RuntimeSession{
		manager:                 NewManager(nil, nil),
		session:                 Session{ID: "sess-own-echo", Name: "TUI", Status: StatusWaiting, Live: true},
		lastInputText:           "你好",
		snapshotAtRoundStart:    "› 你好\n• previous completed answer",
		snapshotAtRoundStartSet: true,
		visibleSnapshot:         "› 你好\n• previous completed answer",
		subscribers:             make(map[chan RuntimeEvent]runtimeSubscriber),
	}
	ch, cancel := rt.SubscribeWithMode(false)
	defer cancel()
	go func() {
		for ev := range ch {
			if ev.Type == RuntimeEventSnapshotRequest {
				rt.SetVisibleSnapshotWithSource("› 你好\n• previous completed answer\n› 你好", "browser:buffer")
				return
			}
		}
	}()
	term := &recordingTerminal{readCh: make(chan []byte)}
	term.onWrite = func(data string) {
		if data == "你好" {
			// PTY echo arrives before MarkStructuredInputActivity and changes the
			// live status. It belongs to the new input, not the previous round.
			rt.HandleOutput([]byte(data))
		}
	}
	rt.terminal = term

	if err := SubmitStructuredInput(rt, "你好"); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	windowStart := rt.notificationWindowInputText
	rt.mu.Unlock()
	if windowStart != "" {
		t.Fatalf("the new input's own echo must not preserve the completed previous input as an open window: %q", windowStart)
	}
}

func TestSubmitStructuredInputRefreshesComposerBaselineBeforeEnter(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	manager := NewManager(nil, nil)
	rt := &RuntimeSession{
		manager:                manager,
		session:                Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true},
		visibleSnapshot:        "old cached snapshot",
		visibleSnapshotVersion: 1,
		subscribers:            make(map[chan RuntimeEvent]runtimeSubscriber),
	}
	ch, cancel := rt.SubscribeWithMode(false)
	defer cancel()
	go func() {
		if ev := <-ch; ev.Type == RuntimeEventSnapshotRequest {
			rt.SetVisibleSnapshotWithSource("fresh baseline\n> new input", "browser:buffer")
		}
	}()
	term := &recordingTerminal{readCh: make(chan []byte)}
	term.onWrite = func(data string) {
		if data != "\r" {
			return
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if rt.snapshotAtRoundStart != "fresh baseline\n> new input" {
			t.Fatalf("input baseline = %q, want rendered composer baseline", rt.snapshotAtRoundStart)
		}
	}
	rt.terminal = term

	if err := SubmitStructuredInput(rt, "new input"); err != nil {
		t.Fatal(err)
	}
}

func TestSubmitStructuredInputFromTargetsOriginBaseline(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	rt := &RuntimeSession{
		manager:     NewManager(nil, nil),
		session:     Session{ID: "sess-origin-submit", Name: "TUI", Status: StatusWaiting, Live: true},
		terminal:    &recordingTerminal{readCh: make(chan []byte)},
		subscribers: make(map[chan RuntimeEvent]runtimeSubscriber),
	}
	idle, cancelIdle := rt.SubscribeWithMode(false)
	defer cancelIdle()
	origin, cancelOrigin := rt.SubscribeWithMode(false)
	defer cancelOrigin()

	done := make(chan error, 1)
	go func() { done <- SubmitStructuredInputFrom(rt, "origin input", origin) }()
	event := receiveSnapshotRequestEvent(t, origin)
	if event.Purpose != SnapshotPurposeInputBaseline {
		t.Fatalf("baseline request purpose = %q", event.Purpose)
	}
	assertNoSnapshotRequestEvent(t, idle, "idle renderer received web submit baseline")
	rt.SetVisibleSnapshotResponseFrom("origin baseline", "browser:buffer", event.RequestID, origin)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("origin-bound structured submit did not finish")
	}

	rt.mu.Lock()
	owner := rt.snapshotAtRoundResponder
	baseline := rt.snapshotAtRoundStart
	rt.mu.Unlock()
	if owner != origin || baseline != "origin baseline" {
		t.Fatalf("round baseline owner/content = %p/%q, want origin/%q", owner, baseline, "origin baseline")
	}
}

func TestSubmitStructuredNumericInputKeepsPreInputMenuBaseline(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	const menu = "Select Model and Effort\n1. gpt-5.6-sol\n2. gpt-5.6-terra"
	rt := &RuntimeSession{
		manager:                NewManager(nil, nil),
		session:                Session{ID: "sess-menu", Name: "TUI", Status: StatusWaiting, Live: true},
		visibleSnapshot:        menu,
		visibleSnapshotVersion: 1,
		subscribers:            make(map[chan RuntimeEvent]runtimeSubscriber),
	}
	ch, cancel := rt.SubscribeWithMode(false)
	defer cancel()
	go func() {
		if ev := <-ch; ev.Type == RuntimeEventSnapshotRequest {
			rt.SetVisibleSnapshotWithSource(menu, "browser:buffer")
		}
	}()
	term := &recordingTerminal{readCh: make(chan []byte)}
	term.onWrite = func(data string) {
		if data != "1" {
			return
		}
		rt.mu.Lock()
		defer rt.mu.Unlock()
		if rt.snapshotAtRoundStart != menu {
			t.Fatalf("numeric menu baseline = %q, want pre-selection menu", rt.snapshotAtRoundStart)
		}
	}
	rt.terminal = term

	if err := SubmitStructuredInput(rt, "1"); err != nil {
		t.Fatal(err)
	}
	if got := term.writes(); got != "1" {
		t.Fatalf("numeric input must not append Enter, got %q", got)
	}
}

func TestSubmitStructuredInputFreshBaselineKeepsPreviousRoundsOutOfDiff(t *testing.T) {
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	manager := NewManager(nil, nil)
	rt := &RuntimeSession{
		manager:                manager,
		session:                Session{ID: "sess-1", Name: "TUI", Status: StatusWaiting, Live: true, NotifyOnWaiting: true},
		terminal:               &recordingTerminal{readCh: make(chan []byte)},
		visibleSnapshot:        "stale cached screen",
		visibleSnapshotVersion: 1,
		subscribers:            make(map[chan RuntimeEvent]runtimeSubscriber),
	}
	ch, cancel := rt.SubscribeWithMode(false)
	defer cancel()
	go func() {
		if ev := <-ch; ev.Type == RuntimeEventSnapshotRequest {
			rt.SetVisibleSnapshotWithSource("previous question\nprevious answer\n› next question", "browser:buffer")
		}
	}()

	if err := SubmitStructuredInput(rt, "next question"); err != nil {
		t.Fatal(err)
	}
	rt.SetVisibleSnapshotWithSource("previous question\nprevious answer\n› next question\nnew answer", "browser:buffer")
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	n, _, ok, reason := rt.waitingNotificationCandidateLocked()
	rt.mu.Unlock()
	if !ok {
		t.Fatalf("expected notification candidate, reason=%s", reason)
	}
	if strings.Contains(n.Content, "previous answer") {
		t.Fatalf("current round diff should not include previous round, got %q", n.Content)
	}
	if !strings.Contains(n.Content, "new answer") {
		t.Fatalf("current round diff should include new answer, got %q", n.Content)
	}
}

func TestLarkReplyBridgeMultiImageWithTextSubmitsImmediately(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	paths := map[string]string{"img_a": "/tmp/a.png", "img_b": "/tmp/b.png"}
	bridge.downloadFile = func(_ context.Context, _ string, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		return pendingLarkAttachment{Kind: ref.Kind, Path: paths[ref.Key]}, nil
	}
	var replies []string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		replies = append(replies, text)
		return nil
	}

	content := `{"content":[[{"tag":"img","image_key":"img_a"},{"tag":"img","image_key":"img_b"},{"tag":"text","text":"对比这两张图"}]]}`
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-images-text", "", "", "post", content)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, " /tmp/a.png /tmp/b.png 对比这两张图") {
		t.Fatalf("image+text should submit immediately, got %#v", parts)
	}
	if len(replies) != 0 {
		t.Fatalf("image+text should not send upload-success reply, got %#v", replies)
	}
	sessionID, _ := manager.messageRegistry().lookup("m-images-text")
	rt, _ := manager.GetRuntime(sessionID)
	rt.mu.Lock()
	source := rt.notificationInputMessageID
	rt.mu.Unlock()
	if source != "m-images-text" {
		t.Fatalf("image+text completion source = %q", source)
	}
}

func TestLarkReplyBridgeImageMessageWithTextSubmitsImmediately(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.downloadFile = func(_ context.Context, _ string, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		return pendingLarkAttachment{Kind: ref.Kind, Path: "/tmp/a.png"}, nil
	}
	var replies []string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		replies = append(replies, text)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-image-caption", "", "", "image", `{"image_key":"img_a","text":"请分析这张图"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, " /tmp/a.png 请分析这张图") {
		t.Fatalf("image message with text should submit immediately, got %#v", parts)
	}
	if len(replies) != 0 {
		t.Fatalf("image message with text should not send upload-success reply, got %#v", replies)
	}
}

func TestLarkReplyBridgeAttachmentWithTextClearsStalePendingInput(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	paths := map[string]string{"old_img": "/tmp/old.png", "new_img": "/tmp/new.png"}
	bridge.downloadFile = func(_ context.Context, _ string, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		return pendingLarkAttachment{Kind: ref.Kind, Path: paths[ref.Key]}, nil
	}
	bridge.replyText = func(_ context.Context, _ string, _ string) error { return nil }

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-old-image", "", "", "image", `{"image_key":"old_img"}`)); err != nil {
		t.Fatal(err)
	}
	content := `{"content":[[{"tag":"img","image_key":"new_img"},{"tag":"text","text":"分析新的"}]]}`
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-new-image-text", "", "", "post", content)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < 3 {
		t.Fatalf("expected pending input, clear, submitted new input; got %#v", parts)
	}
	if parts[len(parts)-3] != "\x15" {
		t.Fatalf("new attachment+text should clear stale pending input before submit, got %#v", parts)
	}
	if !lastSubmittedWrite(parts, " /tmp/new.png 分析新的") {
		t.Fatalf("new attachment+text should submit only current attachment and text, got %#v", parts)
	}
}

func TestLarkReplyBridgeFileWaitsForTextBeforeEnter(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.downloadFile = func(_ context.Context, _ string, _ string, ref larkAttachmentRef) (pendingLarkAttachment, error) {
		return pendingLarkAttachment{Kind: ref.Kind, Path: "/tmp/report.pdf"}, nil
	}
	var replies []string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		replies = append(replies, text)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-file", "", "", "file", `{"file_key":"file_a","file_name":"报告.pdf"}`)); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); got != " /tmp/report.pdf " {
		t.Fatalf("file-only message should write path without enter, got %q", got)
	}
	if len(replies) != 1 || replies[0] != "文件已上传成功，等待你的说明后执行。" {
		t.Fatalf("unexpected replies: %#v", replies)
	}
}

func TestLarkReplyBridgeIgnoresUnaddressedInteractiveCards(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}
	bridge.addReaction = func(context.Context, string, string) error { t.Fatal("ignored card received a reaction"); return nil }
	bridge.fetchBotIdentity = func(context.Context) (larkBotIdentity, error) {
		t.Fatal("ignored card triggered a bot lookup")
		return larkBotIdentity{}, nil
	}
	for _, senderType := range []string{"user", "app", ""} {
		for i := 0; i < 3; i++ {
			event := p2MessageWithChat("m-card", "parent", "root", "interactive", `{"title":"测试","elements":[{"tag":"div"}]}`, "group", "chat", "sender")
			event.Event.Sender.SenderType = strPtr(senderType)
			if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("interactive card should not create or write a terminal, got %d", len(launcher.terminals))
	}
	if reply != "" {
		t.Fatalf("interactive card should be silently ignored, got %q", reply)
	}
}

func TestLarkReplyBridgeRoutesAddressedCards(t *testing.T) {
	for _, mentionOnly := range []bool{true, false} {
		for _, tc := range []struct {
			name, sender, senderType, mentioned, content string
			wantInput                                    bool
		}{
			{"peer", "ou-peer", "app", "ou-self", `{"elements":[[{"tag":"text","text":"@_user_1 请复核"}]]}`, true},
			{"human", "ou-user", "user", "ou-self", `{"body":{"elements":[{"tag":"markdown","content":"@_user_1 请复核"}]}}`, true},
			{"own", "ou-self", "app", "ou-self", `{"text":"请复核"}`, false},
			{"other bot", "ou-peer", "app", "ou-other", `{"text":"请复核"}`, false},
			{"developer", "ou-peer", "app", "ou-owner", `{"text":"请复核"}`, false},
			{"unreadable reply", "ou-peer", "app", "ou-self", `{"text":"请升级至最新版本客户端，以查看内容"}`, false},
			{"missing mention metadata", "ou-peer", "app", "", `{"text":"<at id=ou-self></at> 请复核"}`, false},
		} {
			t.Run(fmt.Sprintf("%s/mention_only=%v", tc.name, mentionOnly), func(t *testing.T) {
				ctx := context.Background()
				launcher := &recordingLauncher{}
				manager := NewManager(nil, launcher, WithIsolatedMessageRegistry())
				bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
				bridge.botIdentity = larkBotIdentity{OpenID: "ou-self"}
				bridge.SetDeveloperOpenID("ou-owner")
				bridge.addReaction = nil
				bridge.replyText = func(context.Context, string, string) error { t.Fatal("unexpected text reply"); return nil }
				bridge.fetchReferencedMessages = func(context.Context, string) ([]larkReferencedMessage, error) { return nil, nil }
				sess, err := manager.CreateSession(ctx, "Group")
				if err != nil {
					t.Fatal(err)
				}
				defer manager.DeleteSession(ctx, sess.ID)
				if _, _, err := manager.BindLarkChat(ctx, sess.ID, "oc-group"); err != nil {
					t.Fatal(err)
				}
				if _, _, err := manager.UpdateLarkMentionMode(ctx, sess.ID, mentionOnly); err != nil {
					t.Fatal(err)
				}
				if _, _, err := manager.UpdateAssistantMode(ctx, sess.ID, true); err != nil {
					t.Fatal(err)
				}
				event := p2MessageWithChat("m-card", "parent", "", "interactive", tc.content, "group", "oc-group", tc.sender)
				event.Event.Sender.SenderType = strPtr(tc.senderType)
				if tc.mentioned != "" {
					event.Event.Message.Mentions = []*larkim.MentionEvent{{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr(tc.mentioned)}}}
				}
				if err := bridge.HandleP2MessageReceive(ctx, event); err != nil {
					t.Fatal(err)
				}
				got := launcher.terminals[0].writes()
				if strings.Contains(got, "请复核") != tc.wantInput || (!tc.wantInput && got != "") {
					t.Fatalf("unexpected terminal input: %q", got)
				}
				if tc.wantInput {
					if err := bridge.HandleP2MessageReceive(ctx, event); err != nil {
						t.Fatal(err)
					}
					if launcher.terminals[0].writes() != got {
						t.Fatal("duplicate card was delivered twice")
					}
					note := manager.sessions[sess.ID].decorateWaitingNotification(WaitingNotification{InputMessageID: "m-card", MentionOpenID: tc.sender})
					if note.BotInput != (tc.senderType == "app") || (note.BotInput && note.MentionOpenID != "") {
						t.Fatalf("card lost input origin: %#v", note)
					}
				}
			})
		}
	}
}

func TestLarkReplyBridgeRepliesWhenPostContentIsUnreadable(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-unreadable-post", "", "", "post", `{"content":[[{"tag":"media","media_key":"unsupported"}]]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("unreadable post should not create or write a terminal, got %d", len(launcher.terminals))
	}
	if !strings.Contains(reply, "无法读取") {
		t.Fatalf("unreadable post should get an explanatory reply, got %q", reply)
	}
}

func TestLarkReplyBridgeRoutesOtherBotAndIgnoresOwnMessages(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.botIdentity = larkBotIdentity{OpenID: "ou-self"}
	bridge.addReaction = nil
	bridge.replyText = func(context.Context, string, string) error { return nil }

	self := p2MessageWithChat("m-self", "", "", "text", `{"text":"开始 测试"}`, "group", "oc-bots", "ou-self")
	self.Event.Sender.SenderType = strPtr("app")
	if err := bridge.HandleP2MessageReceive(context.Background(), self); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("own message should not create a terminal, got %d", len(launcher.terminals))
	}
	peer := p2MessageWithChat("m-peer", "", "", "text", `{"text":"开始 测试"}`, "group", "oc-bots", "ou-peer")
	peer.Event.Sender.SenderType = strPtr("app")
	if err := bridge.HandleP2MessageReceive(context.Background(), peer); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("another bot should create a terminal, got %d", len(launcher.terminals))
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), peer); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("duplicate bot message should not create another terminal, got %d", len(launcher.terminals))
	}
}

func TestLarkReplyBridgeRoutesP2StartAndFollowup(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	var browserMu sync.Mutex
	var browserRequests []string
	manager := NewManager(nil, launcher, WithBrowserNeeded(func(sessionID string) {
		browserMu.Lock()
		defer browserMu.Unlock()
		browserRequests = append(browserRequests, sessionID)
	}))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start", "", "", "text", `{"text":"开始 飞书会话"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 1 {
		t.Fatalf("expected one terminal, got %d", len(launcher.terminals))
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "飞书会话" {
		t.Fatalf("unexpected sessions: %#v", sessions)
	}
	if !sessions[0].NotifyOnWaiting {
		t.Fatalf("lark-created session should enable notifications by default: %#v", sessions[0])
	}
	waitForBrowserRequest(t, &browserMu, &browserRequests, "sess-1")

	err = bridge.HandleP2MessageReceive(context.Background(), p2Message("m-follow", "m-start", "", "text", `{"text":"echo from lark"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := launcher.terminals[0].writes()
	if !strings.Contains(got, PrepareStructuredInput("echo from lark")) {
		t.Fatalf("terminal did not receive followup input: %q", got)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "echo from lark") {
		t.Fatalf("lark followup should submit text and enter atomically, got %#v", parts)
	}
	waitForBrowserRequest(t, &browserMu, &browserRequests, "sess-1")
}

func TestLarkReplyBridgeFollowupCreatesRunningCard(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"bot-start", "bot-running"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-running", "", "", "text", `{"text":"开始 Running会话"}`)); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-follow-running", "m-start-running", "", "text", `{"text":"echo from lark"}`)); err != nil {
		t.Fatal(err)
	}

	notes := notifier.notes()
	var created []WaitingNotification
	for _, note := range notes {
		// Retiring the previous card is asynchronous and may arrive after the
		// new card. Assert creation, not the ordering of unrelated patches.
		if note.MessageID == "" {
			created = append(created, note)
		}
	}
	if len(created) != 2 {
		t.Fatalf("expected start and follow-up cards, got %#v", notes)
	}
	got := created[1]
	if got.Content != RunningNotificationPlaceholder || !got.Running {
		t.Fatalf("running card = %#v", got)
	}
	if got.SessionID == "" {
		t.Fatalf("running card should include session id: %#v", got)
	}
}

func TestLarkReplyBridgeStartWithConfiguredAgentCreatesDedicatedStartupCard(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-running"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: CodexAgentCommand}, nil)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-agent", "", "", "text", `{"text":"开始 Agent会话"}`)); err != nil {
		t.Fatal(err)
	}
	if notes := notifier.notes(); len(notes) != 1 || !notes[0].Startup || !notes[0].StartupInputEnabled || notes[0].Running {
		t.Fatalf("configured Agent should create one dedicated startup card: %#v", notes)
	}
	rt, ok := manager.GetRuntime("sess-1")
	if !ok || !rt.discardingStartupNotifications() {
		t.Fatal("configured Agent startup should still discard its TUI notification")
	}
}

func TestLarkReplyBridgeQueuesFollowupWhileRuntimeRunningDuringStartupWindow(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"old-card", "new-card"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier), WithNotificationUpdateCoalesce(0))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	sess, err := manager.CreateSession(context.Background(), "Queue")
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("runtime session missing")
	}
	rt.mu.Lock()
	rt.session.Status = StatusRunning
	rt.session.LastMode = SessionModeAgent
	rt.session.Live = true
	rt.session.NotifyOnWaiting = true
	rt.inputQueueUntil = time.Now().Add(time.Minute)
	rt.mu.Unlock()
	rt.NotifyInputRunning()
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || !notes[0].Running || notes[0].MessageID != "" {
		t.Fatalf("expected initial running card create, got %#v", notes)
	}
	defaultLarkMessageRegistry.remember(sess.ID, "bot-card")

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-follow-queue", "bot-card", "", "text", `{"text":"queued question"}`)); err != nil {
		t.Fatal(err)
	}
	notes = notifier.notes()
	if len(notes) != 1 {
		t.Fatalf("queued input must not retire the active card or create a new one, got %#v", notes)
	}

	parts := launcher.terminals[0].writeParts()
	if lastSubmittedWrite(parts, "queued question") || strings.Contains(launcher.terminals[0].writes(), "queued question") {
		t.Fatalf("running followup should be queued instead of written immediately, parts=%#v", parts)
	}

	bridge.OnNotificationSent("sess-1")
	parts = launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "queued question") {
		t.Fatalf("queued followup should submit after notification, got %#v", parts)
	}

	rt.mu.Lock()
	rt.session.Status = StatusRunning
	rt.inputQueueUntil = time.Now().Add(-time.Second)
	rt.mu.Unlock()
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-follow-direct", "bot-card", "", "text", `{"text":"direct question"}`)); err != nil {
		t.Fatal(err)
	}
	parts = launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "direct question") {
		t.Fatalf("running followup after startup window should be written immediately, got %#v", parts)
	}
}

func TestLarkReplyBridgeQueuesRecoveryInputUntilComposerReady(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"startup-card", "running-card"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Recovered")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.session.LastMode = SessionModeAgent
	rt.session.LastAgentKind = "codex"
	rt.session.Live = true
	rt.session.NotifyOnWaiting = true
	rt.startupNotifyMode = startupNotifyDiscard
	rt.visibleSnapshot = "OpenAI Codex\nloading"
	rt.visibleSnapshotSource = "browser:buffer;continuity_version=2;render_epoch=1;buffer_type=normal;buffer_at_capacity=false;anchor_guard_active=false;anchor_guard_line=-1;cursor_line=1"
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "startup-anchor")

	event := p2MessageWithChat("startup-queued-message", "startup-anchor", "", "text", `{"text":"我重启了一下，你好呀"}`, "group", "oc-group", "ou-sender")
	if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, "我重启了一下，你好呀") {
		t.Fatalf("startup input was written before the composer was ready: %q", got)
	}
	bridge.mu.Lock()
	queued := append([]larkPipelineInput(nil), bridge.pipelines[sess.ID]...)
	bridge.mu.Unlock()
	if len(queued) != 1 || queued[0].Text != "我重启了一下，你好呀" || !queued[0].PreserveRunningNotification {
		t.Fatalf("startup input queue = %#v", queued)
	}
	notes := notifier.notes()
	if len(notes) != 1 || !notes[0].Startup || notes[0].MessageID != "" {
		t.Fatalf("startup input should remain queued without creating a task card, got %#v", notes)
	}

	rt.mu.Lock()
	rt.visibleSnapshot = strings.Join([]string{
		"Choose working directory to resume this session",
		"1. Use session directory (/tmp/session)",
		"2. Use current directory (/tmp/project)",
		"Press enter to continue",
	}, "\n")
	rt.visibleSnapshotSource = "browser:buffer;continuity_version=2;render_epoch=2;buffer_type=normal;buffer_at_capacity=false;anchor_guard_active=false;anchor_guard_line=-1;cursor_line=3"
	version := rt.notifyVersion
	rt.mu.Unlock()
	rt.notifyIfStillWaiting(version)

	notes = notifier.notes()
	if len(notes) != 1 || !notes[0].Startup || notes[0].Content != StartupNotificationPlaceholder {
		t.Fatalf("startup waiting state should update only the startup card, got %#v", notes)
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, "我重启了一下，你好呀") {
		t.Fatalf("updating the waiting card must not release queued input: %q", got)
	}
	bridge.mu.Lock()
	queuedAfterWaiting := len(bridge.pipelines[sess.ID])
	bridge.mu.Unlock()
	if queuedAfterWaiting != 1 {
		t.Fatalf("waiting card update must preserve the queued input, queued=%d", queuedAfterWaiting)
	}

	rt.mu.Lock()
	rt.stopNotifyTimerLocked()
	rt.visibleSnapshot = "OpenAI Codex\nmodel: gpt-5.6\ndirectory: /tmp/project\n› Ask Codex to do anything"
	rt.visibleSnapshotSource = "browser:buffer;continuity_version=2;render_epoch=3;buffer_type=normal;buffer_at_capacity=false;anchor_guard_active=false;anchor_guard_line=-1;cursor_line=3"
	rt.mu.Unlock()
	rt.notifyIfStillWaitingForInteraction(version)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if lastSubmittedWrite(launcher.terminals[0].writeParts(), "\x1b[200~我重启了一下，你好呀\x1b[201~") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "\x1b[200~我重启了一下，你好呀\x1b[201~") {
		t.Fatalf("queued startup input was not submitted after composer readiness: %#v", parts)
	}
	textWrites := 0
	for _, part := range parts {
		if part == "\x1b[200~我重启了一下，你好呀\x1b[201~" {
			textWrites++
		}
	}
	if textWrites != 1 {
		t.Fatalf("queued startup input should be submitted once, writes=%#v", parts)
	}
	notes = notifier.notes()
	if len(notes) != 3 || !notes[1].StartupComplete || !notes[2].Running || notes[2].MentionOpenID != "ou-sender" {
		t.Fatalf("task card should be created only after startup completion, got %#v", notes)
	}
	rt.mu.Lock()
	runningMessageID := rt.lastNotifiedMessageID
	rt.mu.Unlock()
	if runningMessageID != "running-card" {
		t.Fatalf("running task card = %q, want running-card", runningMessageID)
	}
}

func TestLarkReplyBridgeCreatesOneRunningCardPerQueuedRecoveryInput(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"startup-card", "running-card-1", "running-card-2"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Recovered")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.LastMode = SessionModeAgent
	rt.session.NotifyOnWaiting = true
	rt.startupNotifyMode = startupNotifyDiscard
	rt.mu.Unlock()
	rt.beginStartupNotification("ou-clicker")

	if !bridge.enqueueInputIfRuntimeBusy(rt, sess.ID, []string{"第一条"}, "ou-first", larkRouteContext{MessageID: "input-first"}) {
		t.Fatal("first recovery input should be queued")
	}
	if !bridge.enqueueInputIfRuntimeBusy(rt, sess.ID, []string{"第二条"}, "ou-second", larkRouteContext{MessageID: "input-second"}) {
		t.Fatal("second recovery input should be queued")
	}
	bridge.mu.Lock()
	queued := append([]larkPipelineInput(nil), bridge.pipelines[sess.ID]...)
	bridge.mu.Unlock()
	if len(queued) != 2 || !queued[0].PreserveRunningNotification || !queued[1].PreserveRunningNotification {
		t.Fatalf("queued recovery inputs = %#v", queued)
	}
	if queued[0].InputMessageID != "input-first" || queued[1].InputMessageID != "input-second" {
		t.Fatalf("queued input sources = %#v", queued)
	}
	notes := notifier.notes()
	if len(notes) != 1 || !notes[0].Startup {
		t.Fatalf("queued recovery inputs must not create task cards before startup completes, got %#v", notes)
	}
	rt.mu.Lock()
	startupMentionOpenID := rt.startupNotificationMentionOpenID
	rt.mu.Unlock()
	if startupMentionOpenID != "ou-clicker" {
		t.Fatalf("queued input changed startup card mention to %q", startupMentionOpenID)
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, "第一条") || strings.Contains(got, "第二条") {
		t.Fatalf("queued recovery inputs must not reach the terminal early: %q", got)
	}

	rt.mu.Lock()
	rt.startupNotifyMode = startupNotifyNormal
	rt.mu.Unlock()
	bridge.OnNotificationSent(sess.ID)
	notes = notifier.notes()
	if len(notes) != 2 || !notes[1].Running || notes[1].MentionOpenID != "ou-first" || notes[1].InputMessageID != "input-first" {
		t.Fatalf("first task card should be created when the first queued input starts, got %#v", notes)
	}
	bridge.mu.Lock()
	remaining := len(bridge.pipelines[sess.ID])
	bridge.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("queued inputs remaining after first dispatch = %d, want 1", remaining)
	}

	bridge.OnNotificationSent(sess.ID)
	notes = notifier.notes()
	if len(notes) != 3 || !notes[2].Running || notes[2].MentionOpenID != "ou-second" || notes[2].InputMessageID != "input-second" {
		t.Fatalf("second task card should be created when the second queued input starts, got %#v", notes)
	}
	written := launcher.terminals[0].writes()
	firstIndex := strings.Index(written, "第一条")
	secondIndex := strings.Index(written, "第二条")
	if firstIndex < 0 || secondIndex <= firstIndex {
		t.Fatalf("queued recovery inputs were not dispatched in order: %q", written)
	}
}

func TestLarkReplyBridgeStartupCardInputIsSeparatedFromQueuedChatInput(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"startup-card"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Recovered")
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.session.LastMode = SessionModeAgent
	rt.session.NotifyOnWaiting = true
	rt.startupNotifyMode = startupNotifyDiscard
	rt.mu.Unlock()
	defaultLarkMessageRegistry.rememberLatest(sess.ID)

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("round-input-1", "", "", "text", `{"text":"2"}`)); err != nil {
		t.Fatal(err)
	}
	if parts := launcher.terminals[0].writeParts(); len(parts) != 0 {
		t.Fatalf("ordinary chat input must remain queued during startup, got %#v", parts)
	}
	bridge.mu.Lock()
	queued := len(bridge.pipelines[sess.ID])
	bridge.mu.Unlock()
	if queued != 1 {
		t.Fatalf("ordinary chat input should enter the task queue, queued=%d", queued)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || !notes[0].Startup {
		t.Fatalf("ordinary chat input should not create a task card during startup, got %#v", notes)
	}

	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{
			Value:     map[string]interface{}{"iris_action": "startup_submit", "session_id": sess.ID},
			FormValue: map[string]interface{}{"iris_startup_input": "2"},
		},
		Operator: &callback.Operator{OpenID: "ou-operator"},
		Context:  &callback.Context{OpenMessageID: "startup-card"},
	}}
	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已提交" {
		t.Fatalf("startup submit response = %#v", resp)
	}
	if parts := launcher.terminals[0].writeParts(); len(parts) != 1 || parts[0] != "2" {
		t.Fatalf("startup card input should write only to the startup terminal, got %#v", parts)
	}
}

func TestLarkReplyBridgeOverlappingFollowupFreezesRunningCardEndToEnd(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"card-start", "card-2", "card-3"}}
	manager := NewManager(
		nil,
		launcher,
		WithNotifier(notifier),
		WithWaitingTransitionDelays(20*time.Millisecond, 20*time.Millisecond),
		WithNotificationUpdateCoalesce(0),
	)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-overlap", "", "", "text", `{"text":"开始 Overlap"}`)); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime("sess-1")
	if !ok {
		t.Fatal("runtime session missing")
	}
	rt.SetVisibleSnapshot("chat\n>")

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-second-overlap", "m-start-overlap", "", "text", `{"text":"second question"}`)); err != nil {
		t.Fatal(err)
	}
	rt.SetVisibleSnapshot("chat\n>\n> second question\npartial second answer")
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-third-overlap", "m-second-overlap", "", "text", `{"text":"third question"}`)); err != nil {
		t.Fatal(err)
	}
	if !rt.NotificationMessageFrozen("card-2") {
		t.Fatal("previous running card should be frozen")
	}

	rt.SetVisibleSnapshot("chat\n>\n> second question\npartial second answer\n> third question\nfinal third answer\n>")
	launcher.terminals[0].readCh <- []byte("final third answer\r\n")

	notes := waitForNotifierNotes(t, notifier, 6)
	if len(notes) != 6 {
		t.Fatalf("expected three running cards, two disabled updates, and one final update, got %#v", notes)
	}
	runningCreates := 0
	disabledStart := false
	disabledSecond := false
	finalLatest := false
	want := "> second question\npartial second answer\n> third question\nfinal third answer\n>"
	for _, note := range notes {
		if note.MessageID == "" && note.Content == RunningNotificationPlaceholder && note.Running {
			runningCreates++
		}
		if note.MessageID == "card-start" && note.Disabled && !note.Running {
			disabledStart = true
		}
		if note.MessageID == "card-2" && note.Disabled && !note.Running {
			disabledSecond = true
		}
		if note.MessageID == "card-3" && note.Content == want && !note.Running && !note.Disabled {
			finalLatest = true
		}
	}
	if runningCreates != 3 || !disabledStart || !disabledSecond || !finalLatest {
		t.Fatalf("overlap should disable old cards and update latest card, got %#v", notes)
	}
}

func TestLarkReplyBridgeModelShortcutUsesNativeCommand(t *testing.T) {
	for _, command := range []string{CodexAgentCommand, ClaudeAgentCommand, AidenAgentCommand, AidenCodexAgentCommand, AidenClaudeAgentCommand, "traecli --yolo", "custom-agent"} {
		t.Run(command, func(t *testing.T) {
			resetLarkRegistryForTest()
			launcher := &recordingLauncher{}
			manager := NewManager(nil, launcher)
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			sess, err := manager.CreateSession(context.Background(), "Model")
			if err != nil {
				t.Fatal(err)
			}
			defer manager.DeleteSession(context.Background(), sess.ID)
			rt, _ := manager.GetRuntime(sess.ID)
			rt.mu.Lock()
			rt.session.LastMode = SessionModeAgent
			rt.session.LastAgentStartCommand = command
			rt.mu.Unlock()
			resp, err := bridge.handleCardAction(context.Background(), &callback.CallBackAction{Value: map[string]interface{}{
				"iris_action": "shortcut", "session_id": sess.ID, "key": "model",
			}}, "", "", "")
			if err != nil || resp != nil {
				t.Fatalf("callback: %v, %v", resp, err)
			}
			parts := launcher.terminals[0].writeParts()
			if len(parts) < 2 || parts[len(parts)-2] != "/model" || parts[len(parts)-1] != "\r" {
				t.Fatalf("expected native /model + Enter, got %q", parts)
			}
			if rt.lastInputText != "/model" {
				t.Fatalf("input = %q", rt.lastInputText)
			}
		})
	}
}

func TestLarkReplyBridgeCardShortcutSendsCtrlC(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "shortcut",
			"session_id":  sess.ID,
			"key":         "ctrl_c",
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) == 0 || parts[len(parts)-1] != "\x03" {
		t.Fatalf("shortcut should send Ctrl-C to terminal, got %#v", parts)
	}
	notes := notifier.notes()
	if len(notes) != 0 {
		t.Fatalf("shortcut should not overwrite clicked card with placeholder, got %#v", notes)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("runtime not found")
	}
	if rt.lastNotifiedMessageID != "bot-card" {
		t.Fatalf("shortcut should keep clicked card as notification anchor, got %q", rt.lastNotifiedMessageID)
	}
}

func TestLarkReplyBridgeLegacyCardPayloadSendsCtrlC(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"open_message_id":"bot-card","action":{"value":{"iris_action":"shortcut","session_id":"` + sess.ID + `","key":"ctrl_c"}}}`)

	resp, err := bridge.handleCardActionPayload(context.Background(), payload)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) == 0 || parts[len(parts)-1] != "\x03" {
		t.Fatalf("legacy card payload should send Ctrl-C to terminal, got %#v", parts)
	}
}

func TestLarkReplyBridgeCardDeleteSessionRemovesBotFromChat(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	uploadsDir := t.TempDir()
	bridge := NewLarkReplyBridge("cli_a", "secret", manager, uploadsDir)
	var removedChats []string
	bridge.removeBotFromChat = func(_ context.Context, chatID string) error {
		removedChats = append(removedChats, chatID)
		return nil
	}
	sess, err := manager.CreateSession(context.Background(), "Delete")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-chat-delete"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	uploadPath := filepath.Join(uploadsDir, sess.ID)
	if err := os.MkdirAll(uploadPath, 0o755); err != nil {
		t.Fatal(err)
	}
	defaultLarkMessageRegistry.remember(sess.ID, "bot-card")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "delete_session",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card", OpenChatID: "oc-chat-delete"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "会话已删除，机器人已退出群聊" {
		t.Fatalf("unexpected delete response: %#v", resp)
	}
	if _, ok := manager.GetRuntime(sess.ID); ok {
		t.Fatal("deleted session runtime should be removed")
	}
	if _, ok, err := manager.GetSession(context.Background(), sess.ID); err != nil || ok {
		t.Fatalf("deleted session should not be listed, ok=%v err=%v", ok, err)
	}
	if len(removedChats) != 1 || removedChats[0] != "oc-chat-delete" {
		t.Fatalf("delete should remove bot from bound chat, got %#v", removedChats)
	}
	if got, ok := defaultLarkMessageRegistry.lookupChat("oc-chat-delete"); ok || got != "" {
		t.Fatalf("deleted chat route should be forgotten, got %q,%v", got, ok)
	}
	if _, err := os.Stat(uploadPath); !os.IsNotExist(err) {
		t.Fatalf("delete should remove session upload dir, err=%v", err)
	}
}

func TestLarkReplyBridgeCardDeleteSessionReportsBotRemovalFailure(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("cli_a", "secret", manager, t.TempDir())
	bridge.removeBotFromChat = func(context.Context, string) error {
		return errors.New("missing permission")
	}
	sess, err := manager.CreateSession(context.Background(), "Delete")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-chat-delete"); err != nil || !ok {
		t.Fatalf("BindLarkChat ok=%v err=%v", ok, err)
	}
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "delete_session",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card", OpenChatID: "oc-chat-delete"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "warning" || !strings.Contains(resp.Toast.Content, "机器人移出群聊失败") {
		t.Fatalf("unexpected delete failure response: %#v", resp)
	}
	if _, ok := manager.GetRuntime(sess.ID); ok {
		t.Fatal("session should still be deleted when bot removal fails")
	}
}

func TestLarkReplyBridgeCardShortcutExitsAgentWithDoubleCtrlC(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "shortcut",
			"session_id":  sess.ID,
			"key":         "exit_agent",
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) == 0 || parts[len(parts)-1] != "\x03\x03" {
		t.Fatalf("exit agent shortcut should send two Ctrl-C inputs, got %#v", parts)
	}
}

func TestLarkReplyBridgeCardRefreshUpdatesClickedMessage(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	setTrustedLegacyRoundFixture(rt, "$", "echo hello\r", "$ echo hello\nhello\n$")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "refresh",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "刷新成功" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].MessageID != "bot-card" || notes[0].Content != "hello\n$" {
		t.Fatalf("manual refresh should patch clicked card, got %#v", notes)
	}
}

func TestLarkReplyBridgeCardToggleAutoRefreshWaitsForInterval(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier), WithAutoRefreshInterval(80*time.Millisecond))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.MarkInputActivity("echo hello\r")
	rt.SetVisibleSnapshot("$ echo hello\nhello\n$")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "toggle_auto_refresh",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已开启自动刷新" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	time.Sleep(40 * time.Millisecond)
	if notes := notifier.notes(); len(notes) != 0 {
		t.Fatalf("toggle should not refresh before configured interval, got %#v", notes)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].MessageID != "bot-card" || !notes[0].AutoRefreshEnabled || notes[0].SuppressUpdateTip {
		t.Fatalf("auto refresh should patch clicked card after interval, got %#v", notes)
	}

	resp, err = bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已关闭自动刷新" {
		t.Fatalf("unexpected close response: %#v", resp)
	}
	notes = waitForNotifierNotes(t, notifier, 2)
	if len(notes) < 2 || notes[1].AutoRefreshEnabled {
		t.Fatalf("toggle close should patch clicked card as auto refresh disabled, got %#v", notes)
	}
}

func TestLarkReplyBridgeCardToggleAutoSummaryPatchesCard(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.MarkInputActivity("echo hello\r")
	rt.SetVisibleSnapshot("$ echo hello\nhello\n$")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "toggle_auto_summary",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已开启自动总结" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].MessageID != "bot-card" || !notes[0].AutoSummaryEnabled {
		t.Fatalf("auto summary should patch clicked card as enabled, got %#v", notes)
	}

	resp, err = bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已关闭自动总结" {
		t.Fatalf("unexpected close response: %#v", resp)
	}
	notes = waitForNotifierNotes(t, notifier, 2)
	if len(notes) < 2 || notes[1].AutoSummaryEnabled {
		t.Fatalf("toggle close should patch clicked card as auto summary disabled, got %#v", notes)
	}
}

func TestLarkReplyBridgeCardToggleMentionModePatchesCard(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.MarkInputActivity("echo hello\r")
	rt.SetVisibleSnapshot("$ echo hello\nhello\n$")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "toggle_mention_mode",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已开启艾特模式" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].MessageID != "bot-card" || !notes[0].MentionModeEnabled {
		t.Fatalf("mention mode should patch clicked card as enabled, got %#v", notes)
	}

	resp, err = bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已关闭艾特模式" {
		t.Fatalf("unexpected close response: %#v", resp)
	}
	notes = waitForNotifierNotes(t, notifier, 2)
	if len(notes) < 2 || notes[1].MentionModeEnabled {
		t.Fatalf("toggle close should patch clicked card as mention mode disabled, got %#v", notes)
	}
}

func TestLarkReplyBridgeDeveloperModeToggleIsOwnerOnly(t *testing.T) {
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetDeveloperOpenID("ou-owner")
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil || !ok {
		t.Fatalf("enable notifications ok=%v err=%v", ok, err)
	}
	rt, _ := manager.GetRuntime(sess.ID)
	rt.mu.Lock()
	rt.lastNotifiedMessageID = "bot-card"
	rt.lastNotifiedContent = "来自 notify 的最终回复"
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	rt.SetVisibleSnapshot("Codex TUI fallback content")
	action := &callback.CallBackAction{Value: map[string]interface{}{
		"iris_action": "toggle_developer_mode",
		"session_id":  sess.ID,
		"update_no":   1,
	}}
	resp, err := bridge.handleCardAction(context.Background(), action, "bot-card", "", "ou-guest")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "只有配置的开发者") {
		t.Fatalf("guest should be rejected: %#v", resp)
	}
	if manager.sessions[sess.ID].Snapshot().DeveloperModeEnabled {
		t.Fatal("guest must not enable developer mode")
	}
	resp, err = bridge.handleCardAction(context.Background(), action, "bot-card", "", "ou-owner")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "已开启开发者模式" {
		t.Fatalf("owner toggle response = %#v", resp)
	}
	if !manager.sessions[sess.ID].Snapshot().DeveloperModeEnabled {
		t.Fatal("owner should enable developer mode")
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].Content != "来自 notify 的最终回复" || !notes[0].DeveloperModeEnabled {
		t.Fatalf("developer toggle should preserve notify content while patching controls, got %#v", notes)
	}
}

func TestLarkReplyBridgeWorkspaceSelectionUsesConfiguredPath(t *testing.T) {
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	workspace := t.TempDir()
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: "codex"}, []WorkspaceOption{{Label: "项目", Value: workspace, Default: true}})
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	action := &callback.CallBackAction{Option: workspace, Value: map[string]interface{}{
		"iris_action": "workspace_select",
		"session_id":  sess.ID,
	}}
	before := launcher.terminals[0].writes()
	resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "当前任务正在进行中，无法切换目录" {
		t.Fatalf("running workspace switch should be rejected: %#v", resp)
	}
	if writes := launcher.terminals[0].writes(); writes != before {
		t.Fatalf("running workspace switch wrote terminal input: %q", writes)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	oldDelay := workspaceSwitchToastDelay
	workspaceSwitchToastDelay = 0
	t.Cleanup(func() { workspaceSwitchToastDelay = oldDelay })
	resp, err = bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "已成功切换目录") {
		t.Fatalf("ordinary members should be able to use visible workspace selector: %#v", resp)
	}
	updated, ok, err := manager.GetSession(context.Background(), sess.ID)
	if err != nil || !ok || updated.LastCWD != workspace {
		t.Fatalf("workspace metadata was not updated: %#v ok=%v err=%v", updated, ok, err)
	}
	if writes := launcher.terminals[0].writes(); !strings.Contains(writes, "/cd "+workspace+"\r") {
		t.Fatalf("Codex workspace command was not submitted: %q", writes)
	}
	rt.HandleOutput([]byte("Codex repainted after /cd"))
	rt.mu.Lock()
	status := rt.session.Status
	controlInputActive := rt.controlInputActive
	roundReplyLen := len(rt.roundReply)
	lastInputText := rt.lastInputText
	rt.mu.Unlock()
	if status != StatusWaiting || !controlInputActive || roundReplyLen != 0 || lastInputText != "" {
		t.Fatalf("workspace control output changed notification round: status=%s active=%v round=%d input=%q", status, controlInputActive, roundReplyLen, lastInputText)
	}
	rt.MarkStructuredInputActivity("下一项真实任务")
	rt.mu.Lock()
	controlInputActive = rt.controlInputActive
	rt.mu.Unlock()
	if controlInputActive {
		t.Fatal("real input should end workspace control notification suppression")
	}
}

func TestLarkReplyBridgeWorkspaceSelectionPreservesCardContent(t *testing.T) {
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "bot-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	workspace := t.TempDir()
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: "codex"}, []WorkspaceOption{{Label: "项目", Value: workspace}})
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.session.NotifyOnWaiting = true
	rt.session.DeveloperModeEnabled = false
	rt.lastNotifiedMessageID = "bot-card"
	rt.lastNotifiedContent = "原卡片正文"
	rt.lastNotifiedRoundHash = notifyContentHash(rt.lastNotifiedContent)
	rt.lastTerminalAgentContext = &TerminalAgentContext{Directory: "~/old", Model: "gpt-5.6", Reasoning: "High"}
	rt.mu.Unlock()
	oldDelay := workspaceSwitchToastDelay
	workspaceSwitchToastDelay = 0
	t.Cleanup(func() { workspaceSwitchToastDelay = oldDelay })

	action := &callback.CallBackAction{Option: workspace, Value: map[string]interface{}{
		"iris_action": "workspace_select",
		"session_id":  sess.ID,
		"update_no":   3,
	}}
	resp, err := bridge.handleCardAction(context.Background(), action, "bot-card", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "已成功切换目录") {
		t.Fatalf("workspace switch response = %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].Content != "原卡片正文" {
		t.Fatalf("workspace controls refresh changed card content: %#v", notes)
	}
	contextPath := ""
	if notes[0].AgentContext != nil {
		contextPath, _ = resolveShellCWD("", "", notes[0].AgentContext.Directory)
	}
	if contextPath != workspace {
		t.Fatalf("workspace controls refresh context = %#v, want %q", notes[0].AgentContext, workspace)
	}
}

func TestLarkReplyBridgeWorkspaceSelectionSupportsCustomAidenCodex(t *testing.T) {
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	workspace := t.TempDir()
	manager.SetAgentConfig(AgentConfig{Kind: "custom", Name: "Aiden Codex", Command: "aiden x codex"}, []WorkspaceOption{{Label: "项目", Value: workspace}})
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.LastAgentKind = "custom"
	rt.session.LastAgentStartCommand = "aiden x codex"
	rt.session.DeveloperModeEnabled = true
	rt.session.Status = StatusWaiting
	rt.mu.Unlock()
	oldDelay := workspaceSwitchToastDelay
	workspaceSwitchToastDelay = 0
	t.Cleanup(func() { workspaceSwitchToastDelay = oldDelay })

	note := rt.decorateWaitingNotification(WaitingNotification{SessionID: sess.ID, Name: sess.Name, Content: "处理中"})
	content, err := larkNotificationCardContent(note, "ou-owner", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, `"iris_action":"workspace_select"`) {
		t.Fatalf("custom aiden x codex card should show workspace selector: %s", content)
	}

	action := &callback.CallBackAction{Option: workspace, Value: map[string]interface{}{
		"iris_action": "workspace_select",
		"session_id":  sess.ID,
	}}
	resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || !strings.Contains(resp.Toast.Content, "已成功切换目录") {
		t.Fatalf("custom aiden x codex should switch workspace: %#v", resp)
	}
	if writes := launcher.terminals[0].writes(); !strings.Contains(writes, "/cd "+workspace+"\r") {
		t.Fatalf("custom aiden x codex workspace command was not submitted: %q", writes)
	}
}

func TestLarkReplyBridgeRestartAgentRequiresDeveloperModeAndReusesStartCommand(t *testing.T) {
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	manager.SetAgentConfig(AgentConfig{Kind: "custom", Command: "my-agent --fast"}, nil)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	action := &callback.CallBackAction{Value: map[string]interface{}{
		"iris_action": "restart_agent",
		"session_id":  sess.ID,
	}}
	resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "请先开启开发者模式" {
		t.Fatalf("restart should require developer mode: %#v", resp)
	}
	if _, _, err := manager.UpdateDeveloperMode(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	before := len(launcher.terminals[0].writeParts())
	resp, err = bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "正在重启 Agent" {
		t.Fatalf("restart response = %#v", resp)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(launcher.terminals[0].writeParts()) < before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < before+2 || parts[before] != "\x03\x03" || parts[before+1] != "my-agent --fast\r" {
		t.Fatalf("restart writes = %#v", parts)
	}
	updated := manager.sessions[sess.ID].Snapshot()
	if updated.LastMode != SessionModeAgent || updated.LastAgentKind != "custom" || updated.LastAgentStartCommand != "my-agent --fast" {
		t.Fatalf("restart recovery state = %#v", updated)
	}
}

func TestLarkReplyBridgeStartupCardRestartDoesNotRequireDeveloperMode(t *testing.T) {
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"new-startup-card"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	manager.SetAgentConfig(AgentConfig{Kind: "custom", Command: "my-agent --fast"}, nil)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.session.NotifyOnWaiting = true
	rt.session.DeveloperModeEnabled = false
	rt.session.LastMode = SessionModeAgent
	rt.session.LastAgentKind = "custom"
	rt.session.LastAgentStartCommand = "my-agent --fast"
	rt.startupNotifyMode = startupNotifyDiscard
	rt.startupNotificationMessageID = "startup-card"
	rt.mu.Unlock()

	action := &callback.CallBackAction{Value: map[string]interface{}{
		"iris_action": "restart_agent",
		"session_id":  sess.ID,
	}}
	before := len(launcher.terminals[0].writeParts())
	resp, err := bridge.handleCardAction(context.Background(), action, "startup-card", "", "ou-clicker")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "正在重启 Agent" {
		t.Fatalf("startup restart response = %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || !notes[0].Startup || notes[0].MentionOpenID != "ou-clicker" {
		t.Fatalf("startup restart should create a new startup card for the clicker, got %#v", notes)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(launcher.terminals[0].writeParts()) < before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < before+2 || parts[before] != "\x03\x03" || parts[before+1] != "my-agent --fast\r" {
		t.Fatalf("startup restart writes = %#v", parts)
	}
	rt.mu.Lock()
	oldFrozen := rt.notificationMessageFrozenLocked("startup-card")
	newStartupMessageID := rt.startupNotificationMessageID
	rt.mu.Unlock()
	if !oldFrozen || newStartupMessageID != "new-startup-card" {
		t.Fatalf("startup restart state: old_frozen=%v new_message=%q", oldFrozen, newStartupMessageID)
	}
}

func TestLarkReplyBridgeRestartAgentReadsGroupContextAfterComposerReady(t *testing.T) {
	oldTimeout := agentRestartContextTimeout
	oldPoll := agentRestartReadyPollInterval
	oldEnterDelay := structuredInputEnterDelay
	agentRestartContextTimeout = 2 * time.Second
	agentRestartReadyPollInterval = time.Millisecond
	structuredInputEnterDelay = 0
	t.Cleanup(func() {
		agentRestartContextTimeout = oldTimeout
		agentRestartReadyPollInterval = oldPoll
		structuredInputEnterDelay = oldEnterDelay
	})

	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{createMessageIDs: []string{"restart-card"}}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: "codex --fast"}, nil)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.Status = StatusWaiting
	rt.session.NotifyOnWaiting = true
	rt.session.DeveloperModeEnabled = true
	rt.session.LarkChatID = "oc-group"
	rt.lastNotifiedMessageID = "old-card"
	rt.lastNotifiedContent = "上一轮已完成"
	rt.notificationMentionOpenID = "ou-old"
	expectedStartCommand := rt.session.LastAgentStartCommand
	rt.mu.Unlock()
	subscriber, cancel := rt.Subscribe()
	t.Cleanup(cancel)
	readySnapshot := "OpenAI Codex\n› Ask Codex to do anything"
	readySource := "browser:buffer;continuity_version=2;render_epoch=3;buffer_type=normal;buffer_at_capacity=false;anchor_guard_active=false;anchor_guard_line=-1;cursor_line=1"
	var outputOnce sync.Once
	go func() {
		for event := range subscriber {
			if event.Type != RuntimeEventSnapshotRequest {
				continue
			}
			outputOnce.Do(func() { rt.HandleOutput([]byte("restarted Codex output")) })
			rt.SetVisibleSnapshotResponseFrom(readySnapshot, readySource, event.RequestID, subscriber)
		}
	}()

	action := &callback.CallBackAction{Value: map[string]interface{}{
		"iris_action": "restart_agent",
		"session_id":  sess.ID,
	}}
	before := len(launcher.terminals[0].writeParts())
	resp, err := bridge.handleCardAction(context.Background(), action, "old-card", "oc-group", "ou-clicker")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "正在重启 Agent" {
		t.Fatalf("restart response = %#v", resp)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(launcher.terminals[0].writeParts()) < before+4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < before+4 || parts[before] != "\x03\x03" || parts[before+1] != expectedStartCommand+"\r" || parts[before+2] != "\x1b[200~"+larkAgentContextPrompt+"\x1b[201~" || parts[before+3] != "\r" {
		t.Fatalf("restart context writes = %#v", parts)
	}
	notes := notifier.notes()
	if len(notes) != 1 || notes[0].MessageID != "" || !notes[0].Startup || !notes[0].StartupInputEnabled || notes[0].Running {
		t.Fatalf("restart should create one dedicated startup card, got %#v", notes)
	}
	if notes[0].MentionOpenID != "ou-clicker" {
		t.Fatalf("restart card mention = %q, want click operator", notes[0].MentionOpenID)
	}
	rt.mu.Lock()
	messageID := rt.lastNotifiedMessageID
	startupMessageID := rt.startupNotificationMessageID
	mentionOpenID := rt.startupNotificationMentionOpenID
	oldFrozen := rt.notificationMessageFrozenLocked("old-card")
	rt.mu.Unlock()
	if messageID != "" || startupMessageID != "restart-card" || mentionOpenID != "ou-clicker" || !oldFrozen {
		t.Fatalf("restart notification state: message=%q startup=%q mention=%q old_frozen=%v", messageID, startupMessageID, mentionOpenID, oldFrozen)
	}
}

func TestLarkReplyBridgeAgentSelectSwitchesToAvailableYoloCommand(t *testing.T) {
	oldTimeout := agentRestartContextTimeout
	oldPoll := agentRestartReadyPollInterval
	oldEnterDelay := structuredInputEnterDelay
	agentRestartContextTimeout = 2 * time.Second
	agentRestartReadyPollInterval = time.Millisecond
	structuredInputEnterDelay = 0
	t.Cleanup(func() {
		agentRestartContextTimeout = oldTimeout
		agentRestartReadyPollInterval = oldPoll
		structuredInputEnterDelay = oldEnterDelay
	})

	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	manager.SetAgentConfig(AgentConfig{Kind: "codex", Command: CodexAgentCommand}, nil)
	manager.SetAvailableAgentOptions([]AgentOption{
		{ID: "codex", Label: "Codex", Kind: "codex", Command: CodexAgentCommand},
		{ID: "claude", Label: "Claude Code", Kind: "claude", Command: ClaudeAgentCommand},
	})
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	action := &callback.CallBackAction{Option: "claude", Value: map[string]interface{}{
		"iris_action": "agent_select",
		"session_id":  sess.ID,
	}}
	resp, err := bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "请先开启开发者模式" {
		t.Fatalf("Agent selection should require developer mode: %#v", resp)
	}
	if _, _, err := manager.UpdateDeveloperMode(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	rt.mu.Lock()
	rt.session.LarkChatID = "oc-group"
	rt.mu.Unlock()
	subscriber, cancel := rt.Subscribe()
	t.Cleanup(cancel)
	var outputOnce sync.Once
	go func() {
		for event := range subscriber {
			if event.Type != RuntimeEventSnapshotRequest {
				continue
			}
			outputOnce.Do(func() { rt.HandleOutput([]byte("switched Claude output")) })
			rt.SetVisibleSnapshotResponseFrom("Claude Code\n❯ Ask Claude anything", "browser:buffer;continuity_version=2;render_epoch=3;buffer_type=normal;buffer_at_capacity=false;anchor_guard_active=false;anchor_guard_line=-1;cursor_line=1", event.RequestID, subscriber)
		}
	}()
	before := len(launcher.terminals[0].writeParts())
	resp, err = bridge.handleCardAction(context.Background(), action, "", "", "ou-member")
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "正在切换至 Claude Code" {
		t.Fatalf("Agent selection response = %#v", resp)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(launcher.terminals[0].writeParts()) < before+4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < before+4 || parts[before] != "\x03\x03" || parts[before+1] != ClaudeAgentCommand+"\r" || parts[before+2] != larkAgentContextPrompt || parts[before+3] != "\r" {
		t.Fatalf("Agent switch writes = %#v", parts)
	}
	updated := manager.sessions[sess.ID].Snapshot()
	if updated.LastMode != SessionModeAgent || updated.LastAgentKind != "claude" || updated.LastAgentStartCommand != ClaudeAgentCommand {
		t.Fatalf("Agent switch state = %#v", updated)
	}
}

func TestLarkReplyBridgeDisabledCardActionsAreBlockedEndToEnd(t *testing.T) {
	tests := []struct {
		name  string
		value map[string]interface{}
	}{
		{
			name:  "agent select",
			value: map[string]interface{}{"iris_action": "agent_select"},
		},
		{
			name: "shortcut",
			value: map[string]interface{}{
				"iris_action": "shortcut",
				"key":         "ctrl_c",
			},
		},
		{
			name: "custom shortcut",
			value: map[string]interface{}{
				"iris_action": "custom_shortcut",
				"command":     "git status",
			},
		},
		{
			name: "refresh",
			value: map[string]interface{}{
				"iris_action": "refresh",
			},
		},
		{
			name: "toggle auto refresh",
			value: map[string]interface{}{
				"iris_action": "toggle_auto_refresh",
			},
		},
		{
			name: "toggle auto summary",
			value: map[string]interface{}{
				"iris_action": "toggle_auto_summary",
			},
		},
		{
			name: "toggle mention mode",
			value: map[string]interface{}{
				"iris_action": "toggle_mention_mode",
			},
		},
		{
			name: "restart agent",
			value: map[string]interface{}{
				"iris_action": "restart_agent",
			},
		},
		{
			name: "delete session",
			value: map[string]interface{}{
				"iris_action": "delete_session",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bridge, rt, launcher, notifier, sessionID := newDisabledCardBridge(t)
			tt.value["session_id"] = sessionID
			event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
				Action:  &callback.CallBackAction{Value: tt.value},
				Context: &callback.Context{OpenMessageID: "old-card"},
			}}

			resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
			if err != nil {
				t.Fatal(err)
			}
			if resp == nil || resp.Toast == nil || resp.Toast.Content != larkDisabledCardToastContent {
				t.Fatalf("disabled card should return disabled toast, got %#v", resp)
			}
			if parts := launcher.terminals[0].writeParts(); len(parts) != 0 {
				t.Fatalf("disabled card should not write terminal input, got %#v", parts)
			}
			if notes := notifier.notes(); len(notes) != 0 {
				t.Fatalf("disabled card should not update notifications, got %#v", notes)
			}
			rt.mu.Lock()
			autoRefreshEnabled := rt.autoRefreshEnabled
			lastInputText := rt.lastInputText
			rt.mu.Unlock()
			if autoRefreshEnabled || lastInputText != "" {
				t.Fatalf("disabled card should not mutate runtime action state, auto=%v input=%q", autoRefreshEnabled, lastInputText)
			}
		})
	}
}

func TestLarkReplyBridgeCompletedStartupCardCanSwitchAgent(t *testing.T) {
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	manager.SetAgentConfig(AgentConfig{ID: "custom-first", Name: "First", Kind: "custom", Command: "first-agent"}, nil)
	manager.SetAvailableAgentOptions([]AgentOption{
		{ID: "custom-first", Label: "First", Kind: "custom", Command: "first-agent"},
		{ID: "custom-next", Label: "Next", Kind: "custom", Command: "next-agent"},
	})
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Iris")
	if err != nil {
		t.Fatal(err)
	}
	rt := manager.sessions[sess.ID]
	t.Cleanup(rt.Close)
	rt.mu.Lock()
	rt.session.DeveloperModeEnabled = false
	rt.startupNotifyMode = startupNotifyNormal // completed, no longer waiting for startup
	rt.startupNotificationMessageID = "startup-card"
	rt.mu.Unlock()
	action := &callback.CallBackAction{Option: "custom-next", Value: map[string]interface{}{"iris_action": "agent_select", "session_id": sess.ID}}
	before := len(launcher.terminals[0].writeParts())
	resp, err := bridge.handleCardAction(context.Background(), action, "startup-card", "", "ou-member")
	if err != nil || resp == nil || resp.Toast == nil || resp.Toast.Content != "正在切换至 Next" {
		t.Fatalf("startup Agent selection failed: %#v, %v", resp, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(launcher.terminals[0].writeParts()) < before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) < before+2 || parts[before] != "\x03\x03" || parts[before+1] != "next-agent\r" {
		t.Fatalf("startup Agent selection writes = %#v", parts)
	}
}

func TestLarkReplyBridgeRefreshCanReanchorClickedCard(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Refresh")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("runtime not found")
	}
	rt.SetVisibleSnapshot("> ask\nanswer\n>")
	rt.mu.Lock()
	rt.lastInputText = "ask"
	rt.snapshotAtRoundStart = ">"
	rt.snapshotAtRoundStartSet = true
	rt.lastNotifiedMessageID = "newer-card"
	rt.lastNotifiedContent = "newer content"
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "clicked-card", "newer-card")
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "refresh",
			"session_id":  sess.ID,
		}},
		Context: &callback.Context{OpenMessageID: "clicked-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.Toast == nil || resp.Toast.Content != "刷新成功" {
		t.Fatalf("refresh should be accepted, got %#v", resp)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || notes[0].MessageID != "clicked-card" {
		t.Fatalf("refresh should patch clicked card, got %#v", notes)
	}
	rt.mu.Lock()
	last := rt.lastNotifiedMessageID
	rt.mu.Unlock()
	if last != "clicked-card" {
		t.Fatalf("refresh should reanchor clicked card, got %q", last)
	}
}

func waitForNotifierNotes(t *testing.T, notifier *recordingNotifier, want int) []WaitingNotification {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		notes := notifier.notes()
		if len(notes) >= want {
			return notes
		}
		time.Sleep(10 * time.Millisecond)
	}
	return notifier.notes()
}

func newDisabledCardBridge(t *testing.T) (*LarkReplyBridge, *RuntimeSession, *recordingLauncher, *recordingNotifier, string) {
	t.Helper()
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "latest-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier), WithAutoRefreshInterval(80*time.Millisecond))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Disabled")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("runtime not found")
	}
	rt.mu.Lock()
	rt.lastNotifiedMessageID = "latest-card"
	rt.lastNotifiedContent = "latest content"
	rt.frozenNotificationMessages = map[string]struct{}{"old-card": {}}
	rt.mu.Unlock()
	defaultLarkMessageRegistry.remember(sess.ID, "old-card")
	defaultLarkMessageRegistry.remember(sess.ID, "latest-card")
	return bridge, rt, launcher, notifier, sess.ID
}

func TestLarkReplyBridgeCardCustomShortcutSubmitsCommand(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "new-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	sess, err := manager.CreateSession(context.Background(), "Shortcut")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	event := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "custom_shortcut",
			"session_id":  sess.ID,
			"command":     "git status",
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}

	resp, err := bridge.HandleCardActionTrigger(context.Background(), event)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	writes := launcher.terminals[0].writes()
	if !strings.Contains(writes, "git status") {
		t.Fatalf("custom shortcut should submit command, writes=%q", writes)
	}
	notes := notifier.notes()
	if len(notes) != 1 || notes[0].MessageID != "" || !notes[0].Running {
		t.Fatalf("custom shortcut should create a new running card instead of updating clicked card, got %#v", notes)
	}
	if rt, ok := manager.GetRuntime(sess.ID); !ok || rt.lastInputText != "git status" {
		t.Fatalf("custom shortcut should be recorded as user input, runtime=%v input=%q", ok, rt.lastInputText)
	}
}

func TestLarkReplyBridgeAutoSummaryRunsAfterUserMessageOnly(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetAutoSummaryPrompt("请总结上一轮输出")
	sess, err := manager.CreateSession(context.Background(), "Summary")
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("expected runtime")
	}
	if enabled, err := rt.ToggleAutoSummary(); err != nil || !enabled {
		t.Fatalf("ToggleAutoSummary enabled=%v err=%v", enabled, err)
	}
	defaultLarkMessageRegistry.rememberChat("oc-summary", sess.ID)

	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-summary", "", "", "text", `{"text":"echo hello"}`, "group", "oc-summary", "ou-user")); err != nil {
		t.Fatal(err)
	}
	waitForTerminalText(t, launcher.terminals[0], "请总结上一轮输出", 1500*time.Millisecond)
	writes := launcher.terminals[0].writes()
	if !strings.Contains(writes, "echo hello") || !strings.Contains(writes, "请总结上一轮输出") {
		t.Fatalf("auto summary should write original input then prompt, got %q", writes)
	}
}

func TestShouldScheduleAutoSummarySkipsNumericAndSlashCommands(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{input: "", want: false},
		{input: "123", want: false},
		{input: "  456  ", want: false},
		{input: "/c", want: false},
		{input: " /stop", want: false},
		{input: "／c", want: false},
		{input: "echo hello", want: true},
		{input: "123 abc", want: true},
	}
	for _, tt := range tests {
		if got := shouldScheduleAutoSummary(tt.input); got != tt.want {
			t.Fatalf("shouldScheduleAutoSummary(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestLarkReplyBridgeAutoSummarySkipsNumericAndSlashCommands(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetAutoSummaryPrompt("请总结上一轮输出")
	sess, err := manager.CreateSession(context.Background(), "Summary")
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("expected runtime")
	}
	if enabled, err := rt.ToggleAutoSummary(); err != nil || !enabled {
		t.Fatalf("ToggleAutoSummary enabled=%v err=%v", enabled, err)
	}
	defaultLarkMessageRegistry.rememberChat("oc-summary-skip", sess.ID)

	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-summary-number", "", "", "text", `{"text":"123"}`, "group", "oc-summary-skip", "ou-user")); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-summary-command", "", "", "text", `{"text":"/noop"}`, "group", "oc-summary-skip", "ou-user")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	if writes := launcher.terminals[0].writes(); strings.Contains(writes, "请总结上一轮输出") {
		t.Fatalf("numeric and slash commands should not trigger auto summary, got %q", writes)
	}
}

func TestLarkReplyBridgeAutoSummaryDoesNotCreateOrDisableCards(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "running-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetAutoSummaryPrompt("请总结上一轮输出")
	sess, err := manager.CreateSession(context.Background(), "Summary")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpdateNotifyOnWaiting(context.Background(), sess.ID, true); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("expected runtime")
	}
	if enabled, err := rt.ToggleAutoSummary(); err != nil || !enabled {
		t.Fatalf("ToggleAutoSummary enabled=%v err=%v", enabled, err)
	}
	defaultLarkMessageRegistry.rememberChat("oc-summary-card", sess.ID)

	if err := bridge.HandleP2MessageReceive(context.Background(), p2MessageWithChat("m-summary-card", "", "", "text", `{"text":"echo hello"}`, "group", "oc-summary-card", "ou-user")); err != nil {
		t.Fatal(err)
	}
	notes := waitForNotifierNotes(t, notifier, 1)
	if len(notes) != 1 || !notes[0].Running || notes[0].Disabled {
		t.Fatalf("user input should create one running card, got %#v", notes)
	}

	waitForTerminalText(t, launcher.terminals[0], "请总结上一轮输出", 1500*time.Millisecond)
	time.Sleep(150 * time.Millisecond)
	notes = notifier.notes()
	if len(notes) != 1 {
		t.Fatalf("auto summary should not create or disable notification cards, got %#v", notes)
	}
	rt.mu.Lock()
	messageID := rt.lastNotifiedMessageID
	running := rt.notificationRunning
	lastInput := rt.lastInputText
	rt.mu.Unlock()
	if messageID != "running-card" || !running || lastInput != "echo hello" {
		t.Fatalf("auto summary should keep original notification state, message=%q running=%v input=%q", messageID, running, lastInput)
	}
}

func TestLarkReplyBridgeCardShortcutsDoNotTriggerAutoSummary(t *testing.T) {
	resetLarkRegistryForTest()
	previousDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = previousDelay }()

	launcher := &recordingLauncher{}
	notifier := &recordingNotifier{messageID: "new-card"}
	manager := NewManager(nil, launcher, WithNotifier(notifier))
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetAutoSummaryPrompt("请总结上一轮输出")
	sess, err := manager.CreateSession(context.Background(), "Summary")
	if err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime(sess.ID)
	if !ok {
		t.Fatal("expected runtime")
	}
	if enabled, err := rt.ToggleAutoSummary(); err != nil || !enabled {
		t.Fatalf("ToggleAutoSummary enabled=%v err=%v", enabled, err)
	}

	customEvent := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "custom_shortcut",
			"session_id":  sess.ID,
			"command":     "git status",
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}
	if resp, err := bridge.HandleCardActionTrigger(context.Background(), customEvent); err != nil || resp != nil {
		t.Fatalf("custom shortcut resp=%#v err=%v", resp, err)
	}

	shortcutEvent := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Action: &callback.CallBackAction{Value: map[string]interface{}{
			"iris_action": "shortcut",
			"session_id":  sess.ID,
			"key":         "enter",
		}},
		Context: &callback.Context{OpenMessageID: "bot-card"},
	}}
	if resp, err := bridge.HandleCardActionTrigger(context.Background(), shortcutEvent); err != nil || resp != nil {
		t.Fatalf("shortcut resp=%#v err=%v", resp, err)
	}

	time.Sleep(1200 * time.Millisecond)
	if writes := launcher.terminals[0].writes(); strings.Contains(writes, "请总结上一轮输出") {
		t.Fatalf("card shortcuts should not trigger auto summary, got %q", writes)
	}
}

func TestLarkReplyBridgeStartRunsConfiguredPresets(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"12": {Commands: []string{"mkdir -p {{session_name}}", "cd {{session_name}}", "codex"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-presets", "", "", "text", `{"text":"开始 测试 12"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "测试" {
		t.Fatalf("preset suffix should not be part of session name, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"mkdir -p '测试'\r",
		"cd '测试'\r",
		"codex\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartRunsStringPresetCode(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"setup":    {Commands: []string{"setup-project"}},
		"qa-agent": {Commands: []string{"qa-agent --run"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-string-code", "", "", "text", `{"text":"开始 测试 setup,qa-agent"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "测试" {
		t.Fatalf("string preset suffix should not be part of session name, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"setup-project\r",
		"qa-agent --run\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("string preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("string preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartWithoutCodesUsesDefaultAgentPreset(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"999999": {Commands: []string{"codex --dangerously-bypass-approvals-and-sandbox"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-no-code", "", "", "text", `{"text":"开始 测试"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"codex --dangerously-bypass-approvals-and-sandbox\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("default workspace writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("default workspace write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeSlashStartWithoutCodesUsesDefaultAgentPreset(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"999999": {Commands: []string{"codex --dangerously-bypass-approvals-and-sandbox"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-slash-start-no-code", "", "", "text", `{"text":"/start 测试"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"codex --dangerously-bypass-approvals-and-sandbox\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("slash start default workspace writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("slash start default workspace write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartCodeZeroOnlyEntersWorkspace(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"0": {Commands: []string{"codex --dangerously-bypass-approvals-and-sandbox"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-code-zero", "", "", "text", `{"text":"开始 测试 0"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("code zero writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("code zero write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartDefaultAgentPresetUsesReservedCode(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"999999": {Commands: []string{"codex --dangerously-bypass-approvals-and-sandbox"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-default-agent-code", "", "", "text", `{"text":"开始 测试 999999"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"codex --dangerously-bypass-approvals-and-sandbox\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("default agent writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("default agent write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartUsesConfiguredDefaultName(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetDefaultStartSessionName("默认会话")

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-default", "", "", "text", `{"text":"开始"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "默认会话" {
		t.Fatalf("start command should use configured default session name, got %#v", sessions)
	}
}

func TestLarkReplyBridgeStartWithoutDefaultKeepsFallbackBehavior(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-no-default", "", "", "text", `{"text":"开始"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "lark-session" {
		t.Fatalf("start without configured default should keep fallback behavior, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	if !lastSubmittedWrite(parts, "开始") {
		t.Fatalf("fallback session should receive original text, got %#v", parts)
	}
}

func TestLarkReplyBridgeImplicitGroupSessionUsesChatName(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.fetchChatMetadata = func(_ context.Context, chatID string) (LarkChatMetadata, error) {
		return LarkChatMetadata{ChatID: chatID, ChatName: "Iris ·iris开发", ChatType: "group"}, nil
	}

	sess, err := bridge.createImplicitLarkSessionForMessage(context.Background(), larkRouteContext{
		ChatID: "oc-dev", ChatType: "group", SenderOpenID: "ou-user",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sess.Name != "Iris ·iris开发" {
		t.Fatalf("implicit group session name = %q, want %q", sess.Name, "Iris ·iris开发")
	}
}

func TestLarkReplyBridgeStartRunsNamePresetOnExactMatch(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetNamePresets(map[string]SessionStartPreset{
		"会话 A": {Commands: []string{"cd sessions/a", "echo {{session_name_raw}}"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-name-preset", "", "", "text", `{"text":"开始 会话 A"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{"cd sessions/a\r", "echo 会话 A\r"}
	if len(parts) != len(want) {
		t.Fatalf("name preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("name preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartNamePresetRequiresExactMatch(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetNamePresets(map[string]SessionStartPreset{
		"会话 A": {Commands: []string{"cd sessions/a"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-name-preset-miss", "", "", "text", `{"text":"开始 会话 A 草稿"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("non-exact name preset should only run default workspace commands, got %#v want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("workspace write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartNamePresetTakesPriorityOverCodePresets(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetNamePresets(map[string]SessionStartPreset{
		"会话 A": {Commands: []string{"name-one", "name-two"}},
	})
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"1": {Commands: []string{"code-one"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-name-before-code", "", "", "text", `{"text":"开始 会话 A 1"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "会话 A" {
		t.Fatalf("preset suffix should not be part of session name, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{"name-one\r", "name-two\r"}
	if len(parts) != len(want) {
		t.Fatalf("preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeExactNamePresetCanEndWithStringCode(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetNamePresets(map[string]SessionStartPreset{
		"会话 dev": {Commands: []string{"name-preset"}},
	})
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"dev": {Commands: []string{"code-preset"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-name-ending-code", "", "", "text", `{"text":"开始 会话 dev"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "会话 dev" {
		t.Fatalf("exact name preset should not be split as code suffix, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{"name-preset\r"}
	if len(parts) != len(want) {
		t.Fatalf("exact name preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("exact name preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartRunsHyphenSeparatedPresetCodes(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"1":   {Commands: []string{"one"}},
		"23":  {Commands: []string{"twenty-three"}},
		"223": {Commands: []string{"two-two-three"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-hyphen-presets", "", "", "text", `{"text":"开始 测试 1-23-223"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "测试" {
		t.Fatalf("hyphen preset suffix should not be part of session name, got %#v", sessions)
	}
	parts := launcher.terminals[0].writeParts()
	want := []string{
		"mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r",
		"cd ${HOME}/'Iris_Workspace/default_dir'\r",
		"one\r",
		"twenty-three\r",
		"two-two-three\r",
	}
	if len(parts) != len(want) {
		t.Fatalf("preset writes = %#v, want %#v", parts, want)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("preset write %d = %q, want %q; all writes=%#v", i, parts[i], want[i], parts)
		}
	}
}

func TestLarkReplyBridgeStartPresetQuotesVariables(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	bridge.SetStartPresets(map[string]SessionStartPreset{
		"1": {Commands: []string{"mkdir -p {{session_name}}", "echo {{session_name_raw}}"}},
	})

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-quoted", "", "", "text", `{"text":"开始 项目 O'Brien 1"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) != 4 {
		t.Fatalf("preset writes = %#v", parts)
	}
	if parts[0] != "mkdir -p ${HOME}/'Iris_Workspace/default_dir'\r" {
		t.Fatalf("workspace mkdir write = %q", parts[0])
	}
	if parts[1] != "cd ${HOME}/'Iris_Workspace/default_dir'\r" {
		t.Fatalf("workspace cd write = %q", parts[1])
	}
	if parts[2] != "mkdir -p '项目 O'\\''Brien'\r" {
		t.Fatalf("quoted session name write = %q", parts[2])
	}
	if parts[3] != "echo 项目 O'Brien\r" {
		t.Fatalf("raw session name write = %q", parts[3])
	}
}

func TestLarkReplyBridgePipesRemainInSingleInput(t *testing.T) {
	oldDelay := structuredInputEnterDelay
	structuredInputEnterDelay = 0
	defer func() { structuredInputEnterDelay = oldDelay }()
	for _, input := range []string{
		"pwd | cd /tmp | pwd", `echo a \| b | pwd`, "echo a || echo b",
		"一｜二︱三￨四", "|", "| 项目 | 状态 |\n| --- | --- |\n| A | 完成 |",
	} {
		t.Run(input, func(t *testing.T) {
			launcher := &recordingLauncher{}
			manager := NewManager(nil, launcher, WithIsolatedMessageRegistry())
			bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
			sess, err := manager.CreateSession(context.Background(), "Pipe会话")
			if err != nil {
				t.Fatal(err)
			}
			defer manager.DeleteSession(context.Background(), sess.ID)
			if _, _, err := manager.BindLarkChat(context.Background(), sess.ID, "oc-pipe"); err != nil {
				t.Fatal(err)
			}
			before := len(launcher.terminals[0].writeParts())
			_, err = bridge.RouteIncomingWithContext(context.Background(), larkRouteContext{MessageID: "m-pipe", ChatID: "oc-pipe", ChatType: "group", SenderOpenID: "ou-user"}, larkIncomingMessage{Text: input})
			if err != nil {
				t.Fatal(err)
			}
			parts := launcher.terminals[0].writeParts()
			if len(parts) != before+2 || parts[before] != input || parts[before+1] != "\r" {
				t.Fatalf("input was changed or split: %#v", parts)
			}
			bridge.OnNotificationSent(sess.ID)
			if len(launcher.terminals[0].writeParts()) != len(parts) {
				t.Fatal("notification submitted an extra request")
			}
		})
	}
}

func TestLarkReplyBridgeStartNamePreservesFullWidthPipe(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-wide-pipe", "", "", "text", `{"text":"开始 测试 ｜ pwd"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "测试 ｜ pwd" {
		t.Fatalf("session name should preserve the entire input, got %#v", sessions)
	}
	before := len(launcher.terminals[0].writeParts())
	bridge.OnNotificationSent("sess-1")
	parts := launcher.terminals[0].writeParts()
	if len(parts) != before {
		t.Fatalf("pipe in session name queued an extra request: %#v", parts)
	}
}

func TestLarkReplyBridgeRoutesP1Start(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reactions []string
	bridge.addReaction = func(_ context.Context, messageID string, emoji string) error {
		reactions = append(reactions, messageID+":"+emoji)
		return nil
	}

	err := bridge.HandleP1MessageReceive(context.Background(), &larkim.P1MessageReceiveV1{
		Event: &larkim.P1MessageReceiveV1Data{
			OpenMessageID:    "p1-start",
			TextWithoutAtBot: "新会话 P1会话",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "P1会话" {
		t.Fatalf("unexpected sessions: %#v", sessions)
	}
	if !sessions[0].NotifyOnWaiting {
		t.Fatalf("P1 lark-created session should enable notifications by default: %#v", sessions[0])
	}
	if len(reactions) != 1 || reactions[0] != "p1-start:"+larkProcessingReactionEmoji {
		t.Fatalf("expected processing reaction on P1 message, got %#v", reactions)
	}
}

func TestLarkReplyBridgeFallbackSessionEnablesNotifications(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-fallback", "", "", "text", `{"text":"echo no explicit session"}`)); err != nil {
		t.Fatal(err)
	}
	sessions, err := manager.ListSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || !sessions[0].NotifyOnWaiting {
		t.Fatalf("fallback lark session should enable notifications by default: %#v", sessions)
	}
}

func TestLarkReplyBridgeCurrentRoundCommandRepliesWithoutWritingTerminal(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var replies []string
	bridge.replyText = func(_ context.Context, messageID string, text string) error {
		replies = append(replies, messageID+":"+text)
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-c", "", "", "text", `{"text":"开始 C会话"}`)); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime("sess-1")
	if !ok {
		t.Fatal("expected sess-1 runtime")
	}
	setTrustedLegacyRoundFixture(rt, "›", "今天天气怎么样\r", strings.Join([]string{
		"> 今天天气怎么样",
		"• 你想查哪个城市的天气？",
		"比如：上海、北京、纽约。",
	}, "\n"))

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-current", "m-start-c", "", "text", `{"text":"/c"}`)); err != nil {
		t.Fatal(err)
	}
	if got := launcher.terminals[0].writes(); strings.Contains(got, "/c") {
		t.Fatalf("/c should not be sent to terminal, writes: %q", got)
	}
	if len(replies) != 1 {
		t.Fatalf("expected one lark reply, got %#v", replies)
	}
	if strings.Contains(replies[0], "> 今天天气怎么样") || !strings.Contains(replies[0], "你想查哪个城市") {
		t.Fatalf("reply did not include current round content: %#v", replies)
	}
}

func TestLarkReplyBridgeCurrentRoundCommandKeepsRawFilteredAndToolContent(t *testing.T) {
	resetLarkRegistryForTest()
	if err := SetLarkNotifyDropLineRules([]LarkNotifyDropLineRule{
		{Kind: "line", Pattern: `^FILTER_ME$`, Action: "drop_line"},
		{Kind: "block_head", Pattern: `^• Ran\b.*`, Action: "drop_block"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := SetLarkNotifyDropLineRules(nil); err != nil {
			t.Fatal(err)
		}
	})
	SetLarkNotifyMaxLines(1)
	t.Cleanup(func() { SetLarkNotifyMaxLines(defaultMaxLarkTextLines) })

	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-raw", "", "", "text", `{"text":"开始 Raw会话"}`)); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime("sess-1")
	if !ok {
		t.Fatal("expected sess-1 runtime")
	}
	want := strings.Join([]string{
		"FILTER_ME",
		"• Ran go test ./...",
		"  tool output that configured block filtering would remove",
		"contact dev@example.com",
		"FINAL_RAW_LINE",
	}, "\n")
	setTrustedLegacyRoundFixture(rt, "$", "show raw\r", "$ show raw\n"+want)

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-current-raw", "m-start-raw", "", "text", `{"text":"/c"}`)); err != nil {
		t.Fatal(err)
	}
	if reply != want {
		t.Fatalf("/c must bypass configured filtering, tool-block removal, email sanitizing, and truncation:\n%q\nwant:\n%q", reply, want)
	}
}

func TestLarkReplyBridgeCurrentRoundCommandFallsBackToRawVisibleSnapshotWithoutAnchor(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-raw-full", "", "", "text", `{"text":"开始 RawFull会话"}`)); err != nil {
		t.Fatal(err)
	}
	rt, ok := manager.GetRuntime("sess-1")
	if !ok {
		t.Fatal("expected sess-1 runtime")
	}
	want := "OLD_HISTORY_IS_EXPLICITLY_REQUESTED\n› prompt without a trusted baseline\n• raw visible reply"
	rt.SetVisibleSnapshot("\n" + want + "\n")

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-current-raw-full", "m-start-raw-full", "", "text", `{"text":"/c"}`)); err != nil {
		t.Fatal(err)
	}
	if reply != want {
		t.Fatalf("unanchored /c must return the trimmed complete visible snapshot:\n%q\nwant:\n%q", reply, want)
	}
}

func TestLarkReplyBridgeStopCommandSendsCtrlC(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-stop", "", "", "text", `{"text":"开始 Stop会话"}`)); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-stop", "m-start-stop", "", "text", `{"text":"/stop"}`)); err != nil {
		t.Fatal(err)
	}
	parts := launcher.terminals[0].writeParts()
	if len(parts) == 0 || parts[len(parts)-1] != "\x03" {
		t.Fatalf("/stop should send Ctrl-C to terminal, got %#v", parts)
	}
	if strings.Contains(launcher.terminals[0].writes(), "/stop") {
		t.Fatalf("/stop should not be sent as text, writes: %q", launcher.terminals[0].writes())
	}
}

func TestLarkReplyBridgeStopCommandWithoutSessionDoesNotCreateTerminal(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-stop-missing", "", "", "text", `{"text":"/stop"}`)); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("/stop without a session should not create a terminal, got %d", len(launcher.terminals))
	}
	if reply != "未找到会话" {
		t.Fatalf("reply = %q, want 未找到会话", reply)
	}
}

func TestLarkReplyBridgeCurrentRoundCommandUsesRepliedNotificationSession(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-a", "", "", "text", `{"text":"开始 A会话"}`)); err != nil {
		t.Fatal(err)
	}
	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-start-b", "", "", "text", `{"text":"开始 B会话"}`)); err != nil {
		t.Fatal(err)
	}
	rtA, ok := manager.GetRuntime("sess-1")
	if !ok {
		t.Fatal("expected sess-1 runtime")
	}
	setTrustedLegacyRoundFixture(rtA, "eleven ~ >", "echo A\r", "eleven ~ > echo A\nA content\neleven ~ >")
	rtB, ok := manager.GetRuntime("sess-2")
	if !ok {
		t.Fatal("expected sess-2 runtime")
	}
	setTrustedLegacyRoundFixture(rtB, "eleven ~ >", "echo B\r", "eleven ~ > echo B\nB content\neleven ~ >")
	defaultLarkMessageRegistry.remember("sess-1", "bot-notify-a")
	defaultLarkMessageRegistry.rememberLatest("sess-2")

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-current-a", "bot-notify-a", "", "text", `{"text":"/c"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "A content") || strings.Contains(reply, "B content") {
		t.Fatalf("/c should use replied notification session, reply=%q", reply)
	}
}

func TestLarkReplyBridgeCurrentRoundCommandWithoutSessionDoesNotCreateTerminal(t *testing.T) {
	resetLarkRegistryForTest()
	launcher := &recordingLauncher{}
	manager := NewManager(nil, launcher)
	bridge := NewLarkReplyBridge("app", "secret", manager, t.TempDir())
	var reply string
	bridge.replyText = func(_ context.Context, _ string, text string) error {
		reply = text
		return nil
	}

	if err := bridge.HandleP2MessageReceive(context.Background(), p2Message("m-current-missing", "", "", "text", `{"text":"/c"}`)); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminals) != 0 {
		t.Fatalf("/c without a session should not create a terminal, got %d", len(launcher.terminals))
	}
	if reply != "未找到会话" {
		t.Fatalf("reply = %q, want 未找到会话", reply)
	}
}

func resetLarkRegistryForTest() {
	defaultLarkMessageRegistry.mu.Lock()
	defer defaultLarkMessageRegistry.mu.Unlock()
	defaultLarkMessageRegistry.messageToSession = make(map[string]string)
	defaultLarkMessageRegistry.latestSessionID = ""
	defaultLarkMessageRegistry.chatToSession = make(map[string]string)
	defaultLarkMessageRegistry.botInputs = make(map[string]bool)
}

func p2MessageWithChat(messageID, parentID, rootID, messageType, content, chatType, chatID, openID string) *larkim.P2MessageReceiveV1 {
	msg := p2MessageWithSender(messageID, parentID, rootID, messageType, content, "user")
	msg.Event.Message.ChatId = strPtr(chatID)
	msg.Event.Message.ChatType = strPtr(chatType)
	msg.Event.Sender.SenderId = &larkim.UserId{OpenId: strPtr(openID)}
	return msg
}

func waitForBrowserRequest(t *testing.T, mu *sync.Mutex, requests *[]string, sessionID string) {
	t.Helper()
	for i := 0; i < 50; i++ {
		mu.Lock()
		for _, got := range *requests {
			if got == sessionID {
				mu.Unlock()
				return
			}
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("expected browser request for %s, got %#v", sessionID, *requests)
}

func p2Message(messageID, parentID, rootID, messageType, content string) *larkim.P2MessageReceiveV1 {
	return p2MessageWithSender(messageID, parentID, rootID, messageType, content, "")
}

func p2MessageWithSender(messageID, parentID, rootID, messageType, content, senderType string) *larkim.P2MessageReceiveV1 {
	var sender *larkim.EventSender
	if senderType != "" {
		sender = &larkim.EventSender{SenderType: strPtr(senderType)}
	}
	return &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: sender,
			Message: &larkim.EventMessage{
				MessageId:   strPtr(messageID),
				ParentId:    strPtr(parentID),
				RootId:      strPtr(rootID),
				MessageType: strPtr(messageType),
				Content:     strPtr(content),
			},
		},
	}
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type recordingLauncher struct {
	mu        sync.Mutex
	terminals []*recordingTerminal
}

func (l *recordingLauncher) Launch(context.Context) (ProcessHandle, error) {
	term := &recordingTerminal{readCh: make(chan []byte)}
	l.mu.Lock()
	l.terminals = append(l.terminals, term)
	l.mu.Unlock()
	return recordingHandle{terminal: term}, nil
}

type recordingHandle struct {
	terminal *recordingTerminal
}

func (h recordingHandle) Terminal() Terminal { return h.terminal }
func (h recordingHandle) Process() Waiter    { return blockingWaiter{} }

type recordingTerminal struct {
	mu        sync.Mutex
	buf       strings.Builder
	parts     []string
	writeTime []time.Time
	onWrite   func(string)
	readCh    chan []byte
	closed    bool
}

func (t *recordingTerminal) Read(p []byte) (int, error) {
	b, ok := <-t.readCh
	if !ok {
		return 0, io.EOF
	}
	return copy(p, b), nil
}

func (t *recordingTerminal) Write(p []byte) (int, error) {
	data := string(p)
	t.mu.Lock()
	t.parts = append(t.parts, data)
	t.writeTime = append(t.writeTime, time.Now())
	n, err := t.buf.Write(p)
	onWrite := t.onWrite
	t.mu.Unlock()
	if onWrite != nil {
		onWrite(data)
	}
	return n, err
}

func (t *recordingTerminal) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		close(t.readCh)
		t.closed = true
	}
	return nil
}

func (t *recordingTerminal) Resize(cols, rows uint16) error { return nil }

func (t *recordingTerminal) writes() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

func (t *recordingTerminal) writeParts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := make([]string, len(t.parts))
	copy(cp, t.parts)
	return cp
}

func (t *recordingTerminal) writeTimes() []time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := make([]time.Time, len(t.writeTime))
	copy(cp, t.writeTime)
	return cp
}

func waitForTerminalText(t *testing.T, term *recordingTerminal, text string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(term.writes(), text) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("terminal did not contain %q before timeout, got %q", text, term.writes())
}

func lastSubmittedWrite(parts []string, text string) bool {
	return len(parts) >= 2 && parts[len(parts)-2] == text && isEnterWrite(parts[len(parts)-1])
}

func isEnterWrite(text string) bool {
	return text == "\r"
}

type blockingWaiter struct{}

func (blockingWaiter) Wait() error {
	select {}
}
