// PicoClaw - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 PicoClaw contributors

package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sipeed/picoclaw/pkg/agent/interfaces"
	"github.com/sipeed/picoclaw/pkg/audio/asr"
	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/commands"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/constants"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/routing"
	"github.com/sipeed/picoclaw/pkg/session"
	"github.com/sipeed/picoclaw/pkg/state"
	"github.com/sipeed/picoclaw/pkg/turnresult"
)

type AgentLoop struct {
	// Core dependencies
	bus      interfaces.MessageBus
	cfg      *config.Config
	registry *AgentRegistry
	state    *state.Manager

	// Runtime event system
	runtimeEvents      runtimeevents.Bus
	ownsRuntimeEvents  bool
	runtimeEventLogMu  sync.RWMutex
	runtimeEventLogger *runtimeEventLogger
	runtimeEventLogSub runtimeevents.Subscription
	hooks              *HookManager

	// Runtime state
	running        atomic.Bool
	contextManager ContextManager
	fallback       *providers.FallbackChain
	channelManager interfaces.ChannelManager
	mediaStore     media.MediaStore
	transcriber    asr.Transcriber
	cmdRegistry    *commands.Registry
	mcp            mcpRuntime
	evolution      *evolutionBridge
	hookRuntime    hookRuntime
	steering       *steeringQueue
	pendingSkills  sync.Map
	// pendingModelTier: tier escolhido pelo usuário no composer, armado por
	// sessão e consumido no próximo turno. (seucaranguejo fork)
	pendingModelTier sync.Map
	pendingStops     sync.Map
	// toolDeliveries holds the automation runs whose tools put something in
	// the chat on their own (send_file, send_tts), until DeliveredByTool reads
	// them. (seucaranguejo fork)
	toolDeliveries sync.Map
	// undecidedAgents are the agents already warned that their provider cannot
	// answer the decision model. (seucaranguejo fork)
	undecidedAgents sync.Map
	// loopResolver traduz chave de sessão → Loop. Instalado pelo control-plane,
	// que é quem conhece o vínculo. Nil = todo turno roda no escopo global.
	// (seucaranguejo fork — ver loop.go)
	loopResolver LoopResolver
	// mirror copia para a sessão de um chat externo o que outra sessão entregou
	// nele. (seucaranguejo fork — ver delivery_mirror.go)
	mirror deliveryMirror
	mu     sync.RWMutex

	publicHistoryMu                     sync.RWMutex
	publicHistoryFactory                func(string) memory.PublicHistoryProjector
	sessionHistoryObserverMu            sync.RWMutex
	sessionHistoryObserver              func(string)
	sessionHistoryReceiptObserver       func(string, []memory.CommittedHistoryMessage)
	sessionHistoryContentObserver       func(string, []memory.ContentEntry)
	sessionHistoryContentCommitObserver func(string, []memory.ContentAppendResult)
	sessionHistoryContentInputObserver  func(string, []memory.ContentEntry)

	// workerSem limits concurrent turn processing workers.
	workerSem chan struct{}

	// activeTurnStates tracks active turns per session to prevent duplicates.
	activeTurnStates sync.Map
	subTurnCounter   atomic.Int64

	turnSeq atomic.Uint64

	// activeReqMu/activeReqCond/activeReqCount replace sync.WaitGroup to
	// avoid the "WaitGroup is reused before previous Wait has returned" panic
	// that occurs when Add(1) races with a goroutine-launched Wait().
	activeReqMu    sync.Mutex
	activeReqCond  *sync.Cond
	activeReqCount int

	reloadFunc func() error

	providerFactory func(*config.ModelConfig) (providers.LLMProvider, string, error)
}

