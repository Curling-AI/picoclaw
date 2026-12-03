package redact

import (
	"slices"
	"sort"
	"strings"
)

// The exec tool's command is logged whole, and an agent-browser command in it
// can carry what the assistant types into a page, a login included. The rule
// is the browser tool's: the global flags and the subcommand stay, the
// arguments stay only after a subcommand in safeBrowserCommands, and after any
// other one they are masked to the end of the command. A batch stays only when
// every command in it is in that list. The values of `--headers` and
// `--cdp-headers` go wherever they stand, through headersFlagRe in text.go.
// What a masked command reads from stdin
// is masked too: the here-documents opened on its line and the arguments of the
// commands piped into it. Where a command ends depends on its quotes and
// escapes, so it is read with a small shell lexer rather than a regex.

const agentBrowserName = "agent-browser"

// agentBrowserValueFlags are the global flags that take the next word as their
// value (GLOBAL_FLAGS_WITH_VALUE in agent-browser's cli/src/flags.rs). Any other
// flag is a switch, which may be followed by `true` or `false`.
var agentBrowserValueFlags = map[string]bool{
	"--session": true, "--restore-save": true, "--restore-check-url": true, "--restore-check-text": true,
	"--restore-check-fn": true, "--namespace": true, "--headers": true, "--executable-path": true,
	"--cdp": true, "--cdp-headers": true, "--extension": true, "--init-script": true, "--enable": true,
	"--profile": true, "--state": true, "--proxy": true, "--proxy-bypass": true, "--args": true,
	"--user-agent": true, "-p": true, "--provider": true, "--device": true, "--session-name": true,
	"--color-scheme": true, "--download-path": true, "--max-output": true, "--allowed-domains": true,
	"--capture": true, "--action-policy": true, "--confirm-actions": true, "--config": true,
	"--engine": true, "--input-mode": true, "--screenshot-dir": true, "--screenshot-quality": true,
	"--screenshot-format": true, "--screenshot-renderer": true, "--idle-timeout": true, "--ca-cert": true,
	"--model": true,
}

// Words kept after a masked subcommand: they name what it did, and the text it
// typed comes after them.
var (
	keyboardActions = map[string]bool{"type": true, "inserttext": true, "insertText": true}
	authActions     = map[string]bool{"save": true, "login": true, "list": true, "delete": true, "remove": true}
	batchFlags      = map[string]bool{"--bail": true, "--omit-command": true}
)

// How far around the name agentBrowserProgram looks, so a long word full of
// names costs no more than a short one.
const (
	maxProgramSuffix = 64
	maxURLLookBehind = 256
)

// span is a byte range of the text, replaced by Mask.
type span struct{ start, end int }

// maskAgentBrowser masks what the agent-browser commands in s type or read.
func maskAgentBrowser(s string) string {
	m := &abMasker{s: s, cuts: nil, maskedTo: 0, docs: nil, docIdx: 0, docsReadTo: 0, line: nil, seen: 0, start: 0}
	for i := 0; ; {
		k := strings.Index(s[i:], agentBrowserName)
		if k < 0 {
			break
		}
		at := i + k
		i = at + len(agentBrowserName)
		if prog, ok := agentBrowserProgram(s, at); ok && !m.covered(at) {
			m.command(at, prog)
		}
	}
	return applyCuts(s, m.cuts)
}

// agentBrowserProgram says whether the name at at runs the program
// (`agent-browser`, `agent-browser-real`, `light-agent-browser`,
// `npx agent-browser@latest`, `"$HOME/bin/agent-browser"`) rather than naming a
// folder (`~/.agent-browser/`) or a repository URL, and returns where the
// program word ends.
func agentBrowserProgram(s string, at int) (int, bool) {
	if at > 0 && (isWordByte(s[at-1]) || s[at-1] == '.') {
		return 0, false
	}
	end := at + len(agentBrowserName)
	if end < len(s) && isWordByte(s[end]) {
		return 0, false
	}
	for end < len(s) && end-at-len(agentBrowserName) <= maxProgramSuffix &&
		(isWordByte(s[end]) || strings.IndexByte(".@-", s[end]) >= 0) {
		end++
	}
	if end < len(s) && (s[end] == '"' || s[end] == '\'') {
		end++ // the closing quote of a quoted path
	}
	if end < len(s) && !isBlank(s[end]) && shOperator(s[end:]) == "" && !strings.HasPrefix(s[end:], "\\\n") {
		return 0, false
	}
	from := max(0, at-maxURLLookBehind)
	wordStart := from + strings.LastIndexAny(s[from:at], " \t\r\n") + 1
	return end, !strings.Contains(s[wordStart:at], "://")
}

