// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
	"github.com/sipeed/picoclaw/pkg/session"
	"github.com/sipeed/picoclaw/pkg/tools"
)

// promptCacheKeyForSession names the upstream cache partition of one session.
//
// A key that is ALREADY opaque passes through: hashing an sk_v1_ a second time
// only invents a second name for the same session, and that is how one logical
// session reached through a legacy alias and through its canonical key landed
// in two different partitions — BuildOpaqueSessionKey(alias) IS the canonical
// key, so leaving it alone makes the two converge.
//
// The digest is a pseudonym, not a redaction: it is an unsalted SHA-256 over a
// public alias template, so a low-entropy alias (an agent id plus a phone
// number) is brute-forceable. It is here to avoid shipping the raw alias, not
// to make the session unknowable.
func promptCacheKeyForSession(sessionKey, suffix string) string {
	opaque := strings.ToLower(strings.TrimSpace(sessionKey))
	if !session.IsOpaqueSessionKey(opaque) {
		opaque = session.BuildOpaqueSessionKey(opaque)
	}
	if opaque == "" {
		return ""
	}
	if suffix == "" {
		return opaque
	}
	return opaque + ":" + suffix
}

// promptCacheScope devolve a identidade que deve nomear a partição de cache
// deste turno: a sessão, salvo quando ela é sintética e por execução.
func (ts *turnState) promptCacheScope() string {
	if ts == nil {
		return ""
	}
	if escopo := strings.TrimSpace(ts.promptCacheScopeOverride); escopo != "" {
		return escopo
	}
	return promptCacheScopeForSession(ts.sessionKey)
}

// isCronRun reports whether this turn is a cron run or was spawned by one. A
// child turn is keyed "subturn-N", but it inherits the spawning turn's cache
// scope, which for a cron run is the job ("agent:cron-<job>").
func (ts *turnState) isCronRun() bool {
	if ts == nil {
		return false
	}
	return memory.IsCronRunSessionKey(ts.sessionKey) || memory.IsCronRunSessionKey(ts.promptCacheScope())
}

// promptCacheScopeForSession reduz uma chave de sessão POR EXECUÇÃO à
// identidade estável por trás dela.
//
// Um turno de cron carrega um uuid novo a cada tique (ver tools.cron: a sessão
// é descartável de propósito, o histórico não pode acumular entre execuções).
// Hashear essa chave daria uma partição de cache NOVA a cada 5 minutos, para
// sempre — e justamente nos prompts mais repetitivos do produto, o que é uma
// regressão contra o comportamento anterior, em que a chave era o id do agente.
// O job é o que se repete, então é ele que fica.
func promptCacheScopeForSession(sessionKey string) string {
	if !strings.HasPrefix(sessionKey, CronSessionPrefix) && !strings.HasPrefix(sessionKey, CronModelSessionPrefix) {
		return sessionKey
	}
	// O id do job também é um uuid, então cortar no primeiro "-" pegaria o job
	// pela metade: o que sai é o ÚLTIMO uuid, e só se ele for mesmo um uuid.
	const tamanhoUUID = 36
	if len(sessionKey) < tamanhoUUID+2 || sessionKey[len(sessionKey)-tamanhoUUID-1] != '-' {
		return sessionKey
	}
	if _, err := uuid.Parse(sessionKey[len(sessionKey)-tamanhoUUID:]); err != nil {
		return sessionKey
	}
	return sessionKey[:len(sessionKey)-tamanhoUUID-1]
}

// CallLLM performs an LLM call with fallback support, hook invocation, and retry logic.
// It handles PreLLM setup, the actual LLM invocation with retry, and AfterLLM processing.
// Returns Control indicating what the coordinator should do next.
// maxEmptyResponseRetries caps retries in a row for empty (no content, no tool
// calls) LLM responses. One retry recovers the transient reasoning-only glitch;
// more would just stall visibly silent turns. The count starts over once the
// model emits a real call: a provider's content filter can fire more than once
// on a long turn, and a turn-wide budget of one ended it on the second
// (prod, 2026-10-29).
const maxEmptyResponseRetries = 1

// providerRefused says the provider's safety layer stopped the call: a refusal
// in place of the answer (OpenAI ends it with "stop", Vercel ends Anthropic's
// with "content-filter"), or a content-filter finish alone. (seucaranguejo fork)
func providerRefused(resp *providers.LLMResponse) bool {
	return resp != nil && (resp.Refusal != "" ||
		resp.FinishReason == "content_filter" || resp.FinishReason == "content-filter")
}

// largeToolCount is where a turn's tools array is worth a warning: several
// OpenAI-compatible endpoints refuse more than 128 tools.
const largeToolCount = 100

// maxTruncatedToolCallRetries caps retries IN A ROW after the model answered
// with the tail of a tool call it failed to emit structurally. Same shape and
// same reasoning as maxEmptyResponseRetries: one retry clears the glitch, more
// would burn the tool budget re-rolling a model that cannot get there. The
// count starts over once the model emits a real call again: on long GLM turns
// the glitch comes back every few dozen iterations, and a turn-wide budget of
// one made the second occurrence end a 48-iteration turn with the fallback
// message (prod, 2026-10-09).
const maxTruncatedToolCallRetries = 1

// truncatedToolCallNudge tells the model what went wrong on the wire. Kept
// concrete (name the syntax it just used) because a vague "try again" reliably
// produces the same broken emission.
const truncatedToolCallNudge = "[System] Your last reply reached us as the tail of a tool call written out as text " +
	"(`<function=...><parameter=...>` or `<arg_key>...<arg_value>...` markup), not as a tool call — so nothing ran " +
	"and the user saw raw markup. " +
	"Re-issue that call using the tool-calling API. Do not describe the call, do not write the markup out, and do " +
	"not paste the arguments into your reply."

// maxInterruptedStreamRetries caps retries IN A ROW after a stream was cut
// before it finished; a real call resets it, as with
// maxTruncatedToolCallRetries.
const maxInterruptedStreamRetries = 1

// maxDegenerateResponseRetries caps same-turn retries after the model looped on
// one block. Same one-shot budget as its siblings: the reroll either breaks the
// cycle or the model is not going to answer this turn.
const maxDegenerateResponseRetries = 1

// degenerateResponseNudge points at the loop itself. Naming the failure beats a
// generic "be concise", which a model already stuck in a cycle ignores.
const degenerateResponseNudge = "[System] Your last reply got stuck repeating the same phrase over and over " +
	"instead of answering, and was discarded. Answer the question once, in your own words, and stop."

// reasoningCapNudge goes with the retry of a call that spent its whole output
// limit thinking. Resent unchanged, the request rerolls the same loop: prod,
// 2026-10-28, two calls of 32768 reasoning tokens in a row on GLM, the second
// a cycle of the same few hundred lines.
const reasoningCapNudge = "[System] Your last reply spent your whole output limit on internal reasoning and " +
	"never got to the answer, so nothing reached the user. Keep your reasoning short this time: do not enumerate " +
	"or brainstorm long lists in it, and write the answer to the user."

// keepWatchedReply puts a direct reply the person already watched being
// streamed into the turn's context and the session history, before the message
// they sent meanwhile. Dropped as a stale answer, as a reply nobody saw yet is,
// it vanished from the history the screen reloads, and the next call wrote it
// again without knowing it had. (seucaranguejo fork: the web joins what it
// sends during a reply into the running turn)
func (p *Pipeline) keepWatchedReply(turnCtx context.Context, ts *turnState, exec *turnExecution, content string) {
	msg := assistantReply(exec, content)
	exec.messages = append(exec.messages, msg)
	if !ts.opts.NoHistory {
		p.persistAssistantReply(turnCtx, ts, msg)
	}
}

