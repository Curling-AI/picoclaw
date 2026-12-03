package integrationtools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/session"
)

func TestMessageTool_Execute_Success(t *testing.T) {
	tool := NewMessageTool()

	var sentChannel, sentChatID, sentContent string
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		sentChannel = channel
		sentChatID = chatID
		sentContent = content
		if len(mediaParts) != 0 {
			t.Fatalf("expected no media parts, got %d", len(mediaParts))
		}
		if ToolAgentID(ctx) != "" || ToolSessionKey(ctx) != "" || ToolSessionScope(ctx) != nil {
			t.Fatalf("expected empty turn metadata in basic context, got agent=%q session=%q scope=%+v",
				ToolAgentID(ctx), ToolSessionKey(ctx), ToolSessionScope(ctx))
		}
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	args := map[string]any{
		"content": "Hello, world!",
	}

	result := tool.Execute(ctx, args)

	// Verify message was sent with correct parameters
	if sentChannel != "test-channel" {
		t.Errorf("Expected channel 'test-channel', got '%s'", sentChannel)
	}
	if sentChatID != "test-chat-id" {
		t.Errorf("Expected chatID 'test-chat-id', got '%s'", sentChatID)
	}
	if sentContent != "Hello, world!" {
		t.Errorf("Expected content 'Hello, world!', got '%s'", sentContent)
	}

	// Verify ToolResult meets US-011 criteria:
	// - Send success returns SilentResult (Silent=true)
	if !result.Silent {
		t.Error("Expected Silent=true for successful send")
	}

	// - ForLLM contains send status description
	if result.ForLLM != "Message sent to test-channel:test-chat-id" {
		t.Errorf("Expected ForLLM 'Message sent to test-channel:test-chat-id', got '%s'", result.ForLLM)
	}

	// - ForUser is empty (user already received message directly)
	if result.ForUser != "" {
		t.Errorf("Expected ForUser to be empty, got '%s'", result.ForUser)
	}

	// - IsError should be false
	if result.IsError {
		t.Error("Expected IsError=false for successful send")
	}
}

func TestMessageTool_Execute_WithCustomChannel(t *testing.T) {
	tool := NewMessageTool()

	var sentChannel, sentChatID string
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		sentChannel = channel
		sentChatID = chatID
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "default-channel", "default-chat-id")
	args := map[string]any{
		"content": "Test message",
		"channel": "custom-channel",
		"chat_id": "custom-chat-id",
	}

	result := tool.Execute(ctx, args)

	// Verify custom channel/chatID were used instead of defaults
	if sentChannel != "custom-channel" {
		t.Errorf("Expected channel 'custom-channel', got '%s'", sentChannel)
	}
	if sentChatID != "custom-chat-id" {
		t.Errorf("Expected chatID 'custom-chat-id', got '%s'", sentChatID)
	}

	if !result.Silent {
		t.Error("Expected Silent=true")
	}
	if result.ForLLM != "Message sent to custom-channel:custom-chat-id" {
		t.Errorf("Expected ForLLM 'Message sent to custom-channel:custom-chat-id', got '%s'", result.ForLLM)
	}
}

func TestMessageTool_Execute_SendFailure(t *testing.T) {
	tool := NewMessageTool()

	sendErr := errors.New("network error")
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		return nil, sendErr
	})

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	args := map[string]any{
		"content": "Test message",
	}

	result := tool.Execute(ctx, args)

	// Verify ToolResult for send failure:
	// - Send failure returns ErrorResult (IsError=true)
	if !result.IsError {
		t.Error("Expected IsError=true for failed send")
	}

	// - ForLLM contains error description
	expectedErrMsg := "sending message: network error"
	if result.ForLLM != expectedErrMsg {
		t.Errorf("Expected ForLLM '%s', got '%s'", expectedErrMsg, result.ForLLM)
	}

	// - Err field should contain original error
	if result.Err == nil {
		t.Error("Expected Err to be set")
	}
	if result.Err != sendErr {
		t.Errorf("Expected Err to be sendErr, got %v", result.Err)
	}
}

