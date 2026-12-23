package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

// DeleteSession removes a session from disk: its meta, its transcript, its
// history journal and recovery marker, the files of the legacy keys its meta
// names as aliases, and what is kept of them in memory. Deleting a session that
// does not exist is not an error.
//
// It is the owner's delete, not an automatic prune: a write in flight is
// resolved first, so its journal cannot republish the session, but a history
// that still needs recovery does not hold the delete back (as in the web
// backend's CheckHistoryDeletion).
//
// It holds the session's lock, so an append in flight finishes before the files
// go, and one that follows starts a new session instead of continuing a
// half-removed one.
//
// A conversation from before the canonical keys keeps its history under the
// legacy key. Left behind, it would be promoted back into the canonical session
// on the next message (PromoteAliasHistory), so the aliases go first, each under
// the pair lock that promotion takes. The main session's alias is every agent's
// shared fallback, not one conversation's, and stays. Another process may name
// a new alias meanwhile, so the meta on disk is read again under the session's
// lock, and the delete fails, keeping the canonical meta, if it names one that
// was not removed.
//
// The SetBeforeDelete hook runs per key after the checks that can refuse, before
// its files go; failing, it keeps that key's files and the canonical meta.
//
// Clearing a session (empty history, empty summary) is not a delete: the meta
// and the transcript stay, and the session stays in every listing with no
// messages, where each listing keeps paying for it.
func (s *JSONLStore) DeleteSession(ctx context.Context, sessionKey string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(sessionKey) == "" || strings.TrimSpace(sessionKey) != sessionKey {
		return ErrHistoryOwnershipUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	aliases, err := s.legacyAliases(sessionKey)
	if err != nil {
		return fmt.Errorf("memory: delete session: %w", err)
	}
	var errs []error
	for _, alias := range aliases {
		unlockPair, lockErr := s.lockSessionPairFiles(sessionKey, alias)
		if lockErr != nil {
			errs = append(errs, lockErr)
			continue
		}
		if deleteErr := s.deleteSessionFilesLocked(ctx, alias, true); deleteErr != nil {
			errs = append(errs, deleteErr)
		}
		unlockPair()
	}
	// The canonical meta is the only list of the aliases: it stays until every
	// alias is gone, so a retry still finds the ones that failed.
	if len(errs) > 0 {
		return fmt.Errorf("memory: delete session: %w", errors.Join(errs...))
	}

	unlock, err := s.lockSession(sessionKey)
	if err != nil {
		return fmt.Errorf("memory: delete session: %w", err)
	}
	defer unlock()
	added, err := s.aliasesAddedOnDisk(sessionKey, aliases)
	if err != nil {
		return fmt.Errorf("memory: delete session: %w", err)
	}
	if len(added) > 0 {
		return fmt.Errorf("memory: delete session: %w: %s", errAliasesAddedDuringDelete, strings.Join(added, ", "))
	}
	if err = s.deleteSessionFilesLocked(ctx, sessionKey); err != nil {
		return fmt.Errorf("memory: delete session: %w", err)
	}
	return nil
}

// SetBeforeDelete installs what goes with a session's history, for data kept per
// session outside its files: it runs for each key DeleteSession deletes, after
// ClearHistory empties a history, before a prune removes an empty session's files
// and after the retention removes a cron run's.
func (s *JSONLStore) SetBeforeDelete(fn func(sessionKey string) error) {
	s.beforeDelete.Store(&fn)
}

// beforeDeleteLocked runs what SetBeforeDelete installed for key; the caller
// holds key's lock and has passed every check that can refuse the removal.
func (s *JSONLStore) beforeDeleteLocked(key string) error {
	if fn := s.beforeDelete.Load(); fn != nil && *fn != nil {
		return (*fn)(key)
	}
	return nil
}

// errAliasesAddedDuringDelete: the canonical meta named an alias the delete
// had not removed; the meta stays, so a retry finds it.
var errAliasesAddedDuringDelete = errors.New("aliases named during the delete")

// legacyAliases are the aliases in a session's meta that hold a conversation of
// their own. It reads under the session's lock, after readMeta has recovered a
// journal pending in this process, and from the meta file rather than this
// process's cache, which another process may have outdated. A readMeta failure
// other than a lost lock does not hide them: the meta file still names them.
func (s *JSONLStore) legacyAliases(sessionKey string) ([]string, error) {
	unlock, err := s.lockSession(sessionKey)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, readErr := s.readMeta(sessionKey); errors.Is(readErr, ErrSessionLockLost) {
		return nil, readErr
	}
	return s.legacyAliasesOnDisk(sessionKey)
}

// legacyAliasesOnDisk reads the legacy aliases from the meta file itself; the
// caller holds the session's lock. A missing meta names none, and so does one
// that does not decode; any other read error fails, because the meta is the
// only list of the aliases.
func (s *JSONLStore) legacyAliasesOnDisk(sessionKey string) ([]string, error) {
	meta, _, err := s.readMetaFile(sessionKey)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the aliases: %w", err)
	}
	return legacyAliasesOf(sessionKey, meta.Aliases), nil
}

