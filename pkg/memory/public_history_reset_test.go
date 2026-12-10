package memory

// MST-1275: an exec rm of a session's .jsonl.public or .jsonl.public.index
// locked the conversation for good. These tests pin what replaced the lock: the
// view goes back to Version 0 (never -1), the projector's owner is told, and a
// preparation rebuilds it from the .jsonl. All keys are synthetic.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/fileutil"
	"github.com/sipeed/picoclaw/pkg/memory/sessionlock"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// notifyingProjector is a projector whose owner hears the store's preparation
// notices; prepare, when set, runs on the notice as a synchronous owner would.
type notifyingProjector struct {
	mu      sync.Mutex
	notices []string
	prepare func(key string)
}

func (p *notifyingProjector) Commit(message providers.Message) (PublicHistoryProjectionResult, error) {
	return PublicHistoryProjectionResult{Message: message}, nil
}

func (p *notifyingProjector) Legacy(message providers.Message) (PublicHistoryProjectionResult, error) {
	return PublicHistoryProjectionResult{Message: message}, nil
}

func (p *notifyingProjector) Verify(context.Context, providers.Message) error { return nil }

func (p *notifyingProjector) PublicHistoryNeedsPreparation(key string) {
	p.mu.Lock()
	p.notices = append(p.notices, key)
	prepare := p.prepare
	p.mu.Unlock()
	if prepare != nil {
		prepare(key)
	}
}

func (p *notifyingProjector) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.notices...)
}

func newNotifiedStore(t *testing.T, key string, contents ...string) (*JSONLStore, *notifyingProjector) {
	t.Helper()
	s := newTestStore(t)
	projector := &notifyingProjector{}
	s.SetPublicHistoryProjector(projector)
	for _, content := range contents {
		if err := s.AddMessage(t.Context(), key, "user", content); err != nil {
			t.Fatal(err)
		}
	}
	return s, projector
}

// leavePendingOldJournal fails an append at its meta write, so its recovery
// rolls back to OLD and leaves the journal for the next lock.
func leavePendingOldJournal(t *testing.T, s *JSONLStore, key string) {
	t.Helper()
	sentinel := errors.New("injected meta write failure")
	s.writeFile = func(path string, data []byte, mode os.FileMode) error {
		if path == s.metaPath(key) {
			return sentinel
		}
		return fileutil.WriteFileAtomic(path, data, mode)
	}
	err := s.AddMessage(t.Context(), key, "user", "lost")
	s.writeFile = nil
	if !errors.Is(err, sentinel) {
		t.Fatal("fixture append did not fail at its meta", err)
	}
	if _, err = os.Stat(s.historyRecoveryPath(key)); err != nil {
		t.Fatal("fixture left no pending journal", err)
	}
}