func (p *Pipeline) CallLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	al := p.al
	maxMediaSize := p.Cfg.Agents.Defaults.GetMaxMediaSize()

	// Fresh streamed-output counter for this call so a hard-abort estimate below
	// reflects only what THIS call generated (non-streaming calls stay at 0).
	if ts != nil {
		ts.resetStreamedOutputRunes()
	}

	// PreLLM: resolve media refs (except on iteration 1 where user media is already resolved)
	if iteration > 1 {
		exec.messages = resolveMediaRefs(exec.messages, p.MediaStore, maxMediaSize, exec.currentTurnStart)
	}

	// PreLLM: graceful terminal handling
	exec.gracefulTerminal, _ = ts.gracefulInterruptRequested()

	// Deferred-tool visibility heal (seucaranguejo fork): every tool the
	// outgoing messages reference must be in the tools array. Discovery
	// promotions are in-memory, so a pod restart or TTL expiry could remove
	// MCP tools while the history is full of successful calls to them — the
	// model then "calls" a tool that isn't offered and (in streaming) returns
	// reasoning-only/empty completions, permanently killing the conversation.
	// Verified via A/B replay: with the referenced defs absent, glm-5.2
	// returned empty 6/6; with them present, it acted 48/48.
	ts.seedOfferedTools(ts.agent.Tools)
	selectedTool := selectedToolForTurn(turnCtx, ts.turnID)
	if selectedTool != "" {
		ts.offerTools([]string{selectedTool})
	}
	if _, restricted := tools.ExecutionPolicySkills(turnCtx); restricted {
		ts.offerTools(ts.profile.AllowedTools)
	}
	if referenced := toolCallNamesFromMessages(exec.messages); len(referenced) > 0 {
		ts.offerTools(referenced)
		referenced = slices.DeleteFunc(referenced, func(name string) bool { return name == selectedTool })
		if revived := ts.agent.Tools.EnsureVisible(referenced, discoveryPromoteTTL(p.Cfg)); len(revived) > 0 {
			logger.InfoCF("agent", "Re-promoted deferred tools referenced by session history",
				map[string]any{
					"agent_id":  ts.agent.ID,
					"iteration": iteration,
					"tools":     revived,
				})
		}
	}
	// Same heal (seucaranguejo fork) for tools the model named but hasn't called
	// yet. The turn's own set decides, as in reviveDiscoveredTools, and both
	// share one discovery page per turn: a text naming many tools would
	// otherwise add a page each round. With the page spent there is nothing
	// left to scan for.
	if len(ts.revivedTools) < maxRevivedDiscoveredTools {
		mentioned := mentionedMissingToolNames(exec.messages, ts.agent.Tools, ts.offeredToolSet())
		if mentioned = takeHealBudget(ts, mentioned); len(mentioned) > 0 {
			ts.agent.Tools.EnsureVisible(mentioned, discoveryPromoteTTL(p.Cfg))
			ts.offerTools(mentioned)
			logger.InfoCF("agent", "Offered deferred tools named by the model",
				map[string]any{
					"agent_id":  ts.agent.ID,
					"iteration": iteration,
					"tools":     mentioned,
				})
		}
	}

	exec.providerToolDefs = ts.agent.Tools.ToProviderDefsFor(ts.offeredToolSet())
	exec.providerToolDefs = filterToolsByTurnProfile(exec.providerToolDefs, ts.profile)
	// Tools that only some turns can use (seucaranguejo fork): the decision
	// reads the turn's context, which a hook cannot rewrite tools from, with
	// the turn's origin so OfferedIn can tell a subturn (IsSubTurn).
	exec.providerToolDefs = ts.agent.Tools.WithoutUnofferedTurnScoped(
		withToolTurnOrigin(turnCtx, ts), exec.providerToolDefs)
	exec.providerToolDefs = ts.withoutRetiredConnectors(exec.providerToolDefs)
	// The turn's set only grows (each search adds up to a page of tools), and
	// OpenAI-compatible endpoints reject requests with more than 128 tools.
	if n := len(exec.providerToolDefs); n > largeToolCount {
		logger.WarnCF("agent", "Turn is offering a large number of tools", map[string]any{
			"agent_id": ts.agent.ID, "iteration": iteration, "tools": n,
		})
	}

	// Native web search support
	webSearchEnabled := al.cfg.Tools.IsToolEnabled("web") && turnProfileToolAllowed(ts.profile, "web_search")
	exec.useNativeSearch = webSearchEnabled && al.cfg.Tools.Web.PreferNative &&
		func() bool {
			if ns, ok := exec.activeProvider.(providers.NativeSearchCapable); ok {
				return ns.SupportsNativeSearch()
			}
			return false
		}()
	if exec.useNativeSearch {
		filtered := make([]providers.ToolDefinition, 0, len(exec.providerToolDefs))
		for _, td := range exec.providerToolDefs {
			if td.Function.Name != "web_search" {
				filtered = append(filtered, td)
			}
		}
		exec.providerToolDefs = filtered
	}

	exec.callMessages = withElidedToolResults(exec.messages, exec.currentTurnStart, exec.elidedToolResults)
	// Turn-scoped nudges (tool-budget steering) ride along on every remaining
	// call of this turn but never enter exec.messages / session history — see
	// turnExecution.transientTurnMessages.
	if len(exec.transientTurnMessages) > 0 {
		exec.callMessages = append(
			append([]providers.Message(nil), exec.callMessages...),
			exec.transientTurnMessages...)
	}
	if exec.gracefulTerminal {
		exec.callMessages = append(append([]providers.Message(nil), exec.callMessages...), ts.interruptHintMessage())
		exec.providerToolDefs = nil
		ts.markGracefulTerminalUsed()
	}
	if provider := providerForTurn(ctx, ts.turnID); provider != nil {
		exec.activeProvider = provider
		exec.activeCandidates = nil
		exec.activeModel = provider.GetDefaultModel()
		exec.useNativeSearch = false
	} else if err := p.routeTurnModel(ctx, ts, exec); err != nil {
		return ControlBreak, err
	}

	requestID := newLLMRequestID()
	exec.llmOpts = map[string]any{
		"max_tokens":       ts.agent.MaxTokens,
		"temperature":      ts.agent.Temperature,
		"prompt_cache_key": promptCacheKeyForSession(ts.promptCacheScope(), ""),
		llmRequestIDOption: requestID,
	}
	if exec.useNativeSearch {
		exec.llmOpts["native_search"] = true
	}
	// Turno de cron pede raciocínio alto por OPÇÃO, não por uma entrada
	// dedicada na model_list. O routeCronModelTurn acima já garantiu que este
	// turno está no modelo de cron; aqui só ajustamos o corpo. (fork)
	if strings.HasPrefix(ts.sessionKey, CronModelSessionPrefix) {
		if effort := strings.TrimSpace(p.Cfg.Tools.Cron.ReasoningEffort); effort != "" {
			exec.llmOpts["reasoning_effort"] = effort
		}
	}
	applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)

	exec.llmModel = exec.activeModel
	nativeSearchBeforeHook := exec.useNativeSearch

	// BeforeLLM hook
	if p.Hooks != nil {
		llmReq, decision := p.Hooks.BeforeLLM(turnCtx, &LLMHookRequest{
			Meta:             ts.eventMeta("runTurn", "turn.llm.request"),
			Context:          cloneTurnContext(ts.turnCtx),
			Model:            exec.llmModel,
			Messages:         exec.callMessages,
			Tools:            exec.providerToolDefs,
			Options:          exec.llmOpts,
			GracefulTerminal: exec.gracefulTerminal,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmReq != nil {
				prevModel := exec.llmModel
				exec.llmModel = llmReq.Model
				exec.callMessages = llmReq.Messages
				exec.providerToolDefs = filterToolsByTurnProfile(llmReq.Tools, ts.profile)
				exec.llmOpts = llmReq.Options
				if strings.TrimSpace(exec.llmModel) != "" && exec.llmModel != prevModel {
					if err := p.applyBeforeLLMModelRewrite(ts, exec); err != nil {
						return ControlBreak, err
					}
					applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)
				}
			}
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}
	exec.useNativeSearch = webSearchEnabled && al.cfg.Tools.Web.PreferNative &&
		func() bool {
			if ns, ok := exec.activeProvider.(providers.NativeSearchCapable); ok {
				return ns.SupportsNativeSearch()
			}
			return false
		}()
	if nativeSearchBeforeHook && !exec.useNativeSearch {
		exec.providerToolDefs = restoreToolDefinition(
			exec.providerToolDefs,
			filterToolsByTurnProfile(ts.agent.Tools.ToProviderDefs(), ts.profile),
			"web_search",
		)
	}
	if exec.useNativeSearch {
		exec.providerToolDefs = filterClientWebSearch(exec.providerToolDefs)
		if exec.llmOpts == nil {
			exec.llmOpts = make(map[string]any)
		}
		exec.llmOpts["native_search"] = true
	} else {
		delete(exec.llmOpts, "native_search")
	}

	// A turn whose channel renders tool cards offers every tool the progress
	// title, after the hooks so none drops it; other turns keep the schemas,
	// and the prompt cache, they have. (seucaranguejo fork — MST-957)
	if ts.toolEvents {
		exec.providerToolDefs = tools.WithProgressTitle(exec.providerToolDefs)
	}

	exec.llmRequestID = requestIDFromOptions(exec.llmOpts)

	al.emitEvent(
		runtimeevents.KindAgentLLMRequest,
		ts.eventMeta("runTurn", "turn.llm.request"),
		LLMRequestPayload{
			Model:         exec.llmModel,
			MessagesCount: len(exec.callMessages),
			ToolsCount:    len(exec.providerToolDefs),
			MaxTokens:     ts.agent.MaxTokens,
			Temperature:   ts.agent.Temperature,
			RequestID:     requestID,
		},
	)

	logger.DebugCF("agent", "LLM request",
		map[string]any{
			"agent_id":          ts.agent.ID,
			"iteration":         iteration,
			"model":             exec.llmModel,
			"messages_count":    len(exec.callMessages),
			"tools_count":       len(exec.providerToolDefs),
			"max_tokens":        ts.agent.MaxTokens,
			"temperature":       ts.agent.Temperature,
			"system_prompt_len": len(exec.callMessages[0].Content),
		})
	logger.DebugCF("agent", "Full LLM request",
		map[string]any{
			"iteration":     iteration,
			"messages_json": formatMessagesForLog(exec.callMessages),
			"tools_json":    formatToolsForLog(exec.providerToolDefs),
		})

	// LLM call closure with fallback support
	callLLM := func(
		messagesForCall []providers.Message,
		toolDefsForCall []providers.ToolDefinition,
	) (*providers.LLMResponse, error) {
		providerCtx, providerCancel := context.WithCancel(turnCtx)
		ts.setProviderCancel(providerCancel)
		defer func() {
			providerCancel()
			ts.clearProviderCancel(providerCancel)
		}()

		al.activeRequestsInc()
		defer al.activeRequestsDec()
		exec.servedModel = exec.activeModel

		if response, handled, streamErr := p.tryConfiguredStreamingLLM(
			providerCtx,
			ts,
			exec,
			messagesForCall,
			toolDefsForCall,
		); handled {
			return response, streamErr
		}

		runCandidate := func(
			ctx context.Context,
			candidate providers.FallbackCandidate,
		) (*providers.LLMResponse, error) {
			candidateProvider, err := providerForFallbackCandidate(
				ts.agent,
				exec.activeProvider,
				exec.activeCandidates,
				candidate,
			)
			if err != nil {
				return nil, err
			}
			callOpts := shallowCloneLLMOptions(exec.llmOpts)
			delete(callOpts, "thinking_level")
			candidateTools := toolDefsForCall
			candidateNativeSearch := webSearchEnabled && al.cfg.Tools.Web.PreferNative &&
				func() bool {
					if ns, ok := candidateProvider.(providers.NativeSearchCapable); ok {
						return ns.SupportsNativeSearch()
					}
					return false
				}()
			if candidateNativeSearch {
				candidateTools = filterClientWebSearch(candidateTools)
				callOpts["native_search"] = true
			} else {
				delete(callOpts, "native_search")
				if exec.useNativeSearch {
					candidateTools = restoreToolDefinition(
						candidateTools,
						filterToolsByTurnProfile(ts.agent.Tools.ToProviderDefs(), ts.profile),
						"web_search",
					)
					// The registry's web_search comes without the progress
					// title the other tools of a card turn have; the ones
					// that have it stay as they are. (seucaranguejo fork — MST-957)
					if ts.toolEvents {
						candidateTools = tools.WithProgressTitle(candidateTools)
					}
				}
			}
			candidateCfg := resolveActiveModelConfig(
				p.Cfg,
				ts.agent.Workspace,
				[]providers.FallbackCandidate{candidate},
				candidate.Model,
				p.Cfg.Agents.Defaults.Provider,
			)
			candidateThinking := thinkingSettingsFromModelConfig(candidateCfg)
			applyThinkingOption(callOpts, candidateProvider, candidateThinking, true, ts.agent.ID)
			exec.suppressReasoning = shouldSuppressReasoningFor(candidateThinking)
			return candidateProvider.Chat(ctx, messagesForCall, candidateTools, candidate.Model, callOpts)
		}

		if len(exec.activeCandidates) > 1 && p.Fallback != nil {
			var (
				fbResult *providers.FallbackResult
				fbErr    error
			)
			if hasMediaRefs(messagesForCall) {
				fbResult, fbErr = p.Fallback.ExecuteImageCandidate(
					providerCtx,
					exec.activeCandidates,
					func(ctx context.Context, candidate providers.FallbackCandidate) (*providers.LLMResponse, error) {
						return runCandidate(ctx, candidate)
					},
				)
			} else {
				fbResult, fbErr = p.Fallback.ExecuteCandidate(
					providerCtx,
					exec.activeCandidates,
					runCandidate,
				)
			}
			if fbErr != nil {
				return nil, fbErr
			}
			if fbResult.Provider != "" && len(fbResult.Attempts) > 0 {
				logger.InfoCF(
					"agent",
					fmt.Sprintf("Fallback: succeeded with %s/%s after %d attempts",
						fbResult.Provider, fbResult.Model, len(fbResult.Attempts)+1),
					map[string]any{"agent_id": ts.agent.ID, "iteration": iteration},
				)
			}
			exec.servedModel = ""
			for _, candidate := range exec.activeCandidates {
				if candidate.StableKey() != fbResult.IdentityKey {
					continue
				}
				exec.servedModel = candidate.Model
				exec.llmModelName = resolvedCandidateModelName(
					[]providers.FallbackCandidate{candidate},
					exec.llmModelName,
				)
				break
			}
			return fbResult.Response, nil
		}
		return exec.activeProvider.Chat(providerCtx, messagesForCall, toolDefsForCall, exec.llmModel, exec.llmOpts)
	}

	// Retry loop
	var err error
	maxRetries := p.Cfg.Agents.Defaults.MaxLLMRetries
	if maxRetries <= 0 {
		maxRetries = 2
	}
	backoffSecs := p.Cfg.Agents.Defaults.LLMRetryBackoffSecs
	if backoffSecs <= 0 {
		backoffSecs = 2
	}
	// Set once this call learned that its model cannot read the images the
	// vision model left raw; a context rebuild brings them back. (fork)
	imagesUnreadable := false
	// callView is what a context rebuild actually sends: the rebuild resolves
	// images again, raw, but the model was picked for the described call and
	// may already have shown it cannot read the rest. The guard and the trim
	// measure through it, so a description longer than the raw image's
	// estimate still makes room for itself. (seucaranguejo fork)
	callView := func(messages []providers.Message) []providers.Message {
		messages = p.withKnownImageText(ts, exec, messages)
		if imagesUnreadable {
			messages, _ = stripImages(messages, imageNotSeenNote)
		}
		return messages
	}
	// Delegation only reaches the current turn's images: an image the turn
	// already settled stays settled wherever it sits, once the model is picked.
	exec.callMessages = p.withKnownImageText(ts, exec, exec.callMessages)
	// contextRefusals counts this call's context-window refusals; retry also
	// counts the transient ones (429, 5xx) before them.
	contextRefusals := 0
	// The gateway keys idempotency on the request id: an attempt that reuses it
	// is read as the call before it, and refused once the body changed. Each
	// failure picks the id of the attempt after it, which the retry event names.
	nextRequestID := ""
	modelReplaced := false
	emitRetry := func(attempt int, reason string, backoff time.Duration) {
		al.emitEvent(runtimeevents.KindAgentLLMRetry, ts.eventMeta("runTurn", "turn.llm.retry"), LLMRetryPayload{
			Attempt:    attempt,
			MaxRetries: maxRetries,
			Reason:     reason,
			Error:      err.Error(),
			Backoff:    backoff,
			RequestID:  nextRequestID,
		})
	}
	// The image retries resend the call with other messages, outside the retry
	// budget. (seucaranguejo fork)
	resendWith := func(attempt int, reason, warning string, messages []providers.Message) {
		emitRetry(attempt, reason, 0)
		logger.WarnCF("agent", warning, map[string]any{
			"agent_id":   ts.agent.ID,
			"model_name": exec.llmModelName,
			"error":      err.Error(),
		})
		exec.callMessages = messages
	}
	for retry := 0; retry <= maxRetries; retry++ {
		if nextRequestID != "" {
			exec.llmOpts, exec.llmRequestID = optsWithRequestID(exec.llmOpts, nextRequestID), nextRequestID
		}
		exec.response, err = callLLM(exec.callMessages, exec.providerToolDefs)
		if err == nil {
			break
		}
		nextRequestID = newLLMRequestID()
		if ts.hardAbortRequested() && errors.Is(err, context.Canceled) {
			// The gateway bills the tokens generated before the steer/cancel, but
			// this call returns context.Canceled and never reaches the AfterLLM
			// hook below — so without this it is invisible in usage_events. Meter
			// it with an estimate (see reportAbortedStreamUsage).
			p.reportAbortedStreamUsage(turnCtx, ts, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
		if isConfiguredStreamingVisibleError(err) {
			break
		}

		if !modelReplaced && turnCtx.Err() == nil && hasSmartFallback(err) {
			changed, switchErr := p.fallbackToSmart(turnCtx, ts, exec)
			if switchErr != nil {
				err = switchErr
				break
			}
			if changed {
				modelReplaced = true
				// The flash may not be on VisionModels: the raw images go
				// through the routing again before it gets them.
				// (seucaranguejo fork)
				if exec.directImages {
					if rerouteErr := p.rerouteTurnModel(turnCtx, ts, exec); rerouteErr != nil {
						err = rerouteErr
						break
					}
					exec.callMessages = callView(exec.callMessages)
				}
				retry--
				continue
			}
		}

		if exec.directImages && !exec.directImagesRefused && isRawImageRefusal(err) {
			// VisionModels said this model reads these images, and it refused
			// them: the turn goes the way it would without the list from here
			// on, this call included, to the description or the vision model.
			// Before the invalid-image check, which would settle the images
			// unread without asking the vision model. The memo also settles a
			// copy of an image in the history. Still on the same model with the
			// current turn's images raw, the call goes on below, as it would
			// without the list; another image of the history is not this
			// decision's. (seucaranguejo fork)
			exec.directImagesRefused = true
			from := exec.activeModel
			if rerouteErr := p.rerouteTurnModel(turnCtx, ts, exec); rerouteErr != nil {
				err = rerouteErr
				break
			}
			if resend := callView(exec.callMessages); exec.activeModel != from ||
				!hasRawImages(currentTurnMessages(resend, exec.currentTurnStart)) {
				resendWith(
					retry+1,
					"vision_unsupported",
					"Model declared to read images refused them; routing them as without the list",
					resend,
				)
				retry--
				continue
			}
		}

		if isInvalidImageError(err) {
			// A bad image, not a model without eyes: delegation reads the memo,
			// so the rest of the turn sends the note instead, to any model.
			// Outside the retry budget, like the case below. (seucaranguejo fork)
			if withNote, marked := markImagesUnreadable(exec, exec.callMessages); marked {
				resendWith(retry+1, "invalid_image",
					"Provider refused an image as invalid; leaving it out for the rest of the turn", withNote)
				retry--
				continue
			}
		}

		if hasMediaRefs(exec.callMessages) && isVisionUnsupportedError(err) {
			onImageModel := len(ts.agent.ImageCandidates) > 0 &&
				sameCandidateSet(exec.activeCandidates, ts.agent.ImageCandidates)
			// With a vision model configured, a raw image can still reach another
			// model: one the vision model could not take for a moment, or an
			// inline image from an earlier turn, which delegation never sees. The
			// config does not say which models read images, so this is where we
			// learn it: answer without them instead of ending the turn, as
			// askSideQuestion does. Once per call, and outside the retry budget,
			// which belongs to the provider errors below. (seucaranguejo fork)
			withoutImages, stripped := stripImages(exec.callMessages, imageNotSeenNote)
			if stripped && !imagesUnreadable && len(ts.agent.ImageCandidates) > 0 && !onImageModel {
				resendWith(retry+1, "vision_unsupported",
					"Model cannot read images; retrying the call without them", withoutImages)
				imagesUnreadable = true
				retry--
				continue
			}
			return ControlBreak, visionUnsupportedModelError(
				exec.llmModelName,
				onImageModel,
				len(ts.agent.ImageCandidates) > 0,
			)
		}

		errMsg := strings.ToLower(err.Error())
		retryReason, isTransientError := transientLLMRetryReason(err)
		// See isSizeRefusal. (seucaranguejo fork)
		pastMeasuredWindow := estimateCallTokens(exec.callMessages, exec.providerToolDefs, ts.agent.MaxTokens) >
			ts.agent.refusalWindow(exec.activeModel, turnContextWindow(ts, exec), ts.agent.MaxTokens)
		isContextError := !isTransientError && (isSizeRefusal(err, pastMeasuredWindow) ||
			strings.Contains(errMsg, "context_length_exceeded") ||
			strings.Contains(errMsg, "context window") ||
			strings.Contains(errMsg, "context_window") ||
			strings.Contains(errMsg, "maximum context length") ||
			strings.Contains(errMsg, "token limit") ||
			strings.Contains(errMsg, "too many tokens") ||
			strings.Contains(errMsg, "max_tokens") ||
			strings.Contains(errMsg, "invalidparameter") ||
			strings.Contains(errMsg, "prompt is too long") ||
			// zai/glm vision models (glm-4.6v) return this when the prompt exceeds
			// their 128K window — must classify as a context error so the compaction
			// retry (which then trims to the image model's window) kicks in instead
			// of failing. (seucaranguejo fork)
			strings.Contains(errMsg, "exceeds max length") ||
			strings.Contains(errMsg, "request too large"))

		if isTransientError && retry < maxRetries {
			backoff := time.Duration(retry+1) * time.Duration(backoffSecs) * time.Second
			emitRetry(retry+1, retryReason, backoff)
			logger.WarnCF("agent", "Transient LLM error, retrying after backoff", map[string]any{
				"error":   err.Error(),
				"reason":  retryReason,
				"retry":   retry,
				"backoff": backoff.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, backoff); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				err = sleepErr
				break
			}
			continue
		}

		if isContextError && retry < maxRetries && !ts.opts.NoHistory {
			emitRetry(retry+1, "context_limit", 0)
			logger.WarnCF(
				"agent",
				"Context window error detected, attempting compression",
				map[string]any{
					"error": err.Error(),
					"retry": retry,
				},
			)

			// Guard: when even an empty-history prompt (system + summary +
			// active turn + tool defs + output reserve) exceeds the local
			// budget, dropping persisted history cannot fix the overflow —
			// it would permanently destroy conversation data for nothing.
			// Skip the destructive compaction and retry with only the
			// non-destructive in-request trim below. See compactionCanHelp.
			guardSkills := ts.activeSkills
			if ts.agent.ContextBuilder != nil {
				guardSkills = ts.agent.ContextBuilder.ResolveActiveSkillsForLoop(ts.activeSkills, ts.opts.Loop)
			}
			// Compact/trim to the model actually serving this turn: a media turn
			// routed to the small-context vision model needs its (128K) budget, not
			// the main model's 1M, or the retry never trims enough and 400s again.
			effectiveCW := ts.agent.calibratedWindow(exec.activeModel, turnContextWindow(ts, exec), ts.agent.MaxTokens)
			if learned := exec.learnedContextWindow(); learned > 0 {
				effectiveCW = min(effectiveCW, learned)
			}
			// The upstream refused, again, a call our estimate says fits: its
			// tokenizer counts this content heavier (dense JSON, URLs). Measured
			// against the nominal window, the guard, the trim and the elision
			// below would all find the call fitting and send it unchanged once
			// more. A first refusal is retried as is: it may not be about size.
			// (seucaranguejo fork)
			contextRefusals++
			if sent := estimateCallTokens(
				exec.callMessages, exec.providerToolDefs, ts.agent.MaxTokens,
			); contextRefusals > 1 && sent <= effectiveCW {
				lowered := sent * refusedCallWindowNum / refusedCallWindowDen
				exec.learnContextWindow(lowered)
				logger.WarnCF("agent", "Upstream refused a call the estimate says fits; lowering the turn's window",
					map[string]any{
						"session_key":      ts.sessionKey,
						"model":            exec.llmModelName,
						"estimated_tokens": sent,
						"window":           effectiveCW,
						"lowered_to":       lowered,
					})
				effectiveCW = lowered
			}
			// exec.history is read when the turn starts and lacks what the turn
			// persisted since, its tool results above all. Measured on it, the
			// active turn looked like the user message alone: the guard let the
			// compaction run, and it dropped older history (or, with nothing
			// older, the turn's own tool results) without making the call fit.
			// (seucaranguejo fork)
			historyRead := p.reassembleHistory(ctx, ts, exec, effectiveCW)
			persisted := ts.persistedMessagesSnapshot()
			guardStable, guardTail := splitHistoryForActiveTurn(exec.history, persisted)
			guardElisions := exec.elisionsAt(len(persisted) - len(guardTail))
			guardTurnLen := len(foldSelfDeliveries(guardTail))
			guardBuild := func(trimmedHistory []providers.Message) []providers.Message {
				fullHistory := append(append([]providers.Message(nil), trimmedHistory...), guardTail...)
				req := promptBuildRequestForTurn(ts, fullHistory, exec.summary, "", nil, p.Cfg)
				req.ActiveSkills = append([]string(nil), guardSkills...)
				rebuilt := ts.agent.ContextBuilder.BuildMessagesFromPrompt(req)
				rebuilt = callView(resolveMediaRefs(rebuilt, p.MediaStore, maxMediaSize, len(rebuilt)-guardTurnLen))
				return withElidedToolResults(rebuilt, len(rebuilt)-guardTurnLen, guardElisions)
			}
			budget := callBudget{window: effectiveCW, toolDefs: exec.providerToolDefs, maxTokens: ts.agent.MaxTokens}
			compacted := false
			guard := compactionGuard{historyRead: historyRead, stable: guardStable, build: guardBuild, budget: budget}
			if reason := guard.skipReason(); reason != "" {
				logger.WarnCF("agent",
					"Context error retry: "+reason+" — skipping destructive compaction",
					map[string]any{
						"session_key":    ts.sessionKey,
						"retry":          retry,
						"context_window": effectiveCW,
						"max_tokens":     ts.agent.MaxTokens,
						"tool_defs":      len(exec.providerToolDefs),
					})
			} else {
				// A text here read as an error from the bot: only the web gets a
				// signal, shown as the turn's state; other channels get nothing.
				// (seucaranguejo fork)
				if retry == 0 && ts.channel == "grpc" && ts.opts.AllowInterimPicoPublish {
					al.bus.PublishOutbound(ctx, outboundMessageForTurnWithOptions(
						ts, "", outboundTurnMessageOptions{kind: messageKindContextCompress},
					))
				}

				if compactErr := p.ContextManager.Compact(ctx, &CompactRequest{
					SessionKey:    ts.sessionKey,
					Reason:        ContextCompressReasonRetry,
					Budget:        effectiveCW,
					ProtectedTail: len(guardTail),
				}); compactErr != nil {
					logger.WarnCF("agent", "Context overflow compact failed", map[string]any{
						"session_key": ts.sessionKey,
						"error":       compactErr.Error(),
					})
				}
				compacted = true
			}
			ts.refreshRestorePointFromSession(ts.agent)
			if compacted {
				p.reassembleHistory(ctx, ts, exec, effectiveCW)
			}
			contextualSkills := ts.activeSkills
			if ts.agent.ContextBuilder != nil {
				contextualSkills = ts.agent.ContextBuilder.ResolveActiveSkillsForLoop(ts.activeSkills, ts.opts.Loop)
			}
			ts.recordSkillContextSnapshot(skillContextTriggerContextRetryRebuild, contextualSkills)
			persisted = ts.persistedMessagesSnapshot()
			stableHistory, protectedTurnTail := splitHistoryForActiveTurn(exec.history, persisted)
			tailStart := len(persisted) - len(protectedTurnTail)
			// The built call joins each send of the turn's own script to the
			// result before it: the turn's start and its elisions count in
			// callTail, not in the stored tail. (seucaranguejo fork — see
			// self_delivery.go)
			callTail := foldSelfDeliveries(protectedTurnTail)
			exec.elidedToolResults, exec.elisionsTailStart = exec.elisionsAt(tailStart), tailStart
			buildMessages := func(trimmedHistory []providers.Message) []providers.Message {
				fullHistory := append(append([]providers.Message(nil), trimmedHistory...), protectedTurnTail...)
				rebuildPromptReq := promptBuildRequestForTurn(ts, fullHistory, exec.summary, "", nil, p.Cfg)
				rebuildPromptReq.ActiveSkills = append([]string(nil), contextualSkills...)
				rebuilt := ts.agent.ContextBuilder.BuildMessagesFromPrompt(rebuildPromptReq)
				return resolveMediaRefs(
					rebuilt,
					p.MediaStore,
					maxMediaSize,
					len(rebuilt)-len(callTail),
				)
			}
			originalHistoryCount := len(exec.history)
			// buildCall is what this call sends, composed as at the top of
			// CallLLM: elisions, then the turn's nudges, then the wrap-up hint.
			buildCall := func(trimmedHistory []providers.Message, elided turnElisions) []providers.Message {
				rebuilt := callView(buildMessages(trimmedHistory))
				rebuilt = withElidedToolResults(rebuilt, len(rebuilt)-len(callTail), elided)
				rebuilt = append(append([]providers.Message(nil), rebuilt...), exec.transientTurnMessages...)
				if exec.gracefulTerminal {
					rebuilt = append(rebuilt, ts.interruptHintMessage())
				}
				return rebuilt
			}
			var fit bool
			var trimmedStableHistory []providers.Message
			trimmedStableHistory, exec.callMessages, fit = trimHistory(
				stableHistory,
				func(trimmedHistory []providers.Message) []providers.Message {
					return buildCall(trimmedHistory, exec.elidedToolResults)
				},
				budget,
				0,
			)
			if !fit {
				// Even the active turn alone is past the window: notes stand in
				// for its earliest tool results rather than fail the turn.
				// (seucaranguejo fork)
				history, call, elided, ok := fitTurnByElision(activeTurn{
					stable:       stableHistory,
					messages:     callTail,
					elided:       exec.elidedToolResults,
					savedOutputs: ts.savedToolOutputsSnapshot(),
					save:         func(content string) string { return saveElidedResult(ts, content) },
				}, budget, buildCall)
				if ok {
					logger.WarnCF("agent", "Elided earlier tool results of the active turn to fit the context window",
						map[string]any{
							"session_key":    ts.sessionKey,
							"retry":          retry,
							"newly_elided":   len(elided) - len(exec.elidedToolResults),
							"elided_total":   len(elided),
							"history_msgs":   len(history),
							"context_window": effectiveCW,
						})
					trimmedStableHistory, exec.callMessages, exec.elidedToolResults, fit = history, call, elided, true
				}
			}
			exec.history = append(trimmedStableHistory, protectedTurnTail...)
			exec.messages = buildMessages(trimmedStableHistory)
			exec.currentTurnStart = len(exec.messages) - len(callTail)
			if dropped := originalHistoryCount - len(exec.history); dropped > 0 {
				exec.historyTrimmed = true
				logger.WarnCF("agent", "Trimmed rebuilt history after context retry compaction", map[string]any{
					"session_key":     ts.sessionKey,
					"retry":           retry,
					"dropped_msgs":    dropped,
					"remaining_msgs":  len(exec.history),
					"context_window":  effectiveCW,
					"max_tokens":      ts.agent.MaxTokens,
					"still_overlimit": !fit,
				})
			} else if !fit {
				logger.WarnCF("agent", "Context still exceeds budget after retry compaction rebuild", map[string]any{
					"session_key":         ts.sessionKey,
					"retry":               retry,
					"history_msgs":        len(exec.history),
					"protected_turn_msgs": len(protectedTurnTail),
					"context_window":      effectiveCW,
					"max_tokens":          ts.agent.MaxTokens,
				})
			}
			if !fit {
				err = fmt.Errorf(
					"context window still exceeded after retry compaction; refusing to drop active turn messages: %w",
					err,
				)
				break
			}
			continue
		}
		break
	}

	if err != nil {
		al.emitEvent(
			runtimeevents.KindAgentError,
			ts.eventMeta("runTurn", "turn.error"),
			ErrorPayload{
				Stage:   "llm",
				Message: err.Error(),
			},
		)
		logger.ErrorCF("agent", "LLM call failed",
			map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"model":     exec.llmModel,
				"error":     err.Error(),
			})
		return ControlBreak, fmt.Errorf("LLM call failed after retries: %w", err)
	}

	// AfterLLM hook
	if p.Hooks != nil {
		llmResp, decision := p.Hooks.AfterLLM(turnCtx, &LLMHookResponse{
			Meta:     ts.eventMeta("runTurn", "turn.llm.response"),
			Context:  cloneTurnContext(ts.turnCtx),
			Model:    exec.llmModel,
			Response: exec.response,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	// Save finishReason and usage on the turn state. Use ts directly (the
	// authoritative turn state for this call) rather than a context lookup:
	// the raw ctx passed to CallLLM is not seeded with turnState (only turnCtx
	// is), so turnStateFromContext(ctx) returns nil here and silently dropped
	// both the finish reason and the per-turn token usage. ts is also exactly
	// what the streaming publisher reads via GetLastUsage at finalize.
	if ts != nil {
		ts.SetLastFinishReason(exec.response.FinishReason)
		if exec.response.Usage != nil {
			ts.SetLastUsage(exec.response.Usage)
		}
	}

	if exec.suppressReasoning {
		exec.response.Reasoning = ""
		exec.response.ReasoningContent = ""
		exec.response.ReasoningDetails = nil
	}
	reasoningContent := responseReasoningContent(exec.response)
	// The web gRPC gateway ("grpc") consumes the same structured interim
	// publishing as the native pico web channel so it can show reasoning and
	// tool calls live (seucaranguejo fork).
	structuredInterimChannel := ts.channel == "pico" || ts.channel == "grpc"
	shouldPublishPicoToolCallInterim := structuredInterimChannel && len(exec.response.ToolCalls) > 0
	// A channel that renders tool cards for this chat gets the tool_calls
	// message only: its reasoning and narration keep the path below.
	// (seucaranguejo fork — MST-957)
	shouldPublishToolCallsEvent := !structuredInterimChannel && ts.toolEvents && len(exec.response.ToolCalls) > 0
	if shouldPublishPicoToolCallInterim {
		// Pico tool-call turns publish their reasoning/content/tool summary as a
		// structured sequence after the tool-call payload is normalized below.
	} else if structuredInterimChannel && ts.parentTurnID != "" {
		// A subagent's thoughts are not the conversation's: the web shows its
		// steps under the subagent card. (seucaranguejo fork)
	} else if structuredInterimChannel {
		if exec.streamingPublisher != nil && exec.streamingPublisher.ReasoningPublished() {
			if err := exec.streamingPublisher.FinalizeReasoning(turnCtx, reasoningContent); err != nil {
				logger.WarnCF("agent", "Failed to finalize streamed pico reasoning", map[string]any{
					"channel": ts.channel,
					"chat_id": ts.chatID,
					"error":   err.Error(),
				})
			}
		} else {
			// Publish pico thoughts before the turn context is canceled at return time.
			// The async variant can race with turn teardown and intermittently drop the
			// thought message in CI even though the LLM produced reasoning content.
			al.publishPicoReasoning(turnCtx, reasoningContent, ts.chatID, ts.sessionKey, exec.llmModelName)
		}
	} else {
		go al.handleReasoning(
			turnCtx,
			reasoningContent,
			ts.channel,
			al.targetReasoningChannelID(ts.channel),
		)
	}
	al.emitEvent(
		runtimeevents.KindAgentLLMResponse,
		ts.eventMeta("runTurn", "turn.llm.response"),
		LLMResponsePayload{
			ContentLen:          len(exec.response.Content),
			ToolCalls:           len(exec.response.ToolCalls),
			HasReasoning:        exec.response.Reasoning != "" || exec.response.ReasoningContent != "",
			FinishReason:        exec.response.FinishReason,
			FinishReasonMissing: exec.response.FinishReasonMissing,
			StreamInterrupted:   exec.response.StreamInterrupted,
			CompletionTokens:    responseCompletionTokens(exec.response),
			RequestID:           exec.response.ProviderRequestID,
			UpstreamID:          exec.response.UpstreamID,
			ResolvedProvider:    exec.response.ResolvedProvider,
		},
	)

	llmResponseFields := map[string]any{
		"agent_id":       ts.agent.ID,
		"iteration":      iteration,
		"content_chars":  len(exec.response.Content),
		"tool_calls":     len(exec.response.ToolCalls),
		"reasoning":      exec.response.Reasoning,
		"target_channel": al.targetReasoningChannelID(ts.channel),
		"channel":        ts.channel,
	}
	if exec.response.Usage != nil {
		llmResponseFields["prompt_tokens"] = exec.response.Usage.PromptTokens
		llmResponseFields["completion_tokens"] = exec.response.Usage.CompletionTokens
		llmResponseFields["total_tokens"] = exec.response.Usage.TotalTokens
		ts.agent.recordPromptTokens(
			exec.servedModel,
			turnContextWindow(ts, exec),
			exec.callMessages,
			exec.providerToolDefs,
			exec.response.Usage.PromptTokens,
		)
	}
	logger.DebugCF("agent", "LLM response", llmResponseFields)

	// The output-cap nudge rides on the one empty-response retry only. Whatever
	// that retry brought back, "your last reply" now means another reply, and the
	// turn can still send more calls (steering, or a retry from a guard below).
	if exec.emptyResponseRetries > 0 {
		exec.transientTurnMessages = withoutTransientMessage(exec.transientTurnMessages, reasoningCapNudge)
	}

	// A completion that ends in the same block over and over is a generation
	// loop: the model stopped answering and spent the rest of its budget on one
	// phrase. Reported on greenhouse (2026-09-07) as a wall of "princípios de
	// interação com IA /" where an answer should have been.
	//
	// Sits ahead of the no-tool-call split because the loop can happen either
	// way, and the existing loop detector is no help: it counts repeated TOOL
	// calls, not repetition inside one completion.
	if !exec.gracefulTerminal && looksDegenerate(exec.response.Content) {
		// A refusal on the last iteration has no retry to take: drop the text
		// below and end on the refusal notice. (seucaranguejo fork)
		if exec.degenerateResponseRetries < maxDegenerateResponseRetries &&
			!(ts.atIterationCap(iteration) && providerRefused(exec.response)) {
			exec.degenerateResponseRetries++
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.transientTurnMessages = append(exec.transientTurnMessages, providers.Message{
				Role:    "user",
				Content: degenerateResponseNudge,
			})
			logger.WarnCF("agent", "LLM response degenerated into a repeated block; retrying",
				map[string]any{
					"agent_id":      ts.agent.ID,
					"iteration":     iteration,
					"retry":         exec.degenerateResponseRetries,
					"content_chars": len(exec.response.Content),
				})
			return ControlContinue, nil
		}
		// Out of retries: drop the wall of text so it is neither shown nor
		// persisted. The empty-response guard below would otherwise read the
		// blanked content as the reasoning-only glitch and spend another call
		// re-rolling a model that already looped twice, so retire its budget too
		// and let DefaultResponse close the turn.
		logger.WarnCF("agent", "LLM kept degenerating into a repeated block; dropping the text",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"content_chars": len(exec.response.Content),
			})
		exec.response.Content = ""
		exec.emptyResponseRetries = maxEmptyResponseRetries
	}

	// A call the provider's filter stopped asks to run nothing: its tool calls
	// are dropped, and it goes the no-tool-call way, to the refusal notice.
	// (seucaranguejo fork)
	if len(exec.response.ToolCalls) > 0 && providerRefused(exec.response) {
		logger.WarnCF("agent", "Provider's safety layer stopped a call with tool calls; not running them",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"tool_calls":    len(exec.response.ToolCalls),
				"finish_reason": exec.response.FinishReason,
			})
		exec.response.ToolCalls = nil
	}

	// The external caller owns the reply; this turn only records its tool execution.
	if len(exec.response.ToolCalls) == 0 && providerForTurn(turnCtx, ts.turnID) != nil {
		cancelConfiguredStreamingLLM(turnCtx, exec)
		return ControlBreak, nil
	}

	// No-tool-call path: steering check and direct response
	if len(exec.response.ToolCalls) == 0 || exec.gracefulTerminal {
		responseContent := exec.response.Content
		if steerMsgs := al.steeringForLiveTurn(turnCtx, ts.sessionKey); len(steerMsgs) > 0 {
			// What the guards below keep out of the session stays out of it,
			// watched or not: a cut reply and a call written as markup. A reply
			// that only announced a step stays: the person read it, and the
			// turn goes on with what they sent. (seucaranguejo fork)
			kept := exec.streamingPublishedContent && responseContent != "" &&
				!exec.response.StreamInterrupted &&
				!protocoltypes.LooksLikeTruncatedToolCall(responseContent)
			if kept {
				// Flush, not just cancel, as the tool-call path does below: the
				// throttled stream may not have pushed the tail being read.
				if err := finalizeConfiguredStreamingLLM(turnCtx, ts, exec, responseContent, nil); err != nil {
					logger.WarnCF("agent", "Failed to flush the watched reply before the steering message",
						map[string]any{
							"agent_id": ts.agent.ID,
							"channel":  ts.channel,
							"error":    err.Error(),
						})
				}
			}
			cancelConfiguredStreamingLLM(turnCtx, exec)
			if kept {
				p.keepWatchedReply(turnCtx, ts, exec, responseContent)
			}
			logger.InfoCF("agent", "Steering arrived after direct LLM response; continuing turn",
				map[string]any{
					"agent_id":       ts.agent.ID,
					"iteration":      iteration,
					"steering_count": len(steerMsgs),
					"reply_kept":     kept,
				})
			exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
			return ControlContinue, nil
		}

		// A stream cut before it finished hands over whatever text had arrived,
		// and without this the fragment ships as the answer: prod, 2026-10-15/16,
		// ~15 a day, each ending a turn mid-step while the gateway logged the
		// attempt as failed. Re-roll the call, like the guards below do after
		// visible output. Nothing is lost: the fragment never entered history,
		// and the retry goes out with a fresh request id.
		// A refusal is not re-rolled, cut or not. (seucaranguejo fork)
		if exec.response.StreamInterrupted && responseContent != "" && !exec.gracefulTerminal &&
			!ts.atIterationCap(iteration) && !providerRefused(exec.response) &&
			exec.interruptedStreamRetries < maxInterruptedStreamRetries {
			exec.interruptedStreamRetries++
			cancelConfiguredStreamingLLM(turnCtx, exec)
			logger.WarnCF("agent", "LLM stream was cut before it finished; retrying", map[string]any{
				"agent_id":          ts.agent.ID,
				"iteration":         iteration,
				"retry":             exec.interruptedStreamRetries,
				"content_chars":     len(responseContent),
				"request_id":        exec.response.ProviderRequestID,
				"upstream_id":       exec.response.UpstreamID,
				"resolved_provider": exec.response.ResolvedProvider,
			})
			return ControlContinue, nil
		}

		// The provider's safety layer stopped the call. A refusal in words is
		// given again on the same context: no retry. A bare content filter after
		// thinking passed on the retry in prod (2026-10-29), so it keeps its one
		// retry. Either way no reasoning is salvaged, and a turn that ends here
		// ends on the refusal notice, after the text if part of the answer came.
		// The log leaves the refusal's text out: a model's refusal can repeat
		// the request. (seucaranguejo fork)
		exec.providerRefused = providerRefused(exec.response)
		if exec.providerRefused {
			logger.WarnCF("agent", "Provider's safety layer stopped the call",
				map[string]any{
					"agent_id":          ts.agent.ID,
					"iteration":         iteration,
					"model":             exec.llmModelName,
					"resolved_provider": exec.response.ResolvedProvider,
					"finish_reason":     exec.response.FinishReason,
					"refusal_chars":     len(exec.response.Refusal),
					"content_chars":     len(responseContent),
					"request_id":        exec.response.ProviderRequestID,
					"upstream_id":       exec.response.UpstreamID,
				})
		}

		// A response with no content AND no tool calls gives the user the
		// "model returned an empty response" fallback. Observed in prod with
		// reasoning models (thinking emitted, zero visible text): retry the
		// call once before giving up — the glitch is rarely deterministic.
		// Never retry after streaming already delivered visible text (same
		// rule as the stream-error fallback): the user saw output, and a
		// retry would produce a duplicated answer. A filtered call at the
		// iteration cap is not retried: the loop would end on the tool-limit
		// notice instead of the refusal's.
		if responseContent == "" && !exec.gracefulTerminal &&
			!exec.streamingPublishedContent && exec.response.Refusal == "" &&
			!(exec.providerRefused && ts.atIterationCap(iteration)) &&
			exec.emptyResponseRetries < maxEmptyResponseRetries {
			exec.emptyResponseRetries++
			cancelConfiguredStreamingLLM(turnCtx, exec)
			p.reviveDiscoveredTools(ts, exec, iteration)
			outputCapHit := responseHitOutputCap(exec.response, ts.agent.MaxTokens)
			if outputCapHit {
				exec.transientTurnMessages = append(exec.transientTurnMessages, providers.Message{
					Role:    "user",
					Content: reasoningCapNudge,
				})
			}
			logger.WarnCF("agent", "LLM returned empty response (no content, no tool calls); retrying", map[string]any{
				"agent_id":               ts.agent.ID,
				"iteration":              iteration,
				"retry":                  exec.emptyResponseRetries,
				"has_reasoning":          exec.response.ReasoningContent != "" || exec.response.Reasoning != "",
				"finish_reason":          exec.response.FinishReason,
				"finish_reason_reported": !exec.response.FinishReasonMissing,
				"output_cap_hit":         outputCapHit,
				"completion_tokens":      responseCompletionTokens(exec.response),
				"request_id":             exec.response.ProviderRequestID,
				"upstream_id":            exec.response.UpstreamID,
				"resolved_provider":      exec.response.ResolvedProvider,
			})
			return ControlContinue, nil
		}

		// Retries exhausted and still no visible text: before falling back to
		// the synthetic error message, salvage the thinking as the reply.
		// Providers surface it either as reasoning_content (DeepSeek-style)
		// or reasoning (OpenRouter/AI-Gateway-style); check both.
		//
		// Not when the call stopped at the output limit or the provider's content
		// filter: that thinking was cut mid-thought and is no answer. In prod
		// (2026-10-28) it went out as a 73k-character loop of the same list, after
		// a 20-minute turn; on 2026-10-29, as half a sentence in English.
		if responseContent == "" && ts.channel != "pico" && !exec.providerRefused {
			switch {
			case responseHitOutputCap(exec.response, ts.agent.MaxTokens):
				logger.WarnCF(
					"agent",
					"LLM was cut off without answering; not using its reasoning as the reply",
					map[string]any{
						"agent_id":          ts.agent.ID,
						"iteration":         iteration,
						"finish_reason":     exec.response.FinishReason,
						"completion_tokens": responseCompletionTokens(exec.response),
						"reasoning_chars":   len(responseReasoningContent(exec.response)),
						"request_id":        exec.response.ProviderRequestID,
						"upstream_id":       exec.response.UpstreamID,
						"resolved_provider": exec.response.ResolvedProvider,
					},
				)
			// Nor in the main turn of an automation run: its answer is delivered
			// to the owner, and thinking is no answer to deliver. (seucaranguejo
			// fork — MST-795, adapted from picoclaw#128)
			case ts.isCronRunMainTurn() && responseReasoningContent(exec.response) != "":
				logger.WarnCF("agent", "Automation run answered only in reasoning; not using it as the reply",
					map[string]any{
						"agent_id":        ts.agent.ID,
						"iteration":       iteration,
						"reasoning_chars": len(responseReasoningContent(exec.response)),
						"request_id":      exec.response.ProviderRequestID,
					})
			case exec.response.ReasoningContent != "":
				responseContent = exec.response.ReasoningContent
			case exec.response.Reasoning != "":
				responseContent = exec.response.Reasoning
			}
		}

		// A provider that parsed a call can leave its closing tags after a
		// complete answer (`</parameter></invoke>`, DeepSeek's DSML closers): the
		// person would see them, the judge would read them, and the session would
		// keep them. The answer before them is the reply. (seucaranguejo fork)
		if stripped := protocoltypes.StripDanglingCallClosers(responseContent); stripped != responseContent {
			logger.WarnCF("agent", "LLM reply ended in tool-call closing tags it never opened; stripped them",
				map[string]any{
					"agent_id":       ts.agent.ID,
					"iteration":      iteration,
					"content_chars":  len(responseContent),
					"stripped_chars": len(responseContent) - len(stripped),
				})
			responseContent = stripped
		}

		// A reply that ENDS in pseudo-XML tool-call markup is a tool call the
		// model failed to emit structurally — the gateway's own parser matched
		// the opening `<tool_call><function=NAME>`, gave up, and forwarded the
		// remainder as text. The extractor cannot rescue this one: the name
		// went with the prefix, so there is nothing left to call.
		//
		// What matters is that it is NOT delivered as the answer. Persisted, a
		// turn like this teaches the model that writing calls out as prose is
		// what one does here, and the session degrades for good (the same
		// mechanism that made announce-and-stop turns self-reinforcing).
		if protocoltypes.LooksLikeTruncatedToolCall(responseContent) {
			// gracefulTerminal = o usuário interrompeu: as tool defs já foram
			// tiradas da request e o modelo foi mandado encerrar. Insistir numa
			// chamada aqui seria brigar com a interrupção. A call the provider's
			// filter cut is not retried either: it ends on the refusal notice.
			if !exec.gracefulTerminal && !exec.providerRefused &&
				exec.truncatedToolCallRetries < maxTruncatedToolCallRetries {
				exec.truncatedToolCallRetries++
				cancelConfiguredStreamingLLM(turnCtx, exec)
				// Transient, never persisted: it is a correction about THIS
				// emission, and a saved "do not write markup" note reads as a
				// standing instruction in every later turn.
				exec.transientTurnMessages = append(exec.transientTurnMessages, providers.Message{
					Role:    "user",
					Content: truncatedToolCallNudge,
				})
				logger.WarnCF("agent", "LLM answered with a truncated tool call written as text; retrying",
					map[string]any{
						"agent_id":      ts.agent.ID,
						"iteration":     iteration,
						"retry":         exec.truncatedToolCallRetries,
						"content_chars": len(responseContent),
					})
				return ControlContinue, nil
			}
			// Out of retries: drop it and let the coordinator's DefaultResponse
			// answer instead. That one is marked as fallback and stays out of
			// session history, which raw markup would not.
			logger.WarnCF("agent", "LLM kept answering with a truncated tool call; dropping the text",
				map[string]any{
					"agent_id":      ts.agent.ID,
					"iteration":     iteration,
					"content_chars": len(responseContent),
				})
			responseContent = ""
		}

		// A reply that ends the turn on a step it only announced — "deixa eu
		// abrir o artigo.", "Vou refazer com uma ideia visual melhor…", a report
		// introduced with a colon and nothing after it — leaves the person
		// waiting for work that never ran. The decision model reads it, in any
		// language, before or after the turn's tools ran; a regex of verbs and
		// exceptions kept retrying complete answers and dropping them. A reply
		// judged a promise goes back to the model once with a nudge; out of
		// retries, judged otherwise, or with no judge at all, it goes out as
		// it is. (seucaranguejo fork)
		//
		// gracefulTerminal is left alone: the user interrupted and the model was
		// told to wrap up. So are the tool-budget wrap-up, which told the model
		// to deliver, and the last iteration, where a retry would end the loop
		// with no content. So is a reply the provider's filter cut: it ends on
		// the refusal notice, and a retry would drop both.
		if !exec.gracefulTerminal && !exec.providerRefused && len(exec.providerToolDefs) > 0 &&
			strings.TrimSpace(responseContent) != "" {
			verdict := p.judgePromise(turnCtx, ts, exec, responseContent)
			fields := verdict.fields(map[string]any{
				"agent_id":           ts.agent.ID,
				"iteration":          iteration,
				"content_chars":      len(responseContent),
				"tool_ran_this_turn": exec.toolRanThisTurn,
			})
			switch {
			case verdict.err != nil:
				logger.WarnCF("agent", "Promise judge unavailable; delivering the reply", fields)
			case verdict.promised && exec.promiseRetries < maxPromiseRetries &&
				exec.promiseRetriesThisTurn < maxPromiseRetriesPerTurn &&
				!exec.wrapUpNudged && !ts.atIterationCap(iteration):
				exec.promiseRetries++
				exec.promiseRetriesThisTurn++
				cancelConfiguredStreamingLLM(turnCtx, exec)
				p.reviveDiscoveredTools(ts, exec, iteration)
				exec.promiseNudge = promiseNudge(responseContent)
				exec.transientTurnMessages = append(exec.transientTurnMessages, providers.Message{
					Role:    "user",
					Content: exec.promiseNudge,
				})
				fields["retry"] = exec.promiseRetries
				fields["turn_retries"] = exec.promiseRetriesThisTurn
				message := "LLM announced a tool call in prose and stopped; retrying"
				if exec.toolRanThisTurn {
					message = "LLM ended a reply on an unfinished step without a tool call; retrying"
				}
				logger.WarnCF("agent", message, fields)
				return ControlContinue, nil
			case verdict.promised:
				// One line per delivery, so the stops the guard gives up on can be
				// counted; the text stays out of the log.
				fields["retried"] = exec.promiseRetries > 0
				fields["turn_retries"] = exec.promiseRetriesThisTurn
				fields["model"] = exec.llmModelName
				fields["request_id"] = exec.response.ProviderRequestID
				logger.WarnCF("agent", "Final reply still promises a step that never ran; delivering it", fields)
			case verdict.model != "":
				// One line per reply the judge let through, with its probability, so a
				// missed promise can be told from a doubtful one; the text stays out.
				logger.InfoCF("agent", judgeLetThroughLine, fields)
			}
		}

		exec.finalContent = responseContent
		logger.InfoCF("agent", "LLM response without tool calls (direct answer)",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"content_chars": len(exec.finalContent),
				"finish_reason": exec.response.FinishReason,
				"request_id":    exec.response.ProviderRequestID,
			})
		return ControlBreak, nil
	}
	// Tool-call iteration: FLUSH the streamed narration before moving on — do
	// not just cancel. The web-side streamer throttles partial updates (rpc:
	// ~90ms/24 chars), so the tail of an intermediate narration ("…criar a
	// apresent") may never have been pushed; and the tool-call interim below
	// SKIPS re-publishing content that already streamed. Canceling here left
	// the narration bubble truncated mid-word forever. Finalize pushes the full
	// text (the streamer dedupes identical tails) — mirror of the
	// FinalizeReasoning flush above. Only when content actually streamed:
	// otherwise the interim publish below delivers the narration and a flush
	// here would duplicate it. (seucaranguejo fork)
	if exec.streamingPublisher != nil && exec.streamingPublisher.Published() {
		if err := finalizeConfiguredStreamingLLM(turnCtx, ts, exec, exec.response.Content, nil); err != nil {
			logger.WarnCF("agent", "Failed to flush streamed narration before tool calls", map[string]any{
				"agent_id": ts.agent.ID,
				"channel":  ts.channel,
				"error":    err.Error(),
			})
		}
	}
	cancelConfiguredStreamingLLM(turnCtx, exec)

	// Tool-call path: normalize and prepare for tool execution
	exec.normalizedToolCalls = make([]providers.ToolCall, 0, len(exec.response.ToolCalls))
	for _, tc := range exec.response.ToolCalls {
		exec.normalizedToolCalls = append(exec.normalizedToolCalls, providers.NormalizeToolCall(tc))
	}
	// (seucaranguejo fork — MST-957)
	exec.progressTitles = nil
	if ts.toolEvents {
		exec.normalizedToolCalls, exec.progressTitles = takeProgressTitles(ts.agent.Tools, exec.normalizedToolCalls)
	}

	toolNames := make([]string, 0, len(exec.normalizedToolCalls))
	for _, tc := range exec.normalizedToolCalls {
		toolNames = append(toolNames, tc.Name)
	}
	if exec.truncatedToolCallRetries > 0 {
		exec.truncatedToolCallRetries = 0
		exec.transientTurnMessages = withoutTransientMessage(exec.transientTurnMessages, truncatedToolCallNudge)
	}
	exec.interruptedStreamRetries = 0
	exec.emptyResponseRetries = 0
	// The promise nudge asked for the call that just arrived. Left in place, it
	// tells every later request of the turn to take the step now, the final
	// answer included.
	if exec.promiseRetries > 0 {
		exec.promiseRetries = 0
		exec.transientTurnMessages = withoutTransientMessage(exec.transientTurnMessages, exec.promiseNudge)
		exec.promiseNudge = ""
	}
	logger.InfoCF("agent", "LLM requested tool calls",
		map[string]any{
			"agent_id":  ts.agent.ID,
			"tools":     toolNames,
			"count":     len(exec.normalizedToolCalls),
			"iteration": iteration,
		})

	exec.allResponsesHandled = len(exec.normalizedToolCalls) > 0
	assistantMsg := providers.Message{
		Role:             "assistant",
		Content:          exec.response.Content,
		ModelName:        exec.llmModelName,
		ReasoningContent: reasoningContent,
		LLMCall:          llmCallRecord(exec.llmRequestID, exec.response),
		HistoryCallID:    exec.historyCallID,
	}
	for _, tc := range exec.normalizedToolCalls {
		argumentsJSON, _ := json.Marshal(tc.Arguments)
		toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
			exec.response,
			tc,
			exec.messages,
		)
		extraContent := tc.ExtraContent
		if strings.TrimSpace(toolFeedbackExplanation) != "" {
			if extraContent == nil {
				extraContent = &providers.ExtraContent{}
			}
			extraContent.ToolFeedbackExplanation = toolFeedbackExplanation
		}
		thoughtSignature := ""
		if tc.Function != nil {
			thoughtSignature = tc.Function.ThoughtSignature
		}
		assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, providers.ToolCall{
			ID:   tc.ID,
			Type: "function",
			Name: tc.Name,
			Function: &providers.FunctionCall{
				Name:             tc.Name,
				Arguments:        string(argumentsJSON),
				ThoughtSignature: thoughtSignature,
			},
			ExtraContent:     extraContent,
			ThoughtSignature: thoughtSignature,
		})
	}
	exec.messages = append(exec.messages, assistantMsg)
	if !ts.opts.NoHistory {
		ts.appendHistoryMessage(assistantMsg)
		ts.recordPersistedMessage(assistantMsg)
		ts.ingestMessage(turnCtx, al, assistantMsg)
	}
	if shouldPublishPicoToolCallInterim {
		contentStreamed := exec.streamingPublishedContent
		al.publishPicoToolCallInterim(
			turnCtx,
			ts,
			exec.llmModelName,
			reasoningContent,
			exec.response.Content,
			assistantMsg.ToolCalls,
			contentStreamed,
		)
	} else if shouldPublishToolCallsEvent {
		al.publishToolCallsEvent(turnCtx, ts, exec.llmModelName, assistantMsg.ToolCalls, exec.progressTitles)
	}

	return ControlToolLoop, nil
}

