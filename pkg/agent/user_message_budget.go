// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"fmt"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// savedMessageStem names trimmed messages among the saved tool outputs, whose
// bounds they share.
const savedMessageStem = "message"

const readFileToolName = "read_file"

// minMessageLimit keeps a trimmed message's start and end long enough to read
// on their own, whatever share of the window it gets.
const minMessageLimit = 8 << 10

// boundUserMessage holds a message entering the turn to messageLimit:
// unbounded, one past the window's share made the session compact every turn.
func (al *AgentLoop) boundUserMessage(ts *turnState, content string) string {
	// No history: no session to grow, and the turn may store nothing it is
	// sent. No read_file: the saved middle would be out of reach.
	if ts.opts.NoHistory || !canReadSavedText(ts) {
		return content
	}
	limit := al.messageLimit(ts)
	over, ok := saveOversized(ts, savedMessageStem, content, limit)
	if !ok {
		return content
	}
	if over.err != nil { // Trimmed without the saved text, its middle would be lost.
		logger.WarnCF("agent", "Message over the limit could not be saved; it enters the turn whole", over.fields)
		return content
	}
	logger.WarnCF("agent", "Message over the limit; trimmed before entering the turn", over.fields)
	return keepStartAndEnd(content, over.total, limit, func(omitted int) string {
		return omittedMessageMarker(over.total, omitted, over.path)
	})
}

// messageLimit lowers the tool result limit to a message's share of the
// summarization threshold, split among the kept, new and prompt messages.
func (al *AgentLoop) messageLimit(ts *turnState) int {
	limit := al.cfg.Tools.GetMaxResultChars()
	a := ts.agent
	threshold := a.calibratedWindow(expectedTurnModel(ts), a.ContextWindow, 0) * a.SummarizeTokenPercent / 100
	if threshold <= 0 {
		return limit
	}
	// The token estimate counts 2 tokens per 5 characters.
	share := threshold / (max(a.KeepLastMessages, 0) + 2) * 5 / 2
	return min(limit, max(share, minMessageLimit))
}

// canReadSavedText reports whether the model may call read_file this turn.
func canReadSavedText(ts *turnState) bool {
	if ts.agent == nil || ts.agent.Tools == nil {
		return false
	}
	_, registered := ts.agent.Tools.Get(readFileToolName)
	return registered && turnProfileToolAllowed(ts.profile, readFileToolName)
}

// nextSubTurnResult takes the subturn result waiting for the turn, if any, as
// the message that brings it in: filtered, and bounded like any message.
func (al *AgentLoop) nextSubTurnResult(ts *turnState) (providers.Message, bool) {
	if ts.pendingResults == nil {
		return providers.Message{}, false
	}
	select {
	case result, ok := <-ts.pendingResults:
		if ok && result != nil && result.ForLLM != "" {
			msg := subTurnResultPromptMessage(al.cfg.FilterSensitiveData(result.ForLLM))
			msg.Content = al.boundUserMessage(ts, msg.Content)
			return msg, true
		}
	default:
	}
	return providers.Message{}, false
}

// omittedMessageMarker stands in the middle: the start stays first, where
// channels put the sender's tag and the runtime its system prefixes.
func omittedMessageMarker(total, omitted int, savedPath string) string {
	return fmt.Sprintf("\n\n[… %d of this message's %d characters omitted, too long for the conversation. "+
		"The full message is saved at %s%s or search it with grep …]\n\n",
		omitted, total, savedPath, toolshared.SavedOutputSuffix)
}