func TestMessageTool_Execute_MissingContent(t *testing.T) {
	tool := NewMessageTool()

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	args := map[string]any{} // content missing

	result := tool.Execute(ctx, args)

	// Verify error result for missing content/media
	if !result.IsError {
		t.Error("Expected IsError=true for missing content/media")
	}
	if result.ForLLM != "content or media is required" {
		t.Errorf("Expected ForLLM 'content or media is required', got '%s'", result.ForLLM)
	}
}

func TestMessageTool_Execute_NoTargetChannel(t *testing.T) {
	tool := NewMessageTool()
	// No WithToolContext — channel/chatID are empty

	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		return nil, nil
	})

	ctx := context.Background()
	args := map[string]any{
		"content": "Test message",
	}

	result := tool.Execute(ctx, args)

	// Verify error when no target channel specified
	if !result.IsError {
		t.Error("Expected IsError=true when no target channel")
	}
	if result.ForLLM != "No target channel/chat specified" {
		t.Errorf("Expected ForLLM 'No target channel/chat specified', got '%s'", result.ForLLM)
	}
}

func TestMessageTool_Execute_NotConfigured(t *testing.T) {
	tool := NewMessageTool()
	// No SetSendCallback called

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	args := map[string]any{
		"content": "Test message",
	}

	result := tool.Execute(ctx, args)

	// Verify error when send callback not configured
	if !result.IsError {
		t.Error("Expected IsError=true when send callback not configured")
	}
	if result.ForLLM != "Message sending not configured" {
		t.Errorf("Expected ForLLM 'Message sending not configured', got '%s'", result.ForLLM)
	}
}

func TestMessageTool_Name(t *testing.T) {
	tool := NewMessageTool()
	if tool.Name() != "message" {
		t.Errorf("Expected name 'message', got '%s'", tool.Name())
	}
}

func TestMessageTool_Description(t *testing.T) {
	tool := NewMessageTool()
	desc := tool.Description()
	if desc == "" {
		t.Error("Description should not be empty")
	}
}

func TestMessageTool_Parameters(t *testing.T) {
	tool := NewMessageTool()
	params := tool.Parameters()

	// Verify parameters structure
	typ, ok := params["type"].(string)
	if !ok || typ != "object" {
		t.Error("Expected type 'object'")
	}

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("Expected properties to be a map")
	}

	// Check required properties
	required, ok := params["required"].([]string)
	if !ok || len(required) != 1 || required[0] != "content" {
		t.Fatal("Expected content-only required schema when local media is disabled")
	}

	// Check content property
	contentProp, ok := props["content"].(map[string]any)
	if !ok {
		t.Error("Expected 'content' property")
	}
	if contentProp["type"] != "string" {
		t.Error("Expected content type to be 'string'")
	}

	if _, hasMedia := props["media"]; hasMedia {
		t.Fatal("did not expect 'media' property when local media is disabled")
	}

	// Check channel property (optional)
	channelProp, ok := props["channel"].(map[string]any)
	if !ok {
		t.Error("Expected 'channel' property")
	}
	if channelProp["type"] != "string" {
		t.Error("Expected channel type to be 'string'")
	}

	// Check chat_id property (optional)
	chatIDProp, ok := props["chat_id"].(map[string]any)
	if !ok {
		t.Error("Expected 'chat_id' property")
	}
	if chatIDProp["type"] != "string" {
		t.Error("Expected chat_id type to be 'string'")
	}

	// Check reply_to_message_id property (optional)
	replyToProp, ok := props["reply_to_message_id"].(map[string]any)
	if !ok {
		t.Error("Expected 'reply_to_message_id' property")
	}
	if replyToProp["type"] != "string" {
		t.Error("Expected reply_to_message_id type to be 'string'")
	}
}

func TestMessageTool_Parameters_WithLocalMediaEnabled(t *testing.T) {
	tool := NewMessageTool()
	tool.ConfigureLocalMedia(t.TempDir(), true, 1024*1024, nil)
	params := tool.Parameters()

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatal("Expected properties to be a map")
	}
	mediaProp, ok := props["media"].(map[string]any)
	if !ok {
		t.Fatal("Expected 'media' property")
	}
	if mediaProp["type"] != "array" {
		t.Error("Expected media type to be 'array'")
	}
	anyOf, ok := params["anyOf"].([]map[string]any)
	if !ok || len(anyOf) != 2 {
		t.Fatal("Expected anyOf content/media requirement")
	}
	if _, ok := params["required"]; ok {
		t.Fatal("did not expect top-level required content when media is enabled")
	}
}

