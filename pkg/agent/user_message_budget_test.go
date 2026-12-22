package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/tools"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// savedMessage fails the test unless kept holds the start and the end of full
// within the limit, and names a file holding full. Text before the start is
// what the prompt adds around a message.
func savedMessage(t *testing.T, where, kept, full string) {
	t.Helper()
	start := strings.Index(kept, full[:32])
	if start < 0 {
		t.Fatalf("%s: lacks the start of the message:\n%.300s", where, kept)
	}
	kept = kept[start:]
	limit := config.DefaultToolMaxResultChars
	if n := utf8.RuneCountInString(kept); n > limit {
		t.Fatalf("%s: kept %d runes, want at most %d", where, n, limit)
	}
	if !strings.HasSuffix(kept, full[len(full)-32:]) {
		t.Fatalf("%s: lacks the end of the message", where)
	}
	_, after, _ := strings.Cut(kept, "The full message is saved at ")
	path, _, found := strings.Cut(after, toolshared.SavedOutputSuffix)
	if !found {
		t.Fatalf("%s: names no saved file", where)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != full {
		t.Fatalf("%s: %s does not hold the full message (%d bytes, err %v)", where, path, len(data), err)
	}
}

// readerTurn is a turn whose model may call read_file, with a workspace.
func readerTurn(t *testing.T) *turnState {
	t.Helper()
	registry := tools.NewToolRegistry()
	registry.Register(fakeTool{name: readFileToolName})
	return &turnState{workspace: t.TempDir(), agent: &AgentInstance{Tools: registry}}
}

func TestBoundUserMessage(t *testing.T) {
	limit := config.DefaultToolMaxResultChars
	al := &AgentLoop{cfg: &config.Config{}}
	// The start goes first: channels tag the sender there.
	longer := "[SENDER id=1 name=Ana]\ninício da mensagem " + strings.Repeat("ação ", limit/4) + " fim da mensagem"

	t.Run("a longer message keeps its start and end and is saved whole", func(t *testing.T) {
		got := al.boundUserMessage(readerTurn(t), longer)
		if !strings.HasPrefix(got, longer[:64]) {
			t.Fatalf("the trimmed message does not open with its start:\n%.100s", got)
		}
		savedMessage(t, "trimmed", got, longer)
	})

	for _, tc := range []struct {
		name    string
		content string
		turn    func(*turnState)
	}{
		// More bytes than the limit, as many runes.
		{"a message at the limit", strings.Repeat("ç", limit), func(*turnState) {}},
		{"a longer message with nowhere to save it", longer, func(ts *turnState) { ts.workspace = "" }},
		{"a longer message in a turn without history", longer, func(ts *turnState) { ts.opts.NoHistory = true }},
		{"a longer message with no read_file to reach it", longer, func(ts *turnState) {
			ts.agent = &AgentInstance{Tools: tools.NewToolRegistry()}
		}},
		{"a longer message in a turn whose tools are off", longer, func(ts *turnState) {
			ts.profile = config.EffectiveTurnProfile{Enabled: true, ToolsMode: config.TurnProfileModeOff}
		}},
		{"a longer message in a turn that allows other tools only", longer, func(ts *turnState) {
			ts.profile = config.EffectiveTurnProfile{
				Enabled:      true,
				ToolsMode:    config.TurnProfileModeCustom,
				AllowedTools: []string{"web_search"},
			}
		}},
	} {
		t.Run(tc.name+" stays whole", func(t *testing.T) {
			ts := readerTurn(t)
			dir := filepath.Join(ts.workspace, "artifacts", toolOutputDir)
			tc.turn(ts)
			if got := al.boundUserMessage(ts, tc.content); got != tc.content {
				t.Fatal("the message was changed")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("saved %d files for a message that stays whole", len(entries))
			}
		})
	}
}

// The message starting the turn, one sent meanwhile (read by the first steering
// poll), and, past the window, the call proactive compaction builds again.
func TestOversizedMessagesEnterTheTurnTrimmed(t *testing.T) {
	limit := config.DefaultToolMaxResultChars
	opening := "start of the opening message " + strings.Repeat("a", limit) + " end of the opening message"
	steered := "start of the message sent meanwhile " + strings.Repeat(
		"b",
		limit,
	) + " end of the message sent meanwhile"
	past := make([]providers.Message, 0, 20)
	for range 10 {
		past = append(past,
			providers.Message{Role: "user", Content: strings.Repeat("earlier question ", 2_500)},
			providers.Message{Role: "assistant", Content: strings.Repeat("earlier answer ", 2_500)})
	}
	for name, history := range map[string][]providers.Message{"new session": nil, "session past the window": past} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var calls [][]providers.Message
			provider := &capturingMockProvider{response: "ack", captureFn: func(messages []providers.Message) {
				mu.Lock()
				calls = append(calls, slices.Clone(messages))
				mu.Unlock()
			}}
			cfg := testConfig(t)
			cfg.Tools.ReadFile.Enabled = true
			cfg.Agents.Defaults.ContextWindow = 100_000
			al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
			t.Cleanup(al.Close)
			const sessionKey = "agent:main:oversized-messages"
			sessions := al.GetRegistry().GetDefaultAgent().Sessions
			sessions.SetHistory(sessionKey, history)

			if err := al.Steer(providers.Message{Role: "user", Content: steered}); err != nil {
				t.Fatal(err)
			}
			if _, err := al.ProcessDirectWithChannel(
				context.Background(),
				opening,
				sessionKey,
				"test",
				"chat1",
			); err != nil {
				t.Fatal(err)
			}
			waitForSummaries(t, al, sessionKey)

			mu.Lock()
			defer mu.Unlock()
			stored := sessions.GetHistory(sessionKey)
			for _, full := range []string{opening, steered} {
				sentTrimmed := false
				for _, call := range calls {
					for _, m := range call {
						if strings.Contains(m.Content, full) {
							t.Fatalf("a model call got the message starting %q whole", full[:32])
						}
						if strings.Contains(m.Content, full[:32]) {
							savedMessage(t, "model call", m.Content, full)
							sentTrimmed = true
						}
					}
				}
				at := slices.IndexFunc(
					stored,
					func(m providers.Message) bool { return strings.Contains(m.Content, full[:32]) },
				)
				if !sentTrimmed || at < 0 {
					t.Fatalf(
						"message starting %q: sent to the model %v, kept in the session %v",
						full[:32],
						sentTrimmed,
						at >= 0,
					)
				}
				savedMessage(t, "session", stored[at].Content, full)
			}
		})
	}
}

