// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sipeed/picoclaw/pkg/fileutil"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
	"github.com/sipeed/picoclaw/pkg/utils"
)

// Tool results and the active turn (seucaranguejo fork).
//
// The retry path compacts history to make room, but never the active turn:
// its messages are what the model is working on. Nothing bounded what a tool
// could put into that turn, so one result (a 3.2M-character browser snapshot,
// a 2.1M-character exec output) or many medium ones (258 web searches) could
// make the turn alone larger than the window, and the chat failed with
// "refusing to drop active turn messages". Two bounds close that:
//
//   - boundToolResultForLLM trims a single result past the limit before it
//     enters the turn, keeping its start and end and saving the full output
//     to the workspace, where read_file can page through it;
//   - fitTurnByElision, on a context retry where even the turn alone does not
//     fit, stands a short note in for the earliest results of the turn. Only
//     in what is sent: the session keeps every result.

// toolOutputDir sits under artifacts/ to share its persistent mount; the
// Artifacts screen lists only the top level, so these files stay out of the
// user's deliverables (as artifacts/mcp does).
const toolOutputDir = "tool-output"

// savedTexts is a directory under artifacts/ of saved full texts, each with its
// own bounds: a turn's tool outputs must not prune a message's only full copy.
type savedTexts string

const (
	toolOutputs       savedTexts = toolOutputDir
	savedMessages     savedTexts = toolOutputDir + "/messages"
	savedCronMessages savedTexts = toolOutputDir + "/messages/cron"
)

func (s savedTexts) dir(workspace string) string {
	return filepath.Join(workspace, "artifacts", string(s))
}

const (
	// toolOutputHeadShare is the part of the kept characters taken from the
	// start of the output; the rest comes from its end, where commands print
	// errors and summaries.
	toolOutputHeadShare = 0.75
	// The directory sits on the persistent volume and is shared by every
	// conversation and cron of the assistant: a cron that snapshots a large
	// page would otherwise add a file per run. Pruning keeps the newest
	// outputs within both bounds, and drops what an interrupted write left.
	maxSavedToolOutputs     = 128
	maxSavedToolOutputBytes = 256 << 20
	staleToolOutputTempAge  = time.Hour
	// maxToolOutputNameLen keeps the file name far from the filesystem's
	// limit; MCP tool names come from the servers.
	maxToolOutputNameLen = 64
)

const (
	elidedToolResultMarker = "[Tool output elided"
	// A shorter result costs about as much as the note that would replace it.
	minElidableToolResultChars = 1024
	// Running the tool again for less than this costs little, and a turn can
	// elide more small results than saved outputs are kept.
	minSavedElisionChars = 16 * 1024
	// The newest batch, elided only when nothing else makes the call fit,
	// keeps this much of each result: with nothing to read, the model would
	// run the same tools again into the same overflow.
	newestBatchExcerptChars = 1000
	// Each later call of the turn adds its tool results: eliding just enough
	// to fit would have the next call rejected again, at a round trip each.
	elisionHeadroomDivisor = 10
	// A window lowered after the upstream refused the same call twice is this
	// share of the refused call's estimate (see turnExecution.contextWindowCap).
	refusedCallWindowNum, refusedCallWindowDen = 9, 10
)

// boundToolResultForLLM returns content as the turn should keep it: unchanged
// up to the configured limit, otherwise trimmed and pointing at the saved
// full output. fullOutput is the whole output when the tool already trimmed
// content itself, or "".
func (al *AgentLoop) boundToolResultForLLM(ts *turnState, toolName, content, fullOutput string) string {
	if fullOutput != "" {
		content = al.withSavedFullOutput(ts, toolName, content, fullOutput)
	}
	limit := al.cfg.Tools.GetMaxResultChars()
	over, ok := toolOutputs.saveOversized(ts, toolName, content, limit)
	if !ok {
		return content
	}
	over.fields["tool"] = toolName
	if over.err == nil {
		ts.recordSavedToolOutput(over.path)
	}
	logger.WarnCF("agent", "Tool result over the limit; trimmed before entering the turn", over.fields)
	return truncateToolResult(content, over.total, limit, over.path)
}