func TestMessageTool_Execute_WithMediaDisabled(t *testing.T) {
	tool := NewMessageTool()
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		t.Fatal("send callback should not run when message media is disabled")
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "telegram", "-1001")
	result := tool.Execute(ctx, map[string]any{
		"media": []any{
			map[string]any{"path": "photo.jpg"},
		},
	})
	if !result.IsError {
		t.Fatal("expected error when message media is disabled")
	}
	if result.ForLLM != "message media attachments are disabled; enable tools.message.media_enabled to send local media through message" {
		t.Fatalf("unexpected error: %q", result.ForLLM)
	}
}

func TestMessageTool_Execute_WithReplyToMessageID(t *testing.T) {
	tool := NewMessageTool()

	var sentReplyTo string
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		sentReplyTo = replyToMessageID
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	args := map[string]any{
		"content":             "Reply test",
		"reply_to_message_id": "msg-123",
	}

	result := tool.Execute(ctx, args)
	if result.IsError {
		t.Fatalf("expected success, got error: %s", result.ForLLM)
	}
	if sentReplyTo != "msg-123" {
		t.Fatalf("expected reply_to_message_id msg-123, got %q", sentReplyTo)
	}
}

func TestMessageTool_Execute_PropagatesTurnSessionMetadata(t *testing.T) {
	tool := NewMessageTool()

	var gotAgentID, gotSessionKey string
	var gotScope *session.SessionScope
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		gotAgentID = ToolAgentID(ctx)
		gotSessionKey = ToolSessionKey(ctx)
		gotScope = ToolSessionScope(ctx)
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "test-channel", "test-chat-id")
	ctx = WithToolSessionContext(ctx, "main", "sk_v1_tool", &session.SessionScope{
		Version:    session.ScopeVersionV1,
		AgentID:    "main",
		Channel:    "telegram",
		Dimensions: []string{"chat"},
		Values: map[string]string{
			"chat": "direct:test-chat-id",
		},
	})

	result := tool.Execute(ctx, map[string]any{"content": "Hello, world!"})
	if result.IsError {
		t.Fatalf("expected success, got error: %s", result.ForLLM)
	}
	if gotAgentID != "main" {
		t.Fatalf("ToolAgentID() = %q, want main", gotAgentID)
	}
	if gotSessionKey != "sk_v1_tool" {
		t.Fatalf("ToolSessionKey() = %q, want sk_v1_tool", gotSessionKey)
	}
	if gotScope == nil || gotScope.Values["chat"] != "direct:test-chat-id" {
		t.Fatalf("ToolSessionScope() = %+v, want chat scope", gotScope)
	}
}

func TestMessageTool_Execute_WithMedia(t *testing.T) {
	tool := NewMessageTool()
	store := media.NewFileMediaStore()
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(imgPath, []byte("fake image bytes"), 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}
	tool.ConfigureLocalMedia(dir, true, 1024*1024, []*regexp.Regexp{})
	tool.SetMediaStore(store)

	var gotContent string
	var gotParts []bus.MediaPart
	tool.SetSendCallback(func(
		ctx context.Context,
		channel, chatID, content, replyToMessageID string,
		mediaParts []bus.MediaPart,
	) ([]string, error) {
		gotContent = content
		gotParts = append([]bus.MediaPart(nil), mediaParts...)
		return nil, nil
	})

	ctx := WithToolContext(context.Background(), "telegram", "-1001")
	result := tool.Execute(ctx, map[string]any{
		"content": "Caption text",
		"media": []any{
			map[string]any{
				"path": imgPath,
			},
		},
	})
	if result.IsError {
		t.Fatalf("expected success, got error: %s", result.ForLLM)
	}
	if gotContent != "Caption text" {
		t.Fatalf("content = %q, want Caption text", gotContent)
	}
	if len(gotParts) != 1 {
		t.Fatalf("expected 1 media part, got %d", len(gotParts))
	}
	if gotParts[0].Caption != "Caption text" {
		t.Fatalf("first part caption = %q, want Caption text", gotParts[0].Caption)
	}
	if gotParts[0].Ref == "" {
		t.Fatal("expected media ref to be populated")
	}
	if gotParts[0].Type == "" {
		t.Fatal("expected media type to be inferred")
	}
}