// aliasesAddedOnDisk are the legacy aliases the meta on disk names now that
// removed lacks; the caller holds the session's lock.
func (s *JSONLStore) aliasesAddedOnDisk(sessionKey string, removed []string) ([]string, error) {
	onDisk, err := s.legacyAliasesOnDisk(sessionKey)
	if err != nil {
		return nil, err
	}
	var added []string
	for _, alias := range onDisk {
		if !slices.Contains(removed, alias) {
			added = append(added, alias)
		}
	}
	return added, nil
}

// legacyAliasesOf keeps the aliases that are not the session's key and not the
// main session's.
func legacyAliasesOf(sessionKey string, aliases []string) []string {
	var legacy []string
	for _, alias := range aliases {
		if alias == "" || alias == sessionKey || isMainSessionAlias(alias) {
			continue
		}
		legacy = append(legacy, alias)
	}
	return legacy
}

// PruneEmptySessions deletes the sessions that hold nothing and have not been
// written to for minIdle: no message, no summary and nothing in the transcript
// file. It returns the keys it removed. A minIdle of zero or less disables it.
//
// Sessions a clear left behind, before sessions could be deleted, are the
// target: they stay in every listing as empty conversations. The criterion is
// deliberately narrow because it deletes files in production storage. A session
// with a message, a summary, a transcript the meta does not count, a truncated
// history, an unreadable meta or a recent write is never touched. What counts
// as the last write is the files' modification time, as in PruneCronRuns, so a
// session cannot look idle through a meta that says so.
//
// beforeRemove runs before a session's files go, for whatever else is kept per
// session, and gets the meta just read from disk. When it fails the session
// stays and the next pass tries again, so the hook never ends up owning data of
// a session that is gone. A session that fails is skipped, not fatal: the
// others are still pruned and the errors come back joined. ErrKeepSession from
// the hook keeps the session without counting as a failure.
//
// The hook runs under the session's lock, which is what keeps a write from
// landing between the check and the removal. It must not call the session
// store: a call for that session, or for any session of the same lock shard,
// waits for the hook forever. It also holds off writes to that shard while it
// runs, so it has to be quick.
func (s *JSONLStore) PruneEmptySessions(
	minIdle time.Duration,
	now time.Time,
	beforeRemove func(meta SessionMeta) error,
) ([]string, error) {
	if minIdle <= 0 {
		return nil, nil
	}
	cutoff := now.Add(-minIdle)

	var removed []string
	var errs []error
	// Metadata may already be durably gone when a later cleanup phase fails.
	// Its exact prior authorization, not a new emptiness/hook decision, remains
	// discoverable in the existing journal namespace for a warm retry.
	pending, discoveryErr := s.pendingHistoryDeletions("empty")
	if discoveryErr != nil {
		return nil, discoveryErr
	}
	seen := make(map[string]bool)
	skipped := 0
	defer func() { logSkippedSessions(skipped) }()
	for _, key := range pending {
		seen[sanitizeKey(key)] = true
		done, err := s.pruneIfEmpty(key, cutoff, beforeRemove)
		if errors.Is(err, errSessionSkipped) {
			skipped++
		} else if err != nil {
			errs = append(errs, err)
		} else if done {
			removed = append(removed, key)
		}
	}
	for _, meta := range s.ListSessionMetas() {
		if seen[sanitizeKey(meta.Key)] || !isEmptyMeta(meta) {
			continue
		}
		done, err := s.pruneIfEmpty(meta.Key, cutoff, beforeRemove)
		if errors.Is(err, ErrKeepSession) {
			continue
		}
		if errors.Is(err, errSessionSkipped) {
			skipped++
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if done {
			removed = append(removed, meta.Key)
		}
	}
	return removed, errors.Join(errs...)
}

// ErrKeepSession is what a PruneEmptySessions hook returns to keep a session
// the store would remove. A clear leaves a session that looks like the husk of
// a delete, and the caller may hold something of its own for that session.
var ErrKeepSession = errors.New("memory: session kept by the caller")

// errSessionSkipped is pruneIfEmpty leaving a session alone because another
// process holds its lock; it is not a failure.
var errSessionSkipped = errors.New("memory: session skipped: locked by another process")

func isEmptyMeta(meta SessionMeta) bool {
	return meta.Count == 0 && meta.Skip == 0 && meta.PublicHistoryCount == 0 && strings.TrimSpace(meta.Summary) == "" &&
		!meta.HistoryRecoveryRequired
}

// pruneIfEmpty decides again, under the session's lock and from the files
// themselves, what PruneEmptySessions decided from the listing: a message may
// have been written in between, and the cache is not the disk.
func (s *JSONLStore) pruneIfEmpty(key string, cutoff time.Time, beforeRemove func(SessionMeta) error) (bool, error) {
	unlock, locked, lockErr := s.trySessionLock(key)
	if lockErr != nil {
		return false, lockErr
	}
	if !locked {
		return false, errSessionSkipped
	}
	defer unlock()
	if resumed, err := s.resumeHistoryDeletion(context.Background(), key); resumed || err != nil {
		return resumed && err == nil, err
	}

	meta, lastWrite, err := s.readMetaFile(key)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("memory: prune empty sessions: %w", err)
	}
	if meta.Key != key || !isEmptyMeta(meta) {
		return false, nil
	}

	transcript, err := os.Stat(s.jsonlPath(key))
	switch {
	case err == nil:
		if transcript.Size() > 0 {
			return false, nil
		}
		if transcript.ModTime().After(lastWrite) {
			lastWrite = transcript.ModTime()
		}
	case !errors.Is(err, os.ErrNotExist):
		return false, fmt.Errorf("memory: prune empty sessions: stat transcript: %w", err)
	}
	journaled, lastJournal, err := s.historyJournalState(key)
	if err != nil {
		return false, fmt.Errorf("memory: prune empty sessions: %w", err)
	}
	if journaled {
		return false, nil
	}
	if lastJournal.After(lastWrite) {
		lastWrite = lastJournal
	}
	if !lastWrite.Before(cutoff) {
		return false, nil
	}
	// The removal below is guarded like every automatic prune; the hook must
	// not run for a session the guard would keep.
	cached, err := s.readMeta(key)
	if err == nil {
		err = s.guardHistoryMutation(key, cached)
	}
	if errors.Is(err, ErrHistoryRecoveryRequired) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("memory: prune empty sessions: %w", err)
	}

	if beforeRemove != nil {
		// The hook removes what the caller holds of the session.
		if err := s.checkSessionLock(key); err != nil {
			return false, fmt.Errorf("memory: prune empty sessions: %w", err)
		}
		if err := beforeRemove(meta); err != nil {
			return false, fmt.Errorf("memory: prune empty sessions: %w", err)
		}
	}
	if err := s.removeSessionFilesLocked(sanitizeKey(key), sessionRemoval{origin: "empty"}); err != nil {
		return false, fmt.Errorf("memory: prune empty sessions: %w", err)
	}
	return true, nil
}