func restoreToolDefinition(
	current,
	available []providers.ToolDefinition,
	name string,
) []providers.ToolDefinition {
	for _, tool := range current {
		if strings.EqualFold(tool.Function.Name, name) {
			return current
		}
	}
	for _, tool := range available {
		if strings.EqualFold(tool.Function.Name, name) {
			return append(current, tool)
		}
	}
	return current
}

func (p *Pipeline) applyBeforeLLMModelRewrite(ts *turnState, exec *turnExecution) error {
	if p == nil || ts == nil || ts.agent == nil || exec == nil {
		return nil
	}
	rawModel := strings.TrimSpace(exec.llmModel)
	if rawModel == "" {
		return nil
	}

	defaultProvider := "openai"
	if p.Cfg != nil {
		if provider := strings.TrimSpace(p.Cfg.Agents.Defaults.Provider); provider != "" {
			defaultProvider = provider
		}
	}
	defaultProvider = effectiveDefaultProvider(defaultProvider)
	candidates := resolveModelCandidates(p.Cfg, defaultProvider, rawModel, nil)
	if len(candidates) == 0 {
		return fmt.Errorf("hook-selected model %q could not be resolved", rawModel)
	}
	candidate := candidates[0]
	provider := ts.agent.CandidateProviders[candidateProviderKey(candidate)]
	if provider == nil {
		if candidate.ConfigKey == "" && candidate.ConfigIndex == 0 {
			if len(exec.activeCandidates) > 0 &&
				providers.NormalizeProvider(exec.activeCandidates[0].Provider) !=
					providers.NormalizeProvider(candidate.Provider) {
				return fmt.Errorf("hook-selected model %q has no configured provider %q", rawModel, candidate.Provider)
			}
			provider = exec.activeProvider
		} else if len(exec.activeCandidates) > 0 &&
			providers.NormalizeProvider(exec.activeCandidates[0].Provider) ==
				providers.NormalizeProvider(candidate.Provider) &&
			candidateCanInheritProvider(p.Cfg, ts.agent.Workspace, candidate) {
			provider = exec.activeProvider
		} else {
			modelCfg, err := resolvedCandidateModelConfig(p.Cfg, candidate, ts.agent.Workspace)
			if err != nil {
				return fmt.Errorf("resolve hook-selected model %q: %w", rawModel, err)
			}
			factory := providers.CreateProviderFromConfig
			if p.al != nil && p.al.providerFactory != nil {
				factory = p.al.providerFactory
			}
			provider, _, err = factory(modelCfg)
			if err != nil {
				return fmt.Errorf("initialize hook-selected model %q: %w", rawModel, err)
			}
			exec.ownedProviders = append(exec.ownedProviders, provider)
		}
	}
	if provider == nil {
		return fmt.Errorf("hook-selected model %q has no active provider", rawModel)
	}
	exec.activeCandidates = candidates
	exec.activeProvider = provider
	exec.activeModel = resolvedCandidateModel(candidates, rawModel)
	exec.llmModel = exec.activeModel
	exec.activeModelConfig = resolveActiveModelConfig(p.Cfg, ts.agent.Workspace, candidates, rawModel, defaultProvider)
	return nil
}

