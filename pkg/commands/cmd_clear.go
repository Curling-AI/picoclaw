package commands

import (
	"context"
	"errors"
)

// ErrHistoryClearedCopiesKept is a ClearHistory that emptied the history but
// left saved copies of its messages behind.
var ErrHistoryClearedCopiesKept = errors.New("chat history cleared, saved copies kept")

func clearCommand() Definition {
	return Definition{
		Name:        "clear",
		Description: "Clear the chat history",
		Usage:       "/clear",
		Handler: func(_ context.Context, req Request, rt *Runtime) error {
			if rt == nil || rt.ClearHistory == nil {
				return req.Reply(unavailableMsg)
			}
			err := rt.ClearHistory()
			if errors.Is(err, ErrHistoryClearedCopiesKept) {
				// Not a failure to retry: clearing again would take what was said since.
				return req.Reply("Chat history cleared! Some saved copies of long messages could not be deleted.")
			}
			if err != nil {
				return req.Reply("Failed to clear chat history: " + err.Error())
			}
			return req.Reply("Chat history cleared!")
		},
	}
}