// historyJournalState reports whether a session has a history write to recover
// (its journal, decision or recovery marker on disk), and the last time its
// order witness was written. A session with a write to recover is not empty
// whatever its meta says.
func (s *JSONLStore) historyJournalState(key string) (bool, time.Time, error) {
	for _, path := range []string{s.historyRecoveryPath(key), s.historyDecisionPath(key), s.historyRecoveryRequiredPath(key)} {
		_, err := os.Stat(path)
		if err == nil {
			return true, time.Time{}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, time.Time{}, err
		}
	}
	info, err := os.Stat(s.historyOrderWitnessPath(key))
	if errors.Is(err, os.ErrNotExist) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	return false, info.ModTime(), nil
}

// readMetaFile reads a session's meta from disk, bypassing the cache, with the
// file's modification time. A meta that does not decode reads as one with no
// key, which belongs to no session.
func (s *JSONLStore) readMetaFile(key string) (SessionMeta, time.Time, error) {
	f, err := os.Open(s.metaPath(key))
	if err != nil {
		return SessionMeta{}, time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return SessionMeta{}, time.Time{}, fmt.Errorf("stat meta: %w", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return SessionMeta{}, time.Time{}, fmt.Errorf("read meta: %w", err)
	}
	var meta SessionMeta
	if json.Unmarshal(data, &meta) != nil {
		return SessionMeta{}, info.ModTime(), nil
	}
	return meta, info.ModTime(), nil
}