func providerForFallbackCandidate(
	agent *AgentInstance,
	activeProvider providers.LLMProvider,
	activeCandidates []providers.FallbackCandidate,
	candidate providers.FallbackCandidate,
) (providers.LLMProvider, error) {
	if agent != nil {
		if cp, ok := agent.CandidateProviders[candidateProviderKey(candidate)]; ok && cp != nil {
			return cp, nil
		}
	}
	if len(activeCandidates) > 0 &&
		activeCandidates[0].StableKey() == candidate.StableKey() &&
		activeProvider != nil {
		return activeProvider, nil
	}
	if candidate.ConfigKey != "" || candidate.ConfigIndex > 0 {
		return nil, fmt.Errorf("fallback model %q has no initialized configured provider", candidate.Model)
	}
	if len(activeCandidates) > 0 &&
		providers.NormalizeProvider(activeCandidates[0].Provider) != providers.NormalizeProvider(candidate.Provider) {
		return nil, fmt.Errorf("fallback model %q has no configured provider %q", candidate.Model, candidate.Provider)
	}
	if activeProvider == nil {
		return nil, fmt.Errorf("fallback model %q has no active provider", candidate.Model)
	}
	return activeProvider, nil
}

func transientLLMRetryReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}

	// A gateway that owns the wallet answers 404 for a moment after an account
	// is linked, because it serves its catalog from a snapshot rebuilt about
	// once a minute. That heals on its own, so it is worth ONE more attempt —
	// otherwise a brand-new user's very first message fails hard, which is the
	// worst possible first impression. Checked before the generic classifier,
	// which does not classify 404 at all and would fail without retrying.
	// (seucaranguejo fork)
	if providers.IsUnknownGatewayUserError(err) {
		return "unknown_gateway_user", true
	}

	if failErr := providers.ClassifyError(err, "", ""); failErr != nil {
		switch failErr.Reason {
		case providers.FailoverTimeout:
			if failErr.Status >= 500 {
				return "server_error", true
			}
			return "timeout", true
		case providers.FailoverNetwork:
			return "network", true
		case providers.FailoverRateLimit, providers.FailoverOverloaded:
			return "rate_limit", true
		}
	}

	errMsg := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(errMsg, "deadline exceeded") ||
		strings.Contains(errMsg, "client.timeout") ||
		strings.Contains(errMsg, "timed out") ||
		strings.Contains(errMsg, "timeout exceeded") {
		return "timeout", true
	}

	if strings.Contains(errMsg, "connection reset") ||
		strings.Contains(errMsg, "connection refused") ||
		strings.Contains(errMsg, "broken pipe") ||
		strings.Contains(errMsg, "no such host") ||
		strings.Contains(errMsg, "network is unreachable") ||
		strings.Contains(errMsg, "read tcp") ||
		strings.Contains(errMsg, "write tcp") ||
		strings.Contains(errMsg, "eof") {
		return "network", true
	}

	return "", false
}