// processOptions configures how a message is processed
type processOptions struct {
	ExecutionProgress func(stage string)
	Dispatch          DispatchRequest // Normalized routed request boundary for this turn
	SessionKey        string          // Session identifier for history/context
	SessionAliases    []string        // Compatibility aliases for the session key
	Channel           string          // Target channel for tool execution
	ChatID            string          // Target chat ID for tool execution
	MessageID         string          // Current inbound platform message ID
	ReplyToMessageID  string          // Current inbound reply target message ID
	SenderID          string          // Current sender ID for dynamic context
	SenderDisplayName string          // Current sender display name for dynamic context
	UserMessage       string          // User message content (may include prefix)
	ForcedSkills      []string        // Skills explicitly requested for this message
	ObserveSkill      func(string)
	// ModelTier is the user-picked tier for THIS message (composer selector).
	// Empty = main model. Validated by the caller; unknown values are a no-op.
	// (seucaranguejo fork)
	ModelTier string
	// Loop deste turno. Zero value = sem loop (conversa avulsa), que é o
	// caminho normal. Resolvido em runAgentLoop a partir da SessionKey.
	// (seucaranguejo fork — ver loop.go)
	Loop LoopScope
	// MaxToolIterations sobrescreve o teto do agente SÓ neste turno. 0 = usar o
	// do agente. Existe porque o teto é fixado na construção do AgentInstance e
	// um Loop que trabalha sozinho precisa de mais passos que uma conversa.
	// Continua sendo detector de laço preso, não controle de custo — quem faz
	// isso é o orçamento do ciclo, no control-plane. (seucaranguejo fork)
	MaxToolIterations       int
	TurnProfile             config.EffectiveTurnProfile
	voiceSearch             VoiceSearchPolicy
	SystemPromptOverride    string                 // Override the default system prompt (Used by SubTurns)
	Media                   []string               // media:// refs from inbound message
	InitialSteeringMessages []providers.Message    // Steering messages from refactor/agent
	DefaultResponse         string                 // Response when LLM returns empty
	EnableSummary           bool                   // Whether to trigger summarization
	SendResponse            bool                   // Whether to send response via bus
	AllowInterimPicoPublish bool                   // Whether pico tool-call interim text can be published when SendResponse is false
	SuppressToolFeedback    bool                   // Whether to suppress inline tool feedback messages
	NoHistory               bool                   // If true, don't load session history (for heartbeat)
	SkipInitialSteeringPoll bool                   // If true, skip the steering poll at loop start (used by Continue)
	InboundContext          *bus.InboundContext    // Normalized inbound facts for events/hooks
	RouteResult             *routing.ResolvedRoute // Route decision snapshot for events/hooks
	SessionScope            *session.SessionScope  // Session scope snapshot for events/hooks
	// BackgroundResult is the async result this turn was opened for. An abort
	// rolls the turn back, result included; runAgentLoop writes it back as a
	// note.
	BackgroundResult *bus.InboundMessage
}

type continuationTarget struct {
	SessionKey string
	Channel    string
	ChatID     string
}

const (
	defaultResponse            = "The model returned an empty response. This may indicate a provider error or token limit."
	toolLimitResponse          = "I've reached `max_tool_iterations` without a final response. Increase `max_tool_iterations` in config.json if this task needs more tool steps."
	providerRefusedResponse    = "The model provider's safety filter blocked this response, so it was not generated."
	handledToolResponseSummary = "Requested output delivered via tool attachment."
	sessionKeyAgentPrefix      = "agent:"
	pendingTurnPrefix          = "pending-"
	providerReloadGracePeriod  = 30 * time.Second
	metadataKeyMessageKind     = "message_kind"
	metadataKeyToolCalls       = "tool_calls"
	metadataKeyToolCallID      = "tool_call_id"
	metadataKeyOutboundKind    = "outbound_kind"
	messageKindThought         = "thought"
	messageKindToolFeedback    = "tool_feedback"
	messageKindToolCalls       = "tool_calls"
	messageKindToolResult      = "tool_result"
	// messageKindContextCompress tells a web chat the turn is compacting its
	// history after the model refused the call as too long.
	messageKindContextCompress = "context_compress"
	outboundKindFinal          = "final"
	metadataKeyAccountID       = "account_id"
	metadataKeyGuildID         = "guild_id"
	metadataKeyTeamID          = "team_id"
	metadataKeyReplyToMessage  = "reply_to_message_id"
	metadataKeyParentPeerKind  = "parent_peer_kind"
	metadataKeyParentPeerID    = "parent_peer_id"
)