// With history off the turn stores nothing it is sent, a saved copy included,
// and has no session to grow: both ways in leave the message whole.
func TestOversizedMessagesStayWholeWithoutHistory(t *testing.T) {
	var mu sync.Mutex
	var calls [][]providers.Message
	provider := &capturingMockProvider{response: "ack", captureFn: func(messages []providers.Message) {
		mu.Lock()
		calls = append(calls, slices.Clone(messages))
		mu.Unlock()
	}}
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true // what keeps it whole is the history, not a missing reader
	cfg.Agents.Defaults.TurnProfile = config.TurnProfileConfig{
		Enabled: true,
		History: config.TurnProfileBlock{Mode: config.TurnProfileModeOff},
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(al.Close)

	limit := config.DefaultToolMaxResultChars
	opening := "start of the opening message " + strings.Repeat("a", limit) + " end of the opening message"
	steered := "start of the message sent meanwhile " + strings.Repeat(
		"b",
		limit,
	) + " end of the message sent meanwhile"
	if err := al.Steer(providers.Message{Role: "user", Content: steered}); err != nil {
		t.Fatal(err)
	}
	if _, err := al.ProcessDirectWithChannel(
		context.Background(),
		opening,
		"agent:main:no-history",
		"test",
		"chat1",
	); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, full := range []string{opening, steered} {
		whole := slices.ContainsFunc(calls, func(call []providers.Message) bool {
			return slices.ContainsFunc(
				call,
				func(m providers.Message) bool { return strings.Contains(m.Content, full) },
			)
		})
		if !whole {
			t.Fatalf("no model call got the message starting %q whole", full[:32])
		}
	}
	dir := filepath.Join(cfg.Agents.Defaults.Workspace, "artifacts", toolOutputDir)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("saved %d files in a turn without history", len(entries))
	}
}