// The channel parameter names the channels the assistant has: the fixed
// "telegram, whatsapp, etc." made models send to channels that did not exist.
// (seucaranguejo fork)
func TestMessageTool_ChannelParameterNamesTheConnectedChannels(t *testing.T) {
	tool := NewMessageTool()
	connected := []string{"whatsapp_central", "grpc"}
	tool.SetChannelLister(func() []string { return connected })

	channelDescription := func() string {
		props := tool.Parameters()["properties"].(map[string]any)
		return props["channel"].(map[string]any)["description"].(string)
	}
	if got := channelDescription(); !strings.Contains(got, "one of: grpc, whatsapp_central.") ||
		!strings.Contains(got, notListedIsNotConnected) {
		t.Fatalf("channel description = %q, want the connected channels only, and no connector in their place", got)
	}
	connected = nil
	if got := channelDescription(); !strings.Contains(got, "no channel to send to") ||
		!strings.Contains(got, notListedIsNotConnected) {
		t.Fatalf("channel description = %q, want it to say there is none", got)
	}
}

// A model whose message failed posted through the owner's connector instead.
// Only a channel that is not connected gets the advice. (seucaranguejo fork)
func TestMessageTool_Execute_NotConnectedSaysNotToUseAConnector(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantAdvice bool
	}{
		{"channel not connected", fmt.Errorf("%w: %q, nothing was sent", channels.ErrNotConnected, "slack"), true},
		{"provider refused", fmt.Errorf("slack refused the message: %w", channels.ErrSendFailed), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewMessageTool()
			tool.SetSendCallback(
				func(context.Context, string, string, string, string, []bus.MediaPart) ([]string, error) {
					return nil, tc.err
				},
			)

			result := tool.Execute(
				WithToolContext(context.Background(), "slack", "C0TEST"),
				map[string]any{"content": "oi"},
			)

			if !result.IsError || !strings.HasPrefix(result.ForLLM, "sending message: "+tc.err.Error()) {
				t.Fatalf("result = %+v", result)
			}
			if got := strings.Contains(
				result.ForLLM,
				"Do not send it through a connector instead",
			); got != tc.wantAdvice {
				t.Fatalf("advice in %q = %v, want %v", result.ForLLM, got, tc.wantAdvice)
			}
		})
	}
}

// What the platform gave the message reaches the agent, so a delivery can be
// pointed at. (seucaranguejo fork)
func TestMessageTool_Execute_ReportsThePlatformMessageID(t *testing.T) {
	tool := NewMessageTool()
	tool.SetSendCallback(func(context.Context, string, string, string, string, []bus.MediaPart) ([]string, error) {
		return []string{"1764700000.000100"}, nil
	})

	result := tool.Execute(WithToolContext(context.Background(), "slack", "C0TEST"), map[string]any{"content": "oi"})

	if result.IsError || result.ForLLM != "Message sent to slack:C0TEST (message id 1764700000.000100)" {
		t.Fatalf("result = %+v", result)
	}
}

// A message whose attachment could not be checked or prepared is undelivered,
// like a send the channel refused. (seucaranguejo fork)
func TestMessageTool_TakeUndelivered_AttachmentNotSent(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]any{
		"file not found":     []any{map[string]any{"path": filepath.Join(dir, "missing.pdf")}},
		"attachment no path": []any{map[string]any{}},
		"media not a list":   "report.pdf",
	}
	for name, media := range cases {
		t.Run(name, func(t *testing.T) {
			tool := newMediaMessageTool(t, dir, nil)
			ctx := WithToolSessionContext(context.Background(), "main", "agent:cron-job-run", nil)

			result := tool.Execute(ctx, map[string]any{
				"content": "resumo", "channel": "slack", "chat_id": "C0TEST", "media": media,
			})

			if !result.IsError {
				t.Fatalf("result = %+v, want an error", result)
			}
			if err := tool.TakeUndelivered(
				"agent:cron-job-run",
			); err == nil ||
				!strings.Contains(err.Error(), "slack:C0TEST") {
				t.Fatalf("TakeUndelivered() = %v, want the slack message", err)
			}
		})
	}
}

