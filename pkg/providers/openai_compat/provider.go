package openai_compat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers/common"
	"github.com/sipeed/picoclaw/pkg/providers/messageutil"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
)

type (
	ToolCall               = protocoltypes.ToolCall
	FunctionCall           = protocoltypes.FunctionCall
	LLMResponse            = protocoltypes.LLMResponse
	StreamChunk            = protocoltypes.StreamChunk
	UsageInfo              = protocoltypes.UsageInfo
	Message                = protocoltypes.Message
	ToolDefinition         = protocoltypes.ToolDefinition
	ToolFunctionDefinition = protocoltypes.ToolFunctionDefinition
	ExtraContent           = protocoltypes.ExtraContent
	GoogleExtra            = protocoltypes.GoogleExtra
	ReasoningDetail        = protocoltypes.ReasoningDetail
)

type Provider struct {
	apiKey         string
	apiBase        string
	providerName   string
	maxTokensField string // Field name for max tokens (e.g., "max_completion_tokens" for o1/glm models)
	httpClient     *http.Client
	extraBody      map[string]any // Additional fields to inject into request body
	customHeaders  map[string]string
	userAgent      string
	serializeOpts  []common.SerializeOption
}

type Option func(*Provider)

const (
	defaultRequestTimeout           = common.DefaultRequestTimeout
	defaultStreamingReadIdleTimeout = 5 * time.Minute
)

var stripModelPrefixProviders = map[string]struct{}{
	"litellm":     {},
	"nearai":      {},
	"venice":      {},
	"moonshot":    {},
	"nvidia":      {},
	"groq":        {},
	"ollama":      {},
	"deepseek":    {},
	"google":      {},
	"openrouter":  {},
	"siliconflow": {},
	"zhipu":       {},
	"mistral":     {},
	"vivgrid":     {},
	"minimax":     {},
	"novita":      {},
	"lmstudio":    {},
}

func WithMaxTokensField(maxTokensField string) Option {
	return func(p *Provider) {
		p.maxTokensField = maxTokensField
	}
}

func WithUserAgent(userAgent string) Option {
	return func(p *Provider) {
		p.userAgent = userAgent
	}
}

func WithRequestTimeout(timeout time.Duration) Option {
	return func(p *Provider) {
		if timeout > 0 {
			p.httpClient.Timeout = timeout
		}
	}
}

func WithExtraBody(extraBody map[string]any) Option {
	return func(p *Provider) {
		p.extraBody = extraBody
	}
}

func WithCustomHeaders(customHeaders map[string]string) Option {
	return func(p *Provider) {
		p.customHeaders = customHeaders
	}
}

// WithAudioFileParts sends audio as a file part, for gateways that refuse
// input_audio. (seucaranguejo fork)
func WithAudioFileParts() Option {
	return func(p *Provider) {
		p.serializeOpts = append(p.serializeOpts, common.WithAudioFileParts())
	}
}

func WithProviderName(providerName string) Option {
	return func(p *Provider) {
		p.providerName = strings.ToLower(strings.TrimSpace(providerName))
	}
}

func NewProvider(apiKey, apiBase, proxy string, opts ...Option) *Provider {
	p := &Provider{
		apiKey:     apiKey,
		apiBase:    strings.TrimRight(apiBase, "/"),
		httpClient: common.NewHTTPClient(proxy),
	}

	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}

	return p
}

func NewProviderWithMaxTokensField(apiKey, apiBase, proxy, maxTokensField string) *Provider {
	return NewProvider(apiKey, apiBase, proxy, WithMaxTokensField(maxTokensField))
}

func NewProviderWithMaxTokensFieldAndTimeout(
	apiKey, apiBase, proxy, maxTokensField string,
	requestTimeoutSeconds int,
) *Provider {
	return NewProvider(
		apiKey,
		apiBase,
		proxy,
		WithMaxTokensField(maxTokensField),
		WithRequestTimeout(time.Duration(requestTimeoutSeconds)*time.Second),
	)
}