// An async subturn's result can arrive while a tool runs; the turn takes it
// in after the tool, bounded like a message.
func TestOversizedSubTurnResultArrivingDuringAToolEntersTrimmed(t *testing.T) {
	limit := config.DefaultToolMaxResultChars
	result := "start of the subturn result " + strings.Repeat("c", limit) + " end of the subturn result"
	tool := &bigOutputTool{size: 100, onCall: func(ctx context.Context, _ int) {
		ts := turnStateFromContext(ctx)
		ts.pendingResults = make(chan *tools.ToolResult, 1)
		ts.pendingResults <- &tools.ToolResult{ForLLM: result}
	}}
	provider := &windowedToolProvider{toolRounds: 1}
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true
	cfg.Agents.Defaults.KeepLastMessages = noPostTurnSummary
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(al.Close)
	al.RegisterTool(tool)
	const sessionKey = "agent:main:subturn-result"
	if _, err := al.ProcessDirectWithChannel(context.Background(), "go", sessionKey, "test", "chat1"); err != nil {
		t.Fatal(err)
	}

	calls := provider.turnCalls()
	if len(calls) < 2 || !strings.Contains(calls[len(calls)-1].content, result[:32]) {
		t.Fatal("the call after the tool lacks the subturn result")
	}
	for _, call := range calls {
		if strings.Contains(call.content, result) {
			t.Fatal("a model call got the subturn result whole")
		}
	}
	stored := al.GetRegistry().GetDefaultAgent().Sessions.GetHistory(sessionKey)
	at := slices.IndexFunc(stored, func(m providers.Message) bool { return strings.Contains(m.Content, result[:32]) })
	if at < 0 {
		t.Fatal("the session lacks the subturn result")
	}
	savedMessage(t, "session", stored[at].Content, subTurnResultPromptMessage(result).Content)
}

func TestMessageLimit(t *testing.T) {
	al := &AgentLoop{cfg: &config.Config{}}
	for _, tc := range []struct {
		name                  string
		window, percent, keep int
		want                  int
	}{
		{"a window whose share passes the tool limit keeps it", 1_000_000, 50, 6, config.DefaultToolMaxResultChars},
		{"a smaller window gets its share", 100_000, 75, 4, 75_000 / 6 * 5 / 2},
		{"a share below the floor gets the floor", 16_384, 75, 1000, minMessageLimit},
		{"an unknown window keeps the tool limit", 0, 75, 4, config.DefaultToolMaxResultChars},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := &turnState{agent: &AgentInstance{
				ContextWindow:         tc.window,
				SummarizeTokenPercent: tc.percent,
				KeepLastMessages:      tc.keep,
			}}
			if got := al.messageLimit(ts); got != tc.want {
				t.Fatalf("messageLimit = %d, want %d", got, tc.want)
			}
		})
	}
}

// A session fed only messages past its window's share was cut after every
// turn: what it kept already crossed the threshold.
func TestOversizedMessagesLetTheSessionStayBelowTheThreshold(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true
	// Under the tool limit, a message here is still a third of the threshold.
	cfg.Agents.Defaults.ContextWindow = 100_000
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &simpleMockProvider{response: "ack"})
	t.Cleanup(al.Close)
	sessions := al.GetRegistry().GetDefaultAgent().Sessions

	const sessionKey, turns = "agent:main:message-share", 12
	cuts, kept := 0, 0
	for turn := range turns {
		message := fmt.Sprintf("message %02d ", turn) + strings.Repeat("lorem ipsum dolor sit amet, ", 3_500)
		if _, err := al.ProcessDirectWithChannel(
			context.Background(),
			message,
			sessionKey,
			"test",
			"chat1",
		); err != nil {
			t.Fatal(err)
		}
		waitForSummaries(t, al, sessionKey)
		// A turn adds the message and its answer; fewer means the history was cut.
		n := len(sessions.GetHistory(sessionKey))
		if n < kept+2 {
			cuts++
		}
		kept = n
	}
	if cuts > turns/3 {
		t.Fatalf("the history was cut after %d of %d turns", cuts, turns)
	}
}
