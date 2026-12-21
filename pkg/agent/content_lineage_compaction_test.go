package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
)

func newContentCompactionLoop(t *testing.T) (*AgentLoop, *memory.JSONLStore, memory.ContentFrame, string) {
	t.Helper()
	return newContentCompactionLoopAt(t, t.TempDir())
}

// newContentCompactionLoopAt starts the session with contents, alternating user
// and assistant, or with five equal messages.
func newContentCompactionLoopAt(
	t *testing.T,
	dir string,
	contents ...string,
) (*AgentLoop, *memory.JSONLStore, memory.ContentFrame, string) {
	t.Helper()
	al := newCMTestAgentLoop(testConfig(t))
	t.Cleanup(al.Close)
	store, err := memory.NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := "sk_v1_content_context_compaction"
	backend := session.NewJSONLBackend(store)
	al.registry.GetDefaultAgent().Sessions = backend
	at := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	if len(contents) == 0 {
		contents = []string{"same", "same", "same", "same", "same"}
	}
	for i, content := range contents {
		role := map[bool]string{true: "user", false: "assistant"}[i%2 == 0]
		if err = backend.AppendMessage(
			key,
			providers.Message{Role: role, Content: content, CreatedAt: &at},
		); err != nil {
			t.Fatal(err)
		}
	}
	before, err := backend.ReadHistoryContentFrame(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := backend.InitializeHistoryContentIdentity(t.Context(), key, before.Observation)
	if err != nil {
		t.Fatal(err)
	}
	return al, store, frame, key
}

func TestContentLineageContextCompactionKeepsExactTransitionAfterLateCron(t *testing.T) {
	al, store, before, key := newContentCompactionLoop(t)
	events, closeEvents := subscribeRuntimeEventsForTest(t, al, 8, runtimeevents.KindAgentContextCompress)
	defer closeEvents()
	if err := al.contextManager.Compact(
		t.Context(),
		&CompactRequest{SessionKey: key, Reason: ContextCompressReasonRetry},
	); err != nil {
		t.Fatal(err)
	}
	event := waitForRuntimeEvent(
		t,
		events,
		time.Second,
		func(event runtimeevents.Event) bool { return event.Kind == runtimeevents.KindAgentContextCompress },
	)
	payload, ok := event.Payload.(ContextCompressPayload)
	if !ok || payload.ContentTransition == nil {
		t.Fatal("ContextManager committed no immutable content transition")
	}
	transition := *payload.ContentTransition
	if len(transition.Dropped) != 2 || len(transition.Retained) != 3 ||
		transition.Dropped[1] != *before.Entries[1].Ref ||
		transition.Retained[1] != *before.Entries[3].Ref {
		t.Fatal("duplicate answers changed occurrences", transition)
	}
	if err := store.AddFullMessage(
		t.Context(),
		key,
		providers.Message{
			Role:     "assistant",
			Content:  "late cron",
			Delivery: &providers.Delivery{Origin: "cron:job:run-b", At: time.Now()},
		},
	); err != nil {
		t.Fatal(err)
	}
	committed, err := store.ReadHistoryCompactionFrame(t.Context(), key, transition.MutationID, memory.ContentAfter)
	if err != nil {
		t.Fatal(err)
	}
	if len(committed.Entries) != 3 || committed.StateToken != transition.AfterState ||
		committed.Entries[2].Message.Content != "same" {
		t.Fatal("late cron substituted the committed postimage", committed)
	}
	current, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || len(current.Entries) != 4 || current.Entries[3].Message.Delivery.Origin != "cron:job:run-b" ||
		current.StateToken == transition.AfterState {
		t.Fatal("late cron was lost or mistaken for committed postimage", current, err)
	}
	if !reflect.DeepEqual(transition, *payload.ContentTransition) {
		t.Fatal("event changed after a later append")
	}
}

func TestContentLineageContextCompactionPropagatesCancellation(t *testing.T) {
	al, store, before, key := newContentCompactionLoop(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := al.contextManager.Compact(ctx, &CompactRequest{SessionKey: key, Reason: ContextCompressReasonRetry})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("canceled compaction did not preserve cancellation", err)
	}
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.StateToken != before.StateToken || len(after.Entries) != len(before.Entries) {
		t.Fatal("canceled compaction changed durable content", after, err)
	}
}

// duringSummaryProvider runs during while the summarizer waits on its call.
type duringSummaryProvider struct{ during func() }

func (p *duringSummaryProvider) Chat(
	context.Context, []providers.Message, []providers.ToolDefinition, string, map[string]any,
) (*providers.LLMResponse, error) {
	p.during()
	return &providers.LLMResponse{Content: "resumo"}, nil
}

func (p *duringSummaryProvider) GetDefaultModel() string { return "mock-model" }

func TestContentLineageSummaryKeepsWhatWasAppendedDuringTheSummary(t *testing.T) {
	al, store, before, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	agent.KeepLastMessages = 2
	agent.Provider = &duringSummaryProvider{during: func() {
		agent.Sessions.AddMessage(key, "assistant", "entrega durante o resumo")
	}}
	agent.Sessions.SetSummary(key, "resumo anterior")
	events, closeEvents := subscribeRuntimeEventsForTest(t, al, 8, runtimeevents.KindAgentSessionSummarize)
	defer closeEvents()
	manager := al.contextManager.(*legacyContextManager)
	manager.summarizeSession(context.Background(), agent, key, nil)
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.Summary != "resumo" || len(after.Entries) != 4 ||
		*after.Entries[0].Ref != *before.Entries[2].Ref ||
		after.Entries[3].Message.Content != "entrega durante o resumo" {
		t.Fatal("a message appended during the summary discarded it, or was lost", after, err)
	}
	event := waitForRuntimeEvent(t, events, time.Second, func(event runtimeevents.Event) bool {
		return event.Kind == runtimeevents.KindAgentSessionSummarize
	})
	if payload, ok := event.Payload.(SessionSummarizePayload); !ok || payload.KeptMessages != 4 {
		t.Fatal("event does not count the appended message as kept", event.Payload)
	}
}

func TestContentLineageSummaryRejectsConcurrentRollbackWithoutPartialSummary(t *testing.T) {
	al, store, before, key := newContentCompactionLoop(t)
	agent := al.registry.GetDefaultAgent()
	agent.KeepLastMessages = 2
	agent.Provider = &duringSummaryProvider{during: func() {
		agent.Sessions.SetHistory(key, agent.Sessions.GetHistory(key)[:4])
		agent.Sessions.AddMessage(key, "user", "pergunta refeita")
	}}
	events, closeEvents := subscribeRuntimeEventsForTest(t, al, 8, runtimeevents.KindAgentSessionSummarize)
	defer closeEvents()
	manager := al.contextManager.(*legacyContextManager)
	manager.summarizeSession(context.Background(), agent, key, nil)
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || len(after.Entries) != len(before.Entries) || after.Summary != before.Summary ||
		after.Entries[4].Message.Content != "pergunta refeita" {
		t.Fatal("summary of a removed message was committed", after, err)
	}
	if pending, pendingErr := store.ReadPendingHistoryCompaction(
		t.Context(),
		key,
	); pendingErr != nil ||
		pending.MutationID != "" {
		t.Fatal("rejected CAS created a committed transition", pending, pendingErr)
	}
	if len(collectRuntimeEventStream(events)) != 0 {
		t.Fatal("rejected CAS emitted a successful summary event")
	}
}

func confirmPendingCompaction(t *testing.T, store *memory.JSONLStore, key string) {
	t.Helper()
	pending, err := store.ReadPendingHistoryCompaction(t.Context(), key)
	if err != nil || pending.MutationID == "" {
		t.Fatal("no compaction to confirm", pending, err)
	}
	if err = store.AcknowledgeHistoryCompaction(t.Context(), key, memory.ContentArchiveAck{
		DomainID: pending.DomainID, MutationID: pending.MutationID,
		BeforeState: pending.BeforeState, AfterState: pending.AfterState,
		Archived: pending.Dropped, ArchiveCommitID: "archived",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestContentLineageContextCompactionWorksWithoutOrderWitness(t *testing.T) {
	dir := t.TempDir()
	al, store, before, key := newContentCompactionLoopAt(t, dir)
	if err := os.Remove(filepath.Join(dir, key+".jsonl.order-witness")); err != nil {
		t.Fatal(err)
	}
	if err := al.contextManager.Compact(
		t.Context(),
		&CompactRequest{SessionKey: key, Reason: ContextCompressReasonRetry},
	); err != nil {
		t.Fatal("independent content compaction required an order receipt", err)
	}
	after, err := store.ReadHistoryContentFrame(t.Context(), key)
	if err != nil || after.IdentityStatus != memory.ContentIdentityKnown || len(after.Entries) != 3 ||
		*after.Entries[0].Ref != *before.Entries[2].Ref {
		t.Fatal("order loss changed independent retained occurrences", after, err)
	}
	for _, entry := range after.Entries {
		if entry.ReceiptBinding != nil {
			t.Fatal("compaction reattested an unavailable order receipt")
		}
	}
	if _, err = store.ReadHistoryWithReceipts(t.Context(), key); !errors.Is(err, memory.ErrHistoryReceiptUnavailable) {
		t.Fatal("content compaction reopened order receipts", err)
	}
}

type contentCompactionOutcomeStore struct {
	memory.HistoryContentLineage
	transition memory.ContentTransition
	err        error
}

func (s contentCompactionOutcomeStore) CommitHistoryCompaction(
	context.Context,
	string,
	memory.ContentCompactionPlan,
) (memory.ContentTransition, error) {
	return s.transition, s.err
}

func TestContentCompactionKeepsCommittedTransitionWhileArchiveRecoveryIsPending(t *testing.T) {
	_, _, frame, key := newContentCompactionLoop(t)
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprint(committed), func(t *testing.T) {
			source := contentCompactionOutcomeStore{err: memory.ErrContentStateChanged}
			if committed {
				source.transition = memory.ContentTransition{
					Version:      memory.ContentLineageVersion,
					CanonicalKey: key,
					MutationID:   "committed",
				}
				source.err = errors.Join(memory.ErrHistoryInputCommitted, os.ErrPermission)
			}
			view := contentCompactionView{frame: &frame, store: source}
			transition, err := view.commit(t.Context(), key, "summary", 2)
			if committed && (err != nil || transition == nil || transition.MutationID != "committed") {
				t.Fatal("committed transition was discarded", transition, err)
			}
			if !committed && (err == nil || transition != nil) {
				t.Fatal("rejected CAS was reported committed", transition, err)
			}
		})
	}
}