// Another message to the same chat, such as a notice that the report did not
// go or its text without the file, does not cover the report; the report sent
// again with its path corrected does. (seucaranguejo fork)
func TestMessageTool_TakeUndelivered_OnlyTheSameMessageCoversIt(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.pdf")
	if err := os.WriteFile(report, []byte("%PDF"), 0o644); err != nil {
		t.Fatal(err)
	}
	var delivered []string
	tool := newMediaMessageTool(t, dir, &delivered)
	ctx := WithToolSessionContext(context.Background(), "main", "agent:cron-job-run", nil)
	send := func(content, path string) {
		args := map[string]any{"content": content, "channel": "slack", "chat_id": "C0TEST"}
		if path != "" {
			args["media"] = []any{map[string]any{"path": path}}
		}
		tool.Execute(ctx, args)
	}

	send("relatório", filepath.Join(dir, "reports", "report.pdf"))
	send("não consegui anexar o relatório", "")
	send("relatório", "")
	if err := tool.TakeUndelivered("agent:cron-job-run"); err == nil || !strings.Contains(err.Error(), "slack:C0TEST") {
		t.Fatalf("TakeUndelivered() after a notice and the text alone = %v, want the report undelivered", err)
	}

	send("relatório", filepath.Join(dir, "reports", "report.pdf"))
	send("relatório", report)
	if err := tool.TakeUndelivered("agent:cron-job-run"); err != nil {
		t.Fatalf("TakeUndelivered() after the report went out = %v, want nil", err)
	}
	if len(delivered) != 3 {
		t.Fatalf("delivered = %v, want the notice, the text alone and the report", delivered)
	}
}

// newMediaMessageTool is a message tool that can attach files from dir and
// whose sends all go out, appended to delivered when it is not nil.
func newMediaMessageTool(t *testing.T, dir string, delivered *[]string) *MessageTool {
	t.Helper()
	tool := NewMessageTool()
	tool.ConfigureLocalMedia(dir, true, 1024*1024, []*regexp.Regexp{})
	tool.SetMediaStore(media.NewFileMediaStore())
	tool.SetSendCallback(func(_ context.Context, _, _, content, _ string, _ []bus.MediaPart) ([]string, error) {
		if delivered != nil {
			*delivered = append(*delivered, content)
		}
		return nil, nil
	})
	return tool
}

// A send that failed stays undelivered until the same message goes out; a
// send to another chat does not cover it. (seucaranguejo fork)
func TestMessageTool_TakeUndelivered(t *testing.T) {
	tool := NewMessageTool()
	refuse := map[string]error{"slack": errors.New("channel not connected to this assistant: \"slack\"")}
	tool.SetSendCallback(func(_ context.Context, channel, _, _, _ string, _ []bus.MediaPart) ([]string, error) {
		return nil, refuse[channel]
	})
	ctx := WithToolSessionContext(context.Background(), "main", "agent:cron-job-run", nil)
	send := func(channel, chatID string) {
		tool.Execute(ctx, map[string]any{"content": "resumo", "channel": channel, "chat_id": chatID})
	}

	send("slack", "C0TEST")
	send("grpc", "chat-1")
	err := tool.TakeUndelivered("agent:cron-job-run")
	if err == nil || !strings.Contains(err.Error(), "slack:C0TEST") || strings.Contains(err.Error(), "grpc") {
		t.Fatalf("TakeUndelivered() = %v, want the slack send only", err)
	}
	if err := tool.TakeUndelivered("agent:cron-job-run"); err != nil {
		t.Fatalf("second TakeUndelivered() = %v, want the failures forgotten", err)
	}

	send("slack", "C0TEST")
	delete(refuse, "slack")
	send("slack", "C0TEST")
	if err := tool.TakeUndelivered("agent:cron-job-run"); err != nil {
		t.Fatalf("TakeUndelivered() after a delivery to the same chat = %v, want nil", err)
	}
}
