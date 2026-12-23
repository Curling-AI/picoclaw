package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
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
			dir := savedMessages.dir(ts.workspace)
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
	dir := savedMessages.dir(cfg.Agents.Defaults.Workspace)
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
	const sessionKey = "agent:main:limit"
	for _, tc := range []struct {
		name                  string
		window, percent, keep int
		maxTokens             int
		session               []int // characters of each stored message
		active                int   // how many of the last stored messages the turn wrote
		message               int
		want                  int
	}{
		{"a window whose share passes the tool limit keeps it", 1_000_000, 50, 6, 0, nil, 0, 600_000, config.DefaultToolMaxResultChars},
		{"a message the kept ones leave room for keeps the tool limit", 1_000_000, 50, 100, 0, nil, 0, 20_000, config.DefaultToolMaxResultChars},
		{"older history compaction drops does not count", 100_000, 75, 4, 0, []int{150_000, 10, 10, 10, 10}, 0, 40_000, config.DefaultToolMaxResultChars},
		{"a message the kept ones leave no room for gets its share", 1_000_000, 50, 100, 0, []int{1_240_000}, 0, 20_000, 500_000 / 102 * 5 / 2},
		{"a message the kept ones leave less than half the room for gets its share", 1_000_000, 50, 100, 0, []int{700_000}, 0, 20_000, 500_000 / 102 * 5 / 2},
		{"a message past a quarter of the threshold gets its share, even first", 100_000, 75, 4, 0, nil, 0, 98_000, 75_000 / 6 * 5 / 2},
		{"a message the output reserve leaves no room for gets its share", 65_536, 90, 6, 32_768, nil, 0, 30_000, 58_982 / 8 * 5 / 2},
		{"the active turn counts past the kept messages", 100_000, 75, 4, 0, []int{10_000, 10_000, 10, 10, 10, 10}, 6, 40_000, 75_000 / 6 * 5 / 2},
		{"a share below the floor gets the floor", 16_384, 75, 1000, 0, nil, 0, 40_000, minMessageLimit},
		{"an unknown window keeps the tool limit", 0, 75, 4, 0, nil, 0, 600_000, config.DefaultToolMaxResultChars},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := session.NewSessionManager("")
			for _, size := range tc.session {
				sessions.AddMessage(sessionKey, "user", strings.Repeat("s", size))
			}
			history := sessions.GetHistory(sessionKey)
			ts := &turnState{
				sessionKey:        sessionKey,
				persistedMessages: history[len(history)-tc.active:],
				agent: &AgentInstance{
					ContextWindow:         tc.window,
					SummarizeTokenPercent: tc.percent,
					KeepLastMessages:      tc.keep,
					MaxTokens:             tc.maxTokens,
					Sessions:              sessions,
				},
			}
			if got := al.messageLimit(ts, strings.Repeat("m", tc.message)); got != tc.want {
				t.Fatalf("messageLimit = %d, want %d", got, tc.want)
			}
		})
	}
}

