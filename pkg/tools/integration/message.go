package integrationtools

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/h2non/filetype"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/channels"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/media"
	fstools "github.com/sipeed/picoclaw/pkg/tools/fs"
)

// SendCallbackWithContext delivers the message and returns the IDs the
// platform gave it.
type SendCallbackWithContext func(
	ctx context.Context,
	channel, chatID, content, replyToMessageID string,
	mediaParts []bus.MediaPart,
) ([]string, error)

type messageMediaArg struct {
	Path     string
	Type     string
	Filename string
}

// sentTarget records the channel+chatID that the message tool sent to.
type sentTarget struct {
	Channel string
	ChatID  string
}

// sentMessage is what a send tried to deliver. A later delivery covers a
// failure only when it is the same message: same chat, same text and as many
// attachments, since a corrected path still names the same file. A different
// message to that chat, like a notice that the first one failed, does not.
// (seucaranguejo fork)
type sentMessage struct {
	sentTarget
	Content     string
	Attachments int
}

// failedSend is a message that failed and that no later send delivered.
// (seucaranguejo fork)
type failedSend struct {
	sentMessage
	Err string
}

type MessageTool struct {
	sendCallback      SendCallbackWithContext
	workspace         string
	restrict          bool
	maxFileSize       int
	mediaStore        media.MediaStore
	allowPaths        []*regexp.Regexp
	localMediaEnabled bool
	mu                sync.Mutex
	sentTargets       map[string][]sentTarget
	failedSends       map[string][]failedSend
	listChannels      func() []string
}

func NewMessageTool() *MessageTool {
	return &MessageTool{
		sentTargets: make(map[string][]sentTarget),
		failedSends: make(map[string][]failedSend),
	}
}

// SetChannelLister gives the tool the channels it can send to, read each time
// the schema is built. (seucaranguejo fork)
func (t *MessageTool) SetChannelLister(list func() []string) {
	t.listChannels = list
}

// channelDescription names the channels this assistant has: the fixed
// examples made models send to channels that were not connected.
// (seucaranguejo fork)
func (t *MessageTool) channelDescription() string {
	if t.listChannels == nil {
		return "Optional: target channel (telegram, whatsapp, etc.)"
	}
	names := t.listChannels()
	sort.Strings(names)
	if len(names) == 0 {
		return "Optional: target channel. This assistant has no channel to send to; omit to answer in the current conversation." +
			notListedIsNotConnected
	}
	return "Optional: target channel, one of: " + strings.Join(names, ", ") +
		". No other channel exists; omit to answer in the current conversation." + notListedIsNotConnected
}

// A connector posts as the owner, so it is no stand-in for a channel this
// assistant lacks. (seucaranguejo fork)
const (
	notListedIsNotConnected = " A Slack, Telegram or WhatsApp chat not listed here is not connected: a connector would" +
		" post as the owner, which needs their explicit ask."
	notConnectedAdvice = ". Do not send it through a connector instead: a connector posts under the owner's name." +
		" Tell the owner it was not sent; they can connect the channel or ask you to post as themselves."
)

func (t *MessageTool) Name() string {
	return "message"
}

func (t *MessageTool) Description() string {
	if !t.localMediaEnabled {
		return "Send a text message to the user on a chat channel."
	}
	return "Send a message to the user on a chat channel. Supports text-only, media-only, or text with media attachments."
}

func (t *MessageTool) Parameters() map[string]any {
	properties := map[string]any{
		"content": map[string]any{
			"type":        "string",
			"description": "Optional message text. When media is present, this text is used as the caption/body for the media message.",
		},
		"channel": map[string]any{
			"type":        "string",
			"description": t.channelDescription(),
		},
		"chat_id": map[string]any{
			"type":        "string",
			"description": "Optional: target chat/user ID",
		},
		"reply_to_message_id": map[string]any{
			"type":        "string",
			"description": "Optional: reply target message ID for channels that support threaded replies",
		},
	}
	params := map[string]any{
		"type":       "object",
		"properties": properties,
		"required":   []string{"content"},
	}
	if t.localMediaEnabled {
		properties["media"] = map[string]any{
			"type":        "array",
			"description": "Optional local media attachments to send with the message. Requires tools.message.media_enabled.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path to the local file. Relative paths are resolved from workspace.",
					},
					"type": map[string]any{
						"type":        "string",
						"description": "Optional media type hint: image, audio, video, or file.",
					},
					"filename": map[string]any{
						"type":        "string",
						"description": "Optional display filename. Defaults to the basename of path.",
					},
				},
				"required": []string{"path"},
			},
		}
		delete(params, "required")
		params["anyOf"] = []map[string]any{
			{"required": []string{"content"}},
			{"required": []string{"media"}},
		}
	}
	return params
}

func (t *MessageTool) ConfigureLocalMedia(
	workspace string,
	restrict bool,
	maxFileSize int,
	allowPaths []*regexp.Regexp,
) {
	t.workspace = workspace
	t.restrict = restrict
	if maxFileSize <= 0 {
		maxFileSize = config.DefaultMaxMediaSize
	}
	t.maxFileSize = maxFileSize
	t.allowPaths = allowPaths
	t.localMediaEnabled = true
}

