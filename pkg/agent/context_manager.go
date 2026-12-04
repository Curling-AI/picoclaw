package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// ContextManager manages conversation context via a pluggable strategy.
// Exactly ONE ContextManager is active per AgentLoop, selected by config.
// The default ("legacy") preserves current summarization behavior.
type ContextManager interface {
	// Assemble builds budget-aware context from the ContextManager's own storage.
	// Called before BuildMessages. Returns assembled messages ready for LLM.
	Assemble(ctx context.Context, req *AssembleRequest) (*AssembleResponse, error)

	// Compact compresses conversation history.
	// Called after turn completes (may be async internally) and on context overflow (sync).
	Compact(ctx context.Context, req *CompactRequest) error

	// Ingest records a message into the ContextManager's own storage.
	// Called after each message is persisted to session JSONL.
	Ingest(ctx context.Context, req *IngestRequest) error

	// Clear removes all stored context for a session (messages, summaries, etc.).
	// Called when the user issues /clear or /reset.
	Clear(ctx context.Context, sessionKey string) error

	// CompactionState reports whether an asynchronous history compaction is
	// currently running for the session — the UI blocks new sends and shows
	// progress while it is. Implementations without async compaction return
	// the zero value.
	CompactionState(sessionKey string) CompactionState
}

// CompactionState describes an in-flight asynchronous history compaction.
type CompactionState struct {
	Active bool
	// StartedAtMS is the unix-millis timestamp compaction began.
	StartedAtMS int64
	// Messages is the number of history messages being summarized (estimate
	// taken when compaction started).
	Messages int
}

// AssembleRequest is the input to Assemble.
type AssembleRequest struct {
	SessionKey string // session identifier
	Budget     int    // context window in tokens
	MaxTokens  int    // max response tokens
}

// AssembleResponse is the output of Assemble.
type AssembleResponse struct {
	History []providers.Message // assembled conversation history for BuildMessages
	Summary string              // conversation summary embedded into system prompt by BuildMessages
}

// CompactRequest is the input to Compact.
type CompactRequest struct {
	SessionKey string                // session identifier
	Reason     ContextCompressReason // proactive_budget | llm_retry | summarize
	Budget     int                   // context window budget (used for retry aggressive compaction)
	// ProtectedTail is how many messages at the end of the history the
	// compaction must keep: the active turn, on a context retry. Its own
	// steering messages and subturn results also start "turns" for the
	// legacy cut, which would otherwise land inside it. (seucaranguejo fork)
	ProtectedTail int
	// fork is the turn's last LLM request and its reply, for the post-turn
	// summary to resend; nil leaves the summary to summarizeBatch.
	// (seucaranguejo fork)
	fork *compactionFork
}

// compactionFork is a turn's last LLM request plus the reply it produced. The
// summary resends it with the summary request appended, so the provider reads
// the conversation from the prompt cache (same model, messages, tools and
// cache key) instead of a fresh prompt. (seucaranguejo fork)
type compactionFork struct {
	provider providers.LLMProvider
	model    string
	messages []providers.Message
	reply    providers.Message
	tools    []providers.ToolDefinition
	options  map[string]any
}

// IngestRequest is the input to Ingest.
type IngestRequest struct {
	SessionKey string            // session identifier
	Message    providers.Message // the message just persisted
}

// ContextManagerFactory constructs a ContextManager from config.
// al provides access to the AgentLoop's runtime resources (provider, model, workspace, etc.)
// cfg is the raw JSON configuration from config.json (may be nil).
type ContextManagerFactory func(cfg json.RawMessage, al *AgentLoop) (ContextManager, error)

var (
	cmRegistryMu sync.RWMutex
	cmRegistry   = map[string]ContextManagerFactory{}
)

// RegisterContextManager registers a named ContextManager factory.
func RegisterContextManager(name string, factory ContextManagerFactory) error {
	if name == "" {
		return fmt.Errorf("context manager name is required")
	}
	if factory == nil {
		return fmt.Errorf("context manager %q factory is nil", name)
	}

	cmRegistryMu.Lock()
	defer cmRegistryMu.Unlock()

	if _, exists := cmRegistry[name]; exists {
		return fmt.Errorf("context manager %q is already registered", name)
	}
	cmRegistry[name] = factory
	return nil
}

func lookupContextManager(name string) (ContextManagerFactory, bool) {
	cmRegistryMu.RLock()
	defer cmRegistryMu.RUnlock()

	f, ok := cmRegistry[name]
	return f, ok
}
