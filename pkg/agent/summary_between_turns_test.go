package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
)

// startTurn registers a turn of key that has written its prompt.
func startTurn(al *AgentLoop, agent *AgentInstance, key, turnID string) *turnState {
	opts := makeTestProcessOpts(key)
	opts.Dispatch = DispatchRequest{SessionKey: key}
	ts := newTurnState(agent, opts, turnEventScope{turnID: turnID})
	al.registerActiveTurn(ts)
	prompt := providers.Message{Role: "user", Content: "pergunta de " + turnID}
	ts.appendHistoryMessage(prompt)
	ts.recordPersistedMessage(prompt)
	return ts
}

// summarizeAcrossTurns runs a summary that a turn interrupts, and returns
// once the finished summary waits for that turn.
func summarizeAcrossTurns(
	t *testing.T,
	al *AgentLoop,
	key string,
	startTurns func(),
) (done <-chan struct{}) {
	t.Helper()
	agent := al.registry.GetDefaultAgent()
	agent.KeepLastMessages = 2
	agent.Provider = &duringSummaryProvider{during: startTurns}
	manager := al.contextManager.(*legacyContextManager)
	manager.summarizing.Store(agent.ID+":"+key, &compactionEntry{startedAt: time.Now()})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		manager.summarizeSession(context.Background(), agent, key, nil)
	}()
	waitFor(t, "the summary to wait for the turn", func() bool { return al.mirror.awaitsRelease(key) })
	if manager.CompactionState(key).Active {
		t.Error("a summary waiting for the turn shows as compacting")
	}
	return finished
}

func requireUncompacted(t *testing.T, store *memory.JSONLStore, key string, before memory.ContentFrame) {
	t.Helper()
	frame, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || frame.Summary != before.Summary || *frame.Entries[0].Ref != *before.Entries[0].Ref {
		t.Fatal("the summary was committed under a running turn", frame.Summary, err)
	}
}

// A stopped turn puts back the history it started from. A summary committed
// under it would be undone and cost the session its content identity, so the
// summary waits for the turn to end and lands before the next one.
func TestSummaryWaitsForTheTurnThatStartedDuringIt(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			al, store, before, key := newContentCompactionLoop(t)
			agent := al.registry.GetDefaultAgent()
			var ts *turnState
			done := summarizeAcrossTurns(t, al, key, func() { ts = startTurn(al, agent, key, "turn-a") })
			requireUncompacted(t, store, key, before)
			want := 4
			if stopped {
				if err := al.HardAbort(key); err != nil {
					t.Fatal(err)
				}
				if _, err := al.abortTurn(ts); err != nil {
					t.Fatal("stop refused", err)
				}
				want = 3
			}
			al.clearActiveTurn(ts)
			<-done
			after, err := store.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || after.Summary != "resumo" ||
				*after.Entries[0].Ref != *before.Entries[2].Ref || len(after.Entries) != want {
				t.Fatal("summary after the turn", len(after.Entries), "messages, want", want, after, err)
			}
			if !stopped && after.Entries[3].Message.Content != "pergunta de turn-a" {
				t.Fatal("the completed turn's prompt was lost", after.Entries)
			}
		})
	}
}

// Two webhook turns of one session run together, and a placeholder claims the
// session before its turn: the summary waits for all of them.
func TestSummaryWaitsForEveryClaimOnTheSession(t *testing.T) {
	t.Run("two turns", func(t *testing.T) {
		al, store, before, key := newContentCompactionLoop(t)
		agent := al.registry.GetDefaultAgent()
		var first, second *turnState
		done := summarizeAcrossTurns(t, al, key, func() {
			first = startTurn(al, agent, key, "turn-a")
			second = startTurn(al, agent, key, "turn-b")
		})
		// The second turn replaced the first as the session's active turn; only
		// the turn count still says the first one runs.
		al.clearActiveTurn(second)
		waitFor(t, "the summary to wait for the first turn", func() bool { return al.mirror.awaitsRelease(key) })
		requireUncompacted(t, store, key, before)
		al.clearActiveTurn(first)
		<-done
		if after := agent.Sessions.GetSummary(key); after != "resumo" {
			t.Fatal("summary not committed after the last turn", after)
		}
	})
	t.Run("placeholder", func(t *testing.T) {
		al, store, before, key := newContentCompactionLoop(t)
		agent := al.registry.GetDefaultAgent()
		placeholder := &turnState{turnID: makePendingTurnID(key, 1), phase: TurnPhaseSetup}
		done := summarizeAcrossTurns(t, al, key, func() { al.activeTurnStates.LoadOrStore(key, placeholder) })
		requireUncompacted(t, store, key, before)
		al.releaseSessionTurnState(key, placeholder)
		<-done
		if after := agent.Sessions.GetSummary(key); after != "resumo" {
			t.Fatal("summary not committed after the placeholder", after)
		}
	})
}

func TestNextTurnStartsAfterTheSummaryCommit(t *testing.T) {
	al, _, _, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	registered := make(chan *turnState)
	al.writeBetweenTurns(key, func() {
		go func() { registered <- startTurn(al, agent, key, "turn-next") }()
		select {
		case ts := <-registered:
			al.clearActiveTurn(ts)
			t.Fatal("a turn started during the summary commit")
		case <-time.After(100 * time.Millisecond):
		}
	})
	al.clearActiveTurn(<-registered)
}

