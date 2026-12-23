// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
	"github.com/sipeed/picoclaw/pkg/tools"
)

// =============================================================================
// TurnPhase - represents the current phase of a turn
// =============================================================================

type TurnPhase string

const (
	TurnPhaseSetup      TurnPhase = "setup"
	TurnPhaseRunning    TurnPhase = "running"
	TurnPhaseTools      TurnPhase = "tools"
	TurnPhaseFinalizing TurnPhase = "finalizing"
	TurnPhaseCompleted  TurnPhase = "completed"
	TurnPhaseAborted    TurnPhase = "aborted"
)

// =============================================================================
// Control signals - returned from Pipeline methods to drive runTurn's coordinator loop
// =============================================================================

type Control int

const (
	// ControlContinue tells the coordinator to jump back to the top of the turn loop
	// (equivalent to the original "goto turnLoop").
	ControlContinue Control = iota
	// ControlBreak tells the coordinator to exit the turn loop and proceed to Finalize.
	ControlBreak
	// ControlToolLoop tells the coordinator to execute the tool loop.
	ControlToolLoop
)

// ToolControl signals returned from ExecuteTools to drive tool loop iteration.
type ToolControl int

const (
	// ToolControlContinue tells the tool loop to jump to the next iteration
	// (pendingMessages arrived, SubTurn results, etc.).
	ToolControlContinue ToolControl = iota
	// ToolControlBreak tells the tool loop to exit and return to the coordinator.
	ToolControlBreak
	// ToolControlFinalize tells the coordinator that all tool responses were
	// handled and the turn should finalize without another LLM call.
	ToolControlFinalize
)

// LLMPhase indicates which phase the turn is executing in.
type LLMPhase int

const (
	LLMPhaseSetup LLMPhase = iota
	LLMPhasePreLLM
	LLMPhaseLLMCall
	LLMPhaseProcessing
	LLMPhaseToolLoop
	LLMPhaseTools
	LLMPhaseFinalizing
	LLMPhaseCompleted
	LLMPhaseAborted
)

// =============================================================================
// turnResult - returned from runTurn
// =============================================================================

type turnResult struct {
	incomplete   bool
	finalContent string
	modelName    string
	status       TurnEndStatus
	followUps    []bus.InboundMessage
}

// =============================================================================
// ActiveTurnInfo - public info about an active turn
// =============================================================================

type ActiveTurnInfo struct {
	TurnID       string
	AgentID      string
	SessionKey   string
	Channel      string
	ChatID       string
	UserMessage  string
	Phase        TurnPhase
	Iteration    int
	StartedAt    time.Time
	Depth        int
	ParentTurnID string
	ChildTurnIDs []string
}

// =============================================================================
// turnExecution - mutable state that persists across turn loop iterations
// =============================================================================