func (t *MessageTool) SetMediaStore(store media.MediaStore) {
	t.mediaStore = store
}

// ResetSentInRound resets the per-round send tracker for the given session key.
// Called by the agent loop at the start of each inbound message processing round.
func (t *MessageTool) ResetSentInRound(sessionKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	// Delete the key entirely to prevent unbounded map growth over time
	// with many unique sessions. Truncating the slice keeps the key alive.
	delete(t.sentTargets, sessionKey)
	delete(t.failedSends, sessionKey)
}

// TakeUndelivered returns an error naming each message of the session that
// failed and that no later send delivered, and forgets them.
// Nil when every send went out. (seucaranguejo fork)
func (t *MessageTool) TakeUndelivered(sessionKey string) error {
	t.mu.Lock()
	failed := t.failedSends[sessionKey]
	delete(t.failedSends, sessionKey)
	t.mu.Unlock()
	if len(failed) == 0 {
		return nil
	}
	parts := make([]string, len(failed))
	for i, f := range failed {
		parts[i] = fmt.Sprintf("%s:%s (%s)", f.Channel, f.ChatID, f.Err)
	}
	return fmt.Errorf("message not delivered to %s", strings.Join(parts, "; "))
}

// recordSend keeps the session's failed messages: a failure replaces an
// earlier one of the same message, a delivery of it clears it. (seucaranguejo fork)
func (t *MessageTool) recordSend(sessionKey string, sent sentMessage, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := slices.DeleteFunc(t.failedSends[sessionKey], func(f failedSend) bool { return f.sentMessage == sent })
	if err != nil {
		kept = append(kept, failedSend{sentMessage: sent, Err: err.Error()})
	} else {
		t.sentTargets[sessionKey] = append(t.sentTargets[sessionKey], sent.sentTarget)
	}
	if len(kept) == 0 {
		delete(t.failedSends, sessionKey)
		return
	}
	t.failedSends[sessionKey] = kept
}

// HasSentInRound returns true if the message tool sent a message during the current round.
func (t *MessageTool) HasSentInRound(sessionKey string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sentTargets[sessionKey]) > 0
}

// HasSentTo returns true if the message tool sent to the specific channel+chatID
// during the current round. Used by PublishResponseIfNeeded to avoid suppressing
// the final response when the message tool only sent to a different conversation.
func (t *MessageTool) HasSentTo(sessionKey, channel, chatID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, st := range t.sentTargets[sessionKey] {
		if st.Channel == channel && st.ChatID == chatID {
			return true
		}
	}
	return false
}

func (t *MessageTool) SetSendCallback(callback SendCallbackWithContext) {
	t.sendCallback = callback
}

func (t *MessageTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	content, _ := args["content"].(string)
	content = strings.TrimSpace(content)
	attachments := attachmentCount(args["media"])
	if content == "" && attachments == 0 {
		return &ToolResult{ForLLM: "content or media is required", IsError: true}
	}

	channel, _ := args["channel"].(string)
	chatID, _ := args["chat_id"].(string)
	if channel == "" {
		channel = ToolChannel(ctx)
	}
	if chatID == "" {
		chatID = ToolChatID(ctx)
	}
	if channel == "" || chatID == "" {
		return &ToolResult{ForLLM: "No target channel/chat specified", IsError: true}
	}

	// Every failure from here on is a message to this chat that did not go out.
	sent := sentMessage{
		sentTarget:  sentTarget{Channel: channel, ChatID: chatID},
		Content:     content,
		Attachments: attachments,
	}
	result := t.deliver(ctx, args, sent)
	t.recordSend(ToolSessionKey(ctx), sent, deliveryError(result))
	return result
}

// deliver checks the attachments and sends the message to sent's chat.
func (t *MessageTool) deliver(ctx context.Context, args map[string]any, sent sentMessage) *ToolResult {
	mediaArgs, err := parseMessageMediaArgs(args["media"])
	if err != nil {
		return &ToolResult{ForLLM: err.Error(), IsError: true}
	}
	if len(mediaArgs) > 0 && !t.localMediaEnabled {
		return &ToolResult{
			ForLLM:  "message media attachments are disabled; enable tools.message.media_enabled to send local media through message",
			IsError: true,
		}
	}
	if t.sendCallback == nil {
		return &ToolResult{ForLLM: "Message sending not configured", IsError: true}
	}

	channel, chatID := sent.Channel, sent.ChatID
	parts, err := t.buildMediaParts(channel, chatID, sent.Content, mediaArgs)
	if err != nil {
		return &ToolResult{ForLLM: err.Error(), IsError: true, Err: err}
	}

	replyToMessageID, _ := args["reply_to_message_id"].(string)
	ids, err := t.sendCallback(ctx, channel, chatID, sent.Content, replyToMessageID, parts)
	if err != nil {
		forLLM := fmt.Sprintf("sending message: %v", err)
		if errors.Is(err, channels.ErrNotConnected) {
			forLLM += notConnectedAdvice
		}
		return &ToolResult{ForLLM: forLLM, IsError: true, Err: err}
	}

	status := fmt.Sprintf("Message sent to %s:%s", channel, chatID)
	if len(parts) > 0 {
		status = fmt.Sprintf("Message with %d media attachment(s) sent to %s:%s", len(parts), channel, chatID)
	}
	if len(ids) > 0 {
		status += fmt.Sprintf(" (message id %s)", strings.Join(ids, ", "))
	}

	return &ToolResult{
		ForLLM: status,
		Silent: true,
	}
}