// registerSharedTools registers tools that are shared across all agents (web, message, spawn).

func (al *AgentLoop) Run(ctx context.Context) error {
	al.running.Store(true)

	if err := al.ensureHooksInitialized(ctx); err != nil {
		return err
	}
	if err := al.ensureMCPInitialized(ctx); err != nil {
		return err
	}

	idleTicker := time.NewTicker(100 * time.Millisecond)
	defer idleTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-idleTicker.C:
			if !al.running.Load() {
				return nil
			}
		case msg, ok := <-al.bus.InboundChan():
			if !ok {
				return nil
			}

			if al.routeBackgroundResult(msg) {
				continue
			}

			// Resolve the session key for this message
			sessionKey, agentID, ok := al.resolveSteeringTarget(msg)
			if !ok {
				// Non-routable message (e.g., a system message for the main
				// session) — process immediately.
				// Note: system messages are processed in the main goroutine,
				// so they block the receive loop but guarantee session serialization.
				al.processMessageSync(ctx, msg)
				continue
			}

			// Atomically claim the session key with a unique placeholder sentinel
			// to prevent a TOCTOU race where multiple messages for the same session
			// pass the Load check before either registers.
			// The placeholder ensures GetActiveTurnBySession() never returns nil
			// during turn setup. Each placeholder has a unique turnID to prevent
			// cross-worker cleanup issues.
			placeholder := &turnState{
				turnID: makePendingTurnID(sessionKey, al.turnSeq.Add(1)),
				phase:  TurnPhaseSetup,
			}
			if _, loaded := al.activeTurnStates.LoadOrStore(sessionKey, placeholder); loaded {
				isSystem := msg.Channel == "system"
				if isSystem {
					// Claimed between routing and here: the result waits for
					// that turn to end instead of riding its steering queue.
					al.parkBackgroundResult(sessionKey, msg)
					continue
				}
				if al.tryHandleStopCommand(ctx, msg, sessionKey) {
					continue
				}

				msg = al.prepareInboundMessageForAgent(ctx, msg)

				// Another turn is already active (or reserved) for this session — enqueue
				if err := al.enqueueSteeringMessage(sessionKey, agentID, providers.Message{
					Role:    "user",
					Content: msg.Content,
					Media:   append([]string(nil), msg.Media...),
				}); err != nil {
					logger.WarnCF("agent", "Failed to enqueue steering message",
						map[string]any{
							"error":       err.Error(),
							"channel":     msg.Channel,
							"chat_id":     msg.ChatID,
							"session_key": sessionKey,
						})
				}
				continue
			}

			// Session claimed — spawn a worker goroutine that acquires a semaphore
			// slot. The goroutine is spawned immediately so the main loop keeps
			// draining the inbound channel. The goroutine blocks on the semaphore.
			go func(m bus.InboundMessage, ph *turnState) {
				var releaseSession bool
				// Acquire semaphore slot (blocks if at capacity)
				select {
				case al.workerSem <- struct{}{}:
					// Got slot, start worker
				case <-ctx.Done():
					// Context canceled while waiting for a slot — clean up the
					// placeholder to prevent session-level deadlock.
					al.releaseSessionTurnState(sessionKey, nil)
					return
				}

				// Safety-net cleanup: if the placeholder was never replaced by a real
				// turnState (e.g., error before runTurn), delete it here. When runTurn
				// completes normally, clearActiveTurn deletes the real turnState and
				// this becomes a no-op (the key is already gone).
				defer func() {
					if releaseSession {
						// Conditional delete: only remove the entry if it still points
						// to our placeholder. A new message may have claimed the slot
						// between the panic and this defer.
						if actual, ok := al.activeTurnStates.Load(sessionKey); ok {
							if ts, ok := actual.(*turnState); ok && ts == ph {
								al.releaseSessionTurnState(sessionKey, ts)
							}
						}
						return
					}
					if actual, ok := al.activeTurnStates.Load(sessionKey); ok {
						if ts, ok := actual.(*turnState); ok && strings.HasPrefix(ts.turnID, pendingTurnPrefix) {
							// Placeholder still present — runTurn never replaced it.
							al.releaseSessionTurnState(sessionKey, ts)
						}
					}
				}()

				defer func() {
					if r := recover(); r != nil {
						releaseSession = true
						logger.RecoverPanicNoExit(r)
						logger.ErrorCF("agent", "Worker goroutine panicked",
							map[string]any{
								"session_key": sessionKey,
								"channel":     m.Channel,
								"chat_id":     m.ChatID,
								"panic":       fmt.Sprintf("%v", r),
							})
					}
				}()
				defer func() { <-al.workerSem }() // Release slot

				if al.channelManager != nil {
					defer al.channelManager.InvokeTypingStop(m.Channel, m.ChatID)
				}

				if al.takePendingStop(sessionKey) {
					// Same rule as a stop on a live turn: what waited for this
					// session becomes notes, not turns.
					al.parkedResultsToNotes(sessionKey)
					al.releaseSessionTurnState(sessionKey, nil)
					if m.Channel == "system" {
						// The user stopped this conversation: the result is
						// written for its next turn instead of opening one.
						al.recordBackgroundNote(m)
						return
					}
					target := &continuationTarget{
						SessionKey: sessionKey,
						Channel:    m.Channel,
						ChatID:     m.ChatID,
					}
					continued, continueErr := al.drainQueuedSteeringContinuations(ctx, target)
					if continueErr != nil {
						al.maybePublishError(ctx, m.Channel, m.ChatID, sessionKey, continueErr)
						return
					}
					if continued != "" {
						al.PublishResponseIfNeeded(ctx, target.Channel, target.ChatID, target.SessionKey, continued)
					}
					return
				}

				al.runTurnWithSteering(ctx, m)
			}(msg, placeholder)

			// TODO: Re-enable media cleanup after inbound media is properly consumed by the agent.
			// Currently disabled because files are deleted before the LLM can access their content.
			// defer func() {
			// 	if al.mediaStore != nil && msg.MediaScope != "" {
			// 		if releaseErr := al.mediaStore.ReleaseAll(msg.MediaScope); releaseErr != nil {
			// 			logger.WarnCF("agent", "Failed to release media", map[string]any{
			// 				"scope": msg.MediaScope,
			// 				"error": releaseErr.Error(),
			// 			})
			// 		}
			// 	}
			// }()
		}
	}
}

