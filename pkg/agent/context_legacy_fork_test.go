package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// forkSummaryProvider answers with a fixed response and keeps everything it was
// sent, with the time its context had left.
type forkSummaryProvider struct {
	resp     *providers.LLMResponse
	err      error
	calls    int
	messages []providers.Message
	tools    []providers.ToolDefinition
	model    string
	options  map[string]any
	timeLeft time.Duration
}

func (p *forkSummaryProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	tools []providers.ToolDefinition,
	model string,
	options map[string]any,
) (*providers.LLMResponse, error) {
	p.calls++
	if deadline, ok := ctx.Deadline(); ok {
		p.timeLeft = time.Until(deadline)
	}
	p.messages, p.tools, p.model, p.options = messages, tools, model, options
	return p.resp, p.err
}

func (p *forkSummaryProvider) GetDefaultModel() string { return "default-model" }

func newForkSummaryLoop(t *testing.T) (*AgentLoop, *AgentInstance, *forkSummaryProvider) {
	t.Helper()
	legacy := &forkSummaryProvider{resp: &providers.LLMResponse{Content: "old summary"}}
	al := NewAgentLoop(&config.Config{Agents: config.AgentsConfig{Defaults: config.AgentDefaults{
		Workspace:         t.TempDir(),
		ModelName:         "test-model",
		MaxTokens:         4096,
		MaxToolIterations: 10,
		ContextWindow:     8000,
	}}}, bus.NewMessageBus(), legacy)
	agent := al.registry.GetDefaultAgent()
	agent.Provider = legacy
	agent.KeepLastMessages = 2
	agent.Sessions.SetHistory("s", []providers.Message{
		{Role: "user", Content: "Q1"},
		{Role: "assistant", Content: "A1"},
		{Role: "user", Content: "Q2"},
		{Role: "assistant", Content: "A2"},
	})
	return al, agent, legacy
}

func turnFork(provider providers.LLMProvider) *compactionFork {
	return &compactionFork{
		provider: provider,
		model:    "turn-model",
		messages: []providers.Message{
			{Role: "system", Content: "system prompt"},
			{Role: "user", Content: "Q1"},
			{Role: "assistant", Content: "A1"},
			{Role: "user", Content: "Q2"},
		},
		reply: providers.Message{Role: "assistant", Content: "A2"},
		tools: []providers.ToolDefinition{
			{Type: "function", Function: providers.ToolFunctionDefinition{Name: "read_file"}},
		},
		options: map[string]any{"prompt_cache_key": "turn-key", llmRequestIDOption: "turn-request", "max_tokens": 4096},
	}
}

func TestSummarizeSession_ResendsTheTurnRequestWithTheSummaryRequestLast(t *testing.T) {
	al, agent, legacy := newForkSummaryLoop(t)
	turn := &forkSummaryProvider{resp: &providers.LLMResponse{Content: " cached summary "}}
	fork := turnFork(turn)

	(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, "s", fork)

	if turn.calls != 1 || legacy.calls != 0 {
		t.Fatalf("turn provider calls = %d, default provider calls = %d; want 1 and 0", turn.calls, legacy.calls)
	}
	if turn.model != "turn-model" || len(turn.tools) != 1 || turn.tools[0].Function.Name != "read_file" {
		t.Fatalf("summary sent model %q and tools %+v, want the turn's", turn.model, turn.tools)
	}
	if len(turn.messages) != 6 || turn.messages[0].Content != "system prompt" || turn.messages[4].Content != "A2" {
		t.Fatalf("summary messages = %+v, want the turn's five then the request", turn.messages)
	}
	if last := turn.messages[5]; last.Role != "user" || last.Content != compactionPrompt {
		t.Fatalf("last message = %+v, want the summary request as a user message", last)
	}
	if turn.options["prompt_cache_key"] != "turn-key" {
		t.Fatalf("cache key = %v, want the turn's", turn.options["prompt_cache_key"])
	}
	if id := turn.options[llmRequestIDOption]; id == "turn-request" || id == "" {
		t.Fatalf("request id = %v, want a new one", id)
	}
	if fork.options[llmRequestIDOption] != "turn-request" || len(fork.messages) != 4 {
		t.Fatal("the summary changed the turn's request")
	}
	if got := agent.Sessions.GetSummary("s"); got != "cached summary" {
		t.Fatalf("summary = %q, want the cached one", got)
	}
	if history := agent.Sessions.GetHistory("s"); len(history) != 2 || history[0].Content != "Q2" {
		t.Fatalf("history = %+v, want the last two messages", history)
	}
}

