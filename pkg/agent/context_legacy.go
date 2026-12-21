package agent

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
)

// legacyContextManager wraps the existing summarization/compression logic
// as a ContextManager implementation. It is the default when no other
// ContextManager is configured.
type legacyContextManager struct {
	al *AgentLoop
	// summarizing dedups async Compact (post-turn) AND doubles as the
	// queryable "compacting now" state for the UI: key agentID:sessionKey,
	// value *compactionEntry.
	summarizing sync.Map
}

// compactionEntry is the live state of one async summarization run.
type compactionEntry struct {
	startedAt time.Time
	messages  int
}

// CompactionState reports the in-flight summarization for a session, keyed
// exactly like maybeSummarize stores it (default agent's ID + session key).
func (m *legacyContextManager) CompactionState(sessionKey string) CompactionState {
	agent := m.al.registry.GetDefaultAgent()
	if agent == nil {
		return CompactionState{}
	}
	v, ok := m.summarizing.Load(agent.ID + ":" + sessionKey)
	if !ok {
		return CompactionState{}
	}
	// A finished summary waiting for the running turn is not compacting.
	if m.al.mirror.awaitsRelease(sessionKey) {
		return CompactionState{}
	}
	entry, ok := v.(*compactionEntry)
	if !ok {
		return CompactionState{Active: true}
	}
	return CompactionState{
		Active:      true,
		StartedAtMS: entry.startedAt.UnixMilli(),
		Messages:    entry.messages,
	}
}

func (m *legacyContextManager) Assemble(_ context.Context, req *AssembleRequest) (*AssembleResponse, error) {
	// Legacy: read history from session, return as-is.
	// Budget enforcement happens in BuildMessages caller via
	// isOverContextBudget + forceCompression.
	agent := m.al.registry.GetDefaultAgent()
	if agent == nil {
		return &AssembleResponse{}, nil
	}
	history := agent.Sessions.GetHistory(req.SessionKey)
	summary := agent.Sessions.GetSummary(req.SessionKey)
	return &AssembleResponse{
		History: history,
		Summary: summary,
	}, nil
}

func (m *legacyContextManager) Compact(ctx context.Context, req *CompactRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch req.Reason {
	case ContextCompressReasonProactive, ContextCompressReasonRetry:
		// Sync emergency compression — budget exceeded.
		result, ok, err := m.forceCompressionContext(ctx, req.SessionKey, req.ProtectedTail)
		if err != nil {
			return err
		}
		if ok {
			m.al.emitEvent(
				runtimeevents.KindAgentContextCompress,
				m.al.newTurnEventScope("", req.SessionKey, nil).meta(0, "forceCompression", "turn.context.compress"),
				ContextCompressPayload{
					Reason:            req.Reason,
					DroppedMessages:   result.DroppedMessages,
					RemainingMessages: result.RemainingMessages,
					ContentTransition: result.ContentTransition,
				},
			)
		}
	case ContextCompressReasonSummarize:
		m.maybeSummarize(ctx, req.SessionKey, req.Budget, req.fork)
	}
	return nil
}

func (m *legacyContextManager) Ingest(_ context.Context, _ *IngestRequest) error {
	// Legacy: no-op. Messages are persisted by Sessions JSONL.
	return nil
}

func (m *legacyContextManager) Clear(ctx context.Context, sessionKey string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Routed (non-default) agents keep history in their own session store,
	// so resolve the owning agent instead of assuming the default one.
	agent := m.al.agentForSession(sessionKey)
	if agent == nil || agent.Sessions == nil {
		return fmt.Errorf("sessions not initialized")
	}
	if err := clearContextHistory(ctx, agent.Sessions, sessionKey); err != nil {
		return err
	}
	agent.Sessions.SetSummary(sessionKey, "")
	return agent.Sessions.Save(sessionKey)
}