type turnExecution struct {
	incomplete bool
	// Core message state (accumulates throughout the turn)
	messages         []providers.Message // built from ContextBuilder, grows per-iteration
	pendingMessages  []providers.Message // steering/SubTurn messages awaiting injection
	history          []providers.Message // from ContextManager.Assemble
	summary          string
	currentTurnStart int

	// emptyResponseRetries counts retries in a row after the model returned
	// neither content nor tool calls (reasoning-only glitches on thinking
	// models). Capped so a persistently silent model still ends the turn.
	emptyResponseRetries int

	// truncatedToolCallRetries counts retries in a row after the model
	// answered with the tail of a tool call written as markup instead of
	// emitting it structurally. Capped like emptyResponseRetries so a model
	// stuck in that shape still ends the turn; reset by the next real call.
	truncatedToolCallRetries int

	// toolRanThisTurn records whether any tool has executed in THIS turn. The
	// promise judge reads it: before the first tool, "vou buscar" is a call the
	// model failed to emit; after it, a report of what ran.
	toolRanThisTurn bool

	// promiseRetries counts retries in a row after a reply was judged to stop
	// on a step it only announced; a real call resets it. promiseNudge is the
	// note that went out, kept so the reset can take it back out of
	// transientTurnMessages.
	promiseRetries int
	promiseNudge   string
	// promiseRetriesThisTurn counts every promise retry of the turn; no tool
	// call resets it.
	promiseRetriesThisTurn int

	// wrapUpNudged records that the 85% tool-budget warning went out. From
	// there the model was told to deliver what it has, and a nudge to carry on
	// with the next step would contradict it.
	wrapUpNudged bool

	// interruptedStreamRetries counts retries in a row after a stream was cut
	// before it finished and left a fragment as the reply; a real call resets
	// it.
	interruptedStreamRetries int

	// degenerateResponseRetries counts same-turn retries after the model looped
	// on one repeated block instead of answering. Capped like its siblings.
	degenerateResponseRetries int

	// transientTurnMessages are turn-scoped steering notes (tool-budget
	// nudges) appended to callMessages of every remaining iteration of THIS
	// turn but never persisted to session history. Persisting them poisoned
	// sessions: a saved "[System] Tool-budget warning … do not begin large new
	// sub-tasks" reads as a standing anti-tool instruction in every later
	// turn (observed in prod — sessions accumulated up to 4 of them and had
	// 1.6× more empty turns). Mirrors the interruptHintMessage pattern.
	transientTurnMessages []providers.Message

	// elidedToolResults are the tool results of this turn a context retry
	// replaced with a note. Like the nudges above, the elision rides along on
	// every remaining call of the turn and never touches exec.messages or the
	// session. (seucaranguejo fork)
	elidedToolResults turnElisions
	// elisionsTailStart is where, in the turn's persisted messages, the tail
	// the elisions were taken on starts; see elisionsAt.
	elisionsTailStart int

	// contextWindowCap, when set, is the window the rest of the turn is
	// measured against while contextWindowCapModel serves it: the upstream
	// refused a call our estimate said fits, so its tokenizer counts this
	// content heavier. Another model counts with its own tokenizer, whichever
	// router switched to it. See learnedContextWindow. (seucaranguejo fork)
	contextWindowCap      int
	contextWindowCapModel string

	// Turn output
	finalContent string

	// finalIsFallback marks finalContent as coordinator-synthesized fallback
	// text (DefaultResponse) rather than model output. Fallback text must not
	// be persisted to session history: models pattern-match their own prior
	// replies, so a saved "the model returned an empty response" message makes
	// the next empty completion MORE likely and the session degrades
	// permanently (observed in prod: poisoned sessions alternating ~50%
	// empty while fresh sessions never glitched). In the main turn of an
	// automation run it marks the empty end the coordinator closed without
	// any text: nothing to persist, nothing to deliver. (seucaranguejo fork —
	// MST-795)
	finalIsFallback bool
	// fallbackKind is the protocoltypes.Fallback* kind of a fixed text that
	// stands in for the reply; the persisted message carries it.
	fallbackKind string
	// providerRefused marks a turn whose last answer the provider's safety
	// layer stopped: it ends on the refusal notice, not the empty one.
	providerRefused bool

	// Iteration tracking
	iteration int

	// Per-iteration state set by Pipeline.PreLLM
	activeCandidates  []providers.FallbackCandidate
	activeModel       string
	servedModel       string // the candidate that answered the last call; empty when unknown
	activeModelConfig *config.ModelConfig
	activeProvider    providers.LLMProvider
	usedLight         bool
	// effectiveContextWindow is the context budget for the model actually serving
	// this turn. routeMediaTurn sets it to the (smaller) image-model window when a
	// media turn routes to the vision model, so compaction/trim targets the vision
	// model's real limit instead of the main model's. 0 = use the agent default.
	// (seucaranguejo fork)
	effectiveContextWindow int

	// mediaAnalysisCache memoizes vision-delegation sub-call results within a
	// turn, keyed by a hash of the image data URL(s), so an image is analyzed
	// once even though the agentic loop re-resolves it every iteration.
	// (seucaranguejo fork)
	mediaAnalysisCache map[string]string
	// unreadableImages holds, by the same hash, the images the vision model
	// refused this turn, or any model refused as invalid. They become unreadableImageNote in every later call
	// instead of going back to any model. (seucaranguejo fork)
	unreadableImages map[string]struct{}
	// directImages: this call sends its images raw to a model VisionModels
	// names (routeImagesDirect). directImagesRefused: that model refused them,
	// and the turn's images go the way they would without VisionModels from
	// then on. (seucaranguejo fork)
	directImages        bool
	directImagesRefused bool

	// LLM call per-iteration state
	response            *providers.LLMResponse
	normalizedToolCalls []providers.ToolCall
	// progressTitles are the titles the model wrote for this call's tool
	// calls, by call id, taken out of their arguments (takeProgressTitles).
	// (seucaranguejo fork — MST-957)
	progressTitles      map[string]string
	allResponsesHandled bool
	streamingPublisher  *streamingChunkPublisher
	streamingFallback   bool
	// streamingPublishedContent records whether configured streaming already
	// delivered visible assistant text this call. It survives the publisher
	// being niled at finalize/cancel, so later code (e.g. the pico tool-call
	// interim) can avoid re-publishing the same narration.
	streamingPublishedContent bool
	suppressReasoning         bool
	callMessages              []providers.Message
	providerToolDefs          []providers.ToolDefinition
	llmModel                  string
	llmModelName              string
	llmOpts                   map[string]any
	llmRequestID              string
	historyCallID             string
	gracefulTerminal          bool
	useNativeSearch           bool
	ownedProviders            []providers.LLMProvider
	// historyTrimmed: a call of this turn left out stored history to fit the
	// window, so a summary of the call would not cover it. (seucaranguejo fork)
	historyTrimmed bool

	// Phase tracking
	phase LLMPhase

	// Abort signaling for coordinator (set by Pipeline methods)
	abortedByHardAbort bool  // true when hard abort triggered during LLM/tools
	abortedByHook      bool  // true when HookActionAbortTurn triggered
	handoffError       error // failed EndTurn tool; the caller may retry its resolution
}

func (exec *turnExecution) closeOwnedProviders() {
	if exec == nil {
		return
	}
	closeUniqueStatefulProviders(exec.ownedProviders...)
	exec.ownedProviders = nil
}

// newTurnExecution creates a turnExecution initialized from turnState and options.
func newTurnExecution(
	agent *AgentInstance,
	opts processOptions,
	history []providers.Message,
	summary string,
	messages []providers.Message,
) *turnExecution {
	return &turnExecution{
		history:          history,
		summary:          summary,
		messages:         messages,
		pendingMessages:  append([]providers.Message(nil), opts.InitialSteeringMessages...),
		currentTurnStart: len(messages),
		iteration:        0,
		phase:            LLMPhaseSetup,
	}
}

// =============================================================================
// turnState - the full state for a turn, constructed once per turn
// =============================================================================