func TestSummarizeSession_DeadlinesOfTheCachedAndTheOldSummary(t *testing.T) {
	const slack = 10 * time.Second
	al, agent, legacy := newForkSummaryLoop(t)
	turn := &forkSummaryProvider{err: errors.New("upstream 500")}

	(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, "s", turnFork(turn))

	// Slower models take close to two minutes for a long conversation's summary.
	if left := turn.timeLeft; left <= 3*time.Minute-slack || left > forkSummaryTimeout {
		t.Fatalf("cached summary had %v left, want about 3 minutes", left)
	}
	// Both budgets add up, so the old summary keeps summarizeTimeout even when
	// the cached one runs to its own deadline.
	if left := legacy.timeLeft; left <= summarizeTimeout+forkSummaryTimeout-slack {
		t.Fatalf("old summary had %v left, want about %v", left, summarizeTimeout+forkSummaryTimeout)
	}
}

func TestSummarizeSession_FallsBackWhenTheCachedSummaryIsUnusable(t *testing.T) {
	for _, c := range []struct {
		name string
		turn *forkSummaryProvider
	}{
		{"error", &forkSummaryProvider{err: errors.New("upstream 500")}},
		{"empty reply", &forkSummaryProvider{resp: &providers.LLMResponse{Content: "  "}}},
		{"tool call", &forkSummaryProvider{resp: &providers.LLMResponse{
			Content:   "let me check",
			ToolCalls: []providers.ToolCall{{ID: "1", Name: "read_file"}},
		}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			al, agent, legacy := newForkSummaryLoop(t)

			(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, "s", turnFork(c.turn))

			if c.turn.calls != 1 || legacy.calls == 0 {
				t.Fatalf(
					"turn provider calls = %d, default provider calls = %d; want 1 and the fallback",
					c.turn.calls,
					legacy.calls,
				)
			}
			if got := agent.Sessions.GetSummary("s"); got != "old summary" {
				t.Fatalf("summary = %q, want the fallback's", got)
			}
		})
	}
}

func TestCompactionFork_IsTheTurnsLastCallAndItsReply(t *testing.T) {
	provider := &forkSummaryProvider{}
	exec := &turnExecution{
		activeProvider: provider,
		llmModel:       "turn-model",
		callMessages:   []providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "Q"}},
		llmOpts:        map[string]any{"prompt_cache_key": "k"},
	}

	fork := exec.compactionFork(providers.Message{Role: "assistant", Content: "A"})

	if fork.model != "turn-model" || fork.provider != provider || len(fork.messages) != 2 ||
		fork.reply.Content != "A" ||
		fork.options["prompt_cache_key"] != "k" {
		t.Fatalf("fork = %+v, want the call plus the reply", fork)
	}
	if (&turnExecution{}).compactionFork(providers.Message{}) != nil {
		t.Fatal("a turn without a call gave a fork")
	}
}

func TestCompactionFork_NoneWhenTheCallIsNotTheWholeConversation(t *testing.T) {
	provider := &forkSummaryProvider{}
	for _, c := range []struct {
		name  string
		setup func(*turnExecution)
	}{
		{"history trimmed to fit", func(e *turnExecution) { e.historyTrimmed = true }},
		{"fallback candidates", func(e *turnExecution) {
			e.activeCandidates = []providers.FallbackCandidate{{Model: "a"}, {Model: "b"}}
		}},
		{"provider closed with the turn", func(e *turnExecution) {
			e.ownedProviders = []providers.LLMProvider{provider}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			exec := &turnExecution{
				activeProvider: provider,
				llmModel:       "turn-model",
				callMessages:   []providers.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "Q"}},
			}
			c.setup(exec)
			if exec.compactionFork(providers.Message{Role: "assistant", Content: "A"}) != nil {
				t.Fatal("got a fork; the summary would replace history the call did not carry")
			}
		})
	}
}

func TestSummarizeSession_SkipsTheCachedSummaryPastTheWindow(t *testing.T) {
	al, agent, legacy := newForkSummaryLoop(t)
	turn := &forkSummaryProvider{resp: &providers.LLMResponse{Content: "cached summary"}}
	fork := turnFork(turn)
	fork.messages[1].Content = strings.Repeat("x", 4*agent.ContextWindow)

	(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, "s", fork)

	if turn.calls != 0 || legacy.calls == 0 {
		t.Fatalf(
			"turn provider calls = %d, default provider calls = %d; want 0 and the fallback",
			turn.calls,
			legacy.calls,
		)
	}
}