// processMessageSync processes a message synchronously (for non-routable/system messages).

// runTurnWithSteering runs a complete turn for a message and drains its steering queue.

// maybePublishError publishes an error response unless the error is context.Canceled.
// Returns true if processing should continue (non-cancellation error or no error),
// false if context was canceled and the caller should return.

// publishResponseOrError publishes the response, or an error message if processing failed.

func (al *AgentLoop) Stop() {
	al.running.Store(false)
	// The next process builds its first prompt from the skill catalog this one
	// read. Saved here, off every turn. (seucaranguejo fork)
	registry := al.GetRegistry()
	for _, id := range registry.ListAgentIDs() {
		if agent, ok := registry.GetAgent(id); ok && agent.ContextBuilder != nil {
			agent.ContextBuilder.saveUnsavedCatalog()
		}
	}
}

// Close releases resources held by agent session stores. Call after Stop.
func (al *AgentLoop) Close() {
	mcpManager := al.mcp.takeManager()

	if mcpManager != nil {
		if err := mcpManager.Close(); err != nil {
			logger.ErrorCF("agent", "Failed to close MCP manager",
				map[string]any{
					"error": err.Error(),
				})
		}
	}
	evolution := al.currentEvolutionBridge()
	if evolution != nil {
		if err := evolution.Close(); err != nil {
			logger.ErrorCF("agent", "Failed to close evolution bridge",
				map[string]any{
					"error": err.Error(),
				})
		}
	}

	al.GetRegistry().Close()
	if al.hooks != nil {
		al.hooks.Close()
	}
	al.closeRuntimeEventLogger()
	if al.runtimeEvents != nil && al.ownsRuntimeEvents {
		if err := al.runtimeEvents.Close(); err != nil {
			logger.ErrorCF("agent", "Failed to close runtime event bus",
				map[string]any{
					"error": err.Error(),
				})
		}
	}
}