// withSavedFullOutput saves fullOutput and opens content, its start and end,
// with a notice of where it went.
func (al *AgentLoop) withSavedFullOutput(ts *turnState, toolName, content, fullOutput string) string {
	fullOutput = al.cfg.FilterSensitiveData(fullOutput)
	path, err := toolOutputs.save(ts.workspace, toolName, fullOutput)
	if err != nil {
		logger.WarnCF("agent", "Could not save the full output of a tool", map[string]any{
			"tool":        toolName,
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
	} else {
		ts.recordSavedToolOutput(path)
	}
	return toolshared.TruncatedResultNotice(utf8.RuneCountInString(fullOutput), path) + content
}

// oversized is content past its limit, saved in full for its trimmed form to
// point at; fields describe it for the log.
type oversized struct {
	total  int
	path   string
	err    error
	fields map[string]any
}

// saveOversized saves content past limit runes under stem; false when it fits.
func (s savedTexts) saveOversized(ts *turnState, stem, content string, limit int) (oversized, bool) {
	if len(content) <= limit {
		return oversized{}, false
	}
	total := utf8.RuneCountInString(content)
	if total <= limit {
		return oversized{}, false
	}
	over := oversized{total: total, fields: map[string]any{
		"chars":       total,
		"limit":       limit,
		"session_key": ts.sessionKey,
	}}
	over.path, over.err = s.save(ts.workspace, stem, content)
	if over.err != nil {
		over.fields["error"] = over.err.Error()
	} else {
		over.fields["saved_to"] = over.path
	}
	return over, true
}

// saveElidedResult stores a result the turn is about to elide, or returns ""
// when the model could not read it back.
func saveElidedResult(ts *turnState, content string) string {
	if !canReadSavedText(ts) {
		return ""
	}
	path, err := toolOutputs.save(ts.workspace, "elided", content)
	if err != nil {
		logger.WarnCF("agent", "Could not save an elided tool result", map[string]any{
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
	}
	return path
}

// save stores content under a name made from its hash: the same output is
// stored once, and its trimmed form reads the same each time, which the loop
// detector's no-progress check relies on.
func (s savedTexts) save(workspace, stem, content string) (string, error) {
	if workspace == "" {
		return "", fmt.Errorf("no workspace to save the full output")
	}
	dir := s.dir(workspace)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	sum := sha256.Sum256([]byte(content))
	path := filepath.Join(dir, toolOutputFileStem(stem)+"_"+hex.EncodeToString(sum[:8])+".txt")
	// A repeat only refreshes the file, so pruning counts it as recent. Gone
	// meanwhile (a concurrent save pruned it), or cut short by a write that
	// failed, it is written again: the notice must point at the whole text.
	if savedWhole(path, content) {
		now := time.Now()
		switch err := os.Chtimes(path, now, now); {
		case err == nil:
			return path, nil
		case !errors.Is(err, fs.ErrNotExist):
			logger.WarnCF("agent", "Could not refresh a saved tool output", map[string]any{
				"path":  path,
				"error": err.Error(),
			})
			return path, nil
		}
	}
	if err := fileutil.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		// The direct-write fallback can leave part of the text at path.
		if !savedWhole(path, content) {
			removeSavedToolOutput(path)
		}
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	pruneSavedToolOutputs(dir, maxSavedToolOutputs, maxSavedToolOutputBytes)
	return path, nil
}

// savedWhole reports whether path holds a file of content's size: the name
// comes from content's hash, so a shorter one is what a failed write left.
func savedWhole(path, content string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() == int64(len(content))
}

func toolOutputFileStem(toolName string) string {
	stem := utils.SanitizeFilename(toolName)
	if len(stem) > maxToolOutputNameLen {
		stem = strings.ToValidUTF8(stem[:maxToolOutputNameLen], "")
	}
	return stem
}

// pruneSavedToolOutputs keeps the most recent outputs within maxFiles and
// maxBytes (the newest always stays), and drops the temporary files
// fileutil.WriteFileAtomic leaves when a write is interrupted. A failure leaves
// extra files behind and is not worth failing the tool result over.
func pruneSavedToolOutputs(dir string, maxFiles int, maxBytes int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type saved struct {
		path    string
		modTime time.Time
		size    int64
	}
	var files []saved
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		switch {
		case strings.HasPrefix(e.Name(), ".tmp-"):
			if time.Since(info.ModTime()) > staleToolOutputTempAge {
				removeSavedToolOutput(path)
			}
		case strings.HasSuffix(e.Name(), ".txt"):
			files = append(files, saved{path, info.ModTime(), info.Size()})
		}
	}
	slices.SortFunc(files, func(a, b saved) int { return b.modTime.Compare(a.modTime) })
	var total int64
	for i, f := range files {
		total += f.size
		if i >= maxFiles || (i > 0 && total > maxBytes) {
			removeSavedToolOutput(f.path)
		}
	}
}

// removeSavedToolOutput warns when it cannot remove path: otherwise the
// directory's bounds would quietly stop holding.
func removeSavedToolOutput(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.WarnCF("agent", "Could not prune a saved tool output", map[string]any{
			"path":  path,
			"error": err.Error(),
		})
	}
}

// truncateToolResult keeps the start and the end of content, total runes long,
// within limit runes, notes included. savedPath is where the full output went,
// or "".
func truncateToolResult(content string, total, limit int, savedPath string) string {
	notice := toolshared.TruncatedResultNotice(total, savedPath)
	limit -= utf8.RuneCountInString(notice)
	return notice + keepStartAndEnd(content, total, limit, toolshared.OmittedOutputMarker)
}

// keepStartAndEnd keeps content's start and end within limit runes, joined by
// marker(omitted runes); byte offsets, since a []rune would quadruple its size.
func keepStartAndEnd(content string, total, limit int, marker func(omitted int) string) string {
	// The omitted count is below total, so this marker is never shorter than
	// the real one.
	start, end, omitted := splitStartAndEnd(content, total, limit-utf8.RuneCountInString(marker(total)))
	return start + marker(omitted) + end
}

// splitStartAndEnd returns the start and the end of content, total runes long,
// that keep runes hold, and how many runes they leave out.
func splitStartAndEnd(content string, total, keep int) (start, end string, omitted int) {
	keep = max(keep, 0)
	head := int(float64(keep) * toolOutputHeadShare)
	start, end = toolshared.HeadAndTail(content, head, keep-head)
	return start, end, total - keep
}

// savedToolOutputPath returns the path a trimmed result's notice names, or "".
// Any tool can print the same words, so callers check the path against what
// the turn saved (activeTurn.savedOutput).
func savedToolOutputPath(content string) string {
	if !strings.HasPrefix(content, toolshared.TruncatedResultPrefix) {
		return ""
	}
	notice, _, _ := strings.Cut(content, "]\n\n")
	_, rest, found := strings.Cut(notice, toolshared.SavedOutputPrefix)
	if !found {
		return ""
	}
	path, _, found := strings.Cut(rest, toolshared.SavedOutputSuffix)
	if !found {
		return ""
	}
	return path
}

// elidedToolResult is a tool result of the active turn a context retry
// replaced with a note. The id guards against the turn's messages moving:
// text-lifted tool calls reuse ids like "xml_call_0" in every response, so the
// id alone cannot tell results apart.
type elidedToolResult struct {
	toolCallID string
	chars      int
	savedPath  string
	excerpt    string // start and end of the result, kept for the newest batch
}

// turnElisions maps offsets from the start of the active turn to the results
// replaced there. The turn only grows by appending, so offsets stay put while
// its start does; see turnExecution.elisionsAt.
type turnElisions map[int]elidedToolResult

// elisionsAt returns the turn's elisions if they were taken on a tail of the
// turn that starts where this one does, tailStart counting in the turn's
// persisted messages. When the history leaves out the head of the turn (the
// seahorse manager keeps only the newest messages of a long turn), the same
// offset names another message, and with reused ids even the id guard would
// pass, so the elisions start over. (seucaranguejo fork)
func (exec *turnExecution) elisionsAt(tailStart int) turnElisions {
	if tailStart != exec.elisionsTailStart {
		return nil
	}
	return exec.elidedToolResults
}

// learnContextWindow lowers the window of the rest of the turn for the model
// now serving it.
func (exec *turnExecution) learnContextWindow(tokens int) {
	exec.contextWindowCap, exec.contextWindowCapModel = tokens, exec.activeModel
}

// learnedContextWindow is the window a refused call taught for the model now
// serving the turn, or 0 when another model taught it.
func (exec *turnExecution) learnedContextWindow() int {
	if exec.contextWindowCapModel != exec.activeModel {
		return 0
	}
	return exec.contextWindowCap
}

func elidedToolResultNote(e elidedToolResult) string {
	next := "Run the tool again with a narrower request if you still need it."
	if e.savedPath != "" {
		next = "Its full output is saved at " + e.savedPath + ": read it from there instead of running the tool again."
	}
	note := fmt.Sprintf("%s to keep this turn within the context window (%d characters). %s]",
		elidedToolResultMarker, e.chars, next)
	if e.excerpt != "" {
		note += "\n\nStart and end of the output:\n\n" + e.excerpt
	}
	return note
}

// toolResultExcerpt is the start and end of content within
// newestBatchExcerptChars, or all of it when shorter.
func toolResultExcerpt(content string, chars int) string {
	const head = newestBatchExcerptChars * 2 / 3
	tail := newestBatchExcerptChars - head
	return toolshared.KeepStartAndEnd(content, chars, head, tail, toolshared.OmittedOutputMarker)
}

// withElidedToolResults returns messages, whose active turn starts at
// turnStart, with the elided results replaced by their notes. messages is the
// turn's own history and is never written; without elisions it is returned as
// is.
func withElidedToolResults(messages []providers.Message, turnStart int, elided turnElisions) []providers.Message {
	if len(elided) == 0 || turnStart < 0 {
		return messages
	}
	var out []providers.Message
	for offset, e := range elided {
		i := turnStart + offset
		if i >= len(messages) || messages[i].Role != "tool" || messages[i].ToolCallID != e.toolCallID {
			continue
		}
		if out == nil {
			out = append([]providers.Message(nil), messages...)
		}
		out[i].Content = elidedToolResultNote(e)
		if sends := strings.TrimLeft(messages[i].JoinedSends, "\n"); sends != "" {
			out[i].Content += "\n\n" + sends
		}
	}
	if out == nil {
		return messages
	}
	return out
}

// callBudget is the room a call must fit in.
type callBudget struct {
	window    int
	toolDefs  []providers.ToolDefinition
	maxTokens int
}

func (b callBudget) overflow(messages []providers.Message) int {
	return contextBudgetOverflow(b.window, messages, b.toolDefs, b.maxTokens)
}

// activeTurn is what a context retry may reshape: the history before the
// active turn, the turn's own messages, the results already elided and the
// full outputs this turn saved.
type activeTurn struct {
	stable, messages []providers.Message
	elided           turnElisions
	savedOutputs     map[string]bool
	// save stores a result about to be elided and returns its path, or "".
	save func(content string) string
}

// savedOutput is where the full output of a trimmed result went, if this turn
// saved it there: a result that only mimics the notice names nothing.
func (t activeTurn) savedOutput(content string) string {
	if path := savedToolOutputPath(content); t.savedOutputs[path] {
		return path
	}
	return ""
}

// saveElided is where the note may send the model for a result it stands in
// for. One that opens with the notice is already a trimmed text.
func (t activeTurn) saveElided(content string, chars int) string {
	if path := t.savedOutput(content); path != "" {
		return path
	}
	if t.save == nil || chars < minSavedElisionChars || strings.HasPrefix(content, toolshared.TruncatedResultPrefix) {
		return ""
	}
	return t.save(content)
}

// fitTurnByElision is the context retry's last resort when even the active
// turn alone is past the window. It elides tool results of the turn, keeping
// headroom for the turn's next calls, then puts back as much of the earlier
// history as still fits under that headroom. build makes the call from a slice
// of the earlier history and a set of elisions.
func fitTurnByElision(
	turn activeTurn,
	budget callBudget,
	build func([]providers.Message, turnElisions) []providers.Message,
) (history, call []providers.Message, next turnElisions, ok bool) {
	headroom := budget.window / elisionHeadroomDivisor
	next, call, ok = elideTurnToolResultsToFit(turn, headroom, func(e turnElisions) ([]providers.Message, int) {
		msgs := build(nil, e)
		return msgs, budget.overflow(msgs)
	})
	if !ok {
		return nil, call, turn.elided, false
	}
	kept, keptCall, fits := trimHistory(
		turn.stable,
		func(h []providers.Message) []providers.Message { return build(h, next) },
		callBudget{window: budget.window - headroom, toolDefs: budget.toolDefs, maxTokens: budget.maxTokens},
		0,
	)
	if fits && len(kept) > 0 {
		return kept, keptCall, next, true
	}
	return nil, call, next, true
}

// elideTurnToolResultsToFit adds tool results of the active turn to its
// elisions until measure says the call fits. Earlier results go first, oldest
// first, until headroom tokens are spare; the newest batch, which the model
// has not read yet, goes only when the call fits no other way. It returns the
// grown set, the call built with it and whether that call fits; the turn's own
// set is not modified.
func elideTurnToolResultsToFit(
	turn activeTurn,
	headroom int,
	measure func(turnElisions) ([]providers.Message, int),
) (turnElisions, []providers.Message, bool) {
	next := maps.Clone(turn.elided)
	if next == nil {
		next = make(turnElisions)
	}
	newest := newestToolBatchStart(turn.messages)
	messages, over := measure(next)
	earlier := elisionPhase{from: 0, to: newest}
	for over+headroom > 0 && pickElisions(turn, earlier, next, over+headroom) {
		messages, over = measure(next)
	}
	newestBatch := elisionPhase{from: newest, to: len(turn.messages), excerpt: true}
	for over > 0 && pickElisions(turn, newestBatch, next, over) {
		messages, over = measure(next)
	}
	if over > 0 {
		return turn.elided, messages, false
	}
	return next, messages, true
}

// elisionPhase is a range of the turn whose results may be elided and
// whether each note keeps an excerpt of its result.
type elisionPhase struct {
	from, to int
	excerpt  bool
}

// pickElisions adds results of the phase's range to next, oldest first, until
// their estimated savings reach goal tokens. It reports whether it added any.
func pickElisions(turn activeTurn, phase elisionPhase, next turnElisions, goal int) bool {
	saved, picked := 0, false
	for offset := phase.from; offset < phase.to && saved < goal; offset++ {
		msg := turn.messages[offset]
		if !elidableToolResult(msg, offset, next) {
			continue
		}
		e := elidedToolResult{
			toolCallID: msg.ToolCallID,
			chars:      utf8.RuneCountInString(msg.Content),
		}
		e.savedPath = turn.saveElided(msg.Content, e.chars)
		if phase.excerpt {
			e.excerpt = toolResultExcerpt(msg.Content, e.chars)
		}
		note := msg
		note.Content = elidedToolResultNote(e)
		gain := EstimateMessageTokens(msg) - EstimateMessageTokens(note)
		if gain <= 0 {
			continue
		}
		next[offset] = e
		saved += gain
		picked = true
	}
	return picked
}

func elidableToolResult(msg providers.Message, offset int, elided turnElisions) bool {
	if msg.Role != "tool" {
		return false
	}
	if _, done := elided[offset]; done {
		return false
	}
	return utf8.RuneCountInString(msg.Content) >= minElidableToolResultChars
}

// newestToolBatchStart is where the results of the turn's last tool calls
// begin: right after its last assistant message.
func newestToolBatchStart(turn []providers.Message) int {
	for i := len(turn) - 1; i >= 0; i-- {
		if turn[i].Role == "assistant" {
			return i + 1
		}
	}
	return 0
}
