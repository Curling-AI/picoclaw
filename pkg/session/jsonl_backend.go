package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// JSONLBackend adapts a memory.Store into the SessionStore interface.
// Write errors are logged rather than returned, matching the fire-and-forget
// contract of SessionManager that the agent loop relies on.
type JSONLBackend struct {
	store memory.Store
}

type metaAwareStore interface {
	GetSessionMeta(ctx context.Context, sessionKey string) (memory.SessionMeta, error)
	UpsertSessionMeta(ctx context.Context, sessionKey string, scope json.RawMessage, aliases []string) error
	ResolveSessionKey(ctx context.Context, sessionKey string) (string, bool, error)
}

type aliasPromotingStore interface {
	PromoteAliasHistory(ctx context.Context, sessionKey string, scope json.RawMessage, aliases []string) (bool, error)
}

type sessionDeletingStore interface {
	DeleteSession(ctx context.Context, sessionKey string) error
}

type sessionRefreshingStore interface {
	RefreshSessionMeta(ctx context.Context, sessionKey string) error
}

type emptySessionPruningStore interface {
	PruneEmptySessions(
		minIdle time.Duration,
		now time.Time,
		beforeRemove func(meta memory.SessionMeta) error,
	) ([]string, error)
}

// MetadataAwareSessionStore exposes structured session metadata operations.
type MetadataAwareSessionStore interface {
	EnsureSessionMetadata(sessionKey string, scope *SessionScope, aliases []string)
	ResolveSessionKey(sessionKey string) string
	GetSessionScope(sessionKey string) *SessionScope
}

// NewJSONLBackend wraps a memory.Store for use as a SessionStore.
func NewJSONLBackend(store memory.Store) *JSONLBackend {
	return &JSONLBackend{store: store}
}

func (b *JSONLBackend) resolveSessionKey(sessionKey string) string {
	resolved, err := b.resolveSessionKeyContext(context.Background(), sessionKey)
	if err != nil {
		log.Printf("session: %v", err)
		return sessionKey
	}
	return resolved
}

func (b *JSONLBackend) resolveSessionKeyContext(ctx context.Context, sessionKey string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("resolve session key: %w", err)
	}
	metaStore, ok := b.store.(metaAwareStore)
	if !ok {
		return sessionKey, nil
	}
	resolved, found, err := metaStore.ResolveSessionKey(ctx, sessionKey)
	if contextErr := ctx.Err(); contextErr != nil {
		return "", fmt.Errorf("resolve session key: %w", contextErr)
	}
	if err != nil {
		return "", fmt.Errorf("resolve session key: %w", err)
	}
	if found && resolved != "" {
		return resolved, nil
	}
	return sessionKey, nil
}

// ResolveSessionKey maps aliases onto their canonical session key when the
// underlying store supports structured metadata. Unknown aliases fall back to
// the original input so existing callers remain compatible.
func (b *JSONLBackend) ResolveSessionKey(sessionKey string) string {
	return b.resolveSessionKey(sessionKey)
}

// EnsureSessionMetadata persists scope and alias metadata for a session.
func (b *JSONLBackend) EnsureSessionMetadata(sessionKey string, scope *SessionScope, aliases []string) {
	metaStore, ok := b.store.(metaAwareStore)
	if !ok {
		return
	}
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return
	}

	var rawScope json.RawMessage
	if scope != nil {
		data, err := json.Marshal(scope)
		if err != nil {
			log.Printf("session: encode session scope: %v", err)
			return
		}
		rawScope = data
	}
	ctx := context.Background()
	if err := metaStore.UpsertSessionMeta(ctx, sessionKey, rawScope, aliases); err != nil {
		log.Printf("session: upsert session metadata: %v", err)
		return
	}

	if promotingStore, ok := b.store.(aliasPromotingStore); ok {
		if _, err := promotingStore.PromoteAliasHistory(ctx, sessionKey, rawScope, aliases); err != nil {
			log.Printf("session: promote alias history: %v", err)
		}
	}
}