// maybeSummarize triggers summarization if the session history exceeds thresholds.
// It runs asynchronously in a goroutine. budget is the window the turn's model
// measured (see calibratedWindow); zero means the agent's nominal window.
func (m *legacyContextManager) maybeSummarize(
	ctx context.Context,
	sessionKey string,
	budget int,
	fork *compactionFork,
) {
	agent := m.al.registry.GetDefaultAgent()
	if agent == nil {
		return
	}
	if budget <= 0 {
		budget = agent.ContextWindow
	}

	newHistory := agent.Sessions.GetHistory(sessionKey)
	tokenEstimate := m.estimateTokens(newHistory)
	threshold := budget * agent.SummarizeTokenPercent / 100

	// A zero message threshold disables the message-count trigger; the token
	// threshold still guards against context overflow.
	msgTrigger := agent.SummarizeMessageThreshold > 0 && len(newHistory) > agent.SummarizeMessageThreshold
	if msgTrigger || tokenEstimate > threshold {
		summarizeKey := agent.ID + ":" + sessionKey
		entry := &compactionEntry{startedAt: time.Now(), messages: len(newHistory)}
		if _, loading := m.summarizing.LoadOrStore(summarizeKey, entry); !loading {
			// The summary is the turn's work done after it: it stays in the
			// turn's task, in a holder of its own, and outlives the turn.
			taskCtx := protocoltypes.WithTaskRole(protocoltypes.WithTaskID(context.Background(),
				protocoltypes.TaskIDFromContext(ctx), protocoltypes.TaskLabelsFromContext(ctx)...),
				protocoltypes.RoleCompaction)
			go func() {
				defer m.summarizing.Delete(summarizeKey)
				defer func() {
					if r := recover(); r != nil {
						logger.WarnCF("agent", "Summarization panic recovered", map[string]any{
							"session_key": sessionKey,
							"panic":       r,
						})
					}
				}()
				logger.Debug("Memory threshold reached. Optimizing conversation history...")
				m.summarizeSession(taskCtx, agent, sessionKey, fork)
			}()
		}
	}
}

type compressionResult struct {
	DroppedMessages   int
	RemainingMessages int
	ContentTransition *memory.ContentTransition
}

// forceCompression aggressively reduces context when the limit is hit.
// It drops the oldest ~50% of Turns (a Turn is a complete user→LLM→response
// cycle, as defined in #1316), so tool-call sequences are never split.
// protectedTail messages at the end of the history are never dropped.
func (m *legacyContextManager) forceCompression(sessionKey string, protectedTail int) (compressionResult, bool) {
	result, changed, err := m.forceCompressionContext(context.Background(), sessionKey, protectedTail)
	if err != nil {
		logger.WarnCF("agent", "Content compaction was not committed", map[string]any{"error": err.Error()})
	}
	return result, changed
}

func (m *legacyContextManager) forceCompressionContext(
	ctx context.Context,
	sessionKey string,
	protectedTail int,
) (compressionResult, bool, error) {
	agent := m.al.registry.GetDefaultAgent()
	if agent == nil {
		return compressionResult{}, false, nil
	}

	view, err := readContentCompactionView(ctx, agent, sessionKey)
	if err != nil {
		return compressionResult{}, false, err
	}
	history := view.history
	if len(history) <= 2 {
		return compressionResult{}, false, nil
	}

	turns := parseTurnBoundaries(history)
	var mid int
	if len(turns) >= 2 {
		mid = turns[len(turns)/2]
	} else {
		mid = findSafeBoundary(history, len(history)/2)
	}
	if protectedTail > 0 {
		start := len(history) - protectedTail
		if start <= 0 {
			return compressionResult{}, false, nil
		}
		if mid <= 0 || mid > start {
			mid = start
		}
	}
	if mid <= 0 {
		// A single complete turn has no safe compaction boundary. Keeping
		// just its user message would erase the confirmed response and tools.
		return compressionResult{}, false, nil
	}
	keptHistory := history[mid:]

	droppedCount := len(history) - len(keptHistory)

	existingSummary := view.summary
	compressionNote := fmt.Sprintf(
		"[Emergency compression dropped %d oldest messages due to context limit]",
		droppedCount,
	)
	if existingSummary != "" {
		compressionNote = existingSummary + "\n\n" + compressionNote
	}
	var transition *memory.ContentTransition
	remaining := len(keptHistory)
	if view.frame != nil {
		transition, err = view.commit(ctx, sessionKey, compressionNote, mid)
		if err != nil {
			return compressionResult{}, false, err
		}
		remaining = len(transition.Retained)
	} else {
		agent.Sessions.SetSummary(sessionKey, compressionNote)
		// The unnegotiated path keeps its existing storage contract.
		agent.Sessions.TruncateHistory(sessionKey, len(keptHistory))
		if err = agent.Sessions.Save(sessionKey); err != nil {
			return compressionResult{}, false, err
		}
	}

	logger.WarnCF("agent", "Forced compression executed", map[string]any{
		"session_key":  sessionKey,
		"dropped_msgs": droppedCount,
		"new_count":    remaining,
	})

	return compressionResult{
		DroppedMessages:   droppedCount,
		RemainingMessages: remaining,
		ContentTransition: transition,
	}, true, nil
}

