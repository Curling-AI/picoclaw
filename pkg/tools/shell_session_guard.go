package tools

import (
	"path/filepath"
	"slices"
	"strings"
)

// sessionInternalSuffixes are the files pkg/memory keeps per session key
// (<key>+suffix); sessionInternalPrefixes, the store's own files. Copied, not
// imported, as pkg/tools/fs does. .locks keeps sessionLocksDenyPatterns and its message.
// (seucaranguejo fork — MST-1275)
var (
	sessionInternalSuffixes = []string{
		".meta.json", ".jsonl", ".jsonl.public", ".jsonl.public.index", ".jsonl.public.index.prepare",
		".jsonl.public.index.building", ".jsonl.content-domain", ".jsonl.order-witness", ".jsonl.commit.json",
		".jsonl.commit.decision", ".jsonl.recovery-required", ".jsonl.read-recovery", ".jsonl.content-preimage.0",
	}
	sessionInternalPrefixes = []string{".pc-history-", ".tmp-", ".content-checkpoint-new."}
	sessionFileCommands     = map[string]bool{"rm": true, "mv": true, "truncate": true}
)

const sessionFilesBlockedMessage = "Command blocked by safety guard (sessions/ holds each conversation's " +
	"files and is managed by the runtime: rm, mv or truncate there corrupt the conversation and can lock it. " +
	"To delete a conversation, the person deletes it in the app.)"

// touchesSessionFiles reports whether command runs rm, mv or truncate on
// sessions/ itself or on a name in it that, literally or as a glob, can match a
// file of the session store. An operand resolves from cwd and the leading cds.
//
// shortcut: catches the accident, not a determined agent. A redirection, cp over a file, sed -i, a script,
// base64, a sub-shell, xargs, a cd after the first command, a `;`-chained cd, a glob in the directory part and
// an operand with $VAR or ~ still reach sessions/; a glob is probed with a synthetic key, so one that pins the
// middle of a real key passes. Upgrade by moving deletes behind the store's API if agents keep reaching sessions/.
func (t *ExecTool) touchesSessionFiles(command, cwd string) bool {
	if t.workingDir == "" {
		return false
	}
	workspace, err := filepath.Abs(t.workingDir)
	if err != nil {
		return false
	}
	base, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	sessions := filepath.Join(workspace, "sessions")
	// The filesystem root lets every literal cd through: sessions/ is judged by path, not by escape.
	starts, rest := skipLeadingCDs(command, base, string(filepath.Separator))
	operands := sessionFileOperands(rest)
	return slices.ContainsFunc(starts, func(start string) bool {
		return slices.ContainsFunc(operands, func(operand string) bool {
			return isSessionFile(logicalPath(start, operand), sessions)
		})
	})
}

// sessionFileOperands lists every word after rm, mv or truncate that is not an
// option, in every command and pipeline stage of text. mv's destination counts.
func sessionFileOperands(text string) []string {
	var operands []string
	for _, unit := range commandUnits(text) {
		for _, words := range pipelineStages(unit) {
			for len(words) > 0 && (commandWrappers[words[0]] || strings.Contains(words[0], "=")) {
				words = words[1:]
			}
			if len(words) == 0 || !sessionFileCommands[filepath.Base(words[0])] {
				continue
			}
			optionsDone := false
			for _, word := range words[1:] {
				switch {
				case !optionsDone && word == "--":
					optionsDone = true
				case optionsDone || !strings.HasPrefix(word, "-"):
					operands = append(operands, word)
				}
			}
		}
	}
	return operands
}

// isSessionFile: sessions/ itself, or a name directly in it that can be a store file.
func isSessionFile(path, sessions string) bool {
	if path == sessions || realPath(path) == realPath(sessions) {
		return true
	}
	if dir := filepath.Dir(path); dir != sessions && realPath(dir) != realPath(sessions) {
		return false
	}
	name := filepath.Base(path)
	if name == ".locks" {
		return false
	}
	wildcard := strings.IndexAny(name, "*?[")
	if wildcard < 0 {
		return isInternalSessionName(name)
	}
	// A synthetic key after the literal part stands for any key the glob reaches.
	literal := name[:wildcard]
	for _, suffix := range sessionInternalSuffixes {
		if matched, _ := filepath.Match(name, literal+"k"+suffix); matched {
			return true
		}
	}
	for _, prefix := range sessionInternalPrefixes {
		if matched, _ := filepath.Match(name, prefix+"x"); matched {
			return true
		}
	}
	return false
}

func isInternalSessionName(name string) bool {
	if strings.Contains(name, ".jsonl.content-preimage.") {
		return true
	}
	hasSuffix := func(suffix string) bool { return strings.HasSuffix(name, suffix) }
	hasPrefix := func(prefix string) bool { return strings.HasPrefix(name, prefix) }
	return slices.ContainsFunc(sessionInternalSuffixes, hasSuffix) ||
		slices.ContainsFunc(sessionInternalPrefixes, hasPrefix)
}