// A message's saved copy is its only full one: the tool outputs saved after it
// must not prune it.
func TestSavedMessagesOutliveToolOutputs(t *testing.T) {
	al := &AgentLoop{cfg: &config.Config{}}
	ts := readerTurn(t)
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	trimmed := al.boundUserMessage(ts, full)
	for i := range maxSavedToolOutputs + 2 {
		if _, err := toolOutputs.save(ts.workspace, "exec", fmt.Sprintf("output %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	savedMessage(t, "after the tool outputs", trimmed, full)
}

// A trimmed message sent again with a line added (an edit) is trimmed again.
// The first trim's note, in the part the second leaves out, names where the
// middle of the original went; it goes along.
func TestTrimmingATrimmedMessageKeepsItsEarlierNote(t *testing.T) {
	al := &AgentLoop{cfg: &config.Config{}}
	ts := readerTurn(t)
	full := "start of the message " + strings.Repeat("m", 3*config.DefaultToolMaxResultChars) + " end of the message"
	first := al.boundUserMessage(ts, full)
	note := earlierMessageNote.FindString(first)
	if note == "" {
		t.Fatal("the first trim left no note")
	}
	edited := first + "\nOne more line."
	second := al.boundUserMessage(ts, edited)
	savedMessage(t, "second trim", second, edited)
	if !strings.Contains(second, note) {
		t.Fatalf(
			"the second trim dropped the first one's note; it keeps %q",
			earlierMessageNote.FindAllString(second, -1),
		)
	}
}

// A trim whose cut falls inside an earlier note moves the cut to the note's
// edge: the note leaves the visible part whole and is repeated, so the path to
// the first saved message stays readable.
func TestTrimmingKeepsAnEarlierNoteTheCutWouldSplit(t *testing.T) {
	limit := config.DefaultToolMaxResultChars
	first := trimMessage(strings.Repeat("a", 300_000), oversized{total: 300_000, path: "/saved/first.txt"}, limit)
	note := earlierMessageNote.FindString(first)
	for name, edited := range map[string]string{
		"at the start": first[900:] + strings.Repeat("c", 1000),
		"at the end":   strings.Repeat("c", 1000) + first[:len(first)-400],
	} {
		t.Run(name, func(t *testing.T) {
			over := oversized{total: utf8.RuneCountInString(edited), path: "/saved/edited.txt"}

			got := trimMessage(edited, over, limit)

			if n := utf8.RuneCountInString(got); n > limit {
				t.Fatalf("trimmed to %d runes, past the limit of %d", n, limit)
			}
			if n := strings.Count(got, note); n != 1 {
				t.Fatalf("the earlier note shows whole %d times, want once", n)
			}
			if n := strings.Count(got, "/saved/first.txt"); n != 1 {
				t.Fatalf("the first saved message is named %d times, want once", n)
			}
		})
	}
}

// savedConversations is a loop where each of keys sent the same message past
// the limit, and the folder it saved them in.
func savedConversations(t *testing.T, keys ...string) (*AgentLoop, string, string) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &simpleMockProvider{response: "ack"})
	t.Cleanup(al.Close)
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	for _, key := range keys {
		if _, err := al.ProcessDirectWithChannel(context.Background(), full, key, "test", "chat1"); err != nil {
			t.Fatal(err)
		}
	}
	dir := savedMessages.dir(cfg.Agents.Defaults.Workspace)
	if entries, _ := os.ReadDir(dir); len(entries) != len(keys) {
		t.Fatalf("the conversations saved %d files, want one each", len(entries))
	}
	return al, dir, full
}

// Deleting or clearing a conversation takes what it saved of the person's
// messages, and only that: another conversation's copy of the same text stays.
func TestRemovingAConversationRemovesItsSavedMessages(t *testing.T) {
	const removed, kept = "agent:main:removed", "agent:main:kept"
	for _, tc := range []struct {
		name   string
		remove func(t *testing.T, al *AgentLoop, sessions session.SessionStore)
	}{
		{"deleted", func(t *testing.T, al *AgentLoop, sessions session.SessionStore) {
			deleter, ok := sessions.(interface{ DeleteSession(key string) error })
			if !ok {
				t.Fatal("fixture lacks session deletion")
			}
			if err := al.RetireSession(t.Context(), removed, func() error { return deleter.DeleteSession(removed) }); err != nil {
				t.Fatal(err)
			}
		}},
		{"cleared", func(t *testing.T, al *AgentLoop, sessions session.SessionStore) {
			reply, err := al.ProcessDirectWithChannel(context.Background(), "/clear", removed, "test", "chat1")
			if err != nil || reply != "Chat history cleared!" {
				t.Fatalf("/clear answered %q, err %v", reply, err)
			}
			if got := len(sessions.GetHistory(removed)); got != 0 {
				t.Fatalf("/clear left %d messages", got)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			al, dir, full := savedConversations(t, removed, kept)
			sessions := al.GetRegistry().GetDefaultAgent().Sessions

			tc.remove(t, al, sessions)

			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Fatalf("%d saved files left, want the kept conversation's only", len(entries))
			}
			stored := sessions.GetHistory(kept)
			at := slices.IndexFunc(stored, func(m providers.Message) bool {
				return strings.Contains(m.Content, full[:32])
			})
			if at < 0 {
				t.Fatal("the kept conversation lacks its message")
			}
			savedMessage(t, "kept conversation", stored[at].Content, full)
		})
	}
}

type failingPublicCleanup struct{ testPublicProjector }

func (failingPublicCleanup) DeleteSession(string) error { return syscall.EIO }

// A /clear whose public media cleanup is left for the store's recovery is a
// clear: the history and the saved messages went.
func TestAClearWithItsRecoveryPendingIsAClear(t *testing.T) {
	const cleared = "agent:main:cleared"
	al, dir, _ := savedConversations(t, cleared)
	al.SetPublicHistoryProjector(func(string) memory.PublicHistoryProjector { return failingPublicCleanup{} })

	reply, err := al.ProcessDirectWithChannel(context.Background(), "/clear", cleared, "test", "chat1")
	if err != nil || reply != "Chat history cleared!" {
		t.Fatalf("/clear answered %q, err %v", reply, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("/clear left %d saved files", len(entries))
	}
}

// A /clear that empties the history but cannot take the saved messages says
// the history went: clearing again would take what was said since. What went
// wrong, with its path, stays in the log.
func TestAClearThatKeepsSavedMessagesSaysTheHistoryWent(t *testing.T) {
	const cleared = "agent:main:cleared"
	al, dir, _ := savedConversations(t, cleared)
	// A file in the folder's place: listing it fails.
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	reply, err := al.ProcessDirectWithChannel(context.Background(), "/clear", cleared, "test", "chat1")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Chat history cleared! Some saved copies of long messages could not be deleted."; reply != want {
		t.Fatalf("/clear answered %q, want %q", reply, want)
	}
	if got := len(al.GetRegistry().GetDefaultAgent().Sessions.GetHistory(cleared)); got != 0 {
		t.Fatalf("/clear left %d messages", got)
	}
}

// ingestCounter counts the messages a turn hands its context manager.
type ingestCounter struct {
	noopContextManager
	ingested int
}

func (c *ingestCounter) Ingest(context.Context, *IngestRequest) error {
	c.ingested++
	return nil
}

// A /clear elsewhere between the save and the append took the copy: the append
// writes it again, and one it cannot write keeps the message out of the history,
// and out of what the turn records and its context manager keeps.
func TestAMessageSavedBeforeAClearElsewhereIsSavedAgainWithItsAppend(t *testing.T) {
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	// The turn's prompt goes in with a receipt when the loop observes them, as the gateway's does.
	appends := map[string]func(*AgentLoop, *turnState, providers.Message){
		"a message the turn takes in": func(al *AgentLoop, ts *turnState, message providers.Message) {
			ts.persistTurnMessage(t.Context(), al, message)
		},
		"the turn's prompt, with a receipt": func(al *AgentLoop, ts *turnState, message providers.Message) {
			al.SetSessionHistoryReceiptObserver(func(string, []memory.CommittedHistoryMessage) {})
			ts.historyRunID = uuid.NewString()
			ts.persistUserPrompt(t.Context(), al, message)
		},
	}
	for name, appendTo := range appends {
		for _, writable := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, copy writable %v", name, writable), func(t *testing.T) {
				workspace := t.TempDir()
				open := func() *session.JSONLBackend {
					store, err := memory.NewJSONLStoreWithBeforeDelete(
						filepath.Join(workspace, "sessions"),
						func(key string) error { return removeSavedMessages(workspace, key) },
					)
					if err != nil {
						t.Fatal(err)
					}
					return session.NewJSONLBackend(store)
				}
				turnStore, elsewhere := open(), open()
				const key = "agent:main:raced"
				ts := readerTurn(t)
				ts.workspace, ts.sessionKey, ts.agent.Sessions = workspace, key, turnStore
				manager := &ingestCounter{}
				al := &AgentLoop{cfg: &config.Config{}, contextManager: manager}
				trimmed := al.boundUserMessage(ts, full)
				if err := elsewhere.ClearHistoryContext(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				dir := savedMessages.dir(workspace)
				if entries, _ := os.ReadDir(dir); len(entries) != 0 {
					t.Fatalf("the clear left %d saved files: the race did not happen", len(entries))
				}
				if !writable { // a file in the folder's place
					if err := os.Remove(dir); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dir, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				appendTo(al, ts, userPromptMessage(trimmed, nil))

				history, kept := elsewhere.GetHistory(key), 0
				if writable {
					kept = 1
				}
				if len(history) != kept || len(ts.persistedMessages) != kept || manager.ingested != kept {
					t.Fatalf("history %d, recorded %d, ingested %d; want %d each",
						len(history), len(ts.persistedMessages), manager.ingested, kept)
				}
				if writable {
					savedMessage(t, "appended after the clear", history[0].Content, full)
				} else if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}

				// Its append over, a reply naming the copy does not bring back what a clear took.
				if err := elsewhere.ClearHistoryContext(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				ts.persistTurnMessage(t.Context(), al, providers.Message{Role: "assistant", Content: trimmed})
				if got := len(elsewhere.GetHistory(key)); got != 1 {
					t.Fatalf("history holds %d messages after the reply, want it alone", got)
				}
				if entries, _ := os.ReadDir(dir); len(entries) != 0 {
					t.Fatalf("the reply wrote %d cleared messages again", len(entries))
				}
			})
		}
	}
}