// MountHook registers an in-process hook on the agent loop.

// UnmountHook removes a previously registered in-process hook.

type turnEventScope struct {
	agentID    string
	sessionKey string
	turnID     string
	context    *TurnContext
}

// ReloadProviderAndConfig atomically swaps the provider and config with proper synchronization.
// It uses a context to allow timeout control from the caller.
// Returns an error if the reload fails or context is canceled.
// openSessionStores lets the registry a reload builds keep the session stores
// the current agents have open, by directory. A second store on the same
// directory is a second writer, with locks, a meta cache and history writer
// state of its own: work still running on the old store (a sweep, a turn) would
// not exclude writes through the new one, and a meta one store had cached would
// outlive a delete through the other.
func (al *AgentLoop) openSessionStores() openSessionStores {
	open := make(map[string]session.SessionStore)
	if current := al.GetRegistry(); current != nil {
		for _, id := range current.ListAgentIDs() {
			if agent, ok := current.GetAgent(id); ok && agent.Sessions != nil {
				open[filepath.Clean(filepath.Join(agent.Workspace, "sessions"))] = agent.Sessions
			}
		}
	}
	return func(dir string) session.SessionStore { return open[filepath.Clean(dir)] }
}

func (al *AgentLoop) ReloadProviderAndConfig(
	ctx context.Context,
	provider providers.LLMProvider,
	cfg *config.Config,
) error {
	// Validate inputs
	if provider == nil {
		return fmt.Errorf("provider cannot be nil")
	}
	if cfg == nil {
		return fmt.Errorf("config cannot be nil")
	}

	var registry *AgentRegistry
	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.RecoverPanicNoExit(r)
				logger.ErrorCF("agent", "Panic during registry creation",
					map[string]any{"panic": r})
				registry = nil
			}
		}()
		registry = newAgentRegistry(cfg, provider, al.openSessionStores())
	}()
	if registry == nil {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("context canceled during registry creation: %w", err)
		}
		return fmt.Errorf("registry creation failed")
	}

	// Check context again before proceeding
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled after registry creation: %w", err)
	}

	// Ensure shared tools are re-registered on the new registry
	registerSharedTools(al, cfg, al.bus, registry, provider)

	// Same observed wrapper as NewAgentLoop: evolution's out-of-pipeline LLM
	// calls must go through AfterLLM so the usage meter sees them.
	evolutionProvider := newObservedProvider(provider, "evolution")
	evolutionProvider.attach(al)
	newEvolution, evolutionErr := newEvolutionBridge(registry, cfg, evolutionProvider)
	if evolutionErr != nil {
		logger.WarnCF("agent", "Failed to reinitialize evolution bridge during reload",
			map[string]any{"error": evolutionErr.Error()})
	}
	if newEvolution != nil {
		newEvolution.setCurrentCheck(al.isCurrentEvolutionBridge)
		if err := newEvolution.subscribeRuntimeEvents(al.runtimeEvents.Channel()); err != nil {
			logger.WarnCF("agent", "Failed to subscribe reloaded evolution bridge to runtime events",
				map[string]any{"error": err.Error()})
		}
	}

	al.projectPublicHistoryRegistry(registry)

	// Atomically swap the config and registry under write lock
	// This ensures readers see a consistent pair
	al.mu.Lock()
	oldRegistry := al.registry
	oldEvolution := al.evolution

	// Store new values
	al.cfg = cfg
	al.registry = registry
	al.evolution = newEvolution

	// Also update fallback chain with new config; rebuild rate limiter registry.
	newRL := providers.NewRateLimiterRegistry()
	for _, agentID := range registry.ListAgentIDs() {
		if agent, ok := registry.GetAgent(agentID); ok {
			newRL.RegisterCandidates(agent.Candidates)
			newRL.RegisterCandidates(agent.LightCandidates)
		}
	}
	al.fallback = providers.NewFallbackChain(providers.NewCooldownTracker(), newRL)

	al.mu.Unlock()
	al.refreshRuntimeEventLogger(cfg)

	// A conexão MCP só cai quando a configuração DELA muda. Trocar de modelo,
	// renomear o agente ou ligar uma tool não invalida um servidor já
	// conectado, e reconectar todos custava os segundos que o usuário via
	// esperando no botão.
	mcpStart := time.Now()
	oldMCPManager, mcpCarried := al.mcp.resetForReload(al.mcpFingerprint())
	al.hookRuntime.reset(al)
	configureHookManagerFromConfig(al.hooks, cfg)
	if err := al.ensureHooksInitialized(ctx); err != nil {
		logger.WarnCF("agent", "Configured hooks failed to reinitialize after reload",
			map[string]any{"error": err.Error()})
	}
	if oldMCPManager != nil {
		if err := oldMCPManager.Close(); err != nil {
			logger.WarnCF("agent", "Failed to close previous MCP manager during reload",
				map[string]any{"error": err.Error()})
		}
	}
	if oldEvolution != nil {
		if err := oldEvolution.Close(); err != nil {
			logger.WarnCF("agent", "Failed to close previous evolution bridge during reload",
				map[string]any{"error": err.Error()})
		}
	}
	if err := al.ensureMCPInitialized(ctx); err != nil {
		logger.WarnCF("agent", "MCP failed to reinitialize after reload",
			map[string]any{"error": err.Error()})
	}
	logger.InfoCF("agent", "MCP ready after reload", map[string]any{
		"reconnected": !mcpCarried,
		"duration_ms": time.Since(mcpStart).Milliseconds(),
	})

	// Close old provider after releasing the lock
	// This prevents blocking readers while closing
	if oldProvider, ok := extractProvider(oldRegistry); ok {
		if stateful, ok := oldProvider.(providers.StatefulProvider); ok {
			al.closeReloadedProvider(ctx, stateful)
		}
	}

	logger.InfoCF("agent", "Provider and config reloaded successfully",
		map[string]any{
			"model": cfg.Agents.Defaults.GetModelName(),
		})

	return nil
}

