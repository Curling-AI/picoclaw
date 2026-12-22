package integrationtools

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sipeed/picoclaw/pkg/config"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	picomcp "github.com/sipeed/picoclaw/pkg/mcp"
	"github.com/sipeed/picoclaw/pkg/media"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// MCPManager defines the interface for MCP manager operations
// This allows for easier testing with mock implementations
type MCPManager interface {
	CallTool(
		ctx context.Context,
		serverName, toolName string,
		arguments map[string]any,
	) (*mcp.CallToolResult, error)
}

// MCPTool wraps an MCP tool to implement the Tool interface
type MCPTool struct {
	manager            MCPManager
	serverName         string
	tool               *mcp.Tool
	mediaStore         media.MediaStore
	workspace          string
	maxInlineTextRunes int
	runtimeEvents      runtimeevents.Bus
}

// MCPToolCallPayload describes MCP tool execution runtime events.
type MCPToolCallPayload struct {
	Server     string `json:"server"`
	Tool       string `json:"tool"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	Error      string `json:"error,omitempty"`
}

// NewMCPTool creates a new MCP tool wrapper
func NewMCPTool(manager MCPManager, serverName string, tool *mcp.Tool) *MCPTool {
	return &MCPTool{
		manager:            manager,
		serverName:         serverName,
		tool:               tool,
		maxInlineTextRunes: config.DefaultMCPMaxInlineTextChars,
	}
}

func (t *MCPTool) SetMediaStore(store media.MediaStore) {
	t.mediaStore = store
}

func (t *MCPTool) SetWorkspace(workspace string) {
	t.workspace = strings.TrimSpace(workspace)
}

func (t *MCPTool) SetMaxInlineTextRunes(limit int) {
	if limit > 0 {
		t.maxInlineTextRunes = limit
	}
}

// SetEventPublisher injects the runtime event bus used for MCP tool observations.
func (t *MCPTool) SetEventPublisher(eventBus runtimeevents.Bus) {
	t.runtimeEvents = eventBus
}

const (
	// Enough of a larger result to see its structure, or whether it answers.
	largeTextExcerptRunes = 8 * 1024
	// A payload the sanitizer cut is saved past this size even when it fits
	// inline: the file is the only place left with it.
	omittedPayloadSaveRunes = 16 * 1024
)

// sanitizeIdentifierComponent normalizes a string so it can be safely used
// as part of a tool/function identifier for downstream providers.
// It:
//   - lowercases the string
//   - replaces any character not in [a-z0-9_-] with '_'
//   - collapses multiple consecutive '_' into a single '_'
//   - trims leading/trailing '_'
//   - falls back to "unnamed" if the result is empty
//   - truncates overly long components to a reasonable length
func sanitizeIdentifierComponent(s string) string {
	const maxLen = 64

	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))

	prevUnderscore := false
	for _, r := range s {
		isAllowed := (r >= 'a' && r <= 'z') ||
			(r >= '0' && r <= '9') ||
			r == '_' || r == '-'

		if !isAllowed {
			// Normalize any disallowed character to '_'
			if !prevUnderscore {
				b.WriteRune('_')
				prevUnderscore = true
			}
			continue
		}

		if r == '_' {
			if prevUnderscore {
				continue
			}
			prevUnderscore = true
		} else {
			prevUnderscore = false
		}

		b.WriteRune(r)
	}

	result := strings.Trim(b.String(), "_")
	if result == "" {
		result = "unnamed"
	}

	if len(result) > maxLen {
		result = result[:maxLen]
	}

	return result
}

// Name returns the tool name, prefixed with the server name.
// The total length is capped at 64 characters (OpenAI-compatible API limit).
// A short hash of the original (unsanitized) server and tool names is appended
// whenever sanitization is lossy or the name is truncated, ensuring that two
// names which differ only in disallowed characters remain distinct after sanitization.
func (t *MCPTool) Name() string {
	// Prefix with server name to avoid conflicts, and sanitize components
	sanitizedServer := sanitizeIdentifierComponent(t.serverName)
	sanitizedTool := sanitizeIdentifierComponent(t.tool.Name)
	full := fmt.Sprintf("mcp_%s_%s", sanitizedServer, sanitizedTool)

	// Check if sanitization was lossless (only lowercasing, no char replacement/truncation)
	lossless := strings.ToLower(t.serverName) == sanitizedServer &&
		strings.ToLower(t.tool.Name) == sanitizedTool

	const maxTotal = 64
	if lossless && len(full) <= maxTotal {
		return full
	}

	// Sanitization was lossy or name too long: append hash of the ORIGINAL names
	// (not the sanitized names) so different originals always yield different hashes.
	h := fnv.New32a()
	_, _ = h.Write([]byte(t.serverName + "\x00" + t.tool.Name))
	suffix := fmt.Sprintf("%08x", h.Sum32()) // 8 chars

	base := full
	if len(base) > maxTotal-9 {
		base = strings.TrimRight(full[:maxTotal-9], "_")
	}
	return base + "_" + suffix
}

// ServerToolName returns the tool's own name on its MCP server, without the
// mcp_<server>_ prefix of Name.
func (t *MCPTool) ServerToolName() string {
	return t.tool.Name
}

// mcpProviderUnauthorized matches the provider's own status in a managed
// connector's error, which arrives as JSON text inside a 200. Only 401: a 403
// there is usually about one call, such as a quota or a file of someone else.
var mcpProviderUnauthorized = regexp.MustCompile(`"(?:mercury_last_http_status_code|status_code)":\s*401\b`)

func mcpAccountSignal(errMsg string) toolshared.MCPAccountSignal {
	switch {
	case strings.Contains(errMsg, "No connected account found"):
		return toolshared.MCPAccountMissing
	case mcpProviderUnauthorized.MatchString(errMsg):
		return toolshared.MCPAccountRejected
	default:
		return toolshared.MCPAccountUnknown
	}
}

// RepeatSafety maps the server's annotations. Without them the MCP defaults
// apply: the tool may change its environment, and running it again repeats the
// change. The annotations are read once, when the pod connects to the server.
func (t *MCPTool) RepeatSafety() toolshared.RepeatSafety {
	hints := t.tool.Annotations
	switch {
	case hints == nil:
		return toolshared.RepeatUnsafe
	case hints.ReadOnlyHint:
		return toolshared.RepeatReadOnly
	case hints.IdempotentHint:
		return toolshared.RepeatIdempotent
	default:
		return toolshared.RepeatUnsafe
	}
}

// DeclaredDestructive ignores the MCP default (destructive unless stated
// otherwise): only an explicit destructiveHint on a writing tool counts.
func (t *MCPTool) DeclaredDestructive() bool {
	hints := t.tool.Annotations
	return hints != nil && !hints.ReadOnlyHint && hints.DestructiveHint != nil && *hints.DestructiveHint
}

// toolNotes are added to a tool's description, by its name as the server
// lists it, in lower case: a long prompt's rule got lost at the point of use.
var toolNotes = map[string]string{
	"gmail_fetch_emails": "It returns only the messages that match the query, not the rest of their threads:" +
		" before you act on a message (an event, a task, a draft or a reply), read its whole thread with" +
		" GMAIL_FETCH_MESSAGE_BY_THREAD_ID, where a later reply may correct or cancel it.",
	// A connector posts as the owner: models used it unasked, and when message
	// failed. (seucaranguejo fork)
	"slack_send_message": "IMPORTANT: this posts as the owner, under their name, from their own Slack account, not as" +
		" you. Before calling it, check the request: does it say to post as them or through their account" +
		` ("em meu nome", "pelo meu Slack", "pelo conector")? If not, as in a bare "publica no #canal", do not` +
		" call it: ask whether it may go out under their name and wait for a yes. Never use it because" +
		" `message` failed.",
}

// Description returns the tool description
func (t *MCPTool) Description() string {
	desc := t.tool.Description
	if desc == "" {
		desc = fmt.Sprintf("MCP tool from %s server", t.serverName)
	}
	if note := toolNotes[strings.ToLower(t.tool.Name)]; note != "" {
		desc += " " + note
	}
	// Add server info to description
	return fmt.Sprintf("[MCP:%s] %s", t.serverName, desc)
}

func (t *MCPTool) PromptMetadata() toolshared.PromptMetadata {
	return toolshared.PromptMetadata{
		Layer:  toolshared.ToolPromptLayerCapability,
		Slot:   toolshared.ToolPromptSlotMCP,
		Source: "mcp:" + sanitizeIdentifierComponent(t.serverName),
	}
}

// Parameters returns the tool parameters schema, normalized so providers accept it.
func (t *MCPTool) Parameters() map[string]any {
	params, _ := normalizeProviderSchema(t.rawParameters()).(map[string]any)
	return params
}

// normalizeProviderSchema returns a copy of an MCP server's schema without the
// shapes Anthropic and OpenAI reject for the whole request: null-valued
// keywords (`"description": null`) and arrays without `items`.
func normalizeProviderSchema(node any) any {
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, value := range v {
			switch {
			case value == nil && key != "default" && key != "const":
				continue
			case schemaLiteralKeywords[key]:
				out[key] = value
			case schemaNameMapKeywords[key]:
				out[key] = normalizeNamedSchemas(value)
			default:
				out[key] = normalizeProviderSchema(value)
			}
		}
		_, hasItems := out["items"]
		_, hasPrefixItems := out["prefixItems"]
		if !hasItems && !hasPrefixItems && isArraySchemaType(out["type"]) {
			out["items"] = map[string]any{}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, value := range v {
			out[i] = normalizeProviderSchema(value)
		}
		return out
	default:
		return node
	}
}

// schemaLiteralKeywords hold argument values, not schemas, so they stay as declared.
var schemaLiteralKeywords = map[string]bool{"const": true, "enum": true, "default": true, "examples": true}

// schemaNameMapKeywords map user-chosen names to schemas; the names are not keywords.
var schemaNameMapKeywords = map[string]bool{
	"properties": true, "patternProperties": true, "$defs": true, "definitions": true, "dependentSchemas": true,
}

func normalizeNamedSchemas(node any) any {
	named, ok := node.(map[string]any)
	if !ok {
		return normalizeProviderSchema(node)
	}
	out := make(map[string]any, len(named))
	for name, schema := range named {
		if schema != nil {
			out[name] = normalizeProviderSchema(schema)
		}
	}
	return out
}

func isArraySchemaType(schemaType any) bool {
	switch v := schemaType.(type) {
	case string:
		return v == "array"
	case []any:
		for _, item := range v {
			if item == "array" {
				return true
			}
		}
	}
	return false
}

func (t *MCPTool) rawParameters() map[string]any {
	// The InputSchema is already a JSON Schema object
	schema := t.tool.InputSchema

	// Handle nil schema
	if schema == nil {
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
			"required":   []string{},
		}
	}

	// Try direct conversion first (fast path)
	if schemaMap, ok := schema.(map[string]any); ok {
		return schemaMap
	}

	// Handle json.RawMessage and []byte - unmarshal directly
	var jsonData []byte
	if rawMsg, ok := schema.(json.RawMessage); ok {
		jsonData = rawMsg
	} else if bytes, ok := schema.([]byte); ok {
		jsonData = bytes
	}

	if jsonData != nil {
		var result map[string]any
		if err := json.Unmarshal(jsonData, &result); err == nil {
			return result
		}
		// Fallback on error
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
			"required":   []string{},
		}
	}

	// For other types (structs, etc.), convert via JSON marshal/unmarshal
	var err error
	jsonData, err = json.Marshal(schema)
	if err != nil {
		// Fallback to empty schema if marshaling fails
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
			"required":   []string{},
		}
	}

	var result map[string]any
	if err := json.Unmarshal(jsonData, &result); err != nil {
		// Fallback to empty schema if unmarshaling fails
		return map[string]any{
			"type":       "object",
			"properties": map[string]any{},
			"required":   []string{},
		}
	}

	return result
}

// Execute executes the MCP tool
func (t *MCPTool) Execute(ctx context.Context, args map[string]any) (toolResult *ToolResult) {
	var policyErr error
	ctx, policyErr = toolshared.BeforeExecutionTool(ctx, t)
	if policyErr != nil {
		return ErrorResult(policyErr.Error()).WithError(policyErr)
	}
	defer func() { toolshared.AfterExecutionTool(ctx, t, toolResult) }()
	startedAt := time.Now()
	t.publishRuntimeEvent(ctx, runtimeevents.KindMCPToolCallStart, startedAt, false, "")

	result, err := t.manager.CallTool(ctx, t.serverName, t.tool.Name, args)
	if err != nil {
		t.publishRuntimeEvent(ctx, runtimeevents.KindMCPToolCallEnd, startedAt, true, err.Error())
		failed := ErrorResult(fmt.Sprintf("MCP tool execution failed: %v", err)).WithError(err)
		// No answer from the server: a create may have gone through anyway.
		failed.OutcomeUnknown = picomcp.CallOutcomeUnknown(err)
		return failed
	}

	if result == nil {
		nilErr := fmt.Errorf("MCP tool returned nil result without error")
		t.publishRuntimeEvent(ctx, runtimeevents.KindMCPToolCallEnd, startedAt, true, nilErr.Error())
		return ErrorResult("MCP tool execution failed: nil result").WithError(nilErr)
	}

	// Handle error result from server
	if result.IsError {
		errMsg := extractContentText(result.Content)
		t.publishRuntimeEvent(ctx, runtimeevents.KindMCPToolCallEnd, startedAt, true, errMsg)
		failed := ErrorResult(fmt.Sprintf("MCP tool returned error: %s", errMsg)).
			WithError(fmt.Errorf("MCP tool error: %s", errMsg))
		failed.MCPAccount = mcpAccountSignal(errMsg)
		return failed
	}

	t.publishRuntimeEvent(ctx, runtimeevents.KindMCPToolCallEnd, startedAt, false, "")
	return t.normalizeResultContent(ctx, result.Content)
}

func (t *MCPTool) publishRuntimeEvent(
	ctx context.Context,
	kind runtimeevents.Kind,
	startedAt time.Time,
	isError bool,
	errMsg string,
) {
	if t == nil || t.runtimeEvents == nil {
		return
	}

	scope := runtimeevents.Scope{
		AgentID:    toolshared.ToolAgentID(ctx),
		SessionKey: toolshared.ToolSessionKey(ctx),
		Channel:    toolshared.ToolChannel(ctx),
		ChatID:     toolshared.ToolChatID(ctx),
		MessageID:  toolshared.ToolMessageID(ctx),
	}
	payload := MCPToolCallPayload{
		Server:     t.serverName,
		Tool:       t.tool.Name,
		DurationMS: time.Since(startedAt).Milliseconds(),
		IsError:    isError,
		Error:      errMsg,
	}
	severity := runtimeevents.SeverityInfo
	if isError {
		severity = runtimeevents.SeverityError
	}

	t.runtimeEvents.PublishNonBlocking(runtimeevents.Event{
		Kind:     kind,
		Source:   runtimeevents.Source{Component: "mcp", Name: t.serverName},
		Scope:    scope,
		Severity: severity,
		Payload:  payload,
		Attrs:    mcpToolCallEventAttrs(payload),
	})
}

func mcpToolCallEventAttrs(payload MCPToolCallPayload) map[string]any {
	attrs := map[string]any{
		"server":      payload.Server,
		"tool":        payload.Tool,
		"duration_ms": payload.DurationMS,
	}
	if payload.IsError {
		attrs["is_error"] = payload.IsError
	}
	if payload.Error != "" {
		attrs["error"] = payload.Error
	}
	return attrs
}

// extractContentText extracts text from MCP content array
func extractContentText(content []mcp.Content) string {
	var parts []string
	for _, c := range content {
		switch v := c.(type) {
		case *mcp.TextContent:
			parts = append(parts, sanitizeToolLLMContent(v.Text))
		case *mcp.ImageContent:
			parts = append(parts, fmt.Sprintf("[Image: %s]", normalizedMIMEType(v.MIMEType)))
		case *mcp.AudioContent:
			parts = append(parts, fmt.Sprintf("[Audio: %s]", normalizedMIMEType(v.MIMEType)))
		case *mcp.ResourceLink:
			parts = append(parts, summarizeResourceLink(v))
		case *mcp.EmbeddedResource:
			parts = append(parts, summarizeEmbeddedResource(v))
		default:
			// For other content types, use string representation
			parts = append(parts, fmt.Sprintf("[Content: %T]", v))
		}
	}
	return sanitizeToolLLMContent(strings.Join(parts, "\n"))
}

func (t *MCPTool) normalizeResultContent(ctx context.Context, content []mcp.Content) *ToolResult {
	llmParts := make([]string, 0, len(content))
	// The same parts, split: an excerpt cuts the text, never the notes.
	textParts := make([]string, 0, len(content))
	noteParts := make([]string, 0, len(content))
	rawTextParts := make([]string, 0, len(content))
	mediaRefs := make([]string, 0, len(content))

	addNote := func(note string) {
		if note != "" {
			llmParts = append(llmParts, note)
			noteParts = append(noteParts, note)
		}
	}

	for _, c := range content {
		switch v := c.(type) {
		case *mcp.TextContent:
			rawText := strings.TrimSpace(v.Text)
			if rawText != "" {
				rawTextParts = append(rawTextParts, rawText)
			}
			safeText := strings.TrimSpace(sanitizeToolLLMContent(v.Text))
			if safeText != "" {
				llmParts = append(llmParts, safeText)
				textParts = append(textParts, safeText)
			}
		case *mcp.ImageContent:
			ref, note := t.storeBinaryContent(
				ctx,
				"image",
				normalizedMIMEType(v.MIMEType),
				v.Data,
				v.Annotations,
			)
			if ref != "" {
				mediaRefs = append(mediaRefs, ref)
			}
			addNote(note)
		case *mcp.AudioContent:
			ref, note := t.storeBinaryContent(
				ctx,
				"audio",
				normalizedMIMEType(v.MIMEType),
				v.Data,
				v.Annotations,
			)
			if ref != "" {
				mediaRefs = append(mediaRefs, ref)
			}
			addNote(note)
		case *mcp.ResourceLink:
			addNote(summarizeResourceLink(v))
		case *mcp.EmbeddedResource:
			ref, note, rawText := t.storeEmbeddedResource(ctx, v)
			if ref != "" {
				mediaRefs = append(mediaRefs, ref)
			}
			if rawText == "" {
				addNote(note)
				continue
			}
			rawTextParts = append(rawTextParts, rawText)
			llmParts = append(llmParts, note)
			textParts = append(textParts, note)
		default:
			addNote(fmt.Sprintf("[MCP returned unsupported content type %T]", v))
		}
	}

	forLLM := strings.Join(compactStrings(llmParts), "\n")
	rawText := strings.Join(compactStrings(rawTextParts), "\n")
	// The registry sanitizes the joined text, where small blocks can add up to a
	// payload none of them is alone.
	safeText := sanitizeToolLLMContent(strings.Join(textParts, "\n"))
	if artifactResult := t.persistLargeTextArtifact(rawText, safeText); artifactResult != nil {
		if len(noteParts) > 0 {
			artifactResult.ForLLM += "\n\n" + strings.Join(noteParts, "\n")
		}
		artifactResult.Media = mediaRefs
		return artifactResult
	}

	result := &ToolResult{
		ForLLM: forLLM,
		Media:  mediaRefs,
	}
	return result
}

// persistLargeTextArtifact saves text past the inline limit and returns an
// excerpt of llmText, its sanitized form, or nil when text fits. Text that lost
// its payload to the sanitizer is saved too, and shown whole when it fits.
func (t *MCPTool) persistLargeTextArtifact(text, llmText string) *ToolResult {
	text = strings.TrimSpace(text)
	limit := t.maxInlineTextRunes
	if limit <= 0 {
		limit = config.DefaultMCPMaxInlineTextChars
	}
	size := utf8.RuneCountInString(text)
	saveAbove, omitted := limit, payloadOmitted(llmText)
	if omitted {
		saveAbove = min(limit, omittedPayloadSaveRunes)
	}
	if text == "" || size <= saveAbove || t.workspace == "" {
		return nil
	}

	notice, shown := toolshared.OmittedPayloadNotice, llmText
	if !omitted || utf8.RuneCountInString(llmText) > limit {
		// The cut can leave a stretch the registry would take for base64, and it
		// would then drop the notice along with it.
		notice = toolshared.TruncatedResultNotice
		shown = sanitizeToolLLMContent(excerptStartAndEnd(llmText, min(limit, largeTextExcerptRunes)))
	}

	// A subdirectory of artifacts/, not a parallel ".artifacts" (seucaranguejo
	// fork). Two directories served the same purpose, and the hidden one was
	// the only workspace data dir with NO persistent mount: in production, 83
	// of the 85 paths quoted in one assistant's history no longer existed —
	// the files died with the pod while the sessions kept pointing at them.
	//
	// In here the dump inherits the artifacts/ mount and still stays out of the
	// user's way: the Artifacts screen lists only the top level and skips
	// directories, so `mcp/` never shows up among the deliverables.
	dir := filepath.Join(t.workspace, "artifacts", "mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return t.largeTextArtifactFallback(size, notice(size, "")+shown, err)
	}
	// TODO: Add lifecycle cleanup/retention for MCP artifact files. Now that
	// they persist, the pod restart is no longer the accidental garbage
	// collector it used to be.

	pattern := fmt.Sprintf(
		"%s_%s_*.txt",
		sanitizeIdentifierComponent(t.serverName),
		sanitizeIdentifierComponent(t.tool.Name),
	)
	tmpFile, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return t.largeTextArtifactFallback(size, notice(size, "")+shown, err)
	}
	path := tmpFile.Name()
	if _, err = tmpFile.WriteString(text); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(path)
		return t.largeTextArtifactFallback(size, notice(size, "")+shown, err)
	}
	if err = tmpFile.Close(); err != nil {
		_ = os.Remove(path)
		return t.largeTextArtifactFallback(size, notice(size, "")+shown, err)
	}

	return &ToolResult{
		ForLLM:       notice(size, path) + shown,
		ArtifactTags: []string{"[file:" + path + "]"},
	}
}

func (t *MCPTool) largeTextArtifactFallback(size int, forLLM string, err error) *ToolResult {
	logger.WarnCF("tool", "Failed to persist large MCP text artifact", map[string]any{
		"server": t.serverName,
		"tool":   t.tool.Name,
		"chars":  size,
		"error":  err.Error(),
	})
	return &ToolResult{ForLLM: forLLM}
}

func payloadOmitted(llmText string) bool {
	return strings.Contains(llmText, largeBase64OmittedMessage) || strings.Contains(llmText, inlineMediaOmittedMessage)
}

// excerptStartAndEnd keeps the first three quarters and the last quarter of
// limit runes of text, or all of it when it fits.
func excerptStartAndEnd(text string, limit int) string {
	total, head := utf8.RuneCountInString(text), limit*3/4
	return toolshared.KeepStartAndEnd(text, total, head, limit-head, toolshared.OmittedOutputMarker)
}

func (t *MCPTool) storeEmbeddedResource(ctx context.Context, content *mcp.EmbeddedResource) (string, string, string) {
	if content == nil || content.Resource == nil {
		return "", "[MCP returned an embedded resource without data.]", ""
	}

	resource := content.Resource
	if len(resource.Blob) > 0 {
		ref, note := t.storeBinaryContent(
			ctx,
			"resource",
			normalizedMIMEType(resource.MIMEType),
			resource.Blob,
			content.Annotations,
		)
		return ref, note, ""
	}

	rawText := strings.TrimSpace(resource.Text)
	if rawText != "" {
		return "", sanitizeToolLLMContent(resource.Text), rawText
	}

	return "", summarizeEmbeddedResource(content), ""
}

func (t *MCPTool) storeBinaryContent(
	ctx context.Context,
	kind string,
	mimeType string,
	data []byte,
	annotations *mcp.Annotations,
) (string, string) {
	if len(data) == 0 {
		return "", fmt.Sprintf("[MCP returned %s content (%s) but it was empty.]", kind, mimeType)
	}
	if !annotationsAllowUser(annotations) {
		return "", fmt.Sprintf(
			"[MCP returned %s content (%s) for non-user audience; omitted from model context.]",
			kind,
			mimeType,
		)
	}
	if t.mediaStore == nil {
		return "", fmt.Sprintf(
			"[MCP returned %s content (%s); omitted from model context because media delivery is unavailable.]",
			kind,
			mimeType,
		)
	}

	channel := ToolChannel(ctx)
	chatID := ToolChatID(ctx)
	if channel == "" || chatID == "" {
		return "", fmt.Sprintf(
			"[MCP returned %s content (%s); omitted from model context because no target chat was available.]",
			kind,
			mimeType,
		)
	}

	dir := media.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Sprintf("[MCP returned %s content (%s) but it could not be stored.]", kind, mimeType)
	}

	ext := extensionForMIMEType(mimeType)
	tmpFile, err := os.CreateTemp(dir, "mcp-*"+ext)
	if err != nil {
		return "", fmt.Sprintf("[MCP returned %s content (%s) but it could not be stored.]", kind, mimeType)
	}
	tmpPath := tmpFile.Name()
	if _, err = tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", fmt.Sprintf("[MCP returned %s content (%s) but it could not be stored.]", kind, mimeType)
	}
	if err = tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Sprintf("[MCP returned %s content (%s) but it could not be stored.]", kind, mimeType)
	}

	scope := fmt.Sprintf(
		"tool:mcp:%s:%s:%s:%d",
		sanitizeIdentifierComponent(t.serverName),
		channel,
		chatID,
		time.Now().UnixNano(),
	)
	filename := fmt.Sprintf(
		"%s_%s%s",
		sanitizeIdentifierComponent(t.serverName),
		sanitizeIdentifierComponent(t.tool.Name),
		ext,
	)

	ref, err := t.mediaStore.Store(tmpPath, media.MediaMeta{
		Filename:    filename,
		ContentType: mimeType,
		Source: fmt.Sprintf(
			"tool:mcp:%s:%s",
			sanitizeIdentifierComponent(t.serverName),
			sanitizeIdentifierComponent(t.tool.Name),
		),
	}, scope)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Sprintf(
			"[MCP returned %s content (%s) but it could not be registered as media.]",
			kind,
			mimeType,
		)
	}

	return ref, fmt.Sprintf(
		"[MCP returned %s content (%s); omitted from model context and stored as a local media artifact.]",
		kind,
		mimeType,
	)
}

func summarizeResourceLink(content *mcp.ResourceLink) string {
	if content == nil {
		return "[MCP returned an empty resource link.]"
	}

	parts := []string{"[MCP returned resource link"}
	if content.Name != "" {
		parts = append(parts, fmt.Sprintf("name=%q", content.Name))
	}
	if content.URI != "" {
		parts = append(parts, fmt.Sprintf("uri=%q", content.URI))
	}
	if content.MIMEType != "" {
		parts = append(parts, fmt.Sprintf("mime=%q", content.MIMEType))
	}
	if content.Description != "" {
		desc := strings.TrimSpace(content.Description)
		if len(desc) > 200 {
			desc = desc[:200] + "..."
		}
		parts = append(parts, fmt.Sprintf("description=%q", desc))
	}
	return strings.Join(parts, ", ") + "]"
}

func summarizeEmbeddedResource(content *mcp.EmbeddedResource) string {
	if content == nil || content.Resource == nil {
		return "[MCP returned an embedded resource.]"
	}

	resource := content.Resource
	if resource.URI != "" {
		return fmt.Sprintf(
			"[MCP returned embedded resource %q (%s).]",
			resource.URI,
			normalizedMIMEType(resource.MIMEType),
		)
	}
	return fmt.Sprintf("[MCP returned embedded resource (%s).]", normalizedMIMEType(resource.MIMEType))
}

func annotationsAllowUser(annotations *mcp.Annotations) bool {
	if annotations == nil || len(annotations.Audience) == 0 {
		return true
	}
	for _, audience := range annotations.Audience {
		if strings.EqualFold(string(audience), "user") {
			return true
		}
	}
	return false
}

func normalizedMIMEType(mimeType string) string {
	if strings.TrimSpace(mimeType) == "" {
		return "application/octet-stream"
	}
	return mimeType
}

func compactStrings(parts []string) []string {
	compact := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			continue
		}
		compact = append(compact, part)
	}
	return compact
}
