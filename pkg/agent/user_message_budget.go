// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// earlierMessageNote matches the note a trim leaves, in a message sent again
// (edited or quoted). Unbounded inside one line: a counted repeat made the
// automaton large and the scan of a crafted message slow.
var earlierMessageNote = regexp.MustCompile(
	`\[… \d{1,12} of this message's \d{1,12} characters omitted[^\n]*? …\]`,
)

// maxEarlierNoteLen bounds a note taken as one: past it, the match is the
// person's text.
const maxEarlierNoteLen = 1100

// maxEarlierMessageNotes bounds the earlier notes a trim repeats.
const maxEarlierMessageNotes = 4

const earlierNotePrefix = "\nThe omitted part holds an earlier note: "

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
	limit := al.messageLimit(ts, content)
	if len(content) <= limit { // fewer bytes than the limit, fewer runes too
		return content
	}
	key := canonicalSessionKey(ts.agent.Sessions, ts.sessionKey)
	saved := savedCopy{texts: savedMessagesOf(key), stem: savedMessageStem(key), content: content}
	over, ok := saved.texts.saveOversized(ts, saved.stem, content, limit)
	if !ok {
		return content
	}
	if over.err != nil { // Trimmed without the saved text, its middle would be lost.
		logger.WarnCF("agent", "Message over the limit could not be saved; it enters the turn whole", over.fields)
		return content
	}
	logger.WarnCF("agent", "Message over the limit; trimmed before entering the turn", over.fields)
	saved.path = over.path
	ts.savedCopiesMu.Lock()
	ts.savedCopies = append(ts.savedCopies, saved)
	ts.savedCopiesMu.Unlock()
	return trimMessage(content, over, limit)
}

// errSavedCopyLost refuses the append of a message naming a saved copy that a
// clear or a prune took and that could not be written again.
var errSavedCopyLost = errors.New("saved message gone and not written again")

// savedCopy is a full message the turn saved and trimmed to name it.
type savedCopy struct {
	texts               savedTexts
	stem, content, path string
}

// rewriteSavedCopies writes again, under the lock of message's append, the copies
// it names: a clear or prune elsewhere since their save took them. Nil for none.
func (ts *turnState) rewriteSavedCopies(message providers.Message) func() error {
	ts.savedCopiesMu.Lock()
	named := slices.DeleteFunc(slices.Clone(ts.savedCopies), func(saved savedCopy) bool {
		return !strings.Contains(message.Content, saved.path)
	})
	ts.savedCopiesMu.Unlock()
	if len(named) == 0 {
		return nil
	}
	return func() error {
		for _, saved := range named {
			if _, err := saved.texts.save(ts.workspace, saved.stem, saved.content); err != nil {
				return fmt.Errorf("%w: %w", errSavedCopyLost, err)
			}
		}
		return nil
	}
}

// forgetSavedCopies ends the rewrite of the copies message names once its append
// is over: a later message naming one must not bring back what a clear took.
func (ts *turnState) forgetSavedCopies(message providers.Message) {
	ts.savedCopiesMu.Lock()
	defer ts.savedCopiesMu.Unlock()
	ts.savedCopies = slices.DeleteFunc(ts.savedCopies, func(saved savedCopy) bool {
		return strings.Contains(message.Content, saved.path)
	})
}

// trimMessage keeps content's start and end within limit runes, joined by a
// note naming the saved message. A note an earlier trim left in the omitted
// part goes along: it names where that part of the text went.
func trimMessage(content string, over oversized, limit int) string {
	notes := slices.DeleteFunc(earlierMessageNote.FindAllStringIndex(content, -1), func(at []int) bool {
		return at[1]-at[0] > maxEarlierNoteLen
	})
	// Sized for as many notes as it may repeat, the cut leaves room for them.
	reserve := min(len(notes), maxEarlierMessageNotes) * (len(earlierNotePrefix) + maxEarlierNoteLen)
	keep := limit - reserve - utf8.RuneCountInString(omittedMessageMarker(over.total, over.total, over.path, nil))
	start, end, _ := splitStartAndEnd(content, over.total, keep)
	start, end = cutAroundNotes(content, notes, start, end)
	omitted := over.total - utf8.RuneCountInString(start) - utf8.RuneCountInString(end)
	return start + omittedMessageMarker(over.total, omitted, over.path, omittedNotes(content, notes, start, end)) + end
}

// cutAroundNotes moves a cut that falls inside a note to the note's edge, so
// the note goes whole into the omitted part, which repeats it.
func cutAroundNotes(content string, notes [][]int, start, end string) (string, string) {
	head, tail := len(start), len(content)-len(end)
	for _, at := range notes {
		if at[0] < head && head < at[1] {
			head = at[0]
		}
		if at[0] < tail && tail < at[1] {
			tail = at[1]
		}
	}
	return content[:head], content[tail:]
}

// omittedNotes are the first notes, at most maxEarlierMessageNotes, that only
// the part between start and end holds.
func omittedNotes(content string, notes [][]int, start, end string) []string {
	var omitted []string
	seen := map[string]bool{}
	for _, at := range notes {
		note := content[at[0]:at[1]]
		if len(omitted) == maxEarlierMessageNotes {
			break
		}
		if seen[note] || at[0] < len(start) || at[1] > len(content)-len(end) {
			continue
		}
		seen[note] = true
		if !strings.Contains(start, note) && !strings.Contains(end, note) {
			omitted = append(omitted, note)
		}
	}
	return omitted
}