// abMasker masks the agent-browser commands of one text. The names are found
// in order, so every part of the text is lexed a bounded number of times.
type abMasker struct {
	s    string
	cuts []span
	// maskedTo is where the last masked arguments end: a name before it is
	// inside them, or among the words kept before them.
	maskedTo int
	// docs are the here-document bodies masked, in order; docIdx is the first
	// one that does not end before the name being read.
	docs   []span
	docIdx int
	// docsReadTo is where the line of the last masked command ends: its
	// here-documents were read, for every command on it.
	docsReadTo int
	line       *shLine // the line of the last masked command
	// seen is the last name whose line was looked up, and start where that
	// line starts.
	seen, start int
}

func (m *abMasker) covered(at int) bool {
	if at < m.maskedTo {
		return true
	}
	for m.docIdx < len(m.docs) && m.docs[m.docIdx].end <= at {
		m.docIdx++
	}
	return m.docIdx < len(m.docs) && m.docs[m.docIdx].start <= at
}

// command reads the agent-browser command whose program word is s[at:prog]
// and masks what it carries.
func (m *abMasker) command(at, prog int) {
	s := m.s
	lx := newShLexer(s, prog, len(s), false)
	head := abHead{owed: 0, afterSwitch: false, afterEnd: false}
	var words []shToken
	var values []string
	sub := -1
	var lineEnded bool
	for {
		t, ok := lx.next()
		if !ok || t.op != "" {
			lineEnded = ok && t.op == "\n"
			break
		}
		words = append(words, t)
		values = append(values, shUnquote(s[t.start:t.end]))
		if sub < 0 && head.isSubcommand(values[len(values)-1]) {
			sub = len(values) - 1
			if name := strings.ToLower(values[sub]); name != "batch" && safeBrowserCommands[name] {
				return // its arguments carry no typed text
			}
		}
	}
	from, masked := agentBrowserMaskFrom(values, sub)
	if !masked {
		return
	}
	if from < len(words) {
		start := words[from].start
		end := max(words[len(words)-1].end, jsonCommandEnd(s, start))
		m.cuts = append(m.cuts, span{start, end})
		m.maskedTo = max(m.maskedTo, end)
	}
	m.maskStdin(at, prog, lx, lineEnded)
}

// maskStdin masks what the masked command at at reads from stdin: the
// arguments of the commands piped into it, and the bodies of the
// here-documents on its line. lx has read the command up to its end.
func (m *abMasker) maskStdin(at, prog int, lx *shLexer, lineEnded bool) {
	ln := m.lineOf(at)
	readable := !ln.quotedAround(at, prog)
	if readable {
		m.cuts = append(m.cuts, ln.feeders(at)...)
	}
	if at < m.docsReadTo {
		return // an earlier masked command on this line read its here-documents
	}
	var docs []heredoc
	if readable {
		for _, d := range ln.heredocs {
			if d.at < at {
				docs = append(docs, d)
			}
		}
	}
	for !lineEnded {
		t, ok := lx.next()
		if !ok {
			break
		}
		lineEnded = t.op == "\n"
	}
	m.docsReadTo = lx.i
	if docs = append(docs, lx.heredocs...); lineEnded && len(docs) > 0 {
		bodies := heredocBodies(m.s, lx.i, docs)
		m.cuts = append(m.cuts, bodies...)
		m.docs = append(m.docs, bodies...)
	}
}

// lineOf returns the command line holding at, lexed once for every masked
// command on it. A line the shell reads on past its end (continuedTo) is one
// line with the next.
func (m *abMasker) lineOf(at int) *shLine {
	for i := at; i > m.seen; {
		nl := strings.LastIndexByte(m.s[m.seen:i], '\n')
		if nl < 0 {
			break
		}
		nl += m.seen
		end, goesOn := continuedTo(m.s[:nl])
		if !goesOn {
			m.start = nl + 1
			break
		}
		i = end
	}
	m.seen = at
	if m.line == nil || m.line.start != m.start {
		m.line = readLine(m.s, m.start)
	}
	return m.line
}