func TestNextSubTurnResultSkipsEmptyOnes(t *testing.T) {
	al := NewAgentLoop(testConfig(t), bus.NewMessageBus(), &simpleMockProvider{})
	t.Cleanup(al.Close)
	ts := &turnState{pendingResults: make(chan *tools.ToolResult, 5)}
	for _, result := range []*tools.ToolResult{{}, {ForLLM: "A"}, nil, {ForLLM: "B"}} {
		ts.pendingResults <- result
	}
	close(ts.pendingResults)
	var got []string
	for {
		msg, ok := al.nextSubTurnResult(ts)
		if !ok {
			break
		}
		got = append(got, msg.Content)
	}
	if len(got) != 2 || !strings.Contains(got[0], "A") || !strings.Contains(got[1], "B") {
		t.Fatalf("took %q, want A and B", got)
	}
}

type aliasedSessions interface {
	EnsureSessionMetadata(key string, scope *session.SessionScope, aliases []string)
	DeleteSession(key string) error
}

func aliasedLoop(t *testing.T) (*AgentLoop, session.SessionStore, aliasedSessions, string) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true
	al := NewAgentLoop(cfg, bus.NewMessageBus(), &simpleMockProvider{response: "ack"})
	t.Cleanup(al.Close)
	sessions := al.GetRegistry().GetDefaultAgent().Sessions
	store, ok := sessions.(aliasedSessions)
	if !ok {
		t.Fatalf("fixture store %T lacks aliases or deletion", sessions)
	}
	return al, sessions, store, savedMessages.dir(cfg.Agents.Defaults.Workspace)
}

