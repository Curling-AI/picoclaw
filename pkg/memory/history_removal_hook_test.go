package memory

import (
	"context"
	"errors"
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

// The boot sweep removes an empty session's files only after the hook: a
// failure keeps the session, and the next sweep runs the hook again.
func TestPruneEmptySessions_RunsTheBeforeDeleteHookBeforeTheFilesGo(t *testing.T) {
	store := newTestStore(t)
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
}

// A cron run pruned for its age takes what the hook removes, and a failure
// keeps the run for the next sweep; a conversation is never hooked.
func TestPruneCronRuns_RunsTheBeforeDeleteHookForEachRunRemoved(t *testing.T) {
	dir := t.TempDir()
	store, err := NewJSONLStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const run = "agent_cron-job1-old"
	writeSession(t, dir, run, 30*24*time.Hour)
	writeSession(t, dir, "sk_v1_conversation", 365*24*time.Hour)
	var ran []string
	store.SetBeforeDelete(failingOnce(&ran))

	if removed, _ := store.PruneCronRuns(7*24*time.Hour, time.Now()); removed != 0 {
		t.Fatalf("a sweep whose hook failed removed %d runs", removed)
	}
	if !exists(t, filepath.Join(dir, run+".meta.json")) {
		t.Fatal("the failed hook let the run go")
	}
	if removed, err := store.PruneCronRuns(7*24*time.Hour, time.Now()); err != nil || removed != 1 {
		t.Fatalf("retry removed %d, err %v", removed, err)
	}
	if want := []string{run, run}; !slices.Equal(ran, want) {
		t.Fatalf("the hook ran for %v, want %v", ran, want)
	}
}
