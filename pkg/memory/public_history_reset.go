package memory

// A public view whose files went missing (an exec rm in sessions/) is not a
// lost session: the .jsonl still holds every visible message. The store sends
// such a view back to Version 0, the state the existing paths rebuild from the
// .jsonl, and tells the projector's owner to run PreparePublicHistory. It never
// disables the view (Version -1) for a missing file.

import (
	"context"
	"errors"
	"os"
)

// PublicHistoryPreparationNotifier is an optional capability of a
// PublicHistoryProjector. The store calls it after releasing a session's lock
// when that session's public view lost its .jsonl.public (reset to Version 0)
// or its .jsonl.public.index: the owner runs PreparePublicHistory until Ready.
// It runs on the writer's goroutine and must return at once.
type PublicHistoryPreparationNotifier interface {
	PublicHistoryNeedsPreparation(key string)
}

var (
	errPublicHistorySourceMissing = errors.New("memory: public history source missing")
	errPublicIndexMissing         = errors.New("memory: public history index missing")
)

// clearPublicHistoryView returns meta's public view to Version 0 (never projected).
// PublicHistoryNonLocalImports stays: contentCheckpointDigest binds it to the content witness.
func clearPublicHistoryView(meta *SessionMeta) {
	meta.PublicHistoryVersion = 0
	meta.PublicHistoryGeneration = ""
	meta.PublicHistoryRevision = 0
	meta.PublicHistoryBytes = 0
	meta.PublicHistoryCount = 0
	meta.PublicHistoryDigest = ""
	meta.PublicHistoryComplete = false
	meta.PublicHistoryPreparation = nil
}

// resetPublicHistoryView removes what is left of key's public index and clears
// meta's view. It neither writes the meta nor notifies: the caller does both
// once the meta is durable.
func (s *JSONLStore) resetPublicHistoryView(key string, meta *SessionMeta) error {
	// The lease, not only the hold: a stalled holder must not remove the index another pod rebuilt.
	if err := s.checkSessionLock(key); err != nil {
		return err
	}
	for _, path := range s.publicIndexFiles(key) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	clearPublicHistoryView(meta)
	return nil
}

// reconcileMissingPublicHistory resets key's Version 1 view when a stat proves
// its .jsonl.public absent; any other stat error is returned and the view stays.
// It publishes the reset before the caller reads the view or opens a journal: a
// journal's OLD must match the disk (historyCheckpointMatches compares every
// PublicHistory field). Callers pass the meta as read, before any in-memory
// adjustment, because the reset is written outside a journal.
func (s *JSONLStore) reconcileMissingPublicHistory(key string, meta SessionMeta) (SessionMeta, bool, error) {
	if meta.PublicHistoryVersion != PublicHistoryVersion {
		return meta, false, nil
	}
	if _, err := os.Stat(s.publicHistoryPath(key)); !errors.Is(err, os.ErrNotExist) {
		return meta, false, err
	}
	reset := copyMeta(meta)
	if err := s.resetPublicHistoryView(key, &reset); err != nil {
		return meta, false, err
	}
	if err := s.writeMeta(key, reset); err != nil {
		return meta, false, err
	}
	s.queuePublicPreparation(reset.Key)
	return reset, true, nil
}

// queuePublicPreparation records, under key's lock, that its public view needs
// preparing. The notice leaves when the lock is released (deliverPublicPreparations).
func (s *JSONLStore) queuePublicPreparation(key string) {
	s.publicPreparationMu.Lock()
	if s.publicPreparationDue == nil {
		s.publicPreparationDue = make(map[string]string)
	}
	s.publicPreparationDue[sanitizeKey(key)] = key
	s.publicPreparationMu.Unlock()
}

// deliverPublicPreparations hands the notices queued for keys to the projector,
// or drops them when it does not listen: the boot sweep finds those sessions.
func (s *JSONLStore) deliverPublicPreparations(keys []string) {
	s.publicPreparationMu.Lock()
	var due []string
	for _, key := range keys {
		if queued, ok := s.publicPreparationDue[sanitizeKey(key)]; ok {
			due = append(due, queued)
			delete(s.publicPreparationDue, sanitizeKey(key))
		}
	}
	s.publicPreparationMu.Unlock()
	if len(due) == 0 {
		return
	}
	notifier, ok := s.historyPublicProjector().(PublicHistoryPreparationNotifier)
	if !ok {
		return
	}
	for _, key := range due {
		notifier.PublicHistoryNeedsPreparation(key)
	}
}

// ReconcilePublicHistory runs once per boot, off the request path. It resets
// the sessions whose .jsonl.public went missing and returns the keys whose
// public view needs PreparePublicHistory, including those the constructor's
// recovery reset before a projector could hear about them. A session whose lock
// is in use is skipped: its next lock resets it and notifies the projector.
func (s *JSONLStore) ReconcilePublicHistory(ctx context.Context) ([]string, error) {
	// The listing can recover a pending journal: with ctx done nothing is touched.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var keys []string
	var errs []error
	skipped := 0
	defer func() { logSkippedSessions(skipped) }()
	for _, listed := range s.ListSessionMetas() {
		if err := ctx.Err(); err != nil {
			return keys, err
		}
		if !mayNeedPublicPreparation(listed) {
			continue
		}
		due, err := s.reconcileListedPublicHistory(listed.Key)
		switch {
		case errors.Is(err, errSessionSkipped):
			skipped++
		case err != nil:
			errs = append(errs, err)
		case due:
			keys = append(keys, listed.Key)
		}
	}
	return keys, errors.Join(errs...)
}

// mayNeedPublicPreparation leaves out what has no view to rebuild: an empty
// session, a disabled view (Version -1) and a cron run, which no reader displays.
func mayNeedPublicPreparation(meta SessionMeta) bool {
	return meta.Count > 0 && meta.PublicHistoryVersion >= 0 && !IsCronRunSessionKey(meta.Key)
}

// reconcileListedPublicHistory decides again under the session's lock, from
// the meta on disk, what the listing (served from the cache) suggested.
func (s *JSONLStore) reconcileListedPublicHistory(key string) (bool, error) {
	unlock, locked, err := s.trySessionLock(key)
	if err != nil {
		return false, err
	}
	if !locked {
		return false, errSessionSkipped
	}
	defer unlock()
	meta, err := s.readMeta(key)
	if err != nil || !mayNeedPublicPreparation(meta) {
		return false, err
	}
	if _, statErr := os.Stat(s.jsonlPath(key)); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		return false, statErr
	}
	if _, reset, resetErr := s.reconcileMissingPublicHistory(key, meta); resetErr != nil || reset {
		return reset, resetErr
	}
	// A preparation a restart cut short resumes here: appends skip the view while it exists.
	if meta.PublicHistoryPreparation != nil {
		return true, nil
	}
	// Version 0 is rebuilt from a missing .public; Version 1 only lacks its index.
	path := s.publicHistoryPath(key)
	if meta.PublicHistoryVersion == PublicHistoryVersion {
		path = s.publicIndexPath(key)
	}
	_, statErr := os.Stat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		return true, nil
	}
	return false, statErr
}