func removeFiles(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareUntilReady(t *testing.T, s *JSONLStore, key string) PublicHistoryPreparationResult {
	t.Helper()
	p, err := s.PreparePublicHistory(t.Context(), key, "")
	for i := 0; err == nil && !p.Ready && i < 1000; i++ {
		p, err = s.PreparePublicHistory(t.Context(), key, p.Cursor)
	}
	if err != nil || !p.Ready {
		t.Fatalf("preparation of %s: ready=%v err=%v", key, p.Ready, err)
	}
	return p
}

func diskMeta(t *testing.T, s *JSONLStore, key string) SessionMeta {
	t.Helper()
	meta, err := s.readRecoveryMeta(key)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

// assertRebuiltFromVersion0: only the Version 0 append with Count > 0 writes a
// preparation with a new generation (preparePublicAppend), so the meta passed
// through Version 0 and never through -1.
func assertRebuiltFromVersion0(t *testing.T, s *JSONLStore, key string, before SessionMeta) {
	t.Helper()
	meta := diskMeta(t, s, key)
	if meta.PublicHistoryVersion != PublicHistoryVersion || meta.PublicHistoryPreparation == nil ||
		meta.PublicHistoryGeneration == before.PublicHistoryGeneration {
		t.Fatalf("view not rebuilt from Version 0: version=%d preparation=%v generation changed=%v",
			meta.PublicHistoryVersion, meta.PublicHistoryPreparation != nil,
			meta.PublicHistoryGeneration != before.PublicHistoryGeneration)
	}
}

// publicViewContents prepares key's view and reads its messages in order.
func publicViewContents(t *testing.T, s *JSONLStore, key string) []string {
	t.Helper()
	prepareUntilReady(t, s, key)
	view, err := s.ReadPublicHistory(t.Context(), key)
	if err != nil {
		t.Fatal("read the view:", err)
	}
	contents := make([]string, 0, len(view.Entries))
	for _, entry := range view.Entries {
		contents = append(contents, entry.Message.Content)
	}
	return contents
}

// assertPublicContents prepares key's view and reads it: one entry per visible
// message the .jsonl still holds, in order.
func assertPublicContents(t *testing.T, s *JSONLStore, key string) {
	t.Helper()
	got := publicViewContents(t, s, key)
	history, err := s.GetHistory(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, message := range history {
		if public, ok := publicHistoryMessage(message); ok {
			want = append(want, public.Content)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rebuilt view = %q; want %q", got, want)
	}
}

func assertNotices(t *testing.T, projector *notifyingProjector, want ...string) {
	t.Helper()
	if got := projector.received(); !slices.Equal(got, want) {
		t.Fatalf("preparation notices = %q; want %q", got, want)
	}
}

func TestMissingPublicFilesUnderPendingOldJournal(t *testing.T) {
	for _, removed := range []string{"public", "index", "both"} {
		t.Run(removed, func(t *testing.T) {
			k := "sk_v1_reset_old_" + removed
			s, projector := newNotifiedStore(t, k, "one", "two")
			leavePendingOldJournal(t, s, k)
			before := diskMeta(t, s, k)
			paths := map[string][]string{
				"public": {s.publicHistoryPath(k)},
				"index":  {s.publicIndexPath(k)},
				"both":   {s.publicHistoryPath(k), s.publicIndexPath(k)},
			}[removed]
			removeFiles(t, paths...)

			if err := s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}); err != nil {
				t.Fatal("write after removal:", err)
			}
			for _, path := range []string{s.historyRecoveryPath(k), s.historyDecisionPath(k)} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("journal left behind:", path, err)
				}
			}
			if removed == "index" {
				meta := diskMeta(t, s, k)
				info, err := os.Stat(s.publicHistoryPath(k))
				if err != nil || meta.PublicHistoryVersion != PublicHistoryVersion ||
					meta.PublicHistoryGeneration != before.PublicHistoryGeneration || info.Size() != meta.PublicHistoryBytes {
					t.Fatalf("index-only loss changed the view: %+v %v", meta, err)
				}
			} else {
				assertRebuiltFromVersion0(t, s, k, before)
			}
			assertNotices(t, projector, k)
			assertPublicContents(t, s, k)
		})
	}
}