// continuedTo says whether the shell reads the command line that ends text on
// past the newline after it, and where that line's own text ends: after a
// trailing backslash, or after a trailing `|`, `|&`, `&&` or `||`, which wait
// for the command that follows, blank lines in between.
func continuedTo(text string) (int, bool) {
	if escapesLast(text) {
		return len(text) - 1, true
	}
	for {
		text = strings.TrimRight(text, " \t\r\n")
		start := strings.LastIndexByte(text, '\n') + 1
		line := strings.TrimRight(withoutComment(text[start:]), " \t\r")
		if line == "" && start > 0 {
			text = text[:start] // a comment-only line: the shell reads on past it
			continue
		}
		for _, op := range []string{"|&", "&&", "|"} {
			if rest, found := strings.CutSuffix(line, op); found {
				return start + len(line), !escapesLast(rest) // an escaped operator is a word
			}
		}
		return start + len(line), false
	}
}

// escapesLast says whether text ends in a backslash that escapes what comes
// next: an odd run of them, since `\\` is a literal backslash.
func escapesLast(text string) bool {
	n := len(text) - len(strings.TrimRight(text, "\\"))
	return n%2 == 1
}

// withoutComment cuts a shell comment off line: a # that starts a word outside
// quotes, as in `printf x | # pipe`.
func withoutComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case c == '\\':
			i++
		case quote == '"':
			if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '#' && (i == 0 || strings.IndexByte(" \t;|&()", line[i-1]) >= 0):
			return line[:i]
		}
	}
	return line
}

// abHead finds the subcommand among the words after the program, past the
// global flags and their values.
type abHead struct {
	owed        int  // words a flag still takes as its value
	afterSwitch bool // the last word was a switch, which may take `true` or `false`
	afterEnd    bool // the last word was `--`
}

// isSubcommand says whether v, the next word, is the subcommand.
func (h *abHead) isSubcommand(v string) bool {
	switch {
	case h.afterEnd:
		return true
	case h.owed > 0:
		h.owed--
		return false
	case h.afterSwitch && (v == "true" || v == "false"):
		h.afterSwitch = false
		return false
	}
	h.afterSwitch = false
	switch {
	case v == "--":
		h.afterEnd = true
	case len(v) > 1 && v[0] == '-':
		if agentBrowserValueFlags[v] {
			h.owed = 1
		} else {
			h.afterSwitch = true
		}
	default:
		return true
	}
	return false
}

// agentBrowserMaskFrom returns the index of the first word to mask among the
// words after the program, given the index of the subcommand (-1 when there is
// none), and whether the command is masked at all: a masked command with no
// argument left to mask still has its stdin masked.
func agentBrowserMaskFrom(values []string, sub int) (int, bool) {
	if sub < 0 {
		// No subcommand: a flag took the rest of the command as its value.
		for k, v := range values {
			if !strings.HasPrefix(v, "-") {
				return k, true
			}
		}
		return 0, false
	}
	name, args := strings.ToLower(values[sub]), values[sub+1:]
	switch {
	case name == "batch":
		return sub + 1, !safeBatch(args)
	case safeBrowserCommands[name]:
		return 0, false
	default:
		return sub + 1 + keptWords(name, args), true
	}
}

// keptWords counts the arguments kept after a masked subcommand: the ref of a
// fill or type followed by its text, the action of keyboard and auth, and a
// find's locator through its fill or type.
func keptWords(name string, args []string) int {
	switch name {
	case "fill", "type":
		if len(args) > 1 && isRef(args[0]) {
			return 1
		}
	case "keyboard":
		if len(args) > 0 && keyboardActions[args[0]] {
			return 1
		}
	case "auth":
		if len(args) > 0 && authActions[args[0]] {
			return 1
		}
	case "find":
		for k, a := range args {
			if a == "fill" || a == "type" {
				return k + 1
			}
		}
	}
	return 0
}

// isRef says whether a word is a snapshot ref such as @e26, which names an
// element and not what is typed into it.
func isRef(w string) bool {
	if len(w) < 2 || w[0] != '@' {
		return false
	}
	for i := 1; i < len(w); i++ {
		if !isWordByte(w[i]) {
			return false
		}
	}
	return true
}