func (m *legacyContextManager) summarizeSession(
	ctx context.Context,
	agent *AgentInstance,
	sessionKey string,
	fork *compactionFork,
) {
	started := time.Now()
	timeout := summarizeTimeout
	if fork != nil {
		// The fork has a budget of its own, so a slow one leaves the fallback
		// all of summarizeTimeout.
		timeout += forkSummaryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	view, err := readContentCompactionView(ctx, agent, sessionKey)
	if err != nil {
		logger.WarnCF("agent", "Could not read content for summarization", map[string]any{"error": err.Error()})
		return
	}
	history, summary := view.history, view.summary

	keepLast := agent.KeepLastMessages
	if keepLast <= 0 {
		keepLast = 4
	}

	if len(history) <= keepLast {
		return
	}

	safeCut := findSafeBoundary(history, len(history)-keepLast)
	if safeCut <= 0 {
		return
	}
	keepCount := len(history) - safeCut
	toSummarize := history[:safeCut]

	maxMessageTokens := agent.ContextWindow / 2
	validMessages := make([]providers.Message, 0)
	omitted := false

	for _, msg := range toSummarize {
		// A notice is shown to the person, never to the model. (seucaranguejo fork)
		if msg.Role != "user" && msg.Role != "assistant" || msg.Notice {
			continue
		}
		msgTokens := len(msg.Content) / 2
		if msgTokens > maxMessageTokens {
			omitted = true
			continue
		}
		validMessages = append(validMessages, msg)
	}

	if len(validMessages) == 0 {
		return
	}

	const (
		maxSummarizationMessages = 10
		llmMaxRetries            = 3
	)

	var finalSummary string
	if forked := m.summarizeFork(ctx, agent, sessionKey, fork); forked != "" {
		finalSummary, omitted = forked, false
	} else if len(validMessages) > maxSummarizationMessages {
		mid := len(validMessages) / 2
		mid = m.findNearestUserMessage(validMessages, mid)

		part1 := validMessages[:mid]
		part2 := validMessages[mid:]

		s1, _ := m.summarizeBatch(ctx, agent, sessionKey, part1, "")
		s2, _ := m.summarizeBatch(ctx, agent, sessionKey, part2, "")

		mergePrompt := fmt.Sprintf(
			"Merge these two conversation summaries into one cohesive summary:\n\n1: %s\n\n2: %s",
			s1, s2,
		)

		resp, summaryErr := m.retryLLMCall(ctx, agent, sessionKey, mergePrompt, llmMaxRetries)
		if summaryErr == nil && resp.Content != "" {
			finalSummary = resp.Content
		} else {
			finalSummary = s1 + " " + s2
		}
	} else {
		finalSummary, _ = m.summarizeBatch(ctx, agent, sessionKey, validMessages, summary)
	}

	if omitted && finalSummary != "" {
		finalSummary += "\n[Note: Some oversized messages were omitted from this summary for efficiency.]"
	}

	if finalSummary != "" {
		var transition *memory.ContentTransition
		elapsed := time.Since(started)
		if view.frame != nil && ctx.Err() != nil {
			// The calls ran out of time, and a summary they fell back to is truncated.
			logger.WarnCF(
				"agent",
				"Summary dropped after its timeout",
				map[string]any{"duration_ms": elapsed.Milliseconds()},
			)
			return
		}
		committed := false
		waited := m.al.writeBetweenTurns(sessionKey, turnWaitLimit, func() {
			if view.frame != nil {
				// The wait for a running turn does not count against the timeout.
				transition, err = view.commit(context.WithoutCancel(ctx), sessionKey, finalSummary, safeCut)
				if err != nil {
					// Strict CAS rejects a concurrent edit or removal in its entirety. A
					// later summarization starts from a fresh frame and recalculates.
					logger.WarnCF(
						"agent",
						"Summary did not match current content state",
						map[string]any{"error": err.Error(), "duration_ms": elapsed.Milliseconds()},
					)
					return
				}
				keepCount, committed = len(transition.Retained), true
				return
			}
			current := agent.Sessions.GetHistory(sessionKey)
			// Without a content identity nothing refuses a stale summary: a /clear or
			// a forced compression while it waited would lose messages.
			if agent.Sessions.GetSummary(sessionKey) != summary || len(current) < len(history) ||
				!messageSlicesEquivalent(current[:len(history)], history) {
				logger.WarnCF("agent", "Summary dropped: the session changed while it waited", nil)
				return
			}
			agent.Sessions.SetSummary(sessionKey, finalSummary)
			// O resumo cobre as safeCut primeiras mensagens. O que foi gravado durante
			// as chamadas ao LLM (o turno seguinte, uma entrega espelhada) entrou no
			// fim, e manter só as keepCount últimas descartaria, sem resumo, uma
			// mensagem antiga para cada nova. (seucaranguejo fork — ver
			// delivery_mirror.go)
			keepCount = len(current) - safeCut
			agent.Sessions.TruncateHistory(sessionKey, keepCount)
			if err = agent.Sessions.Save(sessionKey); err != nil {
				logger.WarnCF("agent", "Summary could not be saved", map[string]any{"error": err.Error()})
				return
			}
			committed = true
		})
		if !waited {
			logger.WarnCF("agent", "Summary dropped: the session's turns did not end", map[string]any{
				"session_key": sessionKey,
				"wait_limit":  turnWaitLimit.String(),
			})
		}
		if !committed {
			return
		}
		m.al.emitEvent(
			runtimeevents.KindAgentSessionSummarize,
			m.al.newTurnEventScope(agent.ID, sessionKey, nil).meta(0, "summarizeSession", "turn.session.summarize"),
			SessionSummarizePayload{
				SummarizedMessages: len(validMessages),
				KeptMessages:       keepCount,
				SummaryLen:         len(finalSummary),
				OmittedOversized:   omitted,
				ContentTransition:  transition,
			},
		)
	}
}

const (
	// A summary that waits longer for the session's turns is dropped; the end
	// of the turn that held it summarizes again.
	turnWaitLimit    = 10 * time.Minute
	summarizeTimeout = 120 * time.Second
	// A detailed summary of a long conversation takes slower models close to
	// two minutes; past the timeout the fork's work is thrown away. The model's
	// request_timeout (120 s when unset) must exceed it too.
	forkSummaryTimeout = 180 * time.Second
)

// compactionPrompt closes the turn's own request: a new user message after the
// whole conversation, so everything before it is read from the prompt cache.
// The sections keep the concrete details a continuation needs. (seucaranguejo fork)
const compactionPrompt = "Write a detailed summary of our conversation so far. It will replace the conversation history, " +
	"so you can keep helping me without losing context. Use these sections:\n" +
	"1. My requests and intent: everything I asked for, in detail.\n" +
	"2. Key facts and results: concrete details found or produced (names, ids, numbers, dates, paths, " +
	"links, values from tool results) that may be needed later.\n" +
	"3. Decisions and preferences: what was decided, and my preferences and constraints.\n" +
	"4. Errors and fixes: what went wrong and how it was solved.\n" +
	"5. State of each task: for every task or project discussed, what is done, what is pending, " +
	"and any commitment you made.\n" +
	"6. Current work: what we were doing right before this summary.\n" +
	"7. Next step: what I expect next, if anything.\n" +
	"Be thorough with concrete details: do not drop numbers, names or ids. " +
	"Do not call any tool and do not continue the task: reply only with the summary."

// summarizeFork resends the turn's last request with compactionPrompt
// appended. It returns "" when there is no request or the call gives no usable
// summary (an error, an empty reply, a tool call), and the caller falls back to
// summarizeBatch. (seucaranguejo fork)
func (m *legacyContextManager) summarizeFork(
	ctx context.Context,
	agent *AgentInstance,
	sessionKey string,
	fork *compactionFork,
) string {
	if fork == nil || fork.provider == nil {
		return ""
	}
	messages := slices.Concat(fork.messages, []providers.Message{
		fork.reply,
		{Role: "user", Content: compactionPrompt},
	})
	if estimateCallTokens(messages, fork.tools, agent.MaxTokens) > agent.ContextWindow {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, forkSummaryTimeout)
	defer cancel()

	options := maps.Clone(fork.options)
	if options == nil {
		options = map[string]any{}
	}
	// Same body as the turn's call but for these: the cache key stays.
	options[llmRequestIDOption] = newLLMRequestID()
	options["temperature"] = summaryTemperature

	started := time.Now()
	resp, err := func() (*providers.LLMResponse, error) {
		m.al.activeRequestsInc()
		defer m.al.activeRequestsDec()
		return fork.provider.Chat(ctx, messages, fork.tools, fork.model, options)
	}()
	fields := map[string]any{
		"session_key": sessionKey,
		"model":       fork.model,
		"duration_ms": time.Since(started).Milliseconds(),
	}
	if err == nil {
		notifyBackgroundLLM(ctx, m.al, "summarize", fork.model, resp)
	}
	switch {
	case err != nil:
		fields["error"] = err.Error()
		logger.WarnCF("agent", "Cached summary failed; summarizing the old way", fields)
	case resp == nil || len(resp.ToolCalls) > 0 || strings.TrimSpace(resp.Content) == "":
		fields["tool_calls"] = resp != nil && len(resp.ToolCalls) > 0
		logger.WarnCF("agent", "Cached summary gave no summary; summarizing the old way", fields)
	default:
		if resp.Usage != nil {
			fields["prompt_tokens"] = resp.Usage.PromptTokens
			fields["cached_tokens"] = resp.Usage.CachedPromptTokens
			logger.InfoCF("agent", "Cached summary", fields)
		}
		return strings.TrimSpace(resp.Content)
	}
	return ""
}

func (m *legacyContextManager) findNearestUserMessage(messages []providers.Message, mid int) int {
	originalMid := mid

	for mid > 0 && messages[mid].Role != "user" {
		mid--
	}

	if messages[mid].Role == "user" {
		return mid
	}

	mid = originalMid
	for mid < len(messages) && messages[mid].Role != "user" {
		mid++
	}

	if mid < len(messages) {
		return mid
	}

	return originalMid
}

const summaryTemperature = 0.3

func (m *legacyContextManager) retryLLMCall(
	ctx context.Context,
	agent *AgentInstance,
	sessionKey string,
	prompt string,
	maxRetries int,
) (*providers.LLMResponse, error) {
	var resp *providers.LLMResponse
	var err error

	for attempt := 0; attempt < maxRetries; attempt++ {
		m.al.activeRequestsInc()
		resp, err = func() (*providers.LLMResponse, error) {
			defer m.al.activeRequestsDec()
			return agent.Provider.Chat(
				ctx,
				[]providers.Message{{Role: "user", Content: prompt}},
				nil,
				agent.Model,
				map[string]any{
					"max_tokens":       agent.MaxTokens,
					"temperature":      summaryTemperature,
					"prompt_cache_key": promptCacheKeyForSession(sessionKey, "summarize"),
				},
			)
		}()

		// Out-of-pipeline call: report usage so summarization cost is metered.
		if err == nil {
			notifyBackgroundLLM(ctx, m.al, "summarize", agent.Model, resp)
		}

		if err == nil && resp != nil && resp.Content != "" {
			return resp, nil
		}
		if attempt < maxRetries-1 {
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
	}

	return resp, err
}

func (m *legacyContextManager) summarizeBatch(
	ctx context.Context,
	agent *AgentInstance,
	sessionKey string,
	batch []providers.Message,
	existingSummary string,
) (string, error) {
	const (
		llmMaxRetries             = 3
		fallbackMinContentLength  = 200
		fallbackMaxContentPercent = 10
	)

	var sb strings.Builder
	sb.WriteString("Provide a concise summary of this conversation segment, preserving core context and key points.\n")
	if existingSummary != "" {
		sb.WriteString("Existing context: ")
		sb.WriteString(existingSummary)
		sb.WriteString("\n")
	}
	sb.WriteString("\nCONVERSATION:\n")
	for _, msg := range batch {
		fmt.Fprintf(&sb, "%s: %s\n", msg.Role, msg.Content)
	}
	prompt := sb.String()

	response, err := m.retryLLMCall(ctx, agent, sessionKey, prompt, llmMaxRetries)
	if err == nil && response.Content != "" {
		return strings.TrimSpace(response.Content), nil
	}

	var fallback strings.Builder
	fallback.WriteString("Conversation summary: ")
	for i, msg := range batch {
		if i > 0 {
			fallback.WriteString(" | ")
		}
		content := strings.TrimSpace(msg.Content)
		runes := []rune(content)
		if len(runes) == 0 {
			fallback.WriteString(fmt.Sprintf("%s: ", msg.Role))
			continue
		}

		keepLength := len(runes) * fallbackMaxContentPercent / 100
		if keepLength < fallbackMinContentLength {
			keepLength = fallbackMinContentLength
		}
		if keepLength > len(runes) {
			keepLength = len(runes)
		}

		content = string(runes[:keepLength])
		if keepLength < len(runes) {
			content += "..."
		}
		fallback.WriteString(fmt.Sprintf("%s: %s", msg.Role, content))
	}
	return fallback.String(), nil
}

func (m *legacyContextManager) estimateTokens(messages []providers.Message) int {
	total := 0
	for _, msg := range messages {
		total += EstimateMessageTokens(msg)
	}
	return total
}