// GetRegistry returns the current registry (thread-safe)

// GetConfig returns the current config (thread-safe)

// SetMediaStore injects a MediaStore for media lifecycle management.

// SetTranscriber injects a voice transcriber for agent-level audio transcription.

// SetReloadFunc sets the callback function for triggering config reload.

var audioAnnotationRe = regexp.MustCompile(`\[(voice|audio)(?::[^\]]*)?\]`)

// transcribeAudioInMessage resolves audio media refs, transcribes them, and
// replaces audio annotations in msg.Content with the transcribed text.
// Audio it cannot turn into text gets a note instead (see agent_transcribe.go).

// sendTranscriptionFeedback sends feedback to the user with the result of
// audio transcription if the option is enabled. It uses Manager.SendMessage
// which executes synchronously (rate limiting, splitting, retry) so that
// ordering with the subsequent placeholder is guaranteed.

// inferMediaType determines the media type ("image", "audio", "video", "file")
// from a filename and MIME content type.

// RecordLastChannel records the last active channel for this workspace.
// This uses the atomic state save mechanism to prevent data loss on crash.

// RecordLastChatID records the last active chat ID for this workspace.
// This uses the atomic state save mechanism to prevent data loss on crash.

// ProcessHeartbeat processes a heartbeat request without session history.
// Each heartbeat is independent and doesn't accumulate context.

// runAgentLoop remains the top-level shell that starts a turn and publishes
// any post-turn work. runTurn owns the full turn lifecycle.
func (al *AgentLoop) runAgentLoop(
	ctx context.Context,
	agent *AgentInstance,
	opts processOptions,
) (string, error) {
	result, err := al.runAgentLoopResult(ctx, agent, opts)
	return result.Content, err
}