// deliveryError is why result did not deliver its message, nil when it did.
func deliveryError(result *ToolResult) error {
	if !result.IsError {
		return nil
	}
	if result.Err != nil {
		return result.Err
	}
	return errors.New(result.ForLLM)
}

// attachmentCount counts the attachments a call asked for, valid or not, so a
// malformed one still marks the message as carrying media.
func attachmentCount(raw any) int {
	switch items := raw.(type) {
	case nil:
		return 0
	case []any:
		return len(items)
	default:
		return 1
	}
}

func parseMessageMediaArgs(raw any) ([]messageMediaArg, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("media must be an array")
	}
	result := make([]messageMediaArg, 0, len(items))
	for i, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("media[%d] must be an object", i)
		}
		path, _ := obj["path"].(string)
		path = strings.TrimSpace(path)
		if path == "" {
			return nil, fmt.Errorf("media[%d].path is required", i)
		}
		typ, _ := obj["type"].(string)
		filename, _ := obj["filename"].(string)
		result = append(result, messageMediaArg{
			Path:     path,
			Type:     strings.TrimSpace(typ),
			Filename: strings.TrimSpace(filename),
		})
	}
	return result, nil
}

func (t *MessageTool) buildMediaParts(
	channel, chatID, content string,
	mediaArgs []messageMediaArg,
) ([]bus.MediaPart, error) {
	if len(mediaArgs) == 0 {
		return nil, nil
	}
	if !t.localMediaEnabled {
		return nil, fmt.Errorf("message media attachments are disabled")
	}
	if t.mediaStore == nil {
		return nil, fmt.Errorf("media store not configured")
	}
	if strings.TrimSpace(t.workspace) == "" {
		return nil, fmt.Errorf("message media delivery is not configured")
	}

	scope := fmt.Sprintf("tool:message:%s:%s", channel, chatID)
	parts := make([]bus.MediaPart, 0, len(mediaArgs))
	for i, item := range mediaArgs {
		resolved, err := fstools.ValidatePathWithAllowPaths(item.Path, t.workspace, t.restrict, t.allowPaths)
		if err != nil {
			return nil, fmt.Errorf("invalid media[%d].path: %w", i, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("media[%d] file not found: %w", i, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("media[%d] path is a directory, expected a file", i)
		}
		if t.maxFileSize > 0 && info.Size() > int64(t.maxFileSize) {
			return nil, fmt.Errorf("media[%d] file too large: %d bytes (max %d bytes)", i, info.Size(), t.maxFileSize)
		}

		filename := item.Filename
		if filename == "" {
			filename = filepath.Base(resolved)
		}
		contentType := detectMessageMediaType(resolved)
		partType := normalizeMessageMediaType(item.Type, filename, contentType)
		ref, err := t.mediaStore.Store(resolved, media.MediaMeta{
			Filename:      filename,
			ContentType:   contentType,
			Source:        "tool:message",
			CleanupPolicy: media.CleanupPolicyForgetOnly,
		}, scope)
		if err != nil {
			return nil, fmt.Errorf("failed to register media[%d]: %w", i, err)
		}

		part := bus.MediaPart{
			Type:        partType,
			Ref:         ref,
			Filename:    filename,
			ContentType: contentType,
		}
		if i == 0 && content != "" {
			part.Caption = content
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func detectMessageMediaType(path string) string {
	kind, err := filetype.MatchFile(path)
	if err == nil && kind != filetype.Unknown {
		return kind.MIME.Value
	}
	if ext := filepath.Ext(path); ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	return "application/octet-stream"
}

func normalizeMessageMediaType(typeHint, filename, contentType string) string {
	switch strings.ToLower(strings.TrimSpace(typeHint)) {
	case "image", "audio", "video", "file":
		return strings.ToLower(strings.TrimSpace(typeHint))
	}

	ct := strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case strings.HasPrefix(ct, "audio/"):
		return "audio"
	case strings.HasPrefix(ct, "video/"):
		return "video"
	}

	switch strings.ToLower(filepath.Ext(filename)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return "image"
	case ".mp3", ".wav", ".ogg", ".oga", ".m4a", ".flac":
		return "audio"
	case ".mp4", ".mov", ".mkv", ".webm", ".avi":
		return "video"
	default:
		return "file"
	}
}