// A conversation deleted by an alias of its key loses what was saved under
// the key its messages came in with. A removal that fails leaves the
// conversation whole, so the retry by the same alias still finds the files.
func TestRetiringASessionByAliasRemovesItsSavedMessages(t *testing.T) {
	al, sessions, store, dir := aliasedLoop(t)
	const canonical, alias = "agent:main:aliased", "agent:main:alias-of-aliased"
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	if _, err := al.ProcessDirectWithChannel(context.Background(), full, canonical, "test", "chat1"); err != nil {
		t.Fatal(err)
	}
	store.EnsureSessionMetadata(canonical, nil, []string{alias})
	if canonicalSessionKey(sessions, alias) != canonical {
		t.Fatal("the alias does not resolve")
	}
	// A directory under a saved message's name cannot go while it holds a file;
	// it sorts before the saved message, which must go all the same.
	blocker := filepath.Join(dir, savedMessageStem(canonical)+"_.blocker")
	if err := os.MkdirAll(filepath.Join(blocker, "held"), 0o700); err != nil {
		t.Fatal(err)
	}
	retire := func() error {
		return al.RetireSession(t.Context(), alias, func() error { return store.DeleteSession(alias) })
	}

	if err := retire(); err == nil {
		t.Fatal("a saved message that could not be removed went unreported")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("%d entries left after the failure, want only the one in the way", len(entries))
	}
	if len(sessions.GetHistory(canonical)) == 0 {
		t.Fatal("the conversation went before its saved messages")
	}
	if err := os.Remove(filepath.Join(blocker, "held")); err != nil {
		t.Fatal(err)
	}
	if err := retire(); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("%d saved entries outlived the conversation", len(entries))
	}
	if len(sessions.GetHistory(canonical)) != 0 {
		t.Fatal("the conversation outlived its deletion")
	}
}