type turnState struct {
	mu sync.RWMutex

	// offeredTools are the hidden tools this turn sends to the model: what the
	// registry showed on the turn's first call, plus what the turn itself
	// discovers, calls or heals. The set only grows, so neither another
	// session's tool_search nor the agent-wide TTL tick rewrites the tools
	// array under a running turn (each rewrite costs the whole prompt cache).
	offeredTools  map[string]struct{}
	connectors    connectorAccounts
	offeredSeeded bool

	agent   *AgentInstance
	opts    processOptions
	profile config.EffectiveTurnProfile
	scope   turnEventScope

	turnID     string
	agentID    string
	sessionKey string
	// promptCacheScopeOverride: identidade ESTÁVEL que nomeia a partição de
	// cache upstream quando a sessionKey é por execução. Ver promptCacheScope().
	promptCacheScopeOverride string
	activeSkills             []string
	// modelTier: tier escolhido pelo usuário para ESTE turno; "" = modelo
	// principal. Lido por routeModelTierTurn. (seucaranguejo fork)
	modelTier         string
	attemptedSkills   []string
	skillContextTrace []SkillContextSnapshot
	toolKinds         []string
	toolExecutions    []ToolExecutionRecord
	turnCtx           *TurnContext

	channel     string
	chatID      string
	workspace   string
	userMessage string
	media       []string

	savedCopiesMu sync.Mutex
	savedCopies   []savedCopy

	phase     TurnPhase
	iteration int
	// budgetStart is the iteration the turn last read a message the person
	// sent: the cap counts from there, so a request that joins the work gets
	// the whole budget. (seucaranguejo fork)
	budgetStart  int
	startedAt    time.Time
	finalContent string

	// Loop-detection guardrail: constructed lazily once per turn in ExecuteTools
	// and accumulates tool-call patterns across iterations. Accessed only on the
	// turn's own goroutine, so no locking. nil when detection is disabled.
	loopDetector     *LoopDetector
	loopDetectorInit bool

	// repeats is the repeat guard (repeat_guard.go). Turn goroutine only.
	repeats repeatGuard
	// revivedTools holds the discovered tools this turn added to its set
	// without the model calling them: named by the model (mentioned_tools.go)
	// or before a retry (discovery_revival.go). Both share one page of distinct
	// tools per turn (takeHealBudget). Turn goroutine only.
	revivedTools map[string]struct{}

	followUps []bus.InboundMessage

	gracefulInterrupt     bool
	gracefulInterruptHint string
	gracefulTerminalUsed  bool
	hardAbort             bool
	providerCancel        context.CancelFunc
	turnCancel            context.CancelFunc

	backgroundMu         sync.Mutex
	backgroundFailed     bool
	backgroundHandedOver bool

	restorePointHistory []providers.Message // nil until a reliable snapshot has been captured.
	restorePointRefs    []memory.ContentRef // identity of each restorePointHistory message; nil when the session keeps none.
	restorePointDomain  string              // content domain at the restore point; empty without a content identity.
	restorePointSummary string
	persistedMessages   []providers.Message
	// savedToolOutputs are the full outputs this turn saved; see
	// recordSavedToolOutput. (seucaranguejo fork)
	savedToolOutputs map[string]bool
	// selfDeliveries are what this turn's own scripts sent to its chat;
	// selfWritten counts those in the history and selfClosed marks the turn's
	// end. Guarded by the session's mirror stripe; see self_delivery.go.
	// (seucaranguejo fork)
	selfDeliveries []providers.Message
	selfWritten    int
	selfClosed     bool

	// SubTurn support (from HEAD)
	depth                int                    // SubTurn depth (0 for root turn)
	parentTurnID         string                 // Parent turn ID (empty for root turn)
	childTurnIDs         []string               // Child turn IDs
	pendingResults       chan *tools.ToolResult // Channel for SubTurn results
	concurrencySem       chan struct{}          // Semaphore for limiting concurrent SubTurns
	isFinished           atomic.Bool            // Whether this turn has finished
	session              session.SessionStore   // Session store reference
	sessionRefreshErr    error                  // set by newTurnState; runTurn ends the turn on it before SetupTurn
	initialHistoryLength int                    // Snapshot of history length at turn start

	// Additional SubTurn fields
	historyRunID    string
	ctx             context.Context    // Context for this turn
	cancelFunc      context.CancelFunc // Cancel function for this turn's context
	critical        bool               // Whether this SubTurn should continue after parent ends
	parentTurnState *turnState         // Reference to parent turnState
	parentEnded     atomic.Bool        // Whether parent has ended
	closeOnce       sync.Once          // Ensures pendingResults channel is closed once
	finishedChan    chan struct{}      // Closed when turn finishes
	// onStep hears this sub-turn's tool calls, for the live view. (seucaranguejo fork)
	onStep func(tools.SubTurnStep) func(failed bool)
	// toolEvents marks a turn whose channel renders tool cards for its chat
	// (channels.ToolEventsCapable); see toolEventsWanted. Set by runTurn
	// before the turn is visible to other goroutines. (seucaranguejo fork — MST-957)
	toolEvents bool

	// Token budget tracking
	tokenBudget      *atomic.Int64        // Shared token budget counter
	lastFinishReason string               // Last LLM finish_reason
	lastUsage        *providers.UsageInfo // Last LLM usage info
	// streamedOutputRunes is the cumulative visible-output length of the current
	// streaming LLM call, used to estimate usage on a hard-abort (see #1 metering
	// gap: a steered stream is canceled before its usage chunk, so the call is
	// otherwise never metered even though the gateway bills the generated tokens).
	streamedOutputRunes int

	// Back-reference to the owning AgentLoop (set for SubTurns only, used for hard abort cascade)
	al *AgentLoop
}

// =============================================================================
// turnState constructors and active turn management
// =============================================================================