// GetSessionScope reads structured scope metadata for a session key or alias.
func (b *JSONLBackend) GetSessionScope(sessionKey string) *SessionScope {
	metaStore, ok := b.store.(metaAwareStore)
	if !ok {
		return nil
	}
	sessionKey = b.resolveSessionKey(sessionKey)
	meta, err := metaStore.GetSessionMeta(context.Background(), sessionKey)
	if err != nil {
		log.Printf("session: get session metadata: %v", err)
		return nil
	}
	return decodeSessionScope(meta.Scope)
}

// ConversationKeys is sessionKey's canonical key, then the legacy keys its meta
// names as aliases: a promoted conversation wrote under one of those before.
func (b *JSONLBackend) ConversationKeys(sessionKey string) []string {
	sessionKey = b.resolveSessionKey(sessionKey)
	metaStore, ok := b.store.(metaAwareStore)
	if !ok {
		return []string{sessionKey}
	}
	meta, err := metaStore.GetSessionMeta(context.Background(), sessionKey)
	if err != nil {
		return []string{sessionKey}
	}
	return append([]string{sessionKey}, memory.LegacyAliasesOf(sessionKey, meta.Aliases)...)
}

func decodeSessionScope(raw json.RawMessage) *SessionScope {
	if len(raw) == 0 {
		return nil
	}
	var scope SessionScope
	if err := json.Unmarshal(raw, &scope); err != nil {
		log.Printf("session: decode session scope: %v", err)
		return nil
	}
	return CloneScope(&scope)
}

func (b *JSONLBackend) AddMessage(sessionKey, role, content string) {
	sessionKey = b.resolveSessionKey(sessionKey)
	if err := b.store.AddMessage(context.Background(), sessionKey, role, content); err != nil {
		log.Printf("session: add message: %v", err)
	}
}

func (b *JSONLBackend) AddFullMessage(sessionKey string, msg providers.Message) {
	if err := b.AppendMessage(sessionKey, msg); err != nil {
		log.Printf("session: add full message: %v", err)
	}
}

// AppendMessage is AddFullMessage returning the store's error (CheckedAppender).
func (b *JSONLBackend) AppendMessage(sessionKey string, msg providers.Message) error {
	return b.store.AddFullMessage(context.Background(), b.resolveSessionKey(sessionKey), msg)
}

func (b *JSONLBackend) GetHistory(key string) []providers.Message {
	key = b.resolveSessionKey(key)
	msgs, err := b.store.GetHistory(context.Background(), key)
	if err != nil {
		log.Printf("session: get history: %v", err)
		return []providers.Message{}
	}
	for index := range msgs {
		msgs[index].HistoryPublicMessage = nil
		msgs[index].HistoryID = ""
		msgs[index].HistoryRunID = ""
		msgs[index].HistoryOrderVersion = 0
		msgs[index].HistoryStreamID = ""
		msgs[index].HistorySequence = 0
	}
	return msgs
}

// RefreshSession rereads the session's meta from disk (SessionRefresher): the
// store's plain reads serve a cache that another process may have written past.
func (b *JSONLBackend) RefreshSession(key string) error {
	refresher, ok := b.store.(sessionRefreshingStore)
	if !ok {
		return nil
	}
	return refresher.RefreshSessionMeta(context.Background(), b.resolveSessionKey(key))
}

func (b *JSONLBackend) GetSummary(key string) string {
	key = b.resolveSessionKey(key)
	summary, err := b.store.GetSummary(context.Background(), key)
	if err != nil {
		log.Printf("session: get summary: %v", err)
		return ""
	}
	return summary
}

func (b *JSONLBackend) SetSummary(key, summary string) {
	key = b.resolveSessionKey(key)
	if err := b.store.SetSummary(context.Background(), key, summary); err != nil {
		log.Printf("session: set summary: %v", err)
	}
}

