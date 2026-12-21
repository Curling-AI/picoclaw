package agent

import (
	"context"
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
	path, _, found := strings.Cut(after, savedToolOutputSuffix)
	if !found {
		t.Fatalf("%s: names no saved file", where)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != full {
		t.Fatalf("%s: %s does not hold the full message (%d bytes, err %v)", where, path, len(data), err)
	}
}

func TestBoundUserMessage(t *testing.T) {
	limit := config.DefaultToolMaxResultChars
	al := &AgentLoop{cfg: &config.Config{}}

	t.Run("a message at the limit stays whole", func(t *testing.T) {
		ts := &turnState{workspace: t.TempDir()}
		content := strings.Repeat("ç", limit) // more bytes than the limit, as many runes
		if got := al.boundUserMessage(ts, content); got != content {
			t.Fatal("a message at the limit was changed")
		}
		if entries, _ := os.ReadDir(filepath.Join(ts.workspace, "artifacts", toolOutputDir)); len(entries) != 0 {
			t.Fatalf("saved %d files for a message within the limit", len(entries))
		}
	})

	t.Run("a longer message keeps its start and end and is saved whole", func(t *testing.T) {
		ts := &turnState{workspace: t.TempDir()}
		// The start goes first: channels tag the sender there.
		content := "[SENDER id=1 name=Ana]\ninício da mensagem " + strings.Repeat("ação ", limit/4) + " fim da mensagem"
		got := al.boundUserMessage(ts, content)
		if !strings.HasPrefix(got, content[:64]) {
			t.Fatalf("the trimmed message does not open with its start:\n%.100s", got)
		}
		savedMessage(t, "trimmed", got, content)
	})

	t.Run("a longer message that cannot be saved stays whole", func(t *testing.T) {
		ts := &turnState{} // no workspace to save it in
		content := strings.Repeat("a", limit+1)
		if got := al.boundUserMessage(ts, content); got != content {
			t.Fatal("trimmed a message whose full text was not saved")
		}
	})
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