// During a rolling deploy the old pod commits a summary while this one runs a
// turn. Stopping that turn keeps the summary.
func TestStoppedTurnKeepsASummaryAnotherProcessCommitted(t *testing.T) {
	for _, hardAbort := range []bool{false, true} {
		t.Run(fmt.Sprintf("hardAbort=%t", hardAbort), func(t *testing.T) {
			dir := t.TempDir()
			al, store, before, key := newDistinctContentLoop(t, dir)
			agent := al.registry.GetDefaultAgent()
			other := newCMTestAgentLoop(testConfig(t))
			t.Cleanup(other.Close)
			otherStore, err := memory.NewJSONLStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			otherAgent := other.registry.GetDefaultAgent()
			otherAgent.Sessions = session.NewJSONLBackend(otherStore)
			otherAgent.KeepLastMessages = 2
			var ts *turnState
			otherAgent.Provider = &duringSummaryProvider{during: func() {
				ts = startTurn(al, agent, key, "turn-a")
				ts.refreshRestorePointFromSession(agent) // as a context retry does
				if len(ts.restorePointRefs) != len(ts.restorePointHistory) {
					t.Error("restore point refs do not match its messages")
				}
			}}
			other.contextManager.(*legacyContextManager).summarizeSession(context.Background(), otherAgent, key, nil)
			defer al.clearActiveTurn(ts)
			confirmPendingCompaction(t, otherStore, key)
			if hardAbort {
				if err = al.HardAbort(key); err != nil {
					t.Fatal(err)
				}
				cut, readErr := store.ReadHistoryContentFrame(t.Context(), key)
				if readErr != nil || cut.IdentityStatus != memory.ContentIdentityKnown || len(cut.Entries) != 3 ||
					cut.Entries[0].Message.Content != "q2" {
					t.Fatal("hard abort did not cut back to what the summary kept", cut, readErr)
				}
			}
			if _, err = al.abortTurn(ts); err != nil {
				t.Fatal("stop refused", err)
			}
			after, err := store.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || after.Summary != "resumo" ||
				len(after.Entries) != 3 || *after.Entries[0].Ref != *before.Entries[2].Ref ||
				after.Entries[0].Message.Content != "q2" {
				t.Fatal("stopping the turn undid the other process's summary", after, err)
			}
		})
	}
}

// newDistinctContentLoop is newContentCompactionLoopAt with distinct texts,
// so a stale window cannot pass for the compacted one.
func newDistinctContentLoop(t *testing.T, dir string) (*AgentLoop, *memory.JSONLStore, memory.ContentFrame, string) {
	t.Helper()
	al := newCMTestAgentLoop(testConfig(t))
	t.Cleanup(al.Close)
	store, err := memory.NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := "sk_v1_distinct_compaction"
	backend := session.NewJSONLBackend(store)
	al.registry.GetDefaultAgent().Sessions = backend
	for i, content := range []string{"q1", "a1", "q2", "a2", "q3"} {
		role := map[bool]string{true: "user", false: "assistant"}[i%2 == 0]
		if err = backend.AppendMessage(key, providers.Message{Role: role, Content: content}); err != nil {
			t.Fatal(err)
		}
	}
	observed, err := backend.ReadHistoryContentFrame(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := backend.InitializeHistoryContentIdentity(t.Context(), key, observed.Observation)
	if err != nil {
		t.Fatal(err)
	}
	return al, store, frame, key
}

// summaryAfterCut lets another process's summary land right after the stop's
// history cut.
type summaryAfterCut struct {
	*session.JSONLBackend
	commit func()
}

func (s *summaryAfterCut) SetHistoryContext(ctx context.Context, key string, history []providers.Message) error {
	err := s.JSONLBackend.SetHistoryContext(ctx, key, history)
	if commit := s.commit; commit != nil {
		s.commit = nil
		commit()
	}
	return err
}

func TestStoppedTurnDoesNotWriteAnOlderSummaryOverANewOne(t *testing.T) {
	al, store, _, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	view, err := readContentCompactionView(t.Context(), agent, key)
	if err != nil {
		t.Fatal(err)
	}
	ts := startTurn(al, agent, key, "turn-a")
	defer al.clearActiveTurn(ts)
	agent.Sessions = &summaryAfterCut{JSONLBackend: agent.Sessions.(*session.JSONLBackend), commit: func() {
		if _, commitErr := view.commit(t.Context(), key, "resumo novo", 2); commitErr != nil {
			t.Error(commitErr)
		}
	}}
	if _, err = al.abortTurn(ts); err != nil {
		t.Fatal(err)
	}
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.Summary != "resumo novo" || len(after.Entries) != 3 {
		t.Fatal("the stop wrote back the summary of messages that are gone", after.Summary, len(after.Entries), err)
	}
}

func TestStoppedTurnRestoresASessionThatLostItsContentIdentity(t *testing.T) {
	al, store, _, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	ts := startTurn(al, agent, key, "turn-a")
	defer al.clearActiveTurn(ts)
	reshaped := agent.Sessions.GetHistory(key)
	reshaped[0].Content = "rewritten"
	agent.Sessions.SetHistory(key, reshaped)
	if frame, err := store.ReadHistoryContentFrame(t.Context(), key); err != nil ||
		frame.IdentityStatus == memory.ContentIdentityKnown {
		t.Fatal("fixture kept the content identity", err)
	}
	if _, err := al.abortTurn(ts); err != nil {
		t.Fatal(err)
	}
	if left := len(agent.Sessions.GetHistory(key)); left != 5 {
		t.Fatal("stop left", left, "messages, want the 5 the turn started from")
	}
}