func (b *JSONLBackend) SetHistory(key string, history []providers.Message) {
	key = b.resolveSessionKey(key)
	if err := b.store.SetHistory(context.Background(), key, history); err != nil {
		log.Printf("session: set history: %v", err)
	}
}

func (b *JSONLBackend) TruncateHistory(key string, keepLast int) {
	key = b.resolveSessionKey(key)
	if err := b.store.TruncateHistory(context.Background(), key, keepLast); err != nil {
		log.Printf("session: truncate history: %v", err)
	}
}

// Save persists session state. Since the JSONL store fsyncs every write
// immediately, the data is already durable. Save runs compaction to reclaim
// space from logically truncated messages (no-op when there are none).
func (b *JSONLBackend) Save(key string) error {
	key = b.resolveSessionKey(key)
	if store, ok := b.store.(interface {
		CompactForSessionSave(ctx context.Context, sessionKey string) error
	}); ok {
		return store.CompactForSessionSave(context.Background(), key)
	}
	return b.store.Compact(context.Background(), key)
}

// Close releases resources held by the underlying store.
func (b *JSONLBackend) Close() error {
	return b.store.Close()
}

// ListSessions returns all known session keys.
func (b *JSONLBackend) ListSessions() []string {
	return b.store.ListSessions()
}

// DeleteSession removes a session from the store, so it leaves every listing.
// Emptying its history and summary is not enough: the session stays listed with
// no messages, and each listing keeps paying for it. An alias deletes the
// session it belongs to, as every other operation resolves it.
//
// Unlike the fire-and-forget writes above it returns the error, because a
// caller that believes the session is gone must not be told so when it is not.
func (b *JSONLBackend) DeleteSession(key string) error {
	deleter, ok := b.store.(sessionDeletingStore)
	if !ok {
		return memory.ErrHistoryUnsupported
	}
	return deleter.DeleteSession(context.Background(), b.resolveSessionKey(key))
}

// PruneEmptySessions deletes the sessions that hold nothing and have not been
// written to for minIdle, and returns the keys it removed (see
// memory.JSONLStore.PruneEmptySessions for the criterion). beforeRemove runs
// for each session before its files go.
func (b *JSONLBackend) PruneEmptySessions(
	minIdle time.Duration,
	now time.Time,
	beforeRemove func(meta memory.SessionMeta) error,
) ([]string, error) {
	pruner, ok := b.store.(emptySessionPruningStore)
	if !ok {
		return nil, errors.New("session: the store cannot prune empty sessions")
	}
	return pruner.PruneEmptySessions(minIdle, now, beforeRemove)
}

// ListSessionRecords returns per-session metadata straight from the persisted
// meta files when the store supports it. Session listings render on every
// gateway page view; deriving message counts via GetHistory instead would
// read and parse every session's full JSONL (seconds on EFS with ~100
// sessions, observed in prod as multi-second page loads).
func (b *JSONLBackend) ListSessionRecords() []SessionRecord {
	ml, ok := b.store.(interface{ ListSessionMetas() []memory.SessionMeta })
	if !ok {
		// Fallback for stores without meta listing: same cost as the old path.
		keys := b.store.ListSessions()
		records := make([]SessionRecord, 0, len(keys))
		for _, key := range keys {
			records = append(records, SessionRecord{
				SessionKey:   key,
				MessageCount: len(b.GetHistory(key)),
				Scope:        b.GetSessionScope(key),
			})
		}
		return records
	}

	metas := ml.ListSessionMetas()
	records := make([]SessionRecord, 0, len(metas))
	for _, m := range metas {
		count := m.Count - m.Skip
		if count < 0 {
			count = 0
		}
		records = append(records, SessionRecord{
			SessionKey:   m.Key,
			MessageCount: count,
			Created:      m.CreatedAt,
			Updated:      m.UpdatedAt,
			Scope:        decodeSessionScope(m.Scope),
			Aliases:      m.Aliases,
		})
	}
	return records
}