// The owner may prepare on the notice itself: the notice leaves after the lock.
func TestPreparationNoticeArrivesAfterTheLock(t *testing.T) {
	k := "sk_v1_reset_sync"
	s, projector := newNotifiedStore(t, k, "one", "two")
	results := make(chan error, 1)
	projector.prepare = func(key string) {
		_, err := s.PreparePublicHistory(t.Context(), key, "")
		results <- err
	}
	removeFiles(t, s.publicHistoryPath(k))
	done := make(chan error, 1)
	go func() { done <- s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a synchronous owner deadlocked the writer")
	}
	select {
	case err := <-results:
		if err != nil {
			t.Fatal("prepare from the notice:", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the notice never reached the owner")
	}
}

// A holder whose lease lapsed leaves the index alone: another pod may have
// rebuilt it meanwhile.
func TestResetWithoutTheLeaseKeepsTheIndex(t *testing.T) {
	k := "sk_v1_reset_lease"
	s, _ := newNotifiedStore(t, k, "one", "two")
	before := fileSnapshot(t, s, k)
	meta := diskMeta(t, s, k)
	unlock := forgeUnderSessionLock(t, s, k)
	s.checkLockForTest = func(*sessionlock.Lock) error { return sessionlock.ErrLost }
	err := s.resetPublicHistoryView(k, &meta)
	s.checkLockForTest = nil
	unlock()
	if !errors.Is(err, sessionlock.ErrLost) {
		t.Fatal("reset without the lease:", err)
	}
	if after := fileSnapshot(t, s, k); !maps.Equal(after, before) {
		t.Fatal("the reset removed files without the lease")
	}
}

// A .public removed while its view is being prepared restarts the
// preparation; the cursor it handed out names the view that went missing.
func TestPublicSourceRemovedDuringPreparation(t *testing.T) {
	k := "sk_v1_reset_preparing"
	contents := make([]string, 0, 150)
	for i := range 150 {
		contents = append(contents, fmt.Sprintf("message %d", i))
	}
	s, _ := newNotifiedStore(t, k, contents...)
	forgeVersion0(t, s, k)
	p, err := s.PreparePublicHistory(t.Context(), k, "")
	for i := 0; err == nil && !p.Ready && i < 2; i++ {
		p, err = s.PreparePublicHistory(t.Context(), k, p.Cursor)
	}
	if err != nil || p.Ready {
		t.Fatalf("fixture: preparation ready=%v err=%v; want it partway", p.Ready, err)
	}
	removeFiles(t, s.publicHistoryPath(k))
	restarted, err := s.PreparePublicHistory(t.Context(), k, p.Cursor)
	if err != nil {
		t.Fatal("prepare after the source went missing:", err)
	}
	if restarted.Cursor == p.Cursor {
		t.Fatal("the preparation kept the cursor of the missing view")
	}
	assertPublicContents(t, s, k)
}

func TestMissingPublicFilesBetweenAppends(t *testing.T) {
	for _, removed := range []string{"public", "both"} {
		t.Run(removed, func(t *testing.T) {
			k := "sk_v1_reset_between_" + removed
			s, projector := newNotifiedStore(t, k, "one", "two")
			before := diskMeta(t, s, k)
			removeFiles(t, s.publicHistoryPath(k))
			if removed == "both" {
				removeFiles(t, s.publicIndexPath(k))
			}
			if err := s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"}); err != nil {
				t.Fatal("write after removal:", err)
			}
			assertRebuiltFromVersion0(t, s, k, before)
			if _, err := os.Stat(s.historyRecoveryPath(k)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("journal left behind", err)
			}
			assertNotices(t, projector, k)
			assertPublicContents(t, s, k)
		})
	}
}

func TestRewriteAfterMissingPublicSource(t *testing.T) {
	rewrites := map[string]func(s *JSONLStore, k string) error{
		"set_history": func(s *JSONLStore, k string) error {
			history, err := s.GetHistory(context.Background(), k)
			if err != nil {
				return err
			}
			history[len(history)-1].Content = "two edited"
			return s.SetHistory(context.Background(), k, history)
		},
		"compact_for_save": func(s *JSONLStore, k string) error { return s.CompactForSessionSave(context.Background(), k) },
		"compact":          func(s *JSONLStore, k string) error { return s.Compact(context.Background(), k) },
	}
	for name, rewrite := range rewrites {
		t.Run(name, func(t *testing.T) {
			k := "sk_v1_reset_rewrite_" + name
			// The view keeps what the truncation left out of the window: a store
			// that lost nothing gives the view to expect.
			control, _ := newNotifiedStore(t, k, "one", "two")
			s, projector := newNotifiedStore(t, k, "one", "two")
			for _, store := range []*JSONLStore{control, s} {
				if err := store.TruncateHistory(t.Context(), k, 1); err != nil {
					t.Fatal(err)
				}
			}
			removeFiles(t, s.publicHistoryPath(k))
			for _, store := range []*JSONLStore{control, s} {
				if err := rewrite(store, k); err != nil {
					t.Fatal("rewrite:", err)
				}
			}
			// The rewrite resets the view and writes it whole again.
			meta := diskMeta(t, s, k)
			if meta.PublicHistoryVersion != PublicHistoryVersion || meta.PublicHistoryPreparation != nil {
				t.Fatalf("view after the rewrite: version=%d preparation=%v",
					meta.PublicHistoryVersion, meta.PublicHistoryPreparation != nil)
			}
			assertNotices(t, projector, k)
			if got, want := publicViewContents(t, s, k), publicViewContents(t, control, k); !slices.Equal(got, want) {
				t.Fatalf("rebuilt view = %q; want %q", got, want)
			}
		})
	}
}

// A missing .jsonl is not a missing view: the compaction fails as before and
// the view stays.
func TestCompactWithMissingSourceKeepsTheView(t *testing.T) {
	k := "sk_v1_reset_missing_jsonl"
	s, projector := newNotifiedStore(t, k, "one", "two")
	if err := s.TruncateHistory(t.Context(), k, 1); err != nil {
		t.Fatal(err)
	}
	removeFiles(t, s.jsonlPath(k))
	if err := s.Compact(t.Context(), k); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("compact without its .jsonl:", err)
	}
	if meta := diskMeta(t, s, k); meta.PublicHistoryVersion != PublicHistoryVersion {
		t.Fatal("missing .jsonl reset the view", meta.PublicHistoryVersion)
	}
	if _, err := os.Stat(s.publicHistoryPath(k)); err != nil {
		t.Fatal("view removed", err)
	}
	assertNotices(t, projector)
}