// buildRequestBody constructs the common request body for Chat and ChatStream.
func (p *Provider) buildRequestBody(
	messages []Message, tools []ToolDefinition, model string, options map[string]any,
) map[string]any {
	model = normalizeModel(model, p.apiBase)

	requestBody := map[string]any{
		"model":    model,
		"messages": common.SerializeMessages(p.prepareMessagesForRequest(messages), p.serializeOpts...),
	}

	// When fallback uses a different provider (e.g. DeepSeek), that provider must not inject web_search_preview.
	nativeSearch, ok := options["native_search"].(bool)
	if !ok {
		// If the option is present but not a bool, log a warning and
		// treat it as false — web_search_preview must not be injected
		// when the caller cannot express a well-typed intent.
		if _, present := options["native_search"]; present {
			logger.WarnCF(
				"provider.openai_compat",
				"native_search option has unexpected type, ignoring",
				map[string]any{
					"type": fmt.Sprintf("%T", options["native_search"]),
				},
			)
		}
	}
	nativeSearch = nativeSearch && isNativeSearchHost(p.apiBase)
	if len(tools) > 0 || nativeSearch {
		requestBody["tools"] = buildToolsList(tools, nativeSearch)
		requestBody["tool_choice"] = "auto"
	}

	if maxTokens, ok := common.AsInt(options["max_tokens"]); ok {
		fieldName := p.maxTokensField
		if fieldName == "" {
			lowerModel := strings.ToLower(model)
			if strings.Contains(lowerModel, "glm") || strings.Contains(lowerModel, "o1") ||
				strings.Contains(lowerModel, "gpt-5") {
				fieldName = "max_completion_tokens"
			} else {
				fieldName = "max_tokens"
			}
		}
		requestBody[fieldName] = maxTokens
	}

	if temperature, ok := common.AsFloat(options["temperature"]); ok {
		lowerModel := strings.ToLower(model)
		if strings.Contains(lowerModel, "kimi") && strings.Contains(lowerModel, "k2") {
			requestBody["temperature"] = 1.0
		} else {
			requestBody["temperature"] = temperature
		}
	}

	// Prompt caching: pass a stable cache key so OpenAI can bucket requests
	// with the same key and reuse prefix KV cache across calls.
	// Prompt caching is only supported by OpenAI-native endpoints.
	// Non-OpenAI providers reject unknown fields with 422 errors.
	// reasoning_effort por CHAMADA.
	//
	// Existe para que um caminho (a curadoria noturna de memória) peça
	// raciocínio alto sem precisar de uma entrada própria na model_list só para
	// carregar extra_body. Duas entradas do mesmo modelo obrigam a dois
	// model_name, e um model_name que parece nome de modelo acaba vazando para
	// o provedor — foi o que causou model_not_found em produção. (fork)
	if effort, ok := options["reasoning_effort"].(string); ok && strings.TrimSpace(effort) != "" {
		requestBody["reasoning_effort"] = strings.TrimSpace(effort)
	}

	if cacheKey, ok := options["prompt_cache_key"].(string); ok && cacheKey != "" {
		if supportsPromptCacheKey(p.apiBase) {
			requestBody["prompt_cache_key"] = cacheKey
		}
	}

	p.applyThinkingControl(requestBody, model, options)

	// Merge extra body fields configured per-provider/model.
	// These are injected last so they take precedence over defaults.
	maps.Copy(requestBody, p.extraBody)

	return requestBody
}

func (p *Provider) applyThinkingControl(requestBody map[string]any, model string, options map[string]any) {
	level, ok := normalizedThinkingLevel(options)
	if !ok {
		return
	}

	if p.SupportsThinking() {
		p.applyDeepSeekThinkingControl(requestBody, level)
		return
	}

	if level != "off" {
		return
	}

	switch p.thinkingControlKind(model) {
	case "thinking_type":
		requestBody["thinking"] = map[string]any{"type": "disabled"}
	case "enable_thinking":
		requestBody["enable_thinking"] = false
	}
}

func (p *Provider) applyDeepSeekThinkingControl(requestBody map[string]any, level string) {
	switch level {
	case "off":
		requestBody["thinking"] = map[string]any{"type": "disabled"}
	case "low", "medium", "high":
		requestBody["thinking"] = map[string]any{"type": "enabled"}
		requestBody["reasoning_effort"] = "high"
	case "xhigh":
		requestBody["thinking"] = map[string]any{"type": "enabled"}
		requestBody["reasoning_effort"] = "max"
	case "adaptive":
		logger.WarnCF("provider.openai_compat",
			`DeepSeek does not support thinking_level="adaptive"; using provider default thinking behavior`,
			map[string]any{
				"provider":       p.providerName,
				"api_base":       p.apiBase,
				"thinking_level": level,
			},
		)
	}
}