func (al *AgentLoop) runAgentLoopResult(
	ctx context.Context,
	agent *AgentInstance,
	opts processOptions,
) (turnresult.Result, error) {
	opts = normalizeProcessOptions(opts)
	// Resolve o Loop AQUI porque runAgentLoop é o funil de todos os caminhos —
	// web, canais, cron, heartbeat e subturns. Um ponto só cobre todos, em vez
	// de cada chamador ter que lembrar. (seucaranguejo fork)
	if !opts.Loop.Active() {
		opts.Loop = al.resolveLoop(agent, opts.SessionKey)
	}
	// O teto do loop não sobrescreve um pedido explícito do chamador (subturn
	// assíncrono já dobra o seu) — ele só preenche quando ninguém pediu nada.
	if opts.MaxToolIterations <= 0 && opts.Loop.MaxToolIterations > 0 {
		opts.MaxToolIterations = opts.Loop.MaxToolIterations
	}
	var err error
	opts, err = resolveTurnProfileOptions(al.GetConfig(), opts)
	if err != nil {
		return turnresult.Failure(err), err
	}
	opts, err = executionPolicyOptions(ctx, agent, opts)
	if err != nil {
		return turnresult.Failure(err), err
	}
	opts = voiceSearchOptions(ctx, opts)

	// Record last channel for heartbeat notifications (skip internal channels and cli)
	if opts.Dispatch.Channel() != "" &&
		opts.Dispatch.ChatID() != "" &&
		!constants.IsInternalChannel(opts.Dispatch.Channel()) {
		channelKey := fmt.Sprintf("%s:%s", opts.Dispatch.Channel(), opts.Dispatch.ChatID())
		if recordErr := al.RecordLastChannel(channelKey); recordErr != nil {
			logger.WarnCF(
				"agent",
				"Failed to record last channel",
				map[string]any{"error": recordErr.Error()},
			)
		}
	}

	ensureSessionMetadata(
		agent.Sessions,
		opts.Dispatch.SessionKey,
		opts.Dispatch.SessionScope,
		opts.Dispatch.SessionAliases,
	)

	turnScope := al.newTurnEventScope(
		agent.ID,
		opts.Dispatch.SessionKey,
		newTurnContext(opts.Dispatch.InboundContext, opts.Dispatch.RouteResult, opts.Dispatch.SessionScope),
	)
	ts := newTurnState(agent, opts, turnScope)
	pipeline := NewPipeline(al)
	result, err := al.runTurn(ctx, ts, pipeline)
	if err != nil {
		return turnresult.Failure(err), err
	}
	if result.status == TurnEndStatusAborted {
		if note := opts.BackgroundResult; note != nil {
			// The abort (a /stop, live or pending) rolled the turn back with the
			// result that opened it. Written now that the turn is over, after
			// the cut, so the work is not lost.
			al.recordBackgroundNote(*note)
		}
		return turnresult.Result{Status: turnresult.Canceled, Content: ""}, nil
	}

	for _, followUp := range result.followUps {
		if pubErr := al.bus.PublishInbound(ctx, followUp); pubErr != nil {
			logger.WarnCF("agent", "Failed to publish follow-up after turn",
				map[string]any{
					"turn_id": ts.turnID,
					"error":   pubErr.Error(),
				})
		}
	}

	// A late result's turn in an automation run's session delivers what the
	// run would: NO_REPLY is not delivered. (seucaranguejo fork — MST-795)
	delivery := ""
	if opts.SendResponse {
		delivery = deliveredAnswer(opts.Dispatch.SessionKey, opts.Dispatch.Channel(), result.finalContent)
	}
	if delivery != "" {
		agentID, sessionKey, scope := outboundTurnMetadata(
			agent.ID,
			opts.Dispatch.SessionKey,
			opts.Dispatch.SessionScope,
		)
		msg := bus.OutboundMessage{
			Context: outboundContextFromInbound(
				opts.Dispatch.InboundContext,
				opts.Dispatch.Channel(),
				opts.Dispatch.ChatID(),
				opts.Dispatch.ReplyToMessageID(),
			),
			AgentID:      agentID,
			SessionKey:   sessionKey,
			Scope:        scope,
			Content:      delivery,
			ContextUsage: computeContextUsage(agent, opts.Dispatch.SessionKey),
		}
		if modelName := strings.TrimSpace(result.modelName); modelName != "" {
			if msg.Context.Raw == nil {
				msg.Context.Raw = make(map[string]string, 1)
			}
			msg.Context.Raw["model_name"] = modelName
		}
		markFinalOutbound(&msg)
		// O resultado de um subagente chega ao chat de origem por aqui, rodado na
		// sessão principal: entra também na conversa do chat. O DefaultResponse
		// deste caminho é texto sintetizado. (seucaranguejo fork — ver
		// delivery_mirror.go)
		if err := al.bus.PublishOutbound(ctx, msg); err != nil {
			logger.WarnCF("agent", "Failed to publish turn response", map[string]any{
				"channel": opts.Dispatch.Channel(),
				"chat_id": opts.Dispatch.ChatID(),
				"error":   err.Error(),
			})
		} else if delivery != opts.DefaultResponse {
			al.mirrorDelivery(
				opts.Dispatch.SessionKey,
				opts.Dispatch.Channel(),
				opts.Dispatch.ChatID(),
				delivery,
			)
		}
	} else if opts.SendResponse && ts.isCronRunMainTurn() {
		// Nothing goes out, so no final outbound closes the chat's
		// tool-feedback message. (seucaranguejo fork — MST-795)
		al.DismissToolFeedback(ctx, opts.Dispatch.Channel(), opts.Dispatch.ChatID())
	}

	if result.finalContent != "" {
		logger.InfoCF("agent", "Response ready",
			map[string]any{
				"agent_id":     agent.ID,
				"session_key":  opts.Dispatch.SessionKey,
				"iterations":   ts.currentIteration(),
				"final_length": len(result.finalContent),
			})
	}

	status := turnresult.Completed
	if result.status == TurnEndStatusError || result.incomplete {
		status = turnresult.Failed
	}
	return turnresult.Result{Status: status, Content: result.finalContent}, nil
}

