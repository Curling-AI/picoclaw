package tools

import (
	"path/filepath"
	"slices"
	"strings"
)

// sessionFileCommands are the commands that remove or rewrite a file in place.
// (seucaranguejo fork — MST-1275)
var sessionFileCommands = map[string]bool{"rm": true, "mv": true, "truncate": true, "unlink": true}

const sessionFilesBlockedMessage = "Command blocked by safety guard (sessions/ holds each conversation's " +
	"files and is managed by the runtime: rm, mv or truncate there corrupt the conversation and can lock it. " +
	"To delete a conversation, the person deletes it in the app.)"

// touchesSessionFiles reports whether command runs rm, mv, truncate or unlink
// on sessions/ itself or on a name directly in it: no file there is the agent's
// to delete. .locks keeps sessionLocksDenyPatterns and its message. An operand
// resolves from where the shell runs it: the last leading cd for the `&&` chain
// after them, any of them for what also runs when one failed.
//
// shortcut: catches the accident, not a determined agent. A redirection, cp over a file, sed -i, a script,
// base64, a sub-shell, xargs, a `;`-chained cd, a glob in the directory part and an operand with $VAR or ~
// still reach sessions/. Upgrade by moving deletes behind the store's API if agents keep reaching sessions/
// (MST-1286).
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
	guaranteed, fallback := splitAfterAndChain(rest)
	// A later cd is not followed, so any start stays possible.
	if laterDirChangePattern.MatchString(rest) {
		guaranteed, fallback = "", rest
	}
	reaches := func(text string, from []string) bool {
		operands := sessionFileOperands(text)
		return slices.ContainsFunc(from, func(start string) bool {
			return slices.ContainsFunc(operands, func(operand string) bool {
				return isSessionFile(logicalPath(start, operand), sessions)
			})
		})
	}
	return reaches(guaranteed, starts[len(starts)-1:]) || reaches(fallback, starts)
}

// sessionFileOperands lists every word after rm, mv, truncate or unlink that is
// not an option, in every command and pipeline stage of text. mv's destination counts.
func sessionFileOperands(text string) []string {
	var operands []string
	for _, unit := range commandUnits(text) {
		// commandUnits cuts && and ||; a lone & ends a background command too.
		for _, part := range strings.Split(unit, "&") {
			for _, words := range pipelineStages(part) {
				operands = append(operands, commandOperands(words)...)
			}
		}
	}
	return operands
}

func commandOperands(words []string) []string {
	for len(words) > 0 && (commandWrappers[words[0]] || strings.Contains(words[0], "=")) {
		words = words[1:]
	}
	if len(words) == 0 || !sessionFileCommands[filepath.Base(words[0])] {
		return nil
	}
	var operands []string
	optionsDone := false
	for _, word := range words[1:] {
		switch {
		case !optionsDone && word == "--":
			optionsDone = true
		case optionsDone || !strings.HasPrefix(word, "-"):
			operands = append(operands, word)
		}
	}
	return operands
}

// isSessionFile: sessions/ itself, or any name directly in it but .locks.
func isSessionFile(path, sessions string) bool {
	if path == sessions || realPath(path) == realPath(sessions) {
		return true
	}
	dir := filepath.Dir(path)
	return (dir == sessions || realPath(dir) == realPath(sessions)) && filepath.Base(path) != ".locks"
}
