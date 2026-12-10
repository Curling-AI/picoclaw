package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
)

// refreshRecordingStore records the turn's session refreshes and reads, in order.
type refreshRecordingStore struct {
	session.SessionStore
	mu     sync.Mutex
	events []string
}

func (s *refreshRecordingStore) record(event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *refreshRecordingStore) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func (s *refreshRecordingStore) RefreshSession(key string) error {
	s.record("refresh:" + key)
	return nil
}

func (s *refreshRecordingStore) GetHistory(key string) []providers.Message {
	s.record("history")
	return s.SessionStore.GetHistory(key)
}

func (s *refreshRecordingStore) GetSummary(key string) string {
	s.record("summary")
	return s.SessionStore.GetSummary(key)
}

// Another process sharing sessions/ may have written the session since this
// one cached its meta, and the store's plain reads serve that cache. A turn
// rereads its session once, before it first reads the session.
func TestTurnRefreshesItsSessionOnceBeforeReadingIt(t *testing.T) {
	al, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	store := &refreshRecordingStore{SessionStore: agent.Sessions, mu: sync.Mutex{}, events: nil}
	agent.Sessions = store
	key := "test-session-refresh"

	if _, err := al.runAgentLoop(context.Background(), agent, makeTestProcessOptsWithHistory(key)); err != nil {
		t.Fatalf("runAgentLoop failed: %v", err)
	}
	events := store.snapshot()
	refreshes := 0
	for _, event := range events {
		if strings.HasPrefix(event, "refresh:") {
			refreshes++
		}
	}
	if refreshes != 1 || len(events) < 2 || events[0] != "refresh:"+key {
		t.Fatalf("session events = %v; want one refresh of %s before the first read", events, key)
	}
}

// refreshFailingStore is a store whose session cannot be reread, as a session
// whose pending journal fails to recover.
type refreshFailingStore struct {
	session.SessionStore
	err error
}

func (s *refreshFailingStore) RefreshSession(string) error { return s.err }

// A turn whose session cannot be reread ends before any model call, the
// summary's included: it would answer from an empty history and fail on Save.
func TestTurnEndsBeforeTheModelWhenItsSessionCannotBeRead(t *testing.T) {
	provider := &countingReplyProvider{}
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	defer cleanup()
	sentinel := errors.New("pending history recovery failed")
	agent.Sessions = &refreshFailingStore{SessionStore: agent.Sessions, err: sentinel}
	sub := al.SubscribeEvents(16)
	defer al.UnsubscribeEvents(sub.ID)
	opts := makeTestProcessOptsWithHistory("test-session-refresh-fails")
	opts.EnableSummary = true

	_, err := al.runAgentLoop(context.Background(), agent, opts)
	if !errors.Is(err, sentinel) {
		t.Fatalf("runAgentLoop error = %v; want the refresh error", err)
	}
	if calls := provider.count(); calls != 0 {
		t.Fatalf("provider calls = %d; want none", calls)
	}
	evt := waitForEvent(t, sub.C, 2*time.Second, func(e Event) bool { return e.Kind == EventKindError })
	if payload, ok := evt.Payload.(ErrorPayload); !ok || payload.Stage != "session_refresh" {
		t.Fatalf("error event payload = %#v; want stage session_refresh", evt.Payload)
	}
}

// A session never written has no meta to reread: its first turn still calls the model.
func TestTurnOnANewSessionCallsTheModel(t *testing.T) {
	provider := &countingReplyProvider{}
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	defer cleanup()

	opts := makeTestProcessOptsWithHistory("test-session-new")
	if _, err := al.runAgentLoop(context.Background(), agent, opts); err != nil {
		t.Fatalf("runAgentLoop failed: %v", err)
	}
	if provider.count() < 1 {
		t.Fatal("the turn of a new session did not call the model")
	}
}