func newTurnState(agent *AgentInstance, opts processOptions, scope turnEventScope) *turnState {
	ts := &turnState{
		agent:                    agent,
		opts:                     opts,
		profile:                  opts.TurnProfile,
		scope:                    scope,
		turnID:                   scope.turnID,
		agentID:                  agent.ID,
		sessionKey:               opts.Dispatch.SessionKey,
		promptCacheScopeOverride: opts.Dispatch.PromptCacheScope,
		activeSkills:             activeSkillNames(agent, opts),
		modelTier:                opts.ModelTier,
		turnCtx:                  cloneTurnContext(scope.context),
		channel:                  opts.Dispatch.Channel(),
		chatID:                   opts.Dispatch.ChatID(),
		workspace:                agent.Workspace,
		userMessage:              opts.Dispatch.UserMessage,
		media:                    append([]string(nil), opts.Dispatch.Media...),
		phase:                    TurnPhaseSetup,
		startedAt:                time.Now(),
	}

	// Bind session store and capture initial history length for rollback logic.
	// The turn starts here: its first read of the session is the one below.
	if agent != nil && agent.Sessions != nil {
		ts.session = agent.Sessions
		ts.sessionRefreshErr = refreshTurnSession(agent.Sessions, ts.sessionKey)
		// Without a reread there is no restore point: abortTurn must not write a stale cache over the disk.
		if ts.sessionRefreshErr == nil {
			ts.refreshRestorePointFromSession(agent)
			ts.initialHistoryLength = len(ts.restorePointHistory)
		}
	}

	return ts
}

func (al *AgentLoop) registerActiveTurn(ts *turnState) {
	// Under the session's delivery-mirror stripe, so a mirrored delivery either
	// sees this turn or lands before it starts; counted, because two webhook
	// turns of one session overwrite each other's entry below.
	// (seucaranguejo fork — ver delivery_mirror.go)
	stripe := al.mirror.stripe(ts.sessionKey)
	stripe.Lock()
	defer stripe.Unlock()
	al.mirror.beginTurn(ts.sessionKey)
	al.activeTurnStates.Store(ts.sessionKey, ts)
}

func (al *AgentLoop) clearActiveTurn(ts *turnState) {
	al.closeSelfDeliveries(ts)
	al.mirror.endTurn(ts.sessionKey)
	// When a concurrent turn of the same session overwrote this one's entry, the
	// delete is a no-op; the last turn to end still flushes.
	al.activeTurnStates.CompareAndDelete(ts.sessionKey, ts)
	al.flushMirroredDeliveries(ts.sessionKey)
	al.releaseParkedResults(ts.sessionKey)
	// Last: a waiting summary takes the stripe the two above need.
	al.mirror.signalReleased(ts.sessionKey)
}

// releaseSessionTurnState also writes the deliveries that were mirrored into
// this session while the turn held it. (seucaranguejo fork — ver
// delivery_mirror.go)
func (al *AgentLoop) releaseSessionTurnState(sessionKey string, expected *turnState) {
	if expected != nil {
		if actual, ok := al.activeTurnStates.Load(sessionKey); !ok || actual != expected {
			return
		}
	}
	al.activeTurnStates.Delete(sessionKey)
	al.flushMirroredDeliveries(sessionKey)
	al.releaseParkedResults(sessionKey)
	al.mirror.signalReleased(sessionKey)
}

func (al *AgentLoop) getActiveTurnState(sessionKey string) *turnState {
	if val, ok := al.activeTurnStates.Load(sessionKey); ok {
		if ts, ok := val.(*turnState); ok {
			return ts
		}
		// Unexpected non-*turnState value — treat as "no active turn" to avoid
		// panics. This should not happen under normal operation.
	}
	return nil
}

// getAnyActiveTurnState returns any active turn state (for backward compatibility)
func (al *AgentLoop) getAnyActiveTurnState() *turnState {
	var firstTS *turnState
	al.activeTurnStates.Range(func(key, value any) bool {
		if ts, ok := value.(*turnState); ok {
			firstTS = ts
			return false
		}
		return true
	})
	return firstTS
}

func (al *AgentLoop) GetActiveTurn() *ActiveTurnInfo {
	// For backward compatibility, return the first active turn found
	// In the new architecture, there can be multiple concurrent turns
	var firstTS *turnState
	al.activeTurnStates.Range(func(key, value any) bool {
		if ts, ok := value.(*turnState); ok {
			firstTS = ts
			return false
		}
		return true
	})
	if firstTS == nil {
		return nil
	}
	info := firstTS.snapshot()
	return &info
}

func (al *AgentLoop) GetActiveTurnBySession(sessionKey string) *ActiveTurnInfo {
	ts := al.getActiveTurnState(sessionKey)
	if ts == nil {
		return nil
	}
	info := ts.snapshot()
	return &info
}

// =============================================================================
// turnState - getters and setters
// =============================================================================

func (ts *turnState) snapshot() ActiveTurnInfo {
	ts.mu.RLock()
	defer ts.mu.RUnlock()

	return ActiveTurnInfo{
		TurnID:       ts.turnID,
		AgentID:      ts.agentID,
		SessionKey:   ts.sessionKey,
		Channel:      ts.channel,
		ChatID:       ts.chatID,
		UserMessage:  ts.userMessage,
		Phase:        ts.phase,
		Iteration:    ts.iteration,
		StartedAt:    ts.startedAt,
		Depth:        ts.depth,
		ParentTurnID: ts.parentTurnID,
		ChildTurnIDs: append([]string(nil), ts.childTurnIDs...),
	}
}

func (ts *turnState) setPhase(phase TurnPhase) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.phase = phase
}

func (ts *turnState) setIteration(iteration int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.iteration = iteration
}

func (ts *turnState) currentIteration() int {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.iteration
}

