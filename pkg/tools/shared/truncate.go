package toolshared

import (
	"fmt"
	"unicode/utf8"
)

// The notice that opens a trimmed result. An elision note repeats where the
// full output went, so the model reads the file instead of running the tool
// again.
const (
	TruncatedResultPrefix = "[Tool output truncated: "
	SavedOutputPrefix     = "The full output is saved at "
	SavedOutputSuffix     = ": read it in parts with read_file"
)

// TruncatedResultNotice opens a result of total runes trimmed to its start and
// end. savedPath is where the full output went, or "".
func TruncatedResultNotice(total int, savedPath string) string {
	return fmt.Sprintf("%s%d characters, too long for the conversation; only its start and end are shown. %s "+
		"Narrow the request (filters, selectors, limits) instead of repeating it.]\n\n",
		TruncatedResultPrefix, total, savedOutputSentence(savedPath))
}

// OmittedPayloadNotice opens a result of total runes shown whole except for the
// embedded data the sanitizer took out of it.
func OmittedPayloadNotice(total int, savedPath string) string {
	return fmt.Sprintf("%s%d characters; only its embedded data was left out. %s]\n\n",
		TruncatedResultPrefix, total, savedOutputSentence(savedPath))
}

func savedOutputSentence(savedPath string) string {
	if savedPath == "" {
		return "The full output could not be saved."
	}
	return SavedOutputPrefix + savedPath + SavedOutputSuffix + " or search it with grep."
}

// KeepStartAndEnd returns the first head and the last tail runes of content,
// total runes long, joined by marker(omitted runes), or all of it when it fits.
func KeepStartAndEnd(content string, total, head, tail int, marker func(omitted int) string) string {
	if total <= head+tail {
		return content
	}
	start, end := HeadAndTail(content, head, tail)
	return start + marker(total-head-tail) + end
}

// TrimToLimit returns content's start and end, about limit runes in all, for a
// reader with no notice of where the rest went. No limit (0) keeps all of it.
func TrimToLimit(content string, limit int) string {
	if limit <= 0 {
		return content
	}
	return KeepStartAndEnd(content, utf8.RuneCountInString(content), limit-limit/4, limit/4, OmittedOutputMarker)
}

// HeadAndTail returns the first head and the last tail runes of content,
// which must hold more than head+tail runes.
func HeadAndTail(content string, head, tail int) (string, string) {
	headEnd := 0
	for range head {
		_, size := utf8.DecodeRuneInString(content[headEnd:])
		headEnd += size
	}
	tailStart := len(content)
	for range tail {
		_, size := utf8.DecodeLastRuneInString(content[:tailStart])
		tailStart -= size
	}
	return content[:headEnd], content[tailStart:]
}

// OmittedOutputMarker stands between the start and the end of a trimmed result.
func OmittedOutputMarker(omitted int) string {
	return fmt.Sprintf("\n\n[… %d characters omitted …]\n\n", omitted)
}