func normalizedThinkingLevel(options map[string]any) (string, bool) {
	raw, ok := options["thinking_level"].(string)
	if !ok {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "low", "medium", "high", "xhigh", "adaptive":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}

func (p *Provider) thinkingControlKind(model string) string {
	providerName := strings.ToLower(strings.TrimSpace(p.providerName))
	lowerModel := strings.ToLower(strings.TrimSpace(model))

	switch providerName {
	case "volcengine":
		return "thinking_type"
	case "zhipu", "zai":
		return "thinking_type"
	case "qwen", "qwen-portal", "qwen-intl", "qwen-international", "dashscope-intl", "qwen-us", "dashscope-us":
		return "enable_thinking"
	case "modelscope":
		if strings.Contains(lowerModel, "qwen") {
			return "enable_thinking"
		}
	}

	if providerName == "openai" || providerName == "" {
		if isVolcengineHost(p.apiBase) || strings.Contains(lowerModel, "doubao") {
			return "thinking_type"
		}
		if isDashScopeHost(p.apiBase) || strings.Contains(lowerModel, "qwen") {
			return "enable_thinking"
		}
	}

	return ""
}

func isVolcengineHost(apiBase string) bool {
	host := normalizedHostname(apiBase)
	return host == "volcengine.com" || strings.HasSuffix(host, ".volcengine.com") ||
		host == "volces.com" || strings.HasSuffix(host, ".volces.com")
}

func isDashScopeHost(apiBase string) bool {
	host := normalizedHostname(apiBase)
	return host == "dashscope.aliyuncs.com" || strings.HasSuffix(host, ".dashscope.aliyuncs.com")
}

func normalizedHostname(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(parsed.Hostname()))
}

func (p *Provider) applyCustomHeaders(req *http.Request) {
	for k, v := range p.customHeaders {
		if strings.TrimSpace(k) == "" {
			continue
		}
		req.Header.Set(k, v)
	}
}

func (p *Provider) SetProviderName(providerName string) {
	p.providerName = strings.ToLower(strings.TrimSpace(providerName))
}

func (p *Provider) SupportsThinking() bool {
	return strings.EqualFold(strings.TrimSpace(p.providerName), "deepseek") || isDeepSeekHost(p.apiBase)
}

func (p *Provider) prepareMessagesForRequest(messages []Message) []Message {
	if len(messages) == 0 {
		return nil
	}

	if p.requiresToolRoundReasoningReplay() {
		return filterReasoningReplayMessages(messages)
	}
	return stripReasoningMessages(messages)
}

func (p *Provider) requiresToolRoundReasoningReplay() bool {
	return p.providerName == "deepseek" ||
		p.providerName == "mimo" ||
		isDeepSeekHost(p.apiBase) ||
		isMiMoHost(p.apiBase)
}

func isDeepSeekHost(apiBase string) bool {
	parsed, err := url.Parse(strings.TrimSpace(apiBase))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return host == "deepseek.com" || strings.HasSuffix(host, ".deepseek.com")
}

func isMiMoHost(apiBase string) bool {
	parsed, err := url.Parse(strings.TrimSpace(apiBase))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	return host == "xiaomimimo.com" || strings.HasSuffix(host, ".xiaomimimo.com")
}

func filterReasoningReplayMessages(messages []Message) []Message {
	out := make([]Message, 0, len(messages))
	start := 0

	flush := func(end int) {
		if end <= start {
			return
		}
		out = append(out, filterReasoningReplayTurn(messages[start:end])...)
		start = end
	}

	for i := 1; i < len(messages); i++ {
		if messages[i].Role == "user" {
			flush(i)
		}
	}
	flush(len(messages))

	return out
}

func filterReasoningReplayTurn(messages []Message) []Message {
	hasToolInteraction := false
	for _, msg := range messages {
		if msg.Role == "tool" || (msg.Role == "assistant" && len(msg.ToolCalls) > 0) {
			hasToolInteraction = true
			break
		}
	}

	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		if messageutil.IsTransientAssistantThoughtMessage(msg) {
			continue
		}

		cloned := msg
		// DeepSeek and MiMo only require reasoning_content replay for turns
		// that participate in a tool interaction round. For plain assistant
		// turns between two user messages, the reasoning trace is ignored on
		// replay, so we strip it here.
		if cloned.Role == "assistant" && strings.TrimSpace(cloned.ReasoningContent) != "" && !hasToolInteraction {
			cloned.ReasoningContent = ""
		}
		if assistantMessageEmpty(cloned) {
			continue
		}
		out = append(out, cloned)
	}

	return out
}