// safeBatch says whether every command of a batch is in safeBrowserCommands.
// A batch with no command reads them from stdin, which is masked with it.
func safeBatch(args []string) bool {
	commands := 0
	for _, a := range args {
		if batchFlags[a] {
			continue
		}
		fields := strings.Fields(a)
		if len(fields) == 0 || !safeBrowserCommands[strings.ToLower(fields[0])] {
			return false
		}
		commands++
	}
	return commands > 0
}

// jsonCommandEnd is where the command from start ends when a backslash does not
// escape a quote. Inside a JSON string `\"` quotes text, and the mask must reach
// past a separator such quotes hold.
func jsonCommandEnd(s string, start int) int {
	lx := newShLexer(s, start, len(s), true)
	end := start
	for {
		t, ok := lx.next()
		if !ok || t.op != "" {
			return end
		}
		end = t.end
	}
}

// heredocBodies returns the bodies of docs, which follow one another from
// start. A body without its closing line runs to the end of s.
func heredocBodies(s string, start int, docs []heredoc) []span {
	var cuts []span
	pos := start
	for _, d := range docs {
		body := pos
		for {
			if pos >= len(s) {
				if pos > body {
					cuts = append(cuts, span{body, len(s)})
				}
				return cuts
			}
			lineEnd, next := len(s), len(s)
			if nl := strings.IndexByte(s[pos:], '\n'); nl >= 0 {
				lineEnd, next = pos+nl, pos+nl+1
			}
			line := strings.TrimSuffix(s[pos:lineEnd], "\r")
			if d.stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == d.delim {
				if pos > body {
					cuts = append(cuts, span{body, pos - 1})
				}
				pos = next
				break
			}
			pos = next
		}
	}
	return cuts
}

