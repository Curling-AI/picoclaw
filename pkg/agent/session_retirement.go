package agent

import (
	"context"
	"errors"
)

// RetireSession applies deletion under the same boundary that discards late
// results after /clear. The caller first drains the conversation's active turn.
// The full messages saved for the session go first: failing, they leave the
// conversation whole, and a retry by the same key, alias or not, finds them.
func (al *AgentLoop) RetireSession(ctx context.Context, key string, remove func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stripe := al.mirror.stripe(key)
	stripe.Lock()
	defer stripe.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	al.dropMirroredDeliveriesLocked(key)
	if err := al.removeConversationMessages(key); err != nil {
		return err
	}
	if err := remove(); err != nil {
		return err
	}
	// Envelopes can resolve/stamp while remove is running, before they take
	// this stripe. Retire those too before releasing the completed deletion.
	al.dropMirroredDeliveriesLocked(key)
	return nil
}

// removeConversationMessages deletes, in each agent's workspace, the messages
// saved under any key of key's conversation.
func (al *AgentLoop) removeConversationMessages(key string) error {
	registry := al.GetRegistry()
	if registry == nil {
		return nil
	}
	var errs []error
	for _, id := range registry.ListAgentIDs() {
		agent, ok := registry.GetAgent(id)
		if !ok || agent.Workspace == "" {
			continue
		}
		for _, owner := range conversationKeys(agent.Sessions, key) {
			errs = append(errs, removeSavedMessages(agent.Workspace, owner))
		}
	}
	return errors.Join(errs...)
}