// maxIterations é o teto de passos de ferramenta DESTE turno.
//
// O teto do agente é resolvido uma vez, na construção do AgentInstance
// (instance.go), e vale para o pod inteiro. Um Loop que persegue meta sozinho
// precisa de mais passos que uma conversa, e não dá para reconstruir o agente
// por turno — daí o override por opções. Sem override, é exatamente o valor de
// antes. (seucaranguejo fork)
// atIterationCap reports whether iteration is the last one the turn allows. A
// same-turn retry from there ends the loop with no content, and the tool-limit
// fallback replaces the reply the retry was meant to fix.
func (ts *turnState) atIterationCap(iteration int) bool {
	maxIter := ts.maxIterations()
	return maxIter > 0 && ts.budgetUsed(iteration) >= maxIter
}

// restartBudget gives the turn its whole budget again, counting iteration as
// the first: the turn just read a message the person sent. (seucaranguejo
// fork)
func (ts *turnState) restartBudget(iteration int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.budgetStart = iteration - 1
}

// budgetUsed is how many iterations up to iteration count against the cap:
// the ones since the person's latest message. (seucaranguejo fork)
func (ts *turnState) budgetUsed(iteration int) int {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return iteration - ts.budgetStart
}

func (ts *turnState) maxIterations() int {
	if ts == nil {
		return 0
	}
	if ts.opts.MaxToolIterations > 0 {
		return ts.opts.MaxToolIterations
	}
	if ts.agent == nil {
		return 0
	}
	return ts.agent.MaxIterations
}

func (ts *turnState) setFinalContent(content string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.finalContent = content
}

func (ts *turnState) finalContentLen() int {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return len(ts.finalContent)
}

func (ts *turnState) finalContentSnapshot() string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.finalContent
}

func (ts *turnState) recordToolKind(tool string) {
	tool = strings.TrimSpace(tool)
	if tool == "" {
		return
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	for _, existing := range ts.toolKinds {
		if existing == tool {
			return
		}
	}
	ts.toolKinds = append(ts.toolKinds, tool)
}

func (ts *turnState) toolKindsSnapshot() []string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return append([]string(nil), ts.toolKinds...)
}

func (ts *turnState) recordToolExecution(record ToolExecutionRecord) {
	record.Name = strings.TrimSpace(record.Name)
	if record.Name == "" {
		return
	}

	ts.recordToolKind(record.Name)

	ts.mu.Lock()
	defer ts.mu.Unlock()
	record.ErrorSummary = strings.TrimSpace(record.ErrorSummary)
	record.SkillNames = append([]string(nil), record.SkillNames...)
	ts.toolExecutions = append(ts.toolExecutions, record)
}

func (ts *turnState) toolExecutionsSnapshot() []ToolExecutionRecord {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if len(ts.toolExecutions) == 0 {
		return nil
	}

	out := make([]ToolExecutionRecord, 0, len(ts.toolExecutions))
	for _, exec := range ts.toolExecutions {
		exec.SkillNames = append([]string(nil), exec.SkillNames...)
		out = append(out, exec)
	}
	return out
}

func (ts *turnState) recordAttemptedSkills(skillNames []string) {
	if len(skillNames) == 0 {
		return
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	for _, skillName := range skillNames {
		skillName = strings.TrimSpace(skillName)
		if skillName == "" {
			continue
		}
		seen := false
		for _, existing := range ts.attemptedSkills {
			if existing == skillName {
				seen = true
				break
			}
		}
		if seen {
			continue
		}
		ts.attemptedSkills = append(ts.attemptedSkills, skillName)
	}
}

func (ts *turnState) attemptedSkillsSnapshot() []string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return append([]string(nil), ts.attemptedSkills...)
}

func (ts *turnState) recordSkillContextSnapshot(trigger string, skillNames []string) {
	if len(skillNames) == 0 {
		return
	}

	filtered := make([]string, 0, len(skillNames))
	for _, skillName := range skillNames {
		skillName = strings.TrimSpace(skillName)
		if skillName == "" {
			continue
		}
		filtered = append(filtered, skillName)
	}
	if len(filtered) == 0 {
		return
	}

	ts.recordAttemptedSkills(filtered)

	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.skillContextTrace = append(ts.skillContextTrace, SkillContextSnapshot{
		Sequence:   len(ts.skillContextTrace) + 1,
		Trigger:    trigger,
		SkillNames: append([]string(nil), filtered...),
	})
}

func (ts *turnState) latestSkillContextSnapshot() []string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if len(ts.skillContextTrace) == 0 {
		return nil
	}
	return append([]string(nil), ts.skillContextTrace[len(ts.skillContextTrace)-1].SkillNames...)
}

func (ts *turnState) skillContextSnapshotsSnapshot() []SkillContextSnapshot {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	if len(ts.skillContextTrace) == 0 {
		return nil
	}

	snapshots := make([]SkillContextSnapshot, 0, len(ts.skillContextTrace))
	for _, snapshot := range ts.skillContextTrace {
		snapshots = append(snapshots, SkillContextSnapshot{
			Sequence:   snapshot.Sequence,
			Trigger:    snapshot.Trigger,
			SkillNames: append([]string(nil), snapshot.SkillNames...),
		})
	}
	return snapshots
}

func (ts *turnState) setTurnCancel(cancel context.CancelFunc) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.turnCancel = cancel
}

func (ts *turnState) setProviderCancel(cancel context.CancelFunc) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.providerCancel = cancel
}

func (ts *turnState) clearProviderCancel(_ context.CancelFunc) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.providerCancel = nil
}

func (ts *turnState) requestGracefulInterrupt(hint string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.hardAbort {
		return false
	}
	ts.gracefulInterrupt = true
	ts.gracefulInterruptHint = hint
	return true
}

func (ts *turnState) gracefulInterruptRequested() (bool, string) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.gracefulInterrupt && !ts.gracefulTerminalUsed, ts.gracefulInterruptHint
}

func (ts *turnState) markGracefulTerminalUsed() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.gracefulTerminalUsed = true
}

