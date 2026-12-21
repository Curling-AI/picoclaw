package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/config"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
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
	al.writeBetweenTurns(key, time.Minute, func() {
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
			// Distinct texts: the stale cache must not pass for the compacted window.
			al, store, before, key := newContentCompactionLoopAt(t, dir, "q1", "a1", "q2", "a2", "q3")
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

// A session that stays busy, like one whose placeholder was never released,
// drops the summary instead of holding it.
func TestSummaryWaitGivesUpOnASessionThatStaysBusy(t *testing.T) {
	al, _, _, key := newContentCompactionLoop(t)
	al.activeTurnStates.Store(key, &turnState{turnID: makePendingTurnID(key, 1), phase: TurnPhaseSetup})
	wrote := false
	if al.writeBetweenTurns(key, 20*time.Millisecond, func() { wrote = true }) || wrote {
		t.Fatal("the write ran while the session stayed busy")
	}
	if al.mirror.awaitsRelease(key) {
		t.Fatal("the dropped wait still marks the session")
	}
}

func TestContinueReleasesTheSessionWhenItsTurnFailsToStart(t *testing.T) {
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	if err := al.Steer(providers.Message{Role: "user", Content: "and then?"}); err != nil {
		t.Fatal(err)
	}
	cfg.Agents.Defaults.TurnProfile = config.TurnProfileConfig{
		Enabled: true, History: config.TurnProfileBlock{Mode: config.TurnProfileModeCustom},
	}
	if _, err := al.Continue(t.Context(), "test-session", "test", "chat1"); err == nil {
		t.Fatal("fixture: the turn started")
	}
	if al.getActiveTurnState("test-session") != nil {
		t.Fatal("a turn that failed to start kept the session")
	}
}

// Past its timeout a summary may be the truncated fallback of failed calls.
func TestSummaryAfterItsTimeoutIsNotCommitted(t *testing.T) {
	al, store, before, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	agent.KeepLastMessages = 2
	expired, cancel := context.WithCancel(context.Background())
	agent.Provider = &duringSummaryProvider{during: cancel}
	al.contextManager.(*legacyContextManager).summarizeSession(expired, agent, key, nil)
	requireUncompacted(t, store, key, before)
}

// Without a content identity nothing else refuses a summary that waited while
// the session was cleared or cut.
func TestSummaryWithoutContentIdentityChecksTheSessionAfterItsWait(t *testing.T) {
	for name, change := range map[string]func(*AgentLoop, session.SessionStore){
		"cleared": func(al *AgentLoop, _ session.SessionStore) {
			if err := al.contextManager.Clear(context.Background(), mirrorChatSession); err != nil {
				t.Fatal(err)
			}
		},
		"cut": func(_ *AgentLoop, sessions session.SessionStore) {
			sessions.SetHistory(mirrorChatSession, sessions.GetHistory(mirrorChatSession)[2:])
		},
		"summarized": func(_ *AgentLoop, sessions session.SessionStore) {
			sessions.SetSummary(mirrorChatSession, "outro resumo")
		},
	} {
		t.Run(name, func(t *testing.T) {
			al, sessions := newMirrorLoop(t)
			agent := al.registry.GetDefaultAgent()
			agent.KeepLastMessages = 2
			sessions.SetHistory(mirrorChatSession, []providers.Message{
				msg("user", "Q1"), msg("assistant", "A1"), msg("user", "Q2"), msg("assistant", "A2"), msg("user", "Q3"),
			})
			var ts *turnState
			agent.Provider = &duringSummaryProvider{during: func() {
				ts = startTurn(al, agent, mirrorChatSession, "turn-a")
			}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, mirrorChatSession, nil)
			}()
			waitFor(
				t,
				"the summary to wait for the turn",
				func() bool { return al.mirror.awaitsRelease(mirrorChatSession) },
			)
			change(al, sessions)
			want, wantSummary := sessions.GetHistory(mirrorChatSession), sessions.GetSummary(mirrorChatSession)
			al.clearActiveTurn(ts)
			<-done
			if got := sessions.GetSummary(mirrorChatSession); got != wantSummary {
				t.Fatal("a summary of a changed session was written", got)
			}
			if got := sessions.GetHistory(mirrorChatSession); !messageSlicesEquivalent(got, want) {
				t.Fatal("the dropped summary still cut the session", len(got), len(want))
			}
		})
	}
}

// startOtherProcess opens dir as a second process would, compacting at keep.
func startOtherProcess(t *testing.T, dir string, keep int) (*AgentLoop, *AgentInstance, *memory.JSONLStore) {
	t.Helper()
	other := newCMTestAgentLoop(testConfig(t))
	t.Cleanup(other.Close)
	store, err := memory.NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	agent := other.registry.GetDefaultAgent()
	agent.Sessions = session.NewJSONLBackend(store)
	agent.KeepLastMessages = keep
	return other, agent, store
}

// The other process kept none of the turn's restore point: the stop takes out
// the turn's own message and nothing comes back.
func TestStoppedTurnKeepsASummaryThatKeptNoneOfItsRestorePoint(t *testing.T) {
	dir := t.TempDir()
	al, store, _, key := newContentCompactionLoopAt(t, dir, "q1", "a1", "q2", "a2", "q3", "a3")
	agent := al.registry.GetDefaultAgent()
	ts := startTurn(al, agent, key, "turn-a")
	defer al.clearActiveTurn(ts)
	other, otherAgent, otherStore := startOtherProcess(t, dir, 1)
	otherAgent.Provider = &duringSummaryProvider{during: func() {}}
	other.contextManager.(*legacyContextManager).summarizeSession(context.Background(), otherAgent, key, nil)
	confirmPendingCompaction(t, otherStore, key)
	if kept, err := store.ReadHistoryContentFrame(t.Context(), key); err != nil || len(kept.Entries) != 1 {
		t.Fatal("fixture: the summary should keep only the turn's prompt", kept.Entries, err)
	}
	if _, err := al.abortTurn(ts); err != nil {
		t.Fatal("stop refused", err)
	}
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || after.Summary != "resumo" ||
		len(after.Entries) != 0 {
		t.Fatal("the stop brought back what the summary covered", after, err)
	}
}

// Cleared by another process while the turn ran: stopping it brings back
// neither the old history nor the old summary.
func TestStoppedTurnLeavesASessionClearedWhileItRan(t *testing.T) {
	for _, tc := range []struct{ startedEmpty, writtenAfter bool }{
		{false, false}, {false, true}, {true, false}, {true, true},
	} {
		t.Run(fmt.Sprintf("startedEmpty=%t,writtenAfter=%t", tc.startedEmpty, tc.writtenAfter), func(t *testing.T) {
			dir := t.TempDir()
			al, store, _, key := newContentCompactionLoopAt(t, dir)
			agent := al.registry.GetDefaultAgent()
			if tc.startedEmpty {
				agent.Sessions.SetHistory(key, nil)
				if empty, err := store.ReadHistoryContentFrame(t.Context(), key); err != nil ||
					empty.IdentityStatus != memory.ContentIdentityKnown || len(empty.Entries) != 0 {
					t.Fatal("fixture: the session should be empty with a content identity", empty, err)
				}
			}
			agent.Sessions.SetSummary(key, "resumo anterior")
			ts := startTurn(al, agent, key, "turn-a")
			defer al.clearActiveTurn(ts)
			other, otherAgent, _ := startOtherProcess(t, dir, 2)
			if err := other.contextManager.Clear(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.writtenAfter {
				otherAgent.Sessions.AddMessage(key, "user", "pergunta depois do clear")
				want = 1
			}
			if _, err := al.abortTurn(ts); err != nil {
				t.Fatal("stop refused", err)
			}
			after, err := store.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || after.Summary != "" || len(after.Entries) != want {
				t.Fatal("the stop brought back the cleared conversation", after.Summary, after.Entries, err)
			}
		})
	}
}

// appendOnFirstRead writes a message right after the first frame it serves, as
// another writer would between a forced compression's read and its commit.
type appendOnFirstRead struct {
	*session.JSONLBackend
	appended bool
}

func (s *appendOnFirstRead) ReadHistoryContentFrame(ctx context.Context, key string) (memory.ContentFrame, error) {
	frame, err := s.JSONLBackend.ReadHistoryContentFrame(ctx, key)
	if !s.appended {
		s.appended = true
		s.AddMessage(key, "user", "escrita durante o corte")
	}
	return frame, err
}

func TestForcedCompressionCountsWhatWasAppendedBeforeItsCommit(t *testing.T) {
	al, _, _, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	agent.Sessions = &appendOnFirstRead{JSONLBackend: agent.Sessions.(*session.JSONLBackend)}
	result, ok, err := al.contextManager.(*legacyContextManager).forceCompressionContext(t.Context(), key, 0)
	if err != nil || !ok {
		t.Fatal("forced compression did not commit", err)
	}
	if left := len(agent.Sessions.GetHistory(key)); result.RemainingMessages != left {
		t.Fatal("forced compression reports", result.RemainingMessages, "messages left, the session has", left)
	}
}

// An edit keeps the message's occurrence: stopping the turn keeps every message
// it started from, with the other process's edit.
func TestStoppedTurnKeepsAnEditAnotherProcessMade(t *testing.T) {
	for _, hardAbort := range []bool{false, true} {
		t.Run(fmt.Sprintf("hardAbort=%t", hardAbort), func(t *testing.T) {
			dir := t.TempDir()
			al, store, before, key := newContentCompactionLoopAt(t, dir, "q1", "a1", "q2", "a2", "q3")
			agent := al.registry.GetDefaultAgent()
			ts := startTurn(al, agent, key, "turn-a")
			defer al.clearActiveTurn(ts)
			_, _, otherStore := startOtherProcess(t, dir, 2)
			read, err := otherStore.ReadHistoryContentFrame(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			plan := memory.ContentEditPlan{
				DomainID: read.DomainID, BeforeState: read.StateToken, Entries: read.Entries, Summary: read.Summary,
			}
			plan.Entries[0].Message.Content = "q1 editada"
			edited, err := otherStore.CommitHistoryContentEdit(t.Context(), key, plan)
			if err != nil {
				t.Fatal(err)
			}
			confirmPendingMutation(t, otherStore, key)
			if hardAbort {
				if err = al.HardAbort(key); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = al.abortTurn(ts); err != nil {
				t.Fatal("stop refused", err)
			}
			after, err := store.ReadHistoryContentFrame(t.Context(), key)
			if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || len(after.Entries) != 5 ||
				after.Entries[0].Message.Content != "q1 editada" || *after.Entries[0].Ref != *edited.Entries[0].Ref ||
				*after.Entries[4].Ref != *before.Entries[4].Ref {
				t.Fatal("the stop lost the conversation or the other process's edit", after.Entries, err)
			}
		})
	}
}

func confirmPendingMutation(t *testing.T, store *memory.JSONLStore, key string) {
	t.Helper()
	pending, err := store.ReadLatestHistoryContentMutation(t.Context(), key)
	if err != nil || pending.Status != memory.ContentMutationPending {
		t.Fatal("no mutation to confirm", pending, err)
	}
	tr := pending.Transition
	if err = store.AcknowledgeHistoryContentMutation(t.Context(), key, memory.ContentMutationAppliedAck{
		DomainID: tr.DomainID, MutationID: tr.MutationID, IntentDigest: tr.IntentDigest, Kind: tr.Kind,
		BeforeState: tr.BeforeState, AfterState: tr.AfterState, Before: tr.Before, After: tr.After,
		AppliedCommitID: "applied",
	}); err != nil {
		t.Fatal(err)
	}
}

type failingSave struct{ session.SessionStore }

func (failingSave) Save(string) error { return errors.New("disk full") }

// A summary that was not saved does not tell subscribers it was.
func TestSummaryThatFailsToSaveIsNotAnnounced(t *testing.T) {
	al, sessions := newMirrorLoop(t)
	agent := al.registry.GetDefaultAgent()
	agent.KeepLastMessages = 2
	sessions.SetHistory(mirrorChatSession, []providers.Message{
		msg("user", "Q1"), msg("assistant", "A1"), msg("user", "Q2"), msg("assistant", "A2"), msg("user", "Q3"),
	})
	agent.Sessions = failingSave{sessions}
	agent.Provider = &duringSummaryProvider{during: func() {}}
	events, closeEvents := subscribeRuntimeEventsForTest(t, al, 8, runtimeevents.KindAgentSessionSummarize)
	defer closeEvents()
	(&legacyContextManager{al: al}).summarizeSession(context.Background(), agent, mirrorChatSession, nil)
	select {
	case event := <-events:
		t.Fatal("an unsaved summary was announced", event.Payload)
	case <-time.After(200 * time.Millisecond):
	}
}

// Another process compacted the session and then cut its end, as a rollback
// does: the stop keeps the compaction and, as before, puts back the cut end.
func TestStoppedTurnKeepsACompactionFollowedByACut(t *testing.T) {
	dir := t.TempDir()
	al, store, _, key := newContentCompactionLoopAt(t, dir, "q1", "a1", "q2", "a2", "q3")
	agent := al.registry.GetDefaultAgent()
	ts := startTurn(al, agent, key, "turn-a")
	defer al.clearActiveTurn(ts)
	other, otherAgent, otherStore := startOtherProcess(t, dir, 4)
	otherAgent.Provider = &duringSummaryProvider{during: func() {}}
	other.contextManager.(*legacyContextManager).summarizeSession(context.Background(), otherAgent, key, nil)
	confirmPendingCompaction(t, otherStore, key)
	otherAgent.Sessions.SetHistory(key, otherAgent.Sessions.GetHistory(key)[:1])
	if cut, err := store.ReadHistoryContentFrame(t.Context(), key); err != nil || len(cut.Entries) != 1 ||
		cut.Entries[0].Message.Content != "q2" {
		t.Fatal("fixture: the session should keep only q2", cut.Entries, err)
	}
	if _, err := al.abortTurn(ts); err != nil {
		t.Fatal("stop refused", err)
	}
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	got := make([]string, 0, len(after.Entries))
	for _, entry := range after.Entries {
		got = append(got, entry.Message.Content)
	}
	if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || after.Summary != "resumo" ||
		fmt.Sprint(got) != "[q2 a2 q3]" {
		t.Fatal("the stop did not keep the compaction and put back the cut end", got, after.Summary, err)
	}
}