// Only a stat that proves the file absent resets: any other error keeps the view.
func TestNonMissingPublicErrorKeepsTheView(t *testing.T) {
	cases := map[string]func(t *testing.T, s *JSONLStore, k string) error{
		"append": func(t *testing.T, s *JSONLStore, k string) error {
			replaceWithDirectory(t, s.publicHistoryPath(k))
			return s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"})
		},
		"old_journal": func(t *testing.T, s *JSONLStore, k string) error {
			leavePendingOldJournal(t, s, k)
			replaceWithDirectory(t, s.publicHistoryPath(k))
			return s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "three"})
		},
		"set_history": func(t *testing.T, s *JSONLStore, k string) error {
			if err := s.TruncateHistory(t.Context(), k, 1); err != nil {
				t.Fatal(err)
			}
			history, err := s.GetHistory(t.Context(), k)
			if err != nil {
				t.Fatal(err)
			}
			replaceWithDirectory(t, s.publicHistoryPath(k))
			history[len(history)-1].Content = "two edited"
			return s.SetHistory(t.Context(), k, history)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			k := "sk_v1_reset_eisdir_" + name
			s, projector := newNotifiedStore(t, k, "one", "two")
			err := run(t, s, k)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				t.Fatal("a directory in place of the view must fail, not reset:", err)
			}
			meta := diskMeta(t, s, k)
			if meta.PublicHistoryVersion != PublicHistoryVersion || meta.PublicHistoryPreparation != nil {
				t.Fatalf("view changed: version=%d preparation=%v",
					meta.PublicHistoryVersion, meta.PublicHistoryPreparation)
			}
			if info, statErr := os.Stat(s.publicHistoryPath(k)); statErr != nil || !info.IsDir() {
				t.Fatal("directory removed", statErr)
			}
			if name == "old_journal" {
				if _, statErr := os.Stat(s.historyRecoveryPath(k)); statErr != nil {
					t.Fatal("journal resolved over an unreadable view", statErr)
				}
			}
			assertNotices(t, projector)
		})
	}
}

func replaceWithDirectory(t *testing.T, path string) {
	t.Helper()
	removeFiles(t, path)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// The MAPP-303 contract stays: a path error, a missing file included, is never
// an unavailable proof, which would disable the view (Version -1).
func TestPublicProofUnavailableKeepsMAPP303Contract(t *testing.T) {
	missing := func(path string) error { return &os.PathError{Op: "open", Path: path, Err: os.ErrNotExist} }
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"public source missing", missing("sk_v1_x.jsonl.public"), false},
		{"transcript missing", missing("sk_v1_x.jsonl"), false},
		{"artifact missing", &publicArtifactVerificationError{cause: missing("artifact.pdf")}, true},
		{"coverage", ErrPublicHistoryCoverage, true},
		{"coverage with path error", errors.Join(ErrPublicHistoryCoverage, missing("sk_v1_x.jsonl.public")), false},
	}
	for _, c := range cases {
		if got := publicProofUnavailable(c.err); got != c.want {
			t.Errorf("%s: publicProofUnavailable = %v; want %v", c.name, got, c.want)
		}
	}
}

// Known limit after a reset: the prefix of a compacted conversation is not
// rebuilt, so its view stays incomplete and the page closed (MST-1285).
func TestCompactedConversationLosesPrefixAfterReset(t *testing.T) {
	k := "sk_v1_reset_compacted"
	s, _ := newNotifiedStore(t, k, "one", "two", "three")
	if err := s.TruncateHistory(t.Context(), k, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(t.Context(), k); err != nil {
		t.Fatal(err)
	}
	if diskMeta(t, s, k).HistoryPrefix == 0 {
		t.Fatal("fixture did not compact")
	}
	removeFiles(t, s.publicHistoryPath(k))
	if err := s.AddFullMessage(t.Context(), k, providers.Message{Role: "user", Content: "four"}); err != nil {
		t.Fatal("write after removal:", err)
	}
	if p := prepareUntilReady(t, s, k); p.Complete {
		t.Fatal("a compacted prefix came back")
	}
	_, err := s.ReadPublicHistoryPage(t.Context(), PublicHistoryPageRequest{Key: k})
	if !errors.Is(err, ErrPublicHistoryCoverage) {
		t.Fatal("page of an incomplete view:", err)
	}
}