// selectCandidates returns the model candidates and resolved model name to use
// for a conversation turn. When model routing is configured and the incoming
// message scores below the complexity threshold, it returns the light model
// candidates instead of the primary ones.
//
// The returned (candidates, model) pair is used for all LLM calls within one
// turn — tool follow-up iterations use the same tier as the initial call so
// that a multi-step tool chain doesn't switch models mid-way.

// resolveContextManager selects the ContextManager implementation based on config.

// GetStartupInfo returns information about loaded tools and skills for logging.

// formatMessagesForLog formats messages for logging

// formatToolsForLog formats tool definitions for logging

// summarizeSession summarizes the conversation history for a session.
// findNearestUserMessage finds the nearest user message to the given index.
// It searches backward first, then forward if no user message is found.
// retryLLMCall calls the LLM with retry logic.
// summarizeBatch summarizes a batch of messages.
// estimateTokens estimates the number of tokens in a message list.
// Counts Content, ToolCalls arguments, and ToolCallID metadata so that
// tool-heavy conversations are not systematically undercounted.

// askSideQuestion handles /btw commands by creating an isolated provider instance
// that doesn't share state with the main conversation provider.

// shallowCloneLLMOptions creates a shallow copy of LLM options map.
// Note: This is a shallow copy - nested maps/slices are shared.

// hasMediaRefs checks if any message has media references.

// isolatedSideQuestionProvider creates a separate provider instance for /btw commands
// to avoid sharing state with the main conversation provider.

// sideQuestionModelConfig resolves the model config for side questions.

// sideQuestionModelName determines which model name to use for side questions.

// modelNameFromIdentityKey extracts the model name from an identity key.

// closeProviderIfStateful closes a provider if it implements StatefulProvider.

// makePendingTurnID generates a unique turn ID for placeholder turns.
// Format: "pending-{sessionKey}-{sequence}"

// isNativeSearchProvider reports whether the given LLM provider implements
// NativeSearchCapable and returns true for SupportsNativeSearch.

// filterClientWebSearch returns a copy of tools with the client-side
// web_search tool removed. Used when native provider search is preferred.

// Helper to extract provider from registry for cleanup
