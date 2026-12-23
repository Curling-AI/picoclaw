package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// setBeforeDelete changes the hook of a store that is already open.
func (s *JSONLStore) setBeforeDelete(fn func(sessionKey string) error) { s.beforeDelete = fn }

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
	store.setBeforeDelete(failingOnce(&ran))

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

// A clear whose public cleanup fails is written, and its recovery runs no hook:
// the hook runs all the same, and the pending recovery is still reported.
func TestClearHistory_RunsTheBeforeDeleteHookWithItsRecoveryPending(t *testing.T) {
	for name, hookErr := range map[string]error{"hook runs": nil, "hook fails": errors.New("held")} {
		t.Run(name, func(t *testing.T) {
			store := newTestStore(t)
			const key = "agent:main:cleared"
			store.SetPublicHistoryProjector(&publicCleanupFixture{fail: true})
			if err := store.AddMessage(t.Context(), key, "user", "hello"); err != nil {
				t.Fatal(err)
			}
			ran := 0
			store.setBeforeDelete(func(string) error { ran++; return hookErr })

			err := store.ClearHistory(t.Context(), key)
			if !errors.Is(err, ErrHistoryInputCommitted) || !errors.Is(err, syscall.EIO) ||
				errors.Is(err, ErrHistoryClearedDataKept) != (hookErr != nil) || ran != 1 {
				t.Fatalf("ClearHistory = %v after %d hooks", err, ran)
			}
			store.SetPublicHistoryProjector(&publicCleanupFixture{})
			if history, err := store.GetHistory(t.Context(), key); err != nil || len(history) != 0 {
				t.Fatalf("after the recovery: %d messages, err %v", len(history), err)
			}
		})
	}
}

// A clear that never got to write keeps the history and what it points at.
func TestClearHistory_AFailedWriteKeepsWhatTheHookTakes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	store := newTestStore(t)
	const key = "agent:main:cleared"
	if err := store.AddMessage(t.Context(), key, "user", "hello"); err != nil {
		t.Fatal(err)
	}
	store.setBeforeDelete(func(string) error {
		t.Error("a clear that failed ran the hook")
		return nil
	})
	if err := os.Chmod(store.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store.dir, 0o700) })

	err := store.ClearHistory(t.Context(), key)
	if err == nil || errors.Is(err, ErrHistoryInputCommitted) || errors.Is(err, ErrHistoryClearedDataKept) {
		t.Fatalf("ClearHistory = %v, want a failed write", err)
	}
	if history, err := store.GetHistory(t.Context(), key); err != nil || len(history) != 1 {
		t.Fatalf("the failed clear left %d messages, err %v", len(history), err)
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
			store.setBeforeDelete(failingOnce(&ran))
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
			store.setBeforeDelete(failingOnce(&ran))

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

// A cron run whose removal fails before its history is gone keeps what that
// history points at, and the sweep that removes it runs the hook.
func TestPruneCronRuns_AFailedRemovalKeepsWhatTheHookTakes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	for name, projected := range projections {
		t.Run(name, func(t *testing.T) {
			store := projectedStore(t, projected)
			const run = "agent:cron-job1-old"
			if err := store.AddMessage(t.Context(), run, "user", "hello"); err != nil {
				t.Fatal(err)
			}
			age(t, store, run, 30*24*time.Hour)
			ran := 0
			store.setBeforeDelete(func(string) error { ran++; return nil })
			if err := os.Chmod(store.dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(store.dir, 0o700) })

			if removed, _ := store.PruneCronRuns(7*24*time.Hour, time.Now()); removed != 0 || ran != 0 {
				t.Fatalf("a removal that failed counted %d runs and ran the hook %d times", removed, ran)
			}
			if history, err := store.GetHistory(t.Context(), run); err != nil || len(history) != 1 {
				t.Fatalf("the kept run has %d messages, err %v", len(history), err)
			}
			if err := os.Chmod(store.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if removed, err := store.PruneCronRuns(7*24*time.Hour, time.Now()); err != nil || removed != 1 || ran != 1 {
				t.Fatalf("retry removed %d runs with %d hooks, err %v", removed, ran, err)
			}
		})
	}
}

// A cron run's removal cut short after its intent is finished by whichever
// store recovers it next, which runs the hook.
func TestPruneCronRuns_AResumedRemovalRunsTheHook(t *testing.T) {
	store := newTestStore(t)
	store.SetPublicHistoryProjector(&publicCleanupFixture{fail: true})
	const run = "agent:cron-job1-old"
	if err := store.AddMessage(t.Context(), run, "user", "hello"); err != nil {
		t.Fatal(err)
	}
	age(t, store, run, 30*24*time.Hour)
	if removed, _ := store.PruneCronRuns(7*24*time.Hour, time.Now()); removed != 0 {
		t.Fatalf("the fixture's failed cleanup removed %d runs", removed)
	}

	var ran []string
	hook := func(key string) error { ran = append(ran, key); return nil }
	reopened, err := NewJSONLStoreWithBeforeDelete(store.dir, hook)
	if err != nil {
		t.Fatal(err)
	}
	reopened.SetPublicHistoryProjector(&publicCleanupFixture{})
	if want := []string{run}; !slices.Equal(ran, want) || fileExists(reopened.historyRecoveryPath(run)) {
		t.Fatalf("the resumed removal ran the hook for %v, want %v", ran, want)
	}
}

// Without public media to clean up, opening the store finishes a cron run's
// removal cut short at one of its artifacts, and runs the hook.
func TestOpeningTheStoreRunsTheHookOfAResumedRemoval(t *testing.T) {
	store, key, _, _ := deletionRetrySource(t, true, false)
	store.contentStorageFailure = func(_, phase string) error {
		if phase == "remove" {
			return syscall.EIO
		}
		return nil
	}
	if err := store.removeSessionFiles(sanitizeKey(key)); !errors.Is(err, syscall.EIO) {
		t.Fatalf("the removal was not cut short: %v", err)
	}

	var ran []string
	hook := func(key string) error { ran = append(ran, key); return nil }
	reopened, err := NewJSONLStoreWithBeforeDelete(store.dir, hook)
	if err != nil {
		t.Fatal(err)
	}
	if fileExists(reopened.historyRecoveryPath(key)) || fileExists(reopened.jsonlPath(key)) {
		t.Fatal("opening the store left the removal unfinished")
	}
	if want := []string{key}; !slices.Equal(ran, want) {
		t.Fatalf("the hook ran for %v, want %v", ran, want)
	}
}

// A sweep whose hook fails for every run says so once, with the count.
func TestPruneCronRuns_LogsTheHookFailuresOncePerSweep(t *testing.T) {
	for name, projected := range projections {
		t.Run(name, func(t *testing.T) {
			store := projectedStore(t, projected)
			for _, run := range []string{"agent:cron-job1-old", "agent:cron-job1-older"} {
				if err := store.AddMessage(t.Context(), run, "user", "hello"); err != nil {
					t.Fatal(err)
				}
				age(t, store, run, 30*24*time.Hour)
			}
			store.setBeforeDelete(func(string) error { return errors.New("held") })
			logged := captureLog(t)

			if removed, err := store.PruneCronRuns(7*24*time.Hour, time.Now()); err != nil || removed != 2 {
				t.Fatalf("PruneCronRuns removed %d, err %v; want both runs", removed, err)
			}
			got := logged.String()
			if strings.Count(got, hookFailureKind) != 1 || !strings.Contains(got, hookFailureKind+" for 2") {
				t.Fatalf("want the hook failures logged once with both runs:\n%s", got)
			}
		})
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
			store.setBeforeDelete(func(key string) error {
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
