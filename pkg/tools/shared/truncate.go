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
	where := "The full output could not be saved."
	if savedPath != "" {
		where = SavedOutputPrefix + savedPath + SavedOutputSuffix + " or search it with grep."
	}
	return fmt.Sprintf("%s%d characters, too long for the conversation; only its start and end are shown. %s "+
		"Narrow the request (filters, selectors, limits) instead of repeating it.]\n\n",
		TruncatedResultPrefix, total, where)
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