func (ts *turnState) requestHardAbort() bool {
	ts.mu.Lock()
	if ts.hardAbort {
		ts.mu.Unlock()
		return false
	}
	ts.hardAbort = true
	turnCancel := ts.turnCancel
	providerCancel := ts.providerCancel
	ts.mu.Unlock()

	if providerCancel != nil {
		providerCancel()
	}
	if turnCancel != nil {
		turnCancel()
	}
	return true
}

func (ts *turnState) hardAbortRequested() bool {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.hardAbort
}

func (ts *turnState) eventMeta(source, tracePath string) HookMeta {
	snap := ts.snapshot()
	return HookMeta{
		AgentID:     snap.AgentID,
		TurnID:      snap.TurnID,
		SessionKey:  snap.SessionKey,
		Iteration:   snap.Iteration,
		Source:      source,
		TracePath:   tracePath,
		turnContext: cloneTurnContext(ts.turnCtx),
	}
}

func (ts *turnState) captureRestorePoint(
	history []providers.Message,
	refs []memory.ContentRef,
	domain, summary string,
) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.restorePointHistory = append([]providers.Message{}, history...)
	ts.restorePointRefs = refs
	ts.restorePointDomain = domain
	ts.restorePointSummary = summary
}

// moveRestorePointPastCompaction drops what another process's summary removed meanwhile; writing it back undoes it.
// shortcut: a summary committed between this read and the cut costs the content identity; cut in the store if deploys hit it.
func (ts *turnState) moveRestorePointPastCompaction(store session.SessionStore) {
	ts.mu.RLock()
	domain := ts.restorePointDomain
	ts.mu.RUnlock()
	if domain == "" {
		return
	}
	history, current, _, currentDomain, err := readRestorePoint(store, ts.sessionKey)
	if err != nil {
		logger.WarnCF("agent", "Cannot check session restore point against its compactions", map[string]any{
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
		return
	}
	if currentDomain == "" {
		return // The identity is gone: the stop puts back what the turn started from.
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if currentDomain != domain {
		// Cleared since the turn started: none of it is the turn's to put back.
		ts.restorePointHistory, ts.restorePointRefs = nil, nil
		return
	}
	// A compaction that kept none of the restore point leaves it empty.
	dropped := len(ts.restorePointRefs)
	if len(current) > 0 {
		if at := slices.IndexFunc(ts.restorePointRefs, func(ref memory.ContentRef) bool {
			return ref.OccurrenceID == current[0].OccurrenceID
		}); at >= 0 {
			dropped = at
		}
	}
	kept := slices.Clone(ts.restorePointHistory[dropped:])
	keptRefs := slices.Clone(ts.restorePointRefs[dropped:])
	// An edit keeps the occurrence: put back its current revision, not the one the turn read.
	for i := range min(len(keptRefs), len(current)) {
		if keptRefs[i].OccurrenceID == current[i].OccurrenceID {
			kept[i], keptRefs[i] = history[i], current[i]
		}
	}
	ts.restorePointHistory, ts.restorePointRefs = kept, keptRefs
}

func (ts *turnState) recordPersistedMessage(msg providers.Message) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.persistedMessages = append(ts.persistedMessages, msg)
}

// persistTurnMessage stores a message the turn took in as the turn's own: a
// context retry protects the turn from its first persisted message on, and one
// missing from that record left the person's request open to compaction.
func (ts *turnState) persistTurnMessage(ctx context.Context, al *AgentLoop, msg providers.Message) {
	if ts.opts.NoHistory {
		return
	}
	defer ts.forgetSavedCopies(msg)
	// Refused by the history, it would name elsewhere a saved copy that is gone.
	if !ts.appendHistoryMessage(msg) {
		return
	}
	ts.recordPersistedMessage(msg)
	ts.ingestMessage(ctx, al, msg)
}

// persistUserPrompt is persistTurnMessage for the message that opens the turn,
// which goes in with a receipt when the loop observes them.
func (ts *turnState) persistUserPrompt(ctx context.Context, al *AgentLoop, msg providers.Message) {
	defer ts.forgetSavedCopies(msg)
	stored, kept := ts.appendUserPrompt(al, msg)
	if !kept {
		return
	}
	ts.recordPersistedMessage(stored)
	ts.ingestMessage(ctx, al, stored)
}

// recordSavedToolOutput notes a full output this turn saved under
// artifacts/tool-output or artifacts/mcp: the only paths an elision note may point the model
// at. (seucaranguejo fork)
func (ts *turnState) recordSavedToolOutput(path string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.savedToolOutputs == nil {
		ts.savedToolOutputs = make(map[string]bool)
	}
	ts.savedToolOutputs[path] = true
}

// recordSavedArtifacts notes the full outputs a tool saved by itself.
func (ts *turnState) recordSavedArtifacts(tags []string) {
	for _, tag := range tags {
		if path, ok := strings.CutPrefix(tag, "[file:"); ok {
			ts.recordSavedToolOutput(strings.TrimSuffix(path, "]"))
		}
	}
}

func (ts *turnState) savedToolOutputsSnapshot() map[string]bool {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return maps.Clone(ts.savedToolOutputs)
}

func (ts *turnState) persistedMessagesSnapshot() []providers.Message {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return append([]providers.Message(nil), ts.persistedMessages...)
}

func (ts *turnState) refreshRestorePointFromSession(agent *AgentInstance) {
	if agent == nil || agent.Sessions == nil {
		return
	}
	history, refs, summary, domain, err := readRestorePoint(agent.Sessions, ts.sessionKey)
	if err != nil {
		logger.WarnCF("agent", "Cannot capture session restore point", map[string]any{
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
		return
	}

	persisted := ts.persistedMessagesSnapshot()

	if matched := matchingTurnMessageTail(history, persisted); matched > 0 {
		history = append([]providers.Message(nil), history[:len(history)-matched]...)
		refs = refs[:min(len(refs), len(history))]
	}

	ts.captureRestorePoint(history, refs, domain, summary)
}

// readRestorePoint returns no refs and no domain when the session has no content identity.
func readRestorePoint(
	store session.SessionStore,
	key string,
) (history []providers.Message, refs []memory.ContentRef, summary, domain string, err error) {
	if reader, ok := store.(memory.HistoryContentLineage); ok {
		frame, err := reader.ReadHistoryContentFrame(context.Background(), canonicalSessionKey(store, key))
		if !errors.Is(err, memory.ErrHistoryUnsupported) {
			if err != nil {
				return nil, nil, "", "", err
			}
			history = make([]providers.Message, len(frame.Entries))
			for i, entry := range frame.Entries {
				history[i] = entry.Message
				if entry.Ref != nil {
					refs = append(refs, *entry.Ref)
				}
			}
			return history, refs, frame.Summary, frame.DomainID, nil
		}
	}
	return store.GetHistory(key), nil, store.GetSummary(key), "", nil
}

// ingestMessage calls the ContextManager's Ingest method for a persisted message.
// Errors are logged but never block the turn.
func (ts *turnState) ingestMessage(ctx context.Context, al *AgentLoop, msg providers.Message) {
	if al.contextManager == nil {
		return
	}
	if err := al.contextManager.Ingest(ctx, &IngestRequest{
		SessionKey: ts.sessionKey,
		Message:    msg,
	}); err != nil {
		logger.WarnCF("agent", "Context manager ingest failed", map[string]any{
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
	}
}

// The bool confirms history replacement even when the later Save fails.
func (ts *turnState) restoreSession(agent *AgentInstance) (bool, error) {
	ts.moveRestorePointPastCompaction(agent.Sessions)
	ts.mu.RLock()
	if ts.restorePointHistory == nil {
		ts.mu.RUnlock()
		return false, nil
	}
	history := append([]providers.Message(nil), ts.restorePointHistory...)
	summary := ts.restorePointSummary
	tracked := ts.restorePointDomain != ""
	ts.mu.RUnlock()

	err := ts.replaceHistory(agent.Sessions, history)
	if err != nil && !errors.Is(err, memory.ErrHistoryInputCommitted) {
		return false, err
	}
	// With a content identity the summary changes only with the history it
	// covers, by a compaction or a /clear the restore point has moved past.
	if !tracked {
		agent.Sessions.SetSummary(ts.sessionKey, summary)
	}
	return true, errors.Join(err, agent.Sessions.Save(ts.sessionKey))
}

func matchingTurnMessageTail(history, persisted []providers.Message) int {
	maxMatch := min(len(history), len(persisted))
	for size := maxMatch; size > 0; size-- {
		if messageSlicesEquivalent(history[len(history)-size:], persisted[len(persisted)-size:]) {
			return size
		}
	}
	return 0
}

func splitHistoryForActiveTurn(
	history []providers.Message,
	persisted []providers.Message,
) ([]providers.Message, []providers.Message) {
	matched := matchingTurnMessageTail(history, persisted)
	if matched <= 0 {
		return append([]providers.Message(nil), history...), nil
	}

	stable := append([]providers.Message(nil), history[:len(history)-matched]...)
	protected := append([]providers.Message(nil), history[len(history)-matched:]...)
	return stable, protected
}

func messageSlicesEquivalent(a, b []providers.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !messagesEquivalent(a[i], b[i]) {
			return false
		}
	}
	return true
}

func messagesEquivalent(a, b providers.Message) bool {
	return reflect.DeepEqual(normalizeMessageForComparison(a), normalizeMessageForComparison(b))
}

func normalizeMessageForComparison(msg providers.Message) providers.Message {
	// The session stamps CreatedAt on what it stores, and the JSONL round trip
	// drops the monotonic clock; neither is part of the message. A mirrored
	// delivery's time comes back without the clock and in a fixed zone.
	msg.CreatedAt = nil
	msg.JoinedSends = ""
	msg.HistoryCallID = ""
	// History reads omit receipt metadata; it must not hide the active prompt.
	msg.HistoryID, msg.HistoryRunID, msg.HistoryStreamID = "", "", ""
	msg.HistoryOrderVersion, msg.HistorySequence = 0, 0
	if msg.Delivery != nil {
		delivery := *msg.Delivery
		delivery.ID = "" // Persistence identity is absent from the turn's input copy.
		delivery.At = delivery.At.UTC().Round(0)
		msg.Delivery = &delivery
	}
	msg.PromptLayer = ""
	msg.PromptSlot = ""
	msg.PromptSource = ""

	if len(msg.Media) == 0 {
		msg.Media = nil
	}
	if len(msg.Attachments) == 0 {
		msg.Attachments = nil
	}
	if len(msg.SystemParts) == 0 {
		msg.SystemParts = nil
	} else {
		msg.SystemParts = append([]providers.ContentBlock(nil), msg.SystemParts...)
		for i := range msg.SystemParts {
			msg.SystemParts[i].PromptLayer = ""
			msg.SystemParts[i].PromptSlot = ""
			msg.SystemParts[i].PromptSource = ""
		}
	}
	if len(msg.ToolCalls) == 0 {
		msg.ToolCalls = nil
	} else {
		msg.ToolCalls = append([]providers.ToolCall(nil), msg.ToolCalls...)
		for i := range msg.ToolCalls {
			msg.ToolCalls[i].Name = ""
			msg.ToolCalls[i].Arguments = nil
			msg.ToolCalls[i].ThoughtSignature = ""
			if msg.ToolCalls[i].Function != nil {
				fn := *msg.ToolCalls[i].Function
				fn.ThoughtSignature = ""
				msg.ToolCalls[i].Function = &fn
			}
		}
	}

	return msg
}

func (ts *turnState) interruptHintMessage() providers.Message {
	_, hint := ts.gracefulInterruptRequested()
	content := "Interrupt requested. Stop scheduling tools and provide a short final summary."
	if hint != "" {
		content += "\n\nInterrupt hint: " + hint
	}
	return interruptPromptMessage(content)
}

// =============================================================================
// SubTurn-related methods
// =============================================================================

// Finish marks the turn as finished and closes the pendingResults channel
func (ts *turnState) Finish(isHardAbort bool) {
	ts.isFinished.Store(true)

	// Close pendingResults channel exactly once
	ts.closeOnce.Do(func() {
		if ts.pendingResults != nil {
			close(ts.pendingResults)
		}
		ts.mu.Lock()
		if ts.finishedChan == nil {
			ts.finishedChan = make(chan struct{})
		}
		close(ts.finishedChan)
		ts.mu.Unlock()
	})

	// Any graceful finish must signal direct children so nested SubTurns can
	// observe parent completion and decide whether to stop or continue.
	if !isHardAbort {
		ts.parentEnded.Store(true)
	}

	// Cancel the turn context
	if ts.cancelFunc != nil {
		ts.cancelFunc()
	}

	// Hard abort cascades to all child turns
	if isHardAbort && ts.al != nil {
		ts.mu.RLock()
		children := append([]string(nil), ts.childTurnIDs...)
		ts.mu.RUnlock()
		for _, childID := range children {
			if val, ok := ts.al.activeTurnStates.Load(childID); ok {
				if child, ok := val.(*turnState); ok {
					child.Finish(true)
				}
			}
		}
	}
}

// Finished returns whether the turn has finished
func (ts *turnState) Finished() chan struct{} {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.finishedChan == nil {
		ts.finishedChan = make(chan struct{})
	}
	return ts.finishedChan
}

// originSessionKey is the session of the root turn. A sub-turn runs in a
// throwaway session ("subturn-N"); what it launches belongs to the conversation
// that started the chain.
func (ts *turnState) originSessionKey() string {
	return ts.rootTurn().sessionKey
}

// rootTurn is the turn this one was delegated from, through every level, or ts
// itself.
func (ts *turnState) rootTurn() *turnState {
	root := ts
	for root.parentTurnState != nil {
		root = root.parentTurnState
	}
	return root
}

// IsParentEnded checks if the parent turn has ended
func (ts *turnState) IsParentEnded() bool {
	if ts.parentTurnState == nil {
		return false
	}
	return ts.parentTurnState.parentEnded.Load()
}

// GetLastFinishReason returns the last LLM finish_reason
func (ts *turnState) GetLastFinishReason() string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.lastFinishReason
}

// SetLastFinishReason sets the last LLM finish_reason
func (ts *turnState) SetLastFinishReason(reason string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.lastFinishReason = reason
}

// GetLastUsage returns the last LLM usage info
func (ts *turnState) GetLastUsage() *providers.UsageInfo {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.lastUsage
}

// SetLastUsage sets the last LLM usage info
func (ts *turnState) SetLastUsage(usage *providers.UsageInfo) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.lastUsage = usage
}

// setStreamedOutputRunes records the cumulative visible output length (in runes)
// of the CURRENT streaming LLM call. onChunk delivers cumulative content, so the
// last value is the total generated so far — used to estimate usage when a
// stream is hard-aborted (steering) before its usage chunk arrives.
func (ts *turnState) setStreamedOutputRunes(n int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.streamedOutputRunes = n
}

// resetStreamedOutputRunes clears the counter at the start of an LLM call so it
// only reflects the current call (non-streaming calls leave it at 0).
func (ts *turnState) resetStreamedOutputRunes() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.streamedOutputRunes = 0
}

// getStreamedOutputRunes returns the current call's streamed output rune count.
func (ts *turnState) getStreamedOutputRunes() int {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.streamedOutputRunes
}

// =============================================================================
// Context helper functions for turnState
// =============================================================================

type turnStateKeyType struct{}

var turnStateKey = turnStateKeyType{}

func withTurnState(ctx context.Context, ts *turnState) context.Context {
	return context.WithValue(ctx, turnStateKey, ts)
}

func turnStateFromContext(ctx context.Context) *turnState {
	ts, _ := ctx.Value(turnStateKey).(*turnState)
	return ts
}

// TurnStateFromContext retrieves turnState from context (exported for tools)
func TurnStateFromContext(ctx context.Context) *turnState {
	return turnStateFromContext(ctx)
}

// seedOfferedTools takes the registry's visible hidden tools as this turn's
// starting set. Only the first call counts.
func (ts *turnState) seedOfferedTools(registry *tools.ToolRegistry) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.offeredSeeded {
		return
	}
	ts.offeredSeeded = true
	if ts.offeredTools == nil {
		ts.offeredTools = make(map[string]struct{})
	}
	for _, name := range registry.VisibleHiddenNames() {
		ts.offeredTools[name] = struct{}{}
	}
}

// offerTools adds names to the tools this turn sends to the model.
func (ts *turnState) offerTools(names []string) {
	if len(names) == 0 {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.offeredTools == nil {
		ts.offeredTools = make(map[string]struct{}, len(names))
	}
	for _, name := range names {
		ts.offeredTools[name] = struct{}{}
	}
}

// offeredToolSet returns a copy of the tools offered so far.
func (ts *turnState) offeredToolSet() map[string]struct{} {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return maps.Clone(ts.offeredTools)
}