func stripReasoningMessages(messages []Message) []Message {
	out := make([]Message, 0, len(messages))
	for _, msg := range messages {
		if messageutil.IsTransientAssistantThoughtMessage(msg) {
			continue
		}

		cloned := msg
		cloned.ReasoningContent = ""
		if assistantMessageEmpty(cloned) {
			continue
		}
		out = append(out, cloned)
	}
	return out
}

func assistantMessageEmpty(msg Message) bool {
	return msg.Role == "assistant" &&
		strings.TrimSpace(msg.Content) == "" &&
		strings.TrimSpace(msg.ReasoningContent) == "" &&
		len(msg.ToolCalls) == 0 &&
		len(msg.Media) == 0 &&
		len(msg.Attachments) == 0 &&
		strings.TrimSpace(msg.ToolCallID) == ""
}

func (p *Provider) Chat(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
) (*LLMResponse, error) {
	if p.apiBase == "" {
		return nil, fmt.Errorf("API base not configured")
	}

	requestBody := p.tagTurnRequest(ctx, p.buildRequestBody(messages, tools, model, options))

	jsonData, err := json.Marshal(requestBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/chat/completions", bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	p.applyCustomHeaders(req)
	applyRequestIDHeader(req, options)
	p.applyTaskIDHeader(req)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, common.HandleErrorResponse(resp, p.apiBase)
	}

	out, err := common.ReadAndParseResponse(resp, p.apiBase)
	if err != nil {
		return nil, err
	}
	out.ProviderRequestID = resp.Header.Get(requestIDHeader)
	// Same rescue the streaming path does inline: subagents call without
	// streaming, and their GLM calls written as text used to reach the loop as
	// a plain answer.
	if len(out.ToolCalls) == 0 && out.Content != "" {
		if extracted, rest := liftTextToolCalls(out.Content, tools); len(extracted) > 0 {
			out.ToolCalls = extracted
			out.Content = rest
		}
	}
	repairToolCallMarkup(out.ToolCalls, tools, out.UpstreamID, out.ResolvedProvider)
	return out, nil
}

// liftTextToolCalls returns the tool calls the model wrote into text, and the
// text without them, only when every one of them names a tool this request
// offered. A caller that offers no tools (a summary, a side question, an image
// description) keeps its text, and prose that quotes a call to a tool outside
// the request stays prose: run, it would execute something the model only
// showed.
func liftTextToolCalls(text string, tools []ToolDefinition) ([]ToolCall, string) {
	if len(tools) == 0 {
		return nil, text
	}
	extracted, rest := protocoltypes.LiftToolCallsFromText(text)
	if !allOffered(extracted, tools) {
		return nil, text
	}
	return extracted, rest
}

// liftReasoningToolCalls is liftTextToolCalls for a model's thinking, under the
// same rule: a call only counts as the last thing written.
func liftReasoningToolCalls(thinking string, tools []ToolDefinition) []ToolCall {
	if len(tools) == 0 {
		return nil
	}
	extracted, _ := protocoltypes.LiftToolCallsFromText(thinking)
	if !allOffered(extracted, tools) {
		return nil
	}
	return extracted
}

func allOffered(calls []ToolCall, tools []ToolDefinition) bool {
	if len(calls) == 0 {
		return false
	}
	offered := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		offered[t.Function.Name] = struct{}{}
	}
	for _, tc := range calls {
		if _, ok := offered[tc.Name]; !ok {
			return false
		}
	}
	return true
}

// repairToolCallMarkup fixes, in place, structured tool calls that came back
// with GLM argument markup inside them, and logs which ones needed it. The
// log never carries argument values: they are user content.
func repairToolCallMarkup(calls []ToolCall, tools []ToolDefinition, upstreamID, resolvedProvider string) {
	repaired := protocoltypes.RepairToolCallMarkup(calls, tools)
	if len(repaired) == 0 {
		return
	}
	logger.WarnCF("openai_compat", "Repaired GLM argument markup inside tool calls", map[string]any{
		"tools":             repaired,
		"upstream_id":       upstreamID,
		"resolved_provider": resolvedProvider,
	})
}