// reportAbortedStreamUsage meters a hard-aborted (steered) streaming call that
// the normal AfterLLM path never sees: the call returns context.Canceled and
// the pipeline breaks out before the hook, so without this those (often long)
// generations are invisible in usage_events.
//
// Input is taken from the previous call's usage — the prompt is ~identical and
// its cache ratios carry over, which avoids over-billing a huge cached context
// that a naive char-count would treat as uncached. Output is estimated from the
// streamed content length. It is an estimate for the internal usage screen;
// the gateway remains the billing truth.
//
// Whether it counts as BILLABLE depends on the gateway: the original premise
// here was "the gateway already billed the tokens generated up to the cancel",
// which is true of a provider that bills as it streams and FALSE of one that
// only charges on a complete upstream response. Getting that backwards charges
// the user every time they press stop — and the people who steer most are the
// power users. bill_partial_streams carries the answer.
// (seucaranguejo fork)
func (p *Pipeline) reportAbortedStreamUsage(ctx context.Context, ts *turnState, exec *turnExecution) {
	if p == nil || p.Hooks == nil || ts == nil || exec == nil {
		return
	}
	outRunes := ts.getStreamedOutputRunes()
	if outRunes <= 0 {
		return // nothing generated yet (or a non-streaming call) — no estimate
	}
	prev := ts.GetLastUsage()
	if prev == nil {
		return // no input baseline; skip rather than risk a bad estimate
	}
	est := &providers.UsageInfo{
		PromptTokens:       prev.PromptTokens,
		CachedPromptTokens: prev.CachedPromptTokens,
		CompletionTokens:   estimateTokensFromRunes(outRunes),
	}
	est.TotalTokens = est.PromptTokens + est.CompletionTokens
	_, _ = p.Hooks.AfterLLM(ctx, &LLMHookResponse{
		Meta:        ts.eventMeta("runTurn", "turn.llm.response"),
		Context:     cloneTurnContext(ts.turnCtx),
		Model:       exec.llmModel,
		Response:    &providers.LLMResponse{Usage: est},
		NonBillable: !p.billsPartialStreams(),
	})
}

