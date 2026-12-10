package agent

import (
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/session"
)

// refreshTurnSession rereads the turn's session from storage once, before the
// turn first reads it. Another process sharing sessions/ (the other pod of a
// rollout) may have written the session since this one cached its meta, and
// the store's plain reads serve that cache. A failure ends the turn before any
// model call (runTurn): a turn that cannot reread its session would answer
// from an empty history and fail only on Save.
func refreshTurnSession(store session.SessionStore, key string) error {
	refresher, ok := store.(session.SessionRefresher)
	if !ok {
		return nil
	}
	err := refresher.RefreshSession(key)
	if err != nil {
		logger.WarnCF("agent", "Session refresh failed", map[string]any{
			"session_key": key,
			"error":       err.Error(),
		})
	}
	return err
}
