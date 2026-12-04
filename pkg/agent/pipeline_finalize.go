// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"slices"

	"github.com/sipeed/picoclaw/pkg/bus"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// Finalize handles turn finalization, either:
// - Early return when allResponsesHandled=true (ExecuteTools already finalized)
// - Normal finalization for allResponsesHandled=false (sets finalContent, saves session, compact)
func (p *Pipeline) Finalize(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	turnStatus TurnEndStatus,
	finalContent string,
) (turnResult, error) {
	al := p.al
	ts.reportExecutionStage("preparing")

	// When allResponsesHandled=true, ExecuteTools already finalized
	// (added handledToolResponseSummary, saved session, set phase to Completed).
	// But still check for hard abort - if requested, abort the turn.
	if exec.allResponsesHandled {
		if ts.hardAbortRequested() {
			return al.abortTurn(ts)
		}
		ts.setPhase(TurnPhaseCompleted)
		return turnResult{
			finalContent: finalContent,
			modelName:    exec.llmModelName,
			status:       turnStatus,
			followUps:    append([]bus.InboundMessage(nil), ts.followUps...),
		}, nil
	}

	ts.setPhase(TurnPhaseFinalizing)
	ts.setFinalContent(finalContent)
	var fork *compactionFork
	if !ts.opts.NoHistory {
		// Sent while the reply was being written: before the reply, as the user
		// got them. (seucaranguejo fork — see self_delivery.go)
		al.writeSelfDeliveriesBeforeReply(ts, exec)
		// Coordinator-synthesized fallback text (the empty-response notice) is
		// kept out of what the model reads: persisted as a reply, it reads as
		// the model's own and makes it reproduce the failure on every
		// following turn of the session. It is still the turn's last message
		// for the person, who saw it and must find it again on a reload, so it
		// goes in as a notice the history sent to the model skips. Not ingested
		// either: a context manager with its own store would hand it back.
		// (seucaranguejo fork)
		switch {
		case providerForTurn(turnCtx, ts.turnID) != nil:
		case !exec.finalIsFallback:
			reply := assistantReply(exec, finalContent)
			p.persistAssistantReply(turnCtx, ts, reply)
			fork = exec.compactionFork(reply)
		case finalContent != "":
			notice := assistantReply(exec, finalContent)
			// What the empty call thought, maybe a cut-off loop, is not the notice's.
			notice.Notice, notice.ReasoningContent = true, ""
			ts.appendHistoryMessage(notice)
			ts.recordPersistedMessage(notice)
		}
		if err := ts.agent.Sessions.Save(ts.sessionKey); err != nil {
			al.emitEvent(
				runtimeevents.KindAgentError,
				ts.eventMeta("runTurn", "turn.error"),
				ErrorPayload{
					Stage:   "session_save",
					Message: err.Error(),
				},
			)
			cancelConfiguredStreamingLLM(turnCtx, exec)
			return turnResult{status: TurnEndStatusError}, err
		}
	}

	if !ts.opts.NoHistory && ts.opts.EnableSummary {
		al.contextManager.Compact(
			turnCtx,
			&CompactRequest{
				SessionKey: ts.sessionKey,
				Reason:     ContextCompressReasonSummarize,
				Budget:     ts.agent.calibratedWindow(expectedTurnModel(ts), ts.agent.ContextWindow, 0),
				fork:       fork,
			},
		)
	}

	contextUsage := computeContextUsage(ts.agent, ts.sessionKey)
	streamErr := finalizeConfiguredStreamingLLM(turnCtx, ts, exec, finalContent, contextUsage)
	// If streaming never became visible, keep the legacy Pico interim publish path
	// so the final answer is still delivered outside normal SendResponse.
	if ((streamErr != nil && !isConfiguredStreamingVisibleError(streamErr)) || exec.streamingFallback) &&
		!ts.opts.SendResponse && ts.opts.AllowInterimPicoPublish && finalContent != "" {
		msg := outboundMessageForTurnWithOptions(ts, finalContent, outboundTurnMessageOptions{
			modelName: exec.llmModelName,
		})
		msg.ContextUsage = contextUsage
		markFinalOutbound(&msg)
		_ = al.bus.PublishOutbound(turnCtx, msg)
	}
	if streamErr != nil && isConfiguredStreamingVisibleError(streamErr) {
		ts.setPhase(TurnPhaseCompleted)
		return turnResult{
			finalContent: finalContent,
			status:       TurnEndStatusError,
			followUps:    append([]bus.InboundMessage(nil), ts.followUps...),
		}, streamErr
	}
	ts.setPhase(TurnPhaseCompleted)
	return turnResult{
		finalContent: finalContent,
		modelName:    exec.llmModelName,
		status:       turnStatus,
		followUps:    append([]bus.InboundMessage(nil), ts.followUps...),
	}, nil
}

// assistantReply is the model's reply of this call, as the session keeps it.
func assistantReply(exec *turnExecution, content string) providers.Message {
	return providers.Message{
		Role:             "assistant",
		Content:          content,
		ModelName:        exec.llmModelName,
		ReasoningContent: responseReasoningContent(exec.response),
		LLMCall:          llmCallRecord(exec.llmRequestID, exec.response),
		HistoryCallID:    exec.historyCallID,
		Fallback:         exec.fallbackKind,
	}
}

// compactionFork is the turn's last LLM call, as sent, plus the reply it
// produced. It shares the call's slices and options, which the finished turn
// no longer changes; the summary copies what it sends. Nil, leaving the summary
// to summarizeBatch, when the turn made no call, when the call left out stored
// history (the summary replaces the stored history, so it must have seen it),
// when fallback candidates ran it on their own provider and options, and when
// the provider closes with the turn. (seucaranguejo fork)
func (exec *turnExecution) compactionFork(reply providers.Message) *compactionFork {
	if exec.activeProvider == nil || len(exec.callMessages) == 0 || exec.historyTrimmed ||
		len(exec.activeCandidates) > 1 || slices.Contains(exec.ownedProviders, exec.activeProvider) {
		return nil
	}
	return &compactionFork{
		provider: exec.activeProvider,
		model:    exec.llmModel,
		messages: exec.callMessages,
		reply:    reply,
		tools:    exec.providerToolDefs,
		options:  exec.llmOpts,
	}
}

// persistAssistantReply writes a reply into the session history: the turn's
// answer, or a reply the person watched being streamed before the message
// they sent meanwhile (keepWatchedReply). (seucaranguejo fork)
func (p *Pipeline) persistAssistantReply(turnCtx context.Context, ts *turnState, msg providers.Message) {
	ts.appendHistoryMessage(msg)
	ts.recordPersistedMessage(msg)
	ts.ingestMessage(turnCtx, p.al, msg)
}
