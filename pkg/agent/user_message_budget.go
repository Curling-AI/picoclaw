// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"fmt"
	"unicode/utf8"

	"github.com/sipeed/picoclaw/pkg/logger"
)

// savedMessageStem names trimmed messages among the saved tool outputs, whose
// bounds they share.
const savedMessageStem = "message"

// boundUserMessage holds a message entering the turn to the tool result limit:
// unbounded, one past the window's share made the session compact every turn.
func (al *AgentLoop) boundUserMessage(ts *turnState, content string) string {
	limit := al.cfg.Tools.GetMaxResultChars()
	if len(content) <= limit {
		return content
	}
	total := utf8.RuneCountInString(content)
	if total <= limit {
		return content
	}
	fields := map[string]any{
		"chars":       total,
		"limit":       limit,
		"session_key": ts.sessionKey,
	}
	path, err := saveToolOutput(ts.workspace, savedMessageStem, content)
	if err != nil { // Trimmed without the saved text, its middle would be lost.
		fields["error"] = err.Error()
		logger.WarnCF("agent", "Message over the limit could not be saved; it enters the turn whole", fields)
		return content
	}
	fields["saved_to"] = path
	logger.WarnCF("agent", "Message over the limit; trimmed before entering the turn", fields)
	return keepStartAndEnd(content, total, limit, func(omitted int) string {
		return omittedMessageMarker(total, omitted, path)
	})
}

// omittedMessageMarker stands in the middle: the start stays first, where
// channels put the sender's tag and the runtime its system prefixes.
func omittedMessageMarker(total, omitted int, savedPath string) string {
	return fmt.Sprintf("\n\n[… %d of this message's %d characters omitted, too long for the conversation. "+
		"The full message is saved at %s%s (offset/length) or search it with grep …]\n\n",
		omitted, total, savedPath, savedToolOutputSuffix)
}