// billsPartialStreams reports whether the active gateway charges for an
// interrupted stream. Defaults to true, preserving the historical behavior for
// every provider that is not explicitly configured otherwise.
// (seucaranguejo fork)
func (p *Pipeline) billsPartialStreams() bool {
	if p == nil || p.Cfg == nil || p.Cfg.Agents.Defaults.BillPartialStreams == nil {
		return true
	}
	return *p.Cfg.Agents.Defaults.BillPartialStreams
}

// estimateTokensFromRunes approximates a token count from a rune count using a
// rough ~4-chars-per-token heuristic (cross-language). Estimate only — used for
// the aborted-stream metering above, never for billing.
// reassembleHistory reloads the turn's history and summary from the context
// manager and reports whether it could. On failure the ones in hand stay, and
// they may be the copy taken when the turn started.
func (p *Pipeline) reassembleHistory(ctx context.Context, ts *turnState, exec *turnExecution, budget int) bool {
	asmResp, asmErr := p.ContextManager.Assemble(ctx, &AssembleRequest{
		SessionKey: ts.sessionKey,
		Budget:     budget,
		MaxTokens:  ts.agent.MaxTokens,
	})
	if asmErr != nil || asmResp == nil {
		fields := map[string]any{"session_key": ts.sessionKey}
		if asmErr != nil {
			fields["error"] = asmErr.Error()
		}
		logger.WarnCF("agent", "Context retry could not read the current history", fields)
		return false
	}
	exec.history = asmResp.History
	exec.summary = asmResp.Summary
	return true
}

func estimateTokensFromRunes(runes int) int {
	if runes <= 0 {
		return 0
	}
	if t := runes / 4; t > 0 {
		return t
	}
	return 1
}

// withoutTransientMessage drops a one-shot correction once it has done its
// job. Transient messages ride along on every remaining call of the turn, and
// a "re-issue that call" note left at the end of each later request reads as
// an instruction about a call that already went through.
func withoutTransientMessage(msgs []providers.Message, content string) []providers.Message {
	kept := msgs[:0:0]
	for _, m := range msgs {
		if m.Content != content {
			kept = append(kept, m)
		}
	}
	return kept
}