// ChatStream implements streaming via OpenAI-compatible SSE (stream: true).
// onChunk receives the accumulated text so far on each text delta.
func (p *Provider) ChatStream(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
	onChunk func(accumulated string),
) (*LLMResponse, error) {
	return p.ChatStreamEvents(
		ctx,
		messages,
		tools,
		model,
		options,
		func(chunk StreamChunk) {
			if onChunk != nil && strings.TrimSpace(chunk.Content) != "" {
				onChunk(chunk.Content)
			}
		},
	)
}

func (p *Provider) ChatStreamEvents(
	ctx context.Context,
	messages []Message,
	tools []ToolDefinition,
	model string,
	options map[string]any,
	onChunk func(StreamChunk),
) (*LLMResponse, error) {
	if p.apiBase == "" {
		return nil, fmt.Errorf("API base not configured")
	}

	requestBody := p.tagTurnRequest(ctx, p.buildRequestBody(messages, tools, model, options))
	requestBody["stream"] = true

	jsonData, err := json.Marshal(requestBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/chat/completions", bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	p.applyCustomHeaders(req)
	applyRequestIDHeader(req, options)
	p.applyTaskIDHeader(req)

	// Use a client without Timeout for streaming — the http.Client.Timeout covers
	// the entire request lifecycle including body reads, which would kill long streams.
	// Context cancellation still provides the safety net.
	streamClient := &http.Client{Transport: p.httpClient.Transport}
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, common.HandleErrorResponse(resp, p.apiBase)
	}

	out, err := parseStreamResponse(
		ctx,
		withStreamingReadIdleTimeout(resp.Body, defaultStreamingReadIdleTimeout),
		tools,
		onChunk,
	)
	if err != nil {
		return nil, err
	}
	out.ProviderRequestID = resp.Header.Get(requestIDHeader)
	return out, nil
}

func withStreamingReadIdleTimeout(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if body == nil || timeout <= 0 {
		return body
	}
	return &streamingReadIdleTimeoutBody{
		body:    body,
		timeout: timeout,
	}
}

type streamingReadIdleTimeoutBody struct {
	body    io.ReadCloser
	timeout time.Duration
}

func (b *streamingReadIdleTimeoutBody) Read(p []byte) (int, error) {
	timedOut := make(chan struct{})
	timer := time.AfterFunc(b.timeout, func() {
		close(timedOut)
		_ = b.body.Close()
	})
	n, err := b.body.Read(p)
	if !timer.Stop() {
		<-timedOut
		return n, fmt.Errorf("stream idle timeout after %s", b.timeout)
	}
	return n, err
}

func (b *streamingReadIdleTimeoutBody) Close() error {
	return b.body.Close()
}

