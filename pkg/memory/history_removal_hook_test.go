package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/providers"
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
	if err := store.ClearHistory(ctx, cleared); !errors.Is(err, ErrHistoryClearedDataKept) {
		t.Fatalf("a clear whose hook failed returned %v, want ErrHistoryClearedDataKept", err)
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

// A sweep whose hook fails for every run says so once, with the count.
func TestPruneCronRuns_LogsTheHookFailuresOncePerSweep(t *testing.T) {
	store := newTestStore(t)
	for _, run := range []string{"agent:cron-job1-old", "agent:cron-job1-older"} {
		if err := store.AddMessage(t.Context(), run, "user", "hello"); err != nil {
			t.Fatal(err)
		}
		age(t, store, run, 30*24*time.Hour)
	}
	store.SetBeforeDelete(func(string) error { return errors.New("held") })
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	if removed, err := store.PruneCronRuns(7*24*time.Hour, time.Now()); err != nil || removed != 2 {
		t.Fatalf("PruneCronRuns removed %d, err %v; want both runs", removed, err)
	}
	if lines := strings.Count(logged.String(), hookFailureKind); lines != 1 ||
		!strings.Contains(logged.String(), hookFailureKind+" for 2") {
		t.Fatalf("the hook failures were logged %d times, want once with both runs:\n%s", lines, logged.String())
	}
}

// writeRun leaves a cron run with meta on disk, past a week's retention.
func writeRun(t *testing.T, store *JSONLStore, run string, meta SessionMeta) {
	t.Helper()
	writeSession(t, store.dir, sanitizeKey(run), 0)
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(store.metaPath(run), data, 0o644); err != nil {
		t.Fatal(err)
	}
	age(t, store, run, 30*24*time.Hour)
}

// A run a guard keeps keeps what the hook would remove, its history still
// points at it; and the hook never runs for a meta naming another session,
// whose data it would take.
func TestPruneCronRuns_ARunItKeepsIsNotHooked(t *testing.T) {
	const run = "agent:cron-job1-kept"
	for name, meta := range map[string]SessionMeta{
		"kept by a guard":        {Key: run, Count: 1, HistoryRecoveryRequired: true},
		"naming another session": {Key: "sk_v1_conversation", Count: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			writeRun(t, store, run, meta)
			store.SetBeforeDelete(func(key string) error {
				t.Errorf("retention ran the before-delete hook for %s", key)
				return nil
			})

			removed, _ := store.PruneCronRuns(7*24*time.Hour, time.Now())
			if removed != 0 || !fileExists(store.metaPath(run)) {
				t.Fatalf("retention removed %d runs, want the run kept", removed)
			}
		})
	}
}

// The check carried to an append runs once the append may go, and its error
// refuses it: both appends a turn makes honor it.
func TestAppend_RunsTheBeforeAppendCheck(t *testing.T) {
	hello := providers.Message{Role: "user", Content: "hello"}
	for name, appendTo := range map[string]func(context.Context, *JSONLStore, string) error{
		"AddFullMessage": func(ctx context.Context, store *JSONLStore, key string) error {
			return store.AddFullMessage(ctx, key, hello)
		},
		"AppendHistoryReceipt": func(ctx context.Context, store *JSONLStore, key string) error {
			_, err := store.AppendHistoryReceipt(ctx, key, hello)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			const key = "agent:main:checked"
			refused := WithBeforeAppend(t.Context(), func() error { return errors.New("held") })
			if err := appendTo(refused, store, key); err == nil {
				t.Fatal("an append whose check failed went through")
			}
			ran := 0
			checked := WithBeforeAppend(t.Context(), func() error { ran++; return nil })
			if err := appendTo(checked, store, key); err != nil {
				t.Fatal(err)
			}
			history, err := store.GetHistory(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if ran != 1 || len(history) != 1 {
				t.Fatalf("the check ran %d times and the history holds %d messages, want 1 and 1", ran, len(history))
			}
		})
	}
}
