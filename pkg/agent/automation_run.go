package agent

import (
	"context"
	"errors"
	"time"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/tools"
)

// isCronRunMainTurn reports whether this turn runs in an automation run's
// session and is not a turn it spawned: those are keyed "subturn-N", and
// isCronRun counts them too. It is true for the run itself and for every other
// turn in the run's session, such as the one a late result of the run opens
// there after the run ended (processSystemMessage), whose empty answer
// therefore no longer becomes "Background task completed.". The answer of a
// turn in the run's session is delivered to the owner; a child's goes back to
// the run as a tool result. (seucaranguejo fork — MST-795)
func (ts *turnState) isCronRunMainTurn() bool {
	return ts != nil && memory.IsCronRunSessionKey(ts.sessionKey)
}

// logEmptyAutomationAnswer records an automation run that ended without an
// answer: nothing is delivered and the run fails. (seucaranguejo fork — MST-795)
func logEmptyAutomationAnswer(ts *turnState) {
	logger.WarnCF("agent", "Automation run ended without an answer; nothing delivered", map[string]any{
		"agent_id":    ts.agent.ID,
		"session_key": ts.sessionKey,
		"iteration":   ts.currentIteration(),
	})
}

// deliveredAnswer is what a turn's answer delivers to its chat. In an
// automation run's session, where a late result of the run opens a turn after
// the run ended, it is what the run's own answer would deliver
// (tools.AutomationDelivery): that session's history holds the note asking for
// NO_REPLY. In any other session it is the answer as it is. (seucaranguejo
// fork — MST-795)
func deliveredAnswer(sessionKey, channel, answer string) string {
	if !memory.IsCronRunSessionKey(sessionKey) {
		return answer
	}
	delivery, mixed := tools.AutomationDelivery(answer)
	switch {
	case delivery == "" && answer != "":
		logger.InfoCF("agent", "Automation run had nothing to deliver",
			map[string]any{"session_key": sessionKey, "channel": channel})
	case mixed:
		logger.WarnCF("agent", "Automation answer mixed NO_REPLY with text; delivering the text", map[string]any{
			"session_key":     sessionKey,
			"channel":         channel,
			"answer_chars":    len(answer),
			"delivered_chars": len(delivery),
		})
	}
	return delivery
}

// DismissToolFeedback takes the channel's tool-feedback message out of chatID,
// as publishResponse does when the message tool already answered. An
// automation run that delivers nothing has no final outbound to close that
// message: it would stay in the chat, its animation running, and the next
// reply would edit it. (seucaranguejo fork — MST-795)
func (al *AgentLoop) DismissToolFeedback(ctx context.Context, channel, chatID string) {
	if al.channelManager == nil || channel == "" || chatID == "" {
		return
	}
	dismissCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	al.channelManager.DismissToolFeedback(dismissCtx, channel, chatID, nil)
}

// TakeUndelivered reports the sends of the session's message tool that did not
// go out, so an automation run that asked for them is not recorded as
// delivered (tools.CronTool). Each agent has its own message tool and a run
// can be routed to any of them, so it reads them all. (seucaranguejo fork)
func (al *AgentLoop) TakeUndelivered(sessionKey string) error {
	var undelivered []error
	al.GetRegistry().ForEachTool("message", func(tool tools.Tool) {
		if mt, ok := tool.(*tools.MessageTool); ok {
			undelivered = append(undelivered, mt.TakeUndelivered(sessionKey))
		}
	})
	return errors.Join(undelivered...)
}

// noteToolDelivery records that a tool of an automation run put its output in
// the chat on its own: a file from send_file, the audio and text of send_tts.
// Such a run delivered something even when its answer is NO_REPLY. Only a
// run's own session is recorded, one entry per run until DeliveredByTool reads
// it. (seucaranguejo fork)
func (al *AgentLoop) noteToolDelivery(ts *turnState) {
	if ts.isCronRunMainTurn() {
		al.toolDeliveries.Store(ts.sessionKey, struct{}{})
	}
}

// DeliveredByTool reports whether a tool of the run of sessionKey delivered
// something to the chat: a message sent with the message tool, or a tool's
// output put in the chat on its own (noteToolDelivery). Such a run delivered
// something even when its answer was NO_REPLY. It reads the run's record of
// the latter once. (seucaranguejo fork)
func (al *AgentLoop) DeliveredByTool(sessionKey string) bool {
	_, delivered := al.toolDeliveries.LoadAndDelete(sessionKey)
	al.GetRegistry().ForEachTool("message", func(tool tools.Tool) {
		if mt, ok := tool.(*tools.MessageTool); ok && mt.HasSentInRound(sessionKey) {
			delivered = true
		}
	})
	return delivered
}