// applyCuts replaces each range of s with Mask, merging ranges that meet.
func applyCuts(s string, cuts []span) string {
	if len(cuts) == 0 {
		return s
	}
	slices.SortFunc(cuts, func(a, b span) int { return a.start - b.start })
	merged := []span{cuts[0]}
	for _, c := range cuts[1:] {
		if last := &merged[len(merged)-1]; c.start <= last.end {
			last.end = max(last.end, c.end)
		} else {
			merged = append(merged, c)
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for _, c := range merged {
		b.WriteString(s[pos:c.start])
		b.WriteString(Mask)
		pos = c.end
	}
	b.WriteString(s[pos:])
	return b.String()
}

// shLine is a command line lexed from its start, for what comes before a
// command on it.
type shLine struct {
	start    int
	tokens   []shToken
	quoted   []span // quoted text and $(...), in order
	heredocs []heredoc
	// floor is the token below which the commands piped into a masked one
	// were read already.
	floor int
}

func readLine(s string, start int) *shLine {
	lx := newShLexer(s, start, len(s), false)
	lx.trackQuotes = true
	ln := &shLine{start: start, tokens: nil, quoted: nil, heredocs: nil, floor: 0}
	for {
		t, ok := lx.next()
		if !ok || t.op == "\n" && !ln.waitsForCommand() {
			break
		}
		if t.op != "\n" {
			ln.tokens = append(ln.tokens, t)
		}
	}
	ln.quoted, ln.heredocs = lx.quoted, lx.heredocs
	return ln
}

// waitsForCommand says whether the line read so far ends in an operator that
// the shell reads past a newline for the command after it.
func (ln *shLine) waitsForCommand() bool {
	if len(ln.tokens) == 0 {
		return false
	}
	switch ln.tokens[len(ln.tokens)-1].op {
	case "|", "|&", "&&", "||":
		return true
	}
	return false
}

// quotedAround says whether the program word s[at:prog] sits inside quoted
// text, where what comes before it on the line is not its command line. A
// quoted program path (`"$HOME/bin/agent-browser"`) does not.
func (ln *shLine) quotedAround(at, prog int) bool {
	k := sort.Search(len(ln.quoted), func(k int) bool { return ln.quoted[k].end > at })
	return k < len(ln.quoted) && ln.quoted[k].start < at && ln.quoted[k].end > prog
}

// feeders returns the arguments of the commands piped into the command holding
// at: what they print is what it reads. Their names stay.
func (ln *shLine) feeders(at int) []span {
	p := sort.Search(len(ln.tokens), func(k int) bool { return ln.tokens[k].end > at })
	if p == len(ln.tokens) {
		return nil // the line ended before at: it was not read as one
	}
	floor := ln.floor
	ln.floor = max(ln.floor, p)
	k := p - 1
	for k >= floor && ln.tokens[k].op == "" {
		k-- // a wrapper such as npx or timeout
	}
	var cuts []span
	for k >= floor && (ln.tokens[k].op == "|" || ln.tokens[k].op == "|&") {
		last := k - 1
		k--
		for k >= floor && ln.tokens[k].op == "" {
			k--
		}
		if first := k + 1; last > first {
			cuts = append(cuts, span{ln.tokens[first+1].start, ln.tokens[last].end})
		}
	}
	return cuts
}

// shToken is a word of a shell command, or the operator that ends a command:
// `|`, `|&`, `||`, `&`, `&&`, `;` or a newline. op is empty for a word.
type shToken struct {
	start, end int
	op         string
}

// heredoc is a here-document opened at at: its body follows the line, up to a
// line holding only delim (after its leading tabs, for `<<-`).
type heredoc struct {
	at        int
	delim     string
	stripTabs bool
}

// shLexer reads the words and operators of shell text in s[i:end]. Quotes,
// backslash escapes, $'...', backquotes and $(...) keep what they hold in one
// word, separators included.
type shLexer struct {
	s        string
	i, end   int
	heredocs []heredoc // opened by the words read so far
	// jsonQuotes reads a backslash before a quote, outside quotes, as a plain
	// character, so the quote opens quoted text: a command logged inside a
	// JSON string quotes with `\"`.
	jsonQuotes bool
	// After a bare `<<` (or `<<-`, then stripTabs) at docAt, the next word is
	// the delimiter.
	delimNext bool
	docAt     int
	stripTabs bool
	// With trackQuotes, quoted keeps the ranges of quoted text and $(...).
	trackQuotes bool
	quoted      []span
}

func newShLexer(s string, i, end int, jsonQuotes bool) *shLexer {
	return &shLexer{
		s: s, i: i, end: end, heredocs: nil, jsonQuotes: jsonQuotes,
		delimNext: false, docAt: 0, stripTabs: false, trackQuotes: false, quoted: nil,
	}
}

// next returns the next word or operator, and false at the end.
func (lx *shLexer) next() (shToken, bool) {
	for lx.i < lx.end {
		if isBlank(lx.s[lx.i]) {
			lx.i++
		} else if strings.HasPrefix(lx.s[lx.i:lx.end], "\\\n") {
			lx.i += 2 // a line continuation
		} else if lx.s[lx.i] == '#' && !lx.jsonQuotes {
			// A # that starts a word opens a comment, up to the newline, which
			// does not end a line that waits for a command (`printf x | # pipe`).
			if nl := strings.IndexByte(lx.s[lx.i:lx.end], '\n'); nl >= 0 {
				lx.i += nl
			} else {
				lx.i = lx.end
			}
		} else {
			break
		}
	}
	if lx.i >= lx.end {
		return shToken{start: lx.i, end: lx.i, op: ""}, false
	}
	start := lx.i
	if op := shOperator(lx.s[start:lx.end]); op != "" {
		lx.i += len(op)
		return shToken{start: start, end: lx.i, op: op}, true
	}
	lx.word()
	return shToken{start: start, end: lx.i, op: ""}, true
}

// word reads one word and notes a here-document it opens.
func (lx *shLexer) word() {
	s, start := lx.s, lx.i
	depth, opened := 0, 0 // the open $( and where the outer one starts
	docAt, delimAt := -1, -1
	strip := false
	for lx.i < lx.end {
		c := s[lx.i]
		if depth == 0 && (isBlank(c) || shOperator(s[lx.i:lx.end]) != "") {
			break
		}
		next := byte(0)
		if lx.i+1 < lx.end {
			next = s[lx.i+1]
		}
		switch {
		case c == '\\' && lx.jsonQuotes && (next == '"' || next == '\''):
			lx.i++
		case c == '\\':
			lx.i = min(lx.i+2, lx.end)
		case c == '\'':
			lx.quotedText(lx.i, lx.i+1, '\'', false, depth)
		case c == '"' || c == '`':
			lx.quotedText(lx.i, lx.i+1, c, true, depth)
		case c == '$' && next == '\'':
			lx.quotedText(lx.i, lx.i+2, '\'', true, depth)
		case (c == '$' || c == '<' || c == '>') && next == '(':
			if depth == 0 {
				opened = lx.i
			}
			depth++
			lx.i += 2
		case c == ')' && depth > 0:
			depth--
			lx.i++
			lx.noteQuoted(opened, depth)
		case (c == '<' || c == '>') && next == '&':
			lx.i += 2 // a redirection such as 2>&1, not a background job
		case depth == 0 && docAt < 0 && strings.HasPrefix(s[lx.i:lx.end], "<<<"):
			lx.i += 3 // a here-string, read with its word
		case depth == 0 && docAt < 0 && next == '<' && c == '<':
			docAt = lx.i
			lx.i += 2
			if strip = lx.i < lx.end && s[lx.i] == '-'; strip {
				lx.i++
			}
			delimAt = lx.i
		default:
			lx.i++
		}
	}
	if depth > 0 {
		lx.noteQuoted(opened, 0)
	}
	switch {
	case lx.delimNext:
		lx.heredocs = append(lx.heredocs, heredoc{lx.docAt, shUnquote(s[start:lx.i]), lx.stripTabs})
		lx.delimNext = false
	case delimAt == lx.i:
		lx.delimNext, lx.docAt, lx.stripTabs = true, docAt, strip
	case delimAt >= 0:
		lx.heredocs = append(lx.heredocs, heredoc{docAt, shUnquote(s[delimAt:lx.i]), strip})
	}
}

// quotedText moves past quoted text whose quote is at open and whose text
// starts at from.
func (lx *shLexer) quotedText(open, from int, q byte, escapes bool, depth int) {
	lx.i = lx.closing(from, q, escapes)
	lx.noteQuoted(open, depth)
}

// noteQuoted keeps s[open:i] as quoted text when it is not inside $(...).
func (lx *shLexer) noteQuoted(open, depth int) {
	if lx.trackQuotes && depth == 0 {
		lx.quoted = append(lx.quoted, span{open, lx.i})
	}
}

// closing returns the index after the quote q that closes the quoted text
// starting at i, or the end when it never closes.
func (lx *shLexer) closing(i int, q byte, escapes bool) int {
	for ; i < lx.end; i++ {
		switch {
		case lx.s[i] == q:
			return i + 1
		case escapes && lx.s[i] == '\\':
			i++
		}
	}
	return lx.end
}

// shOperator returns the operator s starts with, when it ends a command.
// `&>` is a redirection.
func shOperator(s string) string {
	if s == "" {
		return ""
	}
	switch s[0] {
	case '\n', ';':
		return s[:1]
	case '|', '&':
		if len(s) > 1 && (s[1] == s[0] || s[0] == '|' && s[1] == '&') {
			return s[:2]
		}
		if len(s) > 1 && s[0] == '&' && s[1] == '>' {
			return ""
		}
		return s[:1]
	}
	return ""
}

// shUnquote returns the value of a shell word: quotes removed, escapes read.
func shUnquote(w string) string {
	if !strings.ContainsAny(w, `'"\$`) {
		return w
	}
	var b strings.Builder
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case c == '\\' && i+1 < len(w):
			i++
			b.WriteByte(w[i])
		case c == '\'':
			j := strings.IndexByte(w[i+1:], '\'')
			if j < 0 {
				b.WriteString(w[i+1:])
				return b.String()
			}
			b.WriteString(w[i+1 : i+1+j])
			i += j + 1
		case c == '$' && i+1 < len(w) && w[i+1] == '\'':
			for i += 2; i < len(w) && w[i] != '\''; i++ {
				if w[i] == '\\' && i+1 < len(w) {
					i++
				}
				b.WriteByte(w[i])
			}
		case c == '"':
			for i++; i < len(w) && w[i] != '"'; i++ {
				if w[i] == '\\' && i+1 < len(w) && strings.IndexByte("\"\\$`\n", w[i+1]) >= 0 {
					i++
				}
				b.WriteByte(w[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' || c == '\r' }

func isWordByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