// messageLimit is the tool result limit, or the window's share when content
// whole would leave what compaction keeps without room to spare.
func (al *AgentLoop) messageLimit(ts *turnState, content string) int {
	limit := al.cfg.Tools.GetMaxResultChars()
	a := ts.agent
	model := expectedTurnModel(ts)
	threshold := a.calibratedWindow(model, a.ContextWindow, 0) * a.SummarizeTokenPercent / 100
	if threshold <= 0 {
		return limit
	}
	// The token estimate counts 2 tokens per 5 characters.
	share := max(threshold/(max(a.KeepLastMessages, 0)+2)*5/2, minMessageLimit)
	if share >= limit || len(content) <= share {
		return limit
	}
	callRoom := a.calibratedWindow(model, a.ContextWindow, a.MaxTokens) - a.MaxTokens - promptOverheadTokens(ts)
	// Half: the trimmed messages that follow fill the rest while this one is kept.
	room := min(threshold, callRoom) / 2
	if keptTokens(ts)+2*EstimateMessageTokens(providers.Message{Role: "user", Content: content}) <= room {
		return limit
	}
	return share
}

// promptOverheadTokens is what each call of the turn carries besides its
// messages: the system prompt, with the summary, and the tool definitions.
func promptOverheadTokens(ts *turnState) int {
	a := ts.agent
	tokens := 0
	if a.ContextBuilder != nil && a.Sessions != nil {
		summary := a.Sessions.GetSummary(ts.sessionKey)
		tokens += a.ContextBuilder.EstimateSystemTokens(summary, activeSkillNames(a, ts.opts))
	}
	if a.Tools != nil {
		tokens += EstimateToolDefsTokens(filterToolsByTurnProfile(a.Tools.ToProviderDefs(), ts.profile))
	}
	return tokens
}

// keptTokens is what compaction leaves of the session: its last kept messages,
// or the active turn's, which it never cuts, when they are more.
func keptTokens(ts *turnState) int {
	if ts.agent.Sessions == nil {
		return 0
	}
	history := ts.agent.Sessions.GetHistory(ts.sessionKey)
	kept := max(ts.agent.KeepLastMessages, len(ts.persistedMessagesSnapshot()), 0)
	tokens := 0
	for _, msg := range history[max(len(history)-kept, 0):] {
		tokens += EstimateMessageTokens(msg)
	}
	return tokens
}

// savedMessageStem names a session's saved messages by its key, so deleting
// the session finds them, and two sessions never share one.
func savedMessageStem(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return "message_" + hex.EncodeToString(sum[:8])
}

// savedMessagesOf is where a session's messages are saved: a cron run, each
// with a key of its own, would otherwise prune the conversations' copies.
func savedMessagesOf(sessionKey string) savedTexts {
	if memory.IsCronRunSessionKey(sessionKey) {
		return savedCronMessages
	}
	return savedMessages
}

func canonicalSessionKey(store session.SessionStore, key string) string {
	if resolver, ok := store.(interface{ ResolveSessionKey(key string) string }); ok {
		return resolver.ResolveSessionKey(key)
	}
	return key
}

// removeSavedMessages deletes the full messages saved for sessionKey, which
// hold what the person sent.
func removeSavedMessages(workspace, sessionKey string) error {
	if workspace == "" { // the path would be relative to the process
		return nil
	}
	dir := savedMessagesOf(sessionKey).dir(workspace)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list saved messages: %w", err)
	}
	prefix := savedMessageStem(sessionKey) + "_"
	var errs []error
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove a saved message: %w", err))
		}
	}
	return errors.Join(errs...)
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
	for {
		select {
		case result, ok := <-ts.pendingResults:
			if !ok {
				return providers.Message{}, false
			}
			if result == nil || result.ForLLM == "" {
				continue // an empty result must not hold back the ones behind it
			}
			msg := subTurnResultPromptMessage(al.cfg.FilterSensitiveData(result.ForLLM))
			msg.Content = al.boundUserMessage(ts, msg.Content)
			return msg, true
		default:
			return providers.Message{}, false
		}
	}
}

// takeSubTurnResults takes up to n waiting subturn results into the turn.
func (al *AgentLoop) takeSubTurnResults(ctx context.Context, ts *turnState, n int) []providers.Message {
	var taken []providers.Message
	for range n {
		msg, ok := al.nextSubTurnResult(ts)
		if !ok {
			break
		}
		ts.persistTurnMessage(ctx, al, msg)
		taken = append(taken, msg)
	}
	return taken
}

// omittedMessageMarker stands in the middle: the start stays first, where
// channels put the sender's tag and the runtime its system prefixes.
func omittedMessageMarker(total, omitted int, savedPath string, earlier []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n[… %d of this message's %d characters omitted, too long for the conversation. "+
		"The full message is saved at %s%s or search it with grep …]",
		omitted, total, savedPath, toolshared.SavedOutputSuffix)
	for _, note := range earlier {
		b.WriteString(earlierNotePrefix + note)
	}
	b.WriteString("\n\n")
	return b.String()
}
