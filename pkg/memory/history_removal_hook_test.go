package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// failingOnce records the keys the hook ran for and fails its first call.
func failingOnce(ran *[]string) func(string) error {
	return func(key string) error {
		*ran = append(*ran, key)
		if len(*ran) == 1 {
			return errors.New("held")
		}
		return nil
	}
}

// The hook runs once the cleared history is written: when it fails, the clear
// reports it with the history already empty, and clearing again retries it. A
// history emptied without the owner's clear keeps what the hook would remove.
func TestClearHistory_RunsTheBeforeDeleteHookOnceTheHistoryIsEmpty(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	const cleared, emptied = "agent:main:cleared", "agent:main:emptied"
	for _, key := range []string{cleared, emptied} {
		if err := store.AddMessage(ctx, key, "user", "hello"); err != nil {
			t.Fatal(err)
		}
	}
	var ran []string
	store.SetBeforeDelete(failingOnce(&ran))

	if err := store.SetHistory(ctx, emptied, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearHistory(ctx, cleared); err == nil {
		t.Fatal("a clear whose hook failed reported success")
	}
	history, err := store.GetHistory(ctx, cleared)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 0 {
		t.Fatalf("the hook ran before the clear: %d messages left", len(history))
	}
	if err := store.ClearHistory(ctx, cleared); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if want := []string{cleared, cleared}; !slices.Equal(ran, want) {
		t.Fatalf("the hook ran for %v, want %v", ran, want)
	}
}

// projections are the two stores a prune runs in: without a public history
// projection, and with the one the gateway installs, whose cleanup sends every
// removal through a deletion intent.
var projections = map[string]bool{"without public projection": false, "with public projection": true}

func projectedStore(t *testing.T, projected bool) *JSONLStore {
	t.Helper()
	store := newTestStore(t)
	if projected {
		store.SetPublicHistoryProjector(&publicCleanupFixture{})
	}
	return store
}

// The boot sweep removes an empty session's files only after the hook: a
// failure keeps the session, and the next sweep runs the hook again.
func TestPruneEmptySessions_RunsTheBeforeDeleteHookBeforeTheFilesGo(t *testing.T) {
	for name, projected := range projections {
		t.Run(name, func(t *testing.T) {
			store := projectedStore(t, projected)
			const key = "agent:main:web-cleared"
			seedGhost(t, store, key)
			age(t, store, key, 2*ghostIdle)
			var ran []string
			store.SetBeforeDelete(failingOnce(&ran))
			keep := func(SessionMeta) error { return nil }

			if removed, err := store.PruneEmptySessions(ghostIdle, time.Now(), keep); err == nil || len(removed) != 0 {
				t.Fatalf("a sweep whose hook failed removed %v, err %v", removed, err)
			}
			if !fileExists(store.metaPath(key)) {
				t.Fatal("the failed hook let the session go")
			}
			removed, err := store.PruneEmptySessions(ghostIdle, time.Now(), keep)
			if err != nil || !slices.Equal(removed, []string{key}) {
				t.Fatalf("retry removed %v, err %v", removed, err)
			}
			if want := []string{key, key}; !slices.Equal(ran, want) {
				t.Fatalf("the hook ran for %v, want %v", ran, want)
			}
		})
	}
}

// A cron run pruned for its age takes what the hook removes, and the retention
// does not wait on a failing hook; a conversation is never hooked.
func TestPruneCronRuns_RunsTheBeforeDeleteHookAndDoesNotWaitOnIt(t *testing.T) {
	for name, projected := range projections {
		t.Run(name, func(t *testing.T) {
			store := projectedStore(t, projected)
			const run, conversation = "agent:cron-job1-old", "sk_v1_conversation"
			for _, key := range []string{run, conversation} {
				if err := store.AddMessage(t.Context(), key, "user", "hello"); err != nil {
					t.Fatal(err)
				}
				age(t, store, key, 30*24*time.Hour)
			}
			var ran []string
			store.SetBeforeDelete(failingOnce(&ran))

			if removed, err := store.PruneCronRuns(7*24*time.Hour, time.Now()); err != nil || removed != 1 {
				t.Fatalf("PruneCronRuns removed %d, err %v; want the run despite the failed hook", removed, err)
			}
			if fileExists(store.metaPath(run)) || !fileExists(store.metaPath(conversation)) {
				t.Fatal("the sweep kept the run or removed the conversation")
			}
			if want := []string{run}; !slices.Equal(ran, want) {
				t.Fatalf("the hook ran for %v, want %v", ran, want)
			}
		})
	}
}

// A run a guard keeps keeps what the hook would remove: its history still
// points at it.
func TestPruneCronRuns_ARunAGuardKeepsIsNotHooked(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const run = "agent_cron-job1-guarded"
	writeSession(t, dir, run, 30*24*time.Hour)
	data, err := json.Marshal(SessionMeta{Key: run, Count: 1, HistoryRecoveryRequired: true})
	if err != nil {
		t.Fatal(err)
	}
	meta, stamp := filepath.Join(dir, run+".meta.json"), time.Now().Add(-30*24*time.Hour)
	if err = os.WriteFile(meta, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(meta, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	store.SetBeforeDelete(func(string) error {
		t.Error("retention ran the before-delete hook for a run it keeps")
		return nil
	})

	if removed, _ := store.PruneCronRuns(7*24*time.Hour, time.Now()); removed != 0 || !exists(t, meta) {
		t.Fatalf("retention removed %d runs, want the guarded one kept", removed)
	}
}