// sortedToolIndexes returns a tool-call accumulator map's keys in ascending
// order. Delta indexes are provider-assigned and not guaranteed to be
// contiguous or zero-based.
func sortedToolIndexes[T any](m map[int]T) []int {
	idxs := make([]int, 0, len(m))
	for i := range m {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	return idxs
}

// parseStreamResponse parses an OpenAI-compatible SSE stream.
func parseStreamResponse(
	ctx context.Context,
	reader io.Reader,
	tools []ToolDefinition,
	onChunk func(StreamChunk),
) (*LLMResponse, error) {
	var textContent strings.Builder
	var reasoningContent strings.Builder
	var refusal strings.Builder
	var reasoning strings.Builder
	var reasoningDetails []ReasoningDetail
	var finishReason string
	var usage *UsageInfo
	var upstreamID string
	var resolvedProvider string
	finishReasonReported := false
	// Hulk ends a stream that fails after its first delta with one error frame,
	// or simply closes it (HULK_STREAM_ERROR_EVENTS_ENABLED off, as in prod), and
	// never sends [DONE] after either. EOF alone looks like a clean end, so the
	// terminator is what tells them apart.
	sawDone := false
	errorFrame := false
	frames := newFrameTail()

	// Tool call assembly: OpenAI streams tool calls as incremental deltas
	type toolAccum struct {
		id       string
		name     string
		argsJSON strings.Builder
	}
	activeTools := map[int]*toolAccum{}
	// Latched: once the text is tool-call markup, the rest of it is too.
	markupSuppressed := false

	processEvent := func(data string) error {
		frames.add(data)
		if strings.TrimSpace(data) == "" {
			return nil
		}
		if strings.TrimSpace(data) == "[DONE]" {
			sawDone = true
			return io.EOF
		}

		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Delta struct {
					Content          string            `json:"content"`
					Refusal          string            `json:"refusal"`
					ReasoningContent string            `json:"reasoning_content"`
					Reasoning        string            `json:"reasoning"`
					ReasoningDetails []ReasoningDetail `json:"reasoning_details"`
					ProviderMetadata json.RawMessage   `json:"provider_metadata"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function *struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *UsageInfo `json:"usage"`
			ID    string     `json:"id"`
		}

		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("failed to decode stream event: %w", err)
		}

		// The frame carries no choices, so the loop below would skip it and the
		// cut would pass for a finished answer.
		if len(chunk.Error) > 0 && !bytes.Equal(chunk.Error, []byte("null")) {
			errorFrame = true
			// Code and type only: an upstream message can echo the request.
			var frameErr struct {
				Code json.RawMessage `json:"code"`
				Type string          `json:"type"`
			}
			_ = json.Unmarshal(chunk.Error, &frameErr)
			logger.WarnCF("provider.openai_compat", "stream ended with an error frame",
				map[string]any{
					"upstream_id":       upstreamID,
					"resolved_provider": resolvedProvider,
					"error_code":        string(frameErr.Code),
					"error_type":        frameErr.Type,
				})
			return io.EOF
		}

		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if upstreamID == "" {
			upstreamID = chunk.ID
		}

		if len(chunk.Choices) == 0 {
			return nil
		}

		choice := chunk.Choices[0]

		if resolvedProvider == "" {
			resolvedProvider = common.ResolvedProviderFromMetadata(choice.Delta.ProviderMetadata)
		}

		refusal.WriteString(choice.Delta.Refusal)
		if choice.Delta.ReasoningContent != "" {
			reasoningContent.WriteString(choice.Delta.ReasoningContent)
			if onChunk != nil {
				onChunk(StreamChunk{ReasoningContent: reasoningContent.String()})
			}
		}
		if choice.Delta.Reasoning != "" {
			reasoning.WriteString(choice.Delta.Reasoning)
			if onChunk != nil {
				onChunk(StreamChunk{ReasoningContent: reasoning.String()})
			}
		}
		if len(choice.Delta.ReasoningDetails) > 0 {
			reasoningDetails = append(reasoningDetails, choice.Delta.ReasoningDetails...)
		}
		// Accumulate text content after reasoning so UIs can show thought first
		// when a provider sends both fields in the same event.
		if choice.Delta.Content != "" {
			textContent.WriteString(choice.Delta.Content)
			// Stop PUBLISHING (never accumulating) once the text turns into
			// tool-call markup. The salvage below can turn that text into a
			// real call, but it only runs at end-of-stream — by then the raw
			// `<tool_call><function=…>` has already been streamed to the user
			// and no later finalize retracts it (seen in the kind e2e: the tool
			// ran and the answer arrived, with the markup still sitting above
			// it until a reload).
			//
			// Whatever is withheld is not lost: Finalize delivers the final
			// content at the end of the turn. The cost of a false positive is
			// one message that arrives whole instead of typing itself out.
			if !markupSuppressed && protocoltypes.LooksLikeToolCallMarkup(textContent.String()) {
				markupSuppressed = true
			}
			if onChunk != nil && !markupSuppressed {
				onChunk(StreamChunk{Content: textContent.String()})
			}
		}

		// Accumulate tool call deltas
		for _, tc := range choice.Delta.ToolCalls {
			acc, ok := activeTools[tc.Index]
			if !ok {
				acc = &toolAccum{}
				activeTools[tc.Index] = acc
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Function != nil {
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.argsJSON.WriteString(tc.Function.Arguments)
				}
			}
		}

		// Surface an in-progress snapshot so a UI can show the tool call
		// evolving (name first, then arguments filling in). Arguments are the
		// raw accumulated fragment so far — likely not yet valid JSON.
		if onChunk != nil && len(choice.Delta.ToolCalls) > 0 {
			snapshot := make([]ToolCall, 0, len(activeTools))
			for _, i := range sortedToolIndexes(activeTools) {
				acc := activeTools[i]
				snapshot = append(snapshot, ToolCall{
					ID:   acc.id,
					Type: "function",
					Function: &FunctionCall{
						Name:      acc.name,
						Arguments: acc.argsJSON.String(),
					},
				})
			}
			if len(snapshot) > 0 {
				onChunk(StreamChunk{ToolCalls: snapshot})
			}
		}

		if choice.FinishReason != nil {
			finishReason = *choice.FinishReason
			finishReasonReported = true
		}

		return nil
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024) // 1MB initial, 10MB max
	var eventData strings.Builder
	for scanner.Scan() {
		// Check for context cancellation between chunks
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		line := scanner.Text()
		if line == "" {
			err := processEvent(eventData.String())
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			eventData.Reset()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		data := strings.TrimPrefix(line, "data:")
		data = strings.TrimPrefix(data, " ")
		if eventData.Len() > 0 {
			eventData.WriteByte('\n')
		}
		eventData.WriteString(data)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("streaming read error: %w", err)
	}
	if eventData.Len() > 0 {
		err := processEvent(eventData.String())
		if err != nil && err != io.EOF {
			return nil, err
		}
	}

	// Assemble tool calls from accumulated deltas. Iterate the ACTUAL map keys
	// in order — NOT 0..len-1: providers occasionally stream a lone tool call
	// at index 1, or leave gaps (an aborted call), and the positional loop
	// silently dropped every accumulator whose index fell outside {0..n-1}.
	// A dropped tool call turns a tool-use turn into a bare narration
	// ("announce and stop"), which then poisons the session history.
	var toolCalls []ToolCall
	for _, i := range sortedToolIndexes(activeTools) {
		acc := activeTools[i]
		args := make(map[string]any)
		raw := acc.argsJSON.String()
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				logger.WarnCF("openai_compat", "stream: failed to decode tool call arguments", map[string]any{
					"tool":  acc.name,
					"error": err.Error(),
				})
				args["raw"] = raw
			}
		}
		toolCalls = append(toolCalls, ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: args,
		})
	}

	if finishReason == "" {
		finishReason = "stop"
	}

	// Fallback: some models (e.g. Ollama qwen2.5) embed tool-call JSON in the
	// text content instead of the structured tool_calls field. Extract them.
	content := textContent.String()
	if len(toolCalls) == 0 && content != "" {
		if extracted, rest := liftTextToolCalls(content, tools); len(extracted) > 0 {
			toolCalls = extracted
			content = rest
		}
	}

	// Same fallback, one channel over: reasoning models sometimes emit the call
	// inside their THINKING instead of the content — the turn then comes back
	// with no content and no tool calls, the agent loop salvages the thinking
	// as the reply, and the user reads raw markup (prod, 2026-08-19).
	//
	// Gated on empty content on purpose. A model that answered AND merely
	// mused "I could call read_file" in its scratchpad must not have that
	// musing promoted to a real call. For the same reason only a call that
	// ends the thinking counts: one mid-scratchpad is the model weighing it.
	if len(toolCalls) == 0 && content == "" {
		for _, thinking := range []string{reasoningContent.String(), reasoning.String()} {
			if thinking == "" {
				continue
			}
			if extracted := liftReasoningToolCalls(thinking, tools); len(extracted) > 0 {
				toolCalls = extracted
				break
			}
		}
	}

	repairToolCallMarkup(toolCalls, tools, upstreamID, resolvedProvider)

	// Raw frames are the only way to tell reasoning-only from a dropped final
	// chunk or broken framing after the fact.
	if content == "" && len(toolCalls) == 0 &&
		reasoningContent.Len() == 0 && reasoning.Len() == 0 {
		fields := map[string]any{
			"upstream_id":            upstreamID,
			"resolved_provider":      resolvedProvider,
			"finish_reason":          finishReason,
			"finish_reason_reported": finishReasonReported,
			"completion_tokens":      usageCompletionTokens(usage),
		}
		// A refusal's frames carry its text, which can repeat the request: its
		// size says enough. (seucaranguejo fork)
		if refusal.Len() > 0 {
			fields["refusal_chars"] = refusal.Len()
		} else {
			fields["frames"] = frames.String()
		}
		logger.WarnCF("provider.openai_compat", "stream produced no content, tool calls or reasoning", fields)
	}

	return &LLMResponse{
		Content:             content,
		ReasoningContent:    reasoningContent.String(),
		Reasoning:           reasoning.String(),
		ReasoningDetails:    reasoningDetails,
		ToolCalls:           toolCalls,
		FinishReason:        finishReason,
		FinishReasonMissing: !finishReasonReported,
		StreamInterrupted:   errorFrame || (!sawDone && !finishReasonReported),
		Usage:               usage,
		UpstreamID:          upstreamID,
		ResolvedProvider:    resolvedProvider,
		Refusal:             refusal.String(),
	}, nil
}

func normalizeModel(model, apiBase string) string {
	before, after, ok := strings.Cut(model, "/")
	if !ok {
		return model
	}

	if strings.Contains(strings.ToLower(apiBase), "openrouter.ai") {
		return model
	}

	prefix := strings.ToLower(before)
	if _, ok := stripModelPrefixProviders[prefix]; ok {
		return after
	}

	return model
}

func buildToolsList(tools []ToolDefinition, nativeSearch bool) []any {
	result := make([]any, 0, len(tools)+1)
	for _, t := range tools {
		if nativeSearch && strings.EqualFold(t.Function.Name, "web_search") {
			continue
		}
		// A single lookaround `pattern` fails the WHOLE request with 400 — not
		// just the tool carrying it. Since the tool list travels on every turn,
		// one third-party MCP server with an invalid schema mutes the whole
		// assistant. Stripping here, at the provider boundary, is the only spot
		// that covers EVERY tool: native, skill-provided or MCP. (fork)
		t.Function.Parameters = common.StripUnsupportedPatterns(t.Function.Parameters)
		result = append(result, t)
	}
	if nativeSearch {
		result = append(result, map[string]any{"type": "web_search_preview"})
	}
	return result
}

func (p *Provider) SupportsNativeSearch() bool {
	return isNativeSearchHost(p.apiBase)
}

// isNativeOpenAIOrAzureEndpoint reports whether the given API base points to
// OpenAI's own API or an Azure OpenAI deployment.
func isNativeOpenAIOrAzureEndpoint(apiBase string) bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "api.openai.com" || strings.HasSuffix(host, ".openai.azure.com")
}

func isNativeSearchHost(apiBase string) bool {
	return isNativeOpenAIOrAzureEndpoint(apiBase)
}

const controlPlaneLLMProxyPathPrefix = "/llm-proxy/"

// isControlPlaneLLMProxyEndpoint reports whether this base is our own proxy.
//
// Contains and not HasPrefix: the control plane's base comes from
// INTERNAL_BASE_URL, and putting it behind any ingress subpath would turn the
// path into /<subpath>/llm-proxy/... A prefix match would then silently answer
// false and prompt caching would disappear fleet-wide with no error, no log and
// no failing test — a cost regression nobody would trace back to an ingress
// change.
func isControlPlaneLLMProxyEndpoint(apiBase string) bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return false
	}
	return strings.Contains(u.Path, controlPlaneLLMProxyPathPrefix)
}

// supportsPromptCacheKey reports whether the given API base is known to
// support the prompt_cache_key request field. OpenAI's own API and Azure
// OpenAI support it, and so does the control plane's /llm-proxy, which drops
// the field for the backends that do not take it. All other
// OpenAI-compatible providers (Mistral, Gemini, DeepSeek, Groq, etc.) reject
// unknown fields with 422 errors.
func supportsPromptCacheKey(apiBase string) bool {
	return isNativeOpenAIOrAzureEndpoint(apiBase) || isControlPlaneLLMProxyEndpoint(apiBase)
}

// Decide asks a decision model yes/no questions about input through the
// gateway's Decisions API, with the same credentials and headers as Chat. Each
// answer is the probability of yes; a question the model refused has none.
// (seucaranguejo fork)
func (p *Provider) Decide(
	ctx context.Context,
	model, input string,
	questions []protocoltypes.DecisionQuestion,
) (map[string]float64, error) {
	asked := make([]map[string]string, 0, len(questions))
	for _, q := range questions {
		asked = append(asked, map[string]string{"type": "predicate", "name": q.Name, "instructions": q.Instructions})
	}
	jsonData, err := json.Marshal(map[string]any{"model": model, "input": input, "questions": asked})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal decision request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.apiBase+"/decisions", bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create decision request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	p.applyCustomHeaders(req)
	p.applyTaskIDHeader(req)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send decision request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, common.HandleErrorResponse(resp, p.apiBase)
	}
	var answer struct {
		Answers []struct {
			Type        string   `json:"type"`
			Name        string   `json:"name"`
			Probability *float64 `json:"probability"`
		} `json:"answers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return nil, fmt.Errorf("failed to decode decision response: %w", err)
	}
	probabilities := make(map[string]float64, len(answer.Answers))
	for _, a := range answer.Answers {
		if a.Type == "predicate" && a.Probability != nil {
			probabilities[a.Name] = *a.Probability
		}
	}
	return probabilities, nil
}
