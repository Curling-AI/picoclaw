package agent

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/memory"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/session"
)

type contextHistoryAppender interface {
	AppendHistoryContext(ctx context.Context, key string, message providers.Message) error
}
type contextHistoryReplacer interface {
	SetHistoryContext(ctx context.Context, key string, messages []providers.Message) error
}

// appendUserPrompt returns the message as stored, and false when the history
// refused it for a saved copy it names and could not write again.
func (ts *turnState) appendUserPrompt(loop *AgentLoop, message providers.Message) (providers.Message, bool) {
	run, err := uuid.Parse(ts.historyRunID)
	if loop == nil || err != nil || run == uuid.Nil {
		return message, ts.appendHistoryMessage(message)
	}
	loop.sessionHistoryObserverMu.RLock()
	observed := loop.sessionHistoryReceiptObserver != nil
	loop.sessionHistoryObserverMu.RUnlock()
	writer, supported := ts.agent.Sessions.(session.HistoryReceiptStore)
	if !observed || !supported {
		return message, ts.appendHistoryMessage(message)
	}
	receipt, err := writer.AppendHistoryReceipt(
		ts.historyAppendContext(message),
		ts.sessionKey,
		message,
	)
	switch {
	case errors.Is(err, memory.ErrHistoryInputCommitted):
		warnCommittedHistoryRecovery(ts.sessionKey, err)
		return message, true
	case errors.Is(err, memory.ErrHistoryUnsupported),
		errors.Is(err, memory.ErrHistoryOwnershipUnavailable),
		errors.Is(err, memory.ErrHistoryReceiptUnavailable):
		// These outcomes reject the receipt before writing; uncertain commits
		// must never reach the legacy append and duplicate the prompt.
		return message, ts.appendHistoryMessage(message)
	case err != nil:
		logger.WarnCF(
			"agent",
			"Turn history append failed",
			map[string]any{"operation": "append_user_prompt", "error": err.Error()},
		)
		return message, !errors.Is(err, errSavedCopyLost)
	}
	if !validUserPromptReceipt(receipt, message, ts.historyRunID) {
		logger.WarnCF(
			"agent",
			"User prompt receipt failed validation",
			map[string]any{"operation": "capture_user_prompt"},
		)
		return message, true
	}
	loop.notifySessionHistoryReceipts(ts.sessionKey, []memory.CommittedHistoryMessage{receipt})
	return receipt.Message, true
}

func validUserPromptReceipt(receipt memory.CommittedHistoryMessage, input providers.Message, runID string) bool {
	source, err := uuid.Parse(receipt.Message.HistoryID)
	if err != nil || source == uuid.Nil || !receipt.Order.Valid() || receipt.Message.HistoryRunID != runID ||
		receipt.Message.Role != "user" ||
		receipt.Message.HistoryOrderVersion != receipt.Order.Version ||
		receipt.Message.HistoryStreamID != receipt.Order.StreamID ||
		receipt.Message.HistorySequence != receipt.Order.Sequence {
		return false
	}
	input.HistoryID, input.HistoryRunID = receipt.Message.HistoryID, receipt.Message.HistoryRunID
	input.HistoryOrderVersion, input.HistoryStreamID, input.HistorySequence = receipt.Order.Version, receipt.Order.StreamID, receipt.Order.Sequence
	return messagesEquivalent(input, receipt.Message)
}

// historyAppendContext carries the turn's run, and the saved copies message
// names, to its append.
func (ts *turnState) historyAppendContext(message providers.Message) context.Context {
	ctx := providers.WithHistoryRun(context.Background(), ts.historyRunID)
	if rewrite := ts.rewriteSavedCopies(message); rewrite != nil {
		return memory.WithBeforeAppend(ctx, rewrite)
	}
	return ctx
}

// appendHistoryMessage is false when the history refused message for a saved
// copy it names and could not write again.
func (ts *turnState) appendHistoryMessage(message providers.Message) bool {
	if writer, ok := ts.agent.Sessions.(contextHistoryAppender); ok {
		err := writer.AppendHistoryContext(ts.historyAppendContext(message), ts.sessionKey, message)
		if err != nil {
			logger.WarnCF(
				"agent",
				"Turn history append failed",
				map[string]any{"operation": "append_turn_history", "error": err.Error()},
			)
		}
		return !errors.Is(err, errSavedCopyLost)
	}
	ts.agent.Sessions.AddFullMessage(ts.sessionKey, message)
	return true
}

func (ts *turnState) replaceHistory(store session.SessionStore, messages []providers.Message) error {
	if writer, ok := store.(contextHistoryReplacer); ok {
		err := writer.SetHistoryContext(
			providers.WithHistoryRun(context.Background(), ts.historyRunID),
			ts.sessionKey,
			messages,
		)
		if err != nil {
			logger.WarnCF(
				"agent",
				"Turn history replacement failed",
				map[string]any{"operation": "replace_turn_history", "error": err.Error()},
			)
		}
		return err
	}
	store.SetHistory(ts.sessionKey, messages)
	return nil
}

func clearContextHistory(ctx context.Context, store session.SessionStore, key string) error {
	if clearer, ok := store.(interface {
		ClearHistoryContext(ctx context.Context, key string) error
	}); ok {
		return clearer.ClearHistoryContext(ctx, key)
	}
	if writer, ok := store.(contextHistoryReplacer); ok {
		return writer.SetHistoryContext(ctx, key, nil)
	}
	store.SetHistory(key, nil)
	return nil
}
