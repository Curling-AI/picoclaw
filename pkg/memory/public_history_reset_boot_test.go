package memory

// The boot sweep of MST-1275: it resets what the constructor's recovery found
// without a projector to tell, and lists the views to prepare. Synthetic keys.

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// fileSnapshot holds a session's meta and files byte for byte.
func fileSnapshot(t *testing.T, s *JSONLStore, key string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	paths := append([]string{s.metaPath(key), s.jsonlPath(key), s.publicHistoryPath(key)}, s.publicIndexFiles(key)...)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err == nil {
			snapshot[path] = string(data)
		}
	}
	return snapshot
}

func TestReconcilePublicHistoryAtBoot(t *testing.T) {
	s, _ := newNotifiedStore(t, "sk_v1_boot_a", "one", "two")
	keys := map[string]string{
		"a": "sk_v1_boot_a", "b": "sk_v1_boot_b", "c": "sk_v1_boot_c",
		"d": cronRunKeyPrefixes[0] + "boot", "e": "sk_v1_boot_e", "f": "sk_v1_boot_f",
	}
	// A .public found before the first append disables the view (Version -1).
	if err := os.WriteFile(s.publicHistoryPath(keys["e"]), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "c", "d", "e", "f"} {
		for _, content := range []string{"one", "two"} {
			if err := s.AddMessage(t.Context(), keys[name], "user", content); err != nil {
				t.Fatal(err)
			}
		}
	}
	forgeVersion0(t, s, keys["c"])
	removeFiles(t, s.publicHistoryPath(keys["a"]), s.publicIndexPath(keys["b"]))
	before := map[string]SessionMeta{"b": diskMeta(t, s, keys["b"]), "c": diskMeta(t, s, keys["c"])}
	untouched := map[string]map[string]string{}
	for _, name := range []string{"d", "e", "f"} {
		untouched[name] = fileSnapshot(t, s, keys[name])
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if due, err := s.ReconcilePublicHistory(canceled); !errors.Is(err, context.Canceled) || len(due) != 0 {
		t.Fatal("canceled sweep:", due, err)
	}
	if diskMeta(t, s, keys["a"]).PublicHistoryVersion != PublicHistoryVersion {
		t.Fatal("canceled sweep touched a session")
	}

	due, err := s.ReconcilePublicHistory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{keys["a"], keys["b"], keys["c"]}
	if slices.Sort(due); !slices.Equal(due, want) {
		t.Fatalf("sessions to prepare = %q; want %q", due, want)
	}
	if meta := diskMeta(t, s, keys["a"]); meta.PublicHistoryVersion != 0 {
		t.Fatal("missing source not reset", meta.PublicHistoryVersion)
	}
	for _, path := range s.publicIndexFiles(keys["a"]) {
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatal("index left after reset:", path)
		}
	}
	for name, meta := range before {
		if after := diskMeta(t, s, keys[name]); !historyCheckpointMatches(after, meta) {
			t.Fatalf("%s: meta changed by the sweep", name)
		}
	}
	for name, snapshot := range untouched {
		if after := fileSnapshot(t, s, keys[name]); !maps.Equal(after, snapshot) {
			t.Fatalf("%s: files changed by the sweep", name)
		}
	}
	for _, key := range want {
		prepareUntilReady(t, s, key)
		if err = s.AddMessage(t.Context(), key, "user", "after"); err != nil {
			t.Fatal(key, err)
		}
	}
}

// A sweep canceled before it starts leaves even a pending journal alone: the
// listing would recover it.
func TestReconcilePublicHistoryCanceledLeavesJournal(t *testing.T) {
	k := "sk_v1_boot_journal"
	s, _ := newNotifiedStore(t, k, "one", "two")
	leavePendingOldJournal(t, s, k)
	removeFiles(t, s.publicHistoryPath(k))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ReconcilePublicHistory(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.historyRecoveryPath(k)); err != nil {
		t.Fatal("canceled sweep recovered the journal", err)
	}
}

// A key the constructor reset with no projector to tell is told on its first
// append, which may come before the sweep reaches it.
func TestBootResetKeyAppendedBeforeTheSweepIsNoticed(t *testing.T) {
	k := "sk_v1_boot_append"
	first, _ := newNotifiedStore(t, k, "one", "two")
	leavePendingOldJournal(t, first, k)
	removeFiles(t, first.publicHistoryPath(k))
	s, err := NewJSONLStore(first.dir)
	if err != nil {
		t.Fatal(err)
	}
	projector := &notifyingProjector{}
	s.SetPublicHistoryProjector(projector)
	if err = s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}); err != nil {
		t.Fatal(err)
	}
	assertNotices(t, projector, k)
	prepareUntilReady(t, s, k)
}

// A restart before the preparation ends leaves the view's files in place and
// its preparation in the meta; appends skip the view while it exists, so the
// sweep resumes it.
func TestReconcilePublicHistoryResumesAPreparation(t *testing.T) {
	k := "sk_v1_boot_resume"
	first, _ := newNotifiedStore(t, k, "one", "two")
	removeFiles(t, first.publicHistoryPath(k))
	if err := first.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}); err != nil {
		t.Fatal(err)
	}
	if diskMeta(t, first, k).PublicHistoryPreparation == nil {
		t.Fatal("fixture left no preparation")
	}
	for _, path := range []string{first.publicHistoryPath(k), first.publicIndexPath(k)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("fixture lacks", path, err)
		}
	}
	s, err := NewJSONLStore(first.dir)
	if err != nil {
		t.Fatal(err)
	}
	due, err := s.ReconcilePublicHistory(t.Context())
	if err != nil || !slices.Equal(due, []string{k}) {
		t.Fatalf("sessions to prepare = %q, %v; want %q", due, err, k)
	}
	assertPublicContents(t, s, k)
}

// A rollout's new pod sweeps while the old one still holds a session with a
// pending preparation: the sweep skips it, and the session's next append tells
// the new pod's projector.
func TestPendingPreparationSkippedByTheSweepIsToldOnTheNextAppend(t *testing.T) {
	k := "sk_v1_boot_busy"
	old, _ := newNotifiedStore(t, k, "one", "two")
	removeFiles(t, old.publicHistoryPath(k))
	if err := old.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}); err != nil {
		t.Fatal(err)
	}
	s, err := NewJSONLStore(old.dir)
	if err != nil {
		t.Fatal(err)
	}
	projector := &notifyingProjector{}
	s.SetPublicHistoryProjector(projector)
	release := forgeUnderSessionLock(t, old, k)
	due, err := s.ReconcilePublicHistory(t.Context())
	release()
	if err != nil || len(due) != 0 {
		t.Fatalf("sweep with the lock taken = %q, %v; want the session skipped", due, err)
	}
	if err = s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "four"}); err != nil {
		t.Fatal(err)
	}
	assertNotices(t, projector, k)
	assertPublicContents(t, s, k)
}

func forgeVersion0(t *testing.T, s *JSONLStore, key string) {
	t.Helper()
	meta := diskMeta(t, s, key)
	clearPublicHistoryView(&meta)
	if err := writeMetaLocked(t, s, key, meta); err != nil {
		t.Fatal(err)
	}
	for _, path := range append([]string{s.publicHistoryPath(key)}, s.publicIndexFiles(key)...) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}