// A conversation promoted from a legacy key saved its messages under that key
// before: they go with it. The main session's are every agent's, and stay.
func TestRetiringAPromotedConversationRemovesWhatItSavedBefore(t *testing.T) {
	al, sessions, store, dir := aliasedLoop(t)
	const legacy, canonical, mainSession = "agent:main:legacy-chat", "agent:main:promoted", "agent:main:main"
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	// The main session first: a direct conversation names it as an alias.
	for _, key := range []string{mainSession, legacy} {
		if _, err := al.ProcessDirectWithChannel(context.Background(), full, key, "test", "chat1"); err != nil {
			t.Fatal(err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("saved %d files, want one per conversation", len(entries))
	}
	store.EnsureSessionMetadata(canonical, nil, []string{legacy, mainSession})
	if len(sessions.GetHistory(canonical)) == 0 {
		t.Fatal("the legacy conversation was not promoted")
	}

	remove := func() error { return store.DeleteSession(canonical) }
	if err := al.RetireSession(t.Context(), canonical, remove); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), savedMessageStem(mainSession)+"_") {
		t.Fatalf("saved files left: %v, want the main session's only", entries)
	}
}

// Another process links a legacy key; the delete reads it from disk, so what that key saved goes too.
func TestDeletingAConversationRemovesWhatAnotherProcessLinked(t *testing.T) {
	al, sessions, store, dir := aliasedLoop(t)
	const canonical, legacy = "agent:main:linked-elsewhere", "agent:main:legacy-elsewhere"
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	for _, key := range []string{legacy, canonical} {
		if _, err := al.ProcessDirectWithChannel(context.Background(), full+key, key, "test", "chat1"); err != nil {
			t.Fatal(err)
		}
	}
	if len(sessions.GetHistory(canonical)) == 0 {
		t.Fatal("the conversation kept no history")
	}
	other, err := memory.NewJSONLStore(filepath.Join(al.GetRegistry().GetDefaultAgent().Workspace, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	session.NewJSONLBackend(other).EnsureSessionMetadata(canonical, nil, []string{legacy})

	remove := func() error { return store.DeleteSession(canonical) }
	if err := al.RetireSession(t.Context(), canonical, remove); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("saved files left: %v, want none", entries)
	}
}

// A cron run saves its messages apart: each run has a key of its own, and its
// files would otherwise prune a conversation's only full copy.
func TestCronRunMessagesKeepTheirOwnQuota(t *testing.T) {
	al := &AgentLoop{cfg: &config.Config{}}
	ts := readerTurn(t)
	ts.sessionKey = "agent:main:chat"
	full := "start of the message " + strings.Repeat("m", config.DefaultToolMaxResultChars) + " end of the message"
	trimmed := al.boundUserMessage(ts, full)
	for i := range maxSavedToolOutputs + 2 {
		ts.sessionKey = fmt.Sprintf("agent:cron-job-%d", i)
		al.boundUserMessage(ts, fmt.Sprintf("run %d ", i)+full)
	}
	savedMessage(t, "after the cron runs", trimmed, full)
}

// Notes the start or the end still show take no place among those repeated.
func TestTrimmingRepeatsTheNotesOnlyTheOmittedPartHolds(t *testing.T) {
	note := func(i int) string {
		return fmt.Sprintf("[… 10 of this message's 20 characters omitted, too long for the conversation. "+
			"The full message is saved at /saved/%d.txt: read it in parts with read_file …]", i)
	}
	var shown strings.Builder
	for i := range maxEarlierMessageNotes + 1 {
		shown.WriteString(note(i) + "\n")
	}
	middle := strings.Repeat("a", 100_000) + note(99) + note(0) + strings.Repeat("b", 100_000)
	content := shown.String() + middle + " end"
	over := oversized{total: utf8.RuneCountInString(content), path: "/saved/new.txt"}
	got := trimMessage(content, over, 2*minMessageLimit)
	if !strings.Contains(got, earlierNotePrefix+note(99)) {
		t.Fatal("the note only the omitted part held was not repeated")
	}
	if n := strings.Count(got, earlierNotePrefix); n != 1 {
		t.Fatalf("%d notes repeated, want the omitted one only", n)
	}
}

// queueSubTurnResult stands for a subturn finishing while a tool runs.
func queueSubTurnResult(ctx context.Context, result string) {
	ts := turnStateFromContext(ctx)
	if ts.pendingResults == nil {
		ts.pendingResults = make(chan *tools.ToolResult, 4)
	}
	ts.pendingResults <- &tools.ToolResult{ForLLM: result}
}

// subTurnRespondHook answers for big_output, as a hook that responds does,
// while a subturn finishes.
type subTurnRespondHook struct {
	result string
	calls  atomic.Int32
}

func (h *subTurnRespondHook) BeforeTool(
	ctx context.Context,
	call *ToolCallHookRequest,
) (*ToolCallHookRequest, HookDecision, error) {
	n := int(h.calls.Add(1))
	queueSubTurnResult(ctx, fmt.Sprintf("%s (%d)", h.result, n))
	next := call.Clone()
	next.HookResult = &tools.ToolResult{ForLLM: bigOutput(200_000, n)}
	return next, HookDecision{Action: HookActionRespond}, nil
}

func (h *subTurnRespondHook) AfterTool(
	_ context.Context,
	result *ToolResultHookResponse,
) (*ToolResultHookResponse, HookDecision, error) {
	return result, HookDecision{Action: HookActionContinue}, nil
}

// A subturn result taken in after a tool is part of the active turn. Stored
// in the session but not as the turn's, it hid where the turn starts: the
// context retry then compacted the turn itself, request and tool result.
func TestContextRetryKeepsATurnThatTookInASubTurnResult(t *testing.T) {
	const subTurnResult = "the subturn read both reports"
	for _, hooked := range []bool{false, true} {
		name := map[bool]string{false: "after the tool runs", true: "after a hook answers for it"}[hooked]
		t.Run(name, func(t *testing.T) {
			cfg := windowedConfig(t)
			cfg.Tools.MaxResultChars = 10_000_000
			tool := &bigOutputTool{size: 200_000, onCall: func(ctx context.Context, _ int) {
				queueSubTurnResult(ctx, subTurnResult)
			}}
			turn := newWindowedTurn(t, cfg, tool, 20_000)
			hook := &subTurnRespondHook{result: subTurnResult}
			if hooked {
				if err := turn.al.MountHook(NamedHook("subturn-respond", hook)); err != nil {
					t.Fatal(err)
				}
			}
			const session = "sk_v1_subturn_retry"
			turn.agent.KeepLastMessages = noPostTurnSummary
			turn.run(t, session, "earlier question")
			turn.provider.toolRounds = 1

			turn.run(t, session, "take a snapshot")

			if n := turn.tool.calls.Load() + hook.calls.Load(); n != 1 {
				t.Fatalf("big_output answered %d times, want 1: the turn lost its own result and asked again", n)
			}
			history := turn.agent.Sessions.GetHistory(session)
			if len(history) == 0 || history[0].Content != "earlier question" {
				t.Fatal("the retry compacted the conversation")
			}
			calls := turn.provider.turnCalls()
			last := calls[len(calls)-1]
			if !slices.ContainsFunc(calls, func(c windowedCall) bool { return c.rejected }) {
				t.Fatal("no call was refused: the test did not reach the context retry")
			}
			for _, want := range []string{"take a snapshot", subTurnResult} {
				if last.rejected || !strings.Contains(last.content, want) {
					t.Fatalf("the call after the retry lost %q", want)
				}
			}
		})
	}
}

// Subturn results that arrive during a batch join after the batch's last
// result. Between two of them they split the batch, the history sent to the
// model dropped it whole, and the retry ran the tools again.
func TestSubTurnResultsJoinAfterTheWholeBatch(t *testing.T) {
	const subTurnResult = "a subturn finished"
	for _, hooked := range []bool{false, true} {
		name := map[bool]string{false: "after the tools run", true: "after a hook answers for them"}[hooked]
		t.Run(name, func(t *testing.T) {
			cfg := windowedConfig(t)
			cfg.Tools.MaxResultChars = 10_000_000
			tool := &bigOutputTool{size: 200_000, onCall: func(ctx context.Context, n int) {
				queueSubTurnResult(ctx, fmt.Sprintf("%s (%d)", subTurnResult, n))
			}}
			turn := newWindowedTurn(t, cfg, tool, 20_000)
			hook := &subTurnRespondHook{result: subTurnResult}
			if hooked {
				if err := turn.al.MountHook(NamedHook("subturn-respond", hook)); err != nil {
					t.Fatal(err)
				}
			}
			const session = "sk_v1_subturn_batch"
			turn.agent.KeepLastMessages = noPostTurnSummary
			turn.run(t, session, "earlier question")
			turn.provider.toolRounds, turn.provider.batch = 2, 2

			turn.run(t, session, "take two snapshots")

			if n := turn.tool.calls.Load() + hook.calls.Load(); n != 2 {
				t.Fatalf("big_output answered %d times, want 2: the turn lost its batch and asked again", n)
			}
			history := turn.agent.Sessions.GetHistory(session)
			at := slices.IndexFunc(history, func(m providers.Message) bool { return len(m.ToolCalls) == 2 })
			if at < 0 || len(history) < at+5 {
				t.Fatal("the batch and the two subturn results are not in the history")
			}
			for i, want := range []string{"tool", "tool", "(1)", "(2)"} {
				got := history[at+1+i]
				if got.Role != want && !strings.Contains(got.Content, want) {
					t.Fatalf("message %d after the batch is a %s, want %q", i+1, got.Role, want)
				}
			}
		})
	}
}

// The tool definitions ride on every call: a large set leaves the call less
// room than the threshold.
func TestMessageLimitCountsTheToolDefinitions(t *testing.T) {
	al := &AgentLoop{cfg: &config.Config{}}
	registry := tools.NewToolRegistry()
	registry.Register(describedTool{fakeTool{name: "described"}, strings.Repeat("d", 60_000)})
	ts := &turnState{sessionKey: "agent:main:limit", agent: &AgentInstance{
		ContextWindow:         65_536,
		SummarizeTokenPercent: 90,
		KeepLastMessages:      6,
		MaxTokens:             32_768,
		Sessions:              session.NewSessionManager(""),
		Tools:                 registry,
	}}
	if got, want := al.messageLimit(ts, strings.Repeat("m", 19_500)), 58_982/8*5/2; got != want {
		t.Fatalf("messageLimit = %d, want %d", got, want)
	}
}

type describedTool struct {
	fakeTool
	description string
}

func (d describedTool) Description() string { return d.description }

// The call carries the output reserve, the system prompt and the tools: a first
// message the threshold has room for could still leave the call past the
// window, and the turn failed refusing to drop its own messages.
func TestAFirstMessageLeavesTheCallRoomInASmallWindow(t *testing.T) {
	cfg := testConfig(t)
	cfg.Tools.ReadFile.Enabled = true
	cfg.Agents.Defaults.ContextWindow = 65_536
	cfg.Agents.Defaults.MaxTokens = 32_768
	cfg.Agents.Defaults.SummarizationThresholdPercent = 90
	cfg.Agents.Defaults.KeepLastMessages = 6
	provider := &windowedToolProvider{window: 65_536}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	t.Cleanup(al.Close)
	// A tool set the size of a few connectors'.
	al.RegisterTool(describedTool{fakeTool{name: "connector"}, strings.Repeat("d", 25_000)})

	message := "start " + strings.Repeat("lorem ipsum dolor sit amet, ", 2_300) + " end"
	if _, err := al.ProcessDirectWithChannel(
		context.Background(),
		message,
		"agent:main:small",
		"test",
		"chat1",
	); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(provider.turnCalls(), func(c windowedCall) bool { return c.rejected }) {
		t.Fatal("a call went past the window")
	}
}

// A session fed only messages past its window's share was cut after every
// turn: what it kept already crossed the threshold. With many messages kept,
// the whole ones filled what it kept, and it was cut turn after turn.
func TestOversizedMessagesLetTheSessionStayBelowTheThreshold(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		window, percent, keep int
		turns, message        int
	}{
		{"messages a third of the threshold", 100_000, 0, 0, 12, 98_000},
		{"many kept messages, each three shares", 300_000, 50, 60, 80, 18_141},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Tools.ReadFile.Enabled = true
			cfg.Agents.Defaults.ContextWindow = tc.window
			cfg.Agents.Defaults.SummarizationThresholdPercent = tc.percent
			cfg.Agents.Defaults.KeepLastMessages = tc.keep
			al := NewAgentLoop(cfg, bus.NewMessageBus(), &simpleMockProvider{response: "ack"})
			t.Cleanup(al.Close)
			sessions := al.GetRegistry().GetDefaultAgent().Sessions

			const sessionKey = "agent:main:message-share"
			cuts, kept, lastCut := 0, 0, -2
			for turn := range tc.turns {
				message := fmt.Sprintf("message %02d ", turn) + strings.Repeat("x", tc.message)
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
					if lastCut == turn-1 {
						t.Fatalf("the history was cut after turns %d and %d in a row", turn-1, turn)
					}
					cuts, lastCut = cuts+1, turn
				}
				kept = n
			}
			if cuts > tc.turns/3 {
				t.Fatalf("the history was cut after %d of %d turns", cuts, tc.turns)
			}
		})
	}
}
