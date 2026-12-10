// PicoClaw - Ultra-lightweight personal AI agent

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/constants"
	runtimeevents "github.com/sipeed/picoclaw/pkg/events"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
	"github.com/sipeed/picoclaw/pkg/redact"
	"github.com/sipeed/picoclaw/pkg/tools"
	"github.com/sipeed/picoclaw/pkg/utils"
)

func toolErrorSummary(result *tools.ToolResult) string {
	if result == nil || !result.IsError {
		return ""
	}
	content := strings.TrimSpace(result.ContentForLLM())
	if content == "" && result.Err != nil {
		content = strings.TrimSpace(result.Err.Error())
	}
	return utils.Truncate(content, 200)
}

func inferSkillNamesFromToolCall(ts *turnState, toolName string, toolArgs map[string]any) []string {
	if ts == nil || toolName != "read_file" {
		return nil
	}

	rawPath, ok := toolArgs["path"].(string)
	if !ok {
		return nil
	}
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return nil
	}

	cleanPath := filepath.Clean(path)
	if !filepath.IsAbs(cleanPath) {
		cleanPath = filepath.Join(ts.workspace, cleanPath)
	}
	if filepath.Base(cleanPath) != "SKILL.md" {
		return nil
	}

	var roots []string
	if ts.agent != nil && ts.agent.ContextBuilder != nil {
		roots = ts.agent.ContextBuilder.skillRootsForLoop(ts.opts.Loop)
	}
	if len(roots) == 0 && strings.TrimSpace(ts.workspace) != "" {
		roots = []string{filepath.Join(ts.workspace, "skills")}
	}

	found := make(map[string]struct{})
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(root), cleanPath)
		if err != nil {
			continue
		}
		if rel == "." || rel == "" || strings.HasPrefix(rel, "..") {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 2 || parts[1] != "SKILL.md" {
			continue
		}

		skillName := strings.TrimSpace(parts[0])
		if skillName == "" {
			continue
		}
		if ts.agent != nil && ts.agent.ContextBuilder != nil {
			if canonical, ok := ts.agent.ContextBuilder.ResolveSkillNameForLoop(skillName, ts.opts.Loop); ok {
				skillName = canonical
			}
		}
		found[skillName] = struct{}{}
	}

	if len(found) == 0 {
		return nil
	}

	names := make([]string, 0, len(found))
	for skillName := range found {
		names = append(names, skillName)
	}
	sort.Strings(names)
	return names
}

// ExecuteTools executes the tool loop, handling BeforeTool/ApproveTool/AfterTool hooks,
// tool execution with async callbacks, media delivery, and steering injection.
// Returns ToolControl indicating what the coordinator should do next:
//   - ToolControlContinue: all tool results handled, pendingMessages or steering exists, continue turn
//   - ToolControlBreak: tool loop exited, proceed to coordinator's hardAbort/finalContent/finalize
func (p *Pipeline) ExecuteTools(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) ToolControl {
	al := p.al
	turnCtx = withToolTurnOrigin(turnCtx, ts)
	normalizedToolCalls := exec.normalizedToolCalls
	selectedTool := selectedToolForTurn(turnCtx, ts.turnID)

	ts.setPhase(TurnPhaseTools)
	messages := exec.messages
	handledAttachments := make([]providers.Attachment, 0)

	// Loop-detection guardrail: build once per turn (nil when disabled) so it
	// accumulates tool-call patterns across all iterations of this turn.
	if !ts.loopDetectorInit {
		ts.loopDetector = NewLoopDetector(al.cfg.Tools.LoopDetection)
		ts.loopDetectorInit = true
	}

toolLoop:
	for i, tc := range normalizedToolCalls {
		if ts.hardAbortRequested() {
			exec.abortedByHardAbort = true
			return ToolControlBreak
		}

		toolName := tc.Name
		toolArgs := cloneStringAnyMap(tc.Arguments)
		// skipToolCall answers the call with content instead of running it.
		skipToolCall := func(content string) {
			exec.allResponsesHandled = false
			skipped := providers.ToolCall{ID: tc.ID, Name: toolName}
			messages = append(messages, al.skipToolCalls(turnCtx, ts, []providers.ToolCall{skipped}, content, content)...)
		}
		denyTool := func() bool {
			if selectedTool != "" && toolName != selectedTool {
				skipToolCall(fmt.Sprintf("Tool %q was not selected for this turn.", toolName))
				return true
			}
			if turnProfileToolAllowed(ts.profile, toolName) {
				return false
			}
			skipToolCall(fmt.Sprintf("Tool %q is not allowed by the active turn profile.", toolName))
			return true
		}

		if denyTool() {
			continue
		}

		if server := connectorServer(ts.agent.Tools, toolName); ts.connectors.isRetired(server) {
			skipToolCall(connectorRetiredNote(server))
			continue
		}

		if reason := brokenArgumentsReason(ts.agent.Tools, toolName, toolArgs, exec.response, ts.agent.MaxTokens); reason != "" {
			logger.WarnCF("agent", "Tool call arrived with arguments that are not JSON; not running it",
				map[string]any{
					"agent_id":          ts.agent.ID,
					"iteration":         iteration,
					"tool":              toolName,
					"completion_tokens": responseCompletionTokens(exec.response),
					"max_tokens":        ts.agent.MaxTokens,
				})
			skipToolCall(reason)
			continue
		}

		if al.hooks != nil {
			toolReq, decision := al.hooks.BeforeTool(turnCtx, &ToolCallHookRequest{
				Meta:      ts.eventMeta("runTurn", "turn.tool.before"),
				Context:   cloneTurnContext(ts.turnCtx),
				Tool:      toolName,
				Arguments: toolArgs,
			})
			switch decision.normalizedAction() {
			case HookActionContinue, HookActionModify:
				if toolReq != nil {
					toolName = toolReq.Tool
					toolArgs = toolReq.Arguments
				}
			case HookActionRespond:
				if toolReq != nil && toolReq.HookResult != nil {
					hookResult := toolReq.HookResult

					argsJSON, _ := json.Marshal(redact.ToolArgs(toolName, toolArgs))
					argsPreview := utils.Truncate(string(argsJSON), 200)
					logger.InfoCF("agent", fmt.Sprintf("Tool call (hook respond): %s(%s)", toolName, argsPreview),
						map[string]any{
							"agent_id":  ts.agent.ID,
							"tool":      toolName,
							"iteration": iteration,
						})

					al.emitEvent(
						runtimeevents.KindAgentToolExecStart,
						ts.eventMeta("runTurn", "turn.tool.start"),
						ToolExecStartPayload{
							Tool:      toolName,
							Arguments: cloneEventArguments(toolArgs),
						},
					)

					if shouldPublishToolFeedback(al.cfg, ts) && ts.channel != "pico" {
						toolFeedbackMaxLen := al.cfg.Agents.Defaults.GetToolFeedbackMaxArgsLength()
						toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
							exec.response,
							tc,
							messages,
						)
						feedbackMsg := utils.FormatToolFeedbackMessage(
							toolName,
							toolFeedbackExplanation,
							toolFeedbackArgsPreview(toolArgs, toolFeedbackMaxLen),
						)
						fbCtx, fbCancel := context.WithTimeout(turnCtx, 3*time.Second)
						_ = al.bus.PublishOutbound(fbCtx, outboundMessageForTurnWithOptions(
							ts,
							feedbackMsg,
							outboundTurnMessageOptions{kind: messageKindToolFeedback},
						))
						fbCancel()
					}

					toolDuration := time.Duration(0)

					shouldSendForUser := !hookResult.Silent && hookResult.ForUser != "" &&
						(ts.opts.SendResponse || hookResult.ResponseHandled)
					if shouldSendForUser {
						al.bus.PublishOutbound(ctx, bus.OutboundMessage{
							Context: bus.InboundContext{
								Channel: ts.channel,
								ChatID:  ts.chatID,
								Raw: map[string]string{
									"is_tool_call": "true",
								},
							},
							Content: hookResult.ForUser,
						})
						al.noteToolDelivery(ts)
					}

					if len(hookResult.Media) > 0 && hookResult.ResponseHandled {
						parts := make([]bus.MediaPart, 0, len(hookResult.Media))
						for _, ref := range hookResult.Media {
							part := bus.MediaPart{Ref: ref}
							if al.mediaStore != nil {
								if _, meta, err := al.mediaStore.ResolveWithMeta(ref); err == nil {
									part.Filename = meta.Filename
									part.ContentType = meta.ContentType
									part.Type = inferMediaType(meta.Filename, meta.ContentType)
								}
							}
							parts = append(parts, part)
						}
						outboundMedia := bus.OutboundMediaMessage{
							Channel: ts.channel,
							ChatID:  ts.chatID,
							Context: outboundContextFromInbound(
								ts.opts.Dispatch.InboundContext,
								ts.channel,
								ts.chatID,
								ts.opts.Dispatch.ReplyToMessageID(),
							),
							AgentID:    ts.agent.ID,
							SessionKey: ts.sessionKey,
							Scope:      outboundScopeFromSessionScope(ts.opts.Dispatch.SessionScope),
							Parts:      parts,
						}
						if al.channelManager != nil && ts.channel != "" && !constants.IsInternalChannel(ts.channel) {
							if err := al.channelManager.SendMedia(ctx, outboundMedia); err != nil {
								logger.WarnCF("agent", "Failed to deliver hook media",
									map[string]any{
										"agent_id": ts.agent.ID,
										"tool":     toolName,
										"channel":  ts.channel,
										"chat_id":  ts.chatID,
										"error":    err.Error(),
									})
								hookResult.IsError = true
								hookResult.ForLLM = fmt.Sprintf("failed to deliver attachment: %v", err)
							} else {
								handledAttachments = append(
									handledAttachments,
									buildProviderAttachments(al.mediaStore, hookResult.Media)...,
								)
								al.noteToolDelivery(ts)
							}
						} else if al.bus != nil {
							al.bus.PublishOutboundMedia(ctx, outboundMedia)
							hookResult.ResponseHandled = false
							al.noteToolDelivery(ts)
						}
					}

					if !hookResult.ResponseHandled {
						exec.allResponsesHandled = false
					}

					contentForLLM := hookResult.ContentForLLM()
					if al.cfg.Tools.IsFilterSensitiveDataEnabled() {
						contentForLLM = al.cfg.FilterSensitiveData(contentForLLM)
					}

					var toolResultMedia []string
					if len(hookResult.Media) > 0 && !hookResult.ResponseHandled {
						hookResult.ArtifactTags = buildArtifactTags(al.mediaStore, hookResult.Media)
						contentForLLM = hookResult.ContentForLLM()
						if al.cfg.Tools.IsFilterSensitiveDataEnabled() {
							contentForLLM = al.cfg.FilterSensitiveData(contentForLLM)
						}
						toolResultMedia = append(toolResultMedia, hookResult.Media...)
					}
					contentForLLM = al.boundToolResultForLLM(ts, toolName, contentForLLM)
					toolResultMsg := toolResultPromptMessage(contentForLLM, tc.ID, toolResultMedia)

					al.emitEvent(
						runtimeevents.KindAgentToolExecEnd,
						ts.eventMeta("runTurn", "turn.tool.end"),
						ToolExecEndPayload{
							Tool:       toolName,
							Duration:   toolDuration,
							ForLLMLen:  len(contentForLLM),
							ForUserLen: len(hookResult.ForUser),
							IsError:    hookResult.IsError,
							Async:      hookResult.Async,
						},
					)
					ts.recordToolExecution(ToolExecutionRecord{
						Name:         toolName,
						Success:      !hookResult.IsError,
						ErrorSummary: toolErrorSummary(hookResult),
						SkillNames:   inferSkillNamesFromToolCall(ts, toolName, toolArgs),
						Argument:     toolStepArgument(toolName, toolArgs),
						Background:   toolStepInBackground(toolName, toolArgs),
					})

					messages = append(messages, toolResultMsg)
					if !ts.opts.NoHistory {
						persisted := persistableToolMessage(toolResultMsg, hookResult.EphemeralMedia)
						ts.appendHistoryMessage(persisted)
						ts.recordPersistedMessage(persisted)
						ts.ingestMessage(turnCtx, al, persisted)
					}

					// Surface the tool result as it lands (publishToolResultEvent).
					// (seucaranguejo fork)
					al.publishToolResultEvent(turnCtx, ts, tc.ID, contentForLLM, hookResult.IsError)

					if hookResult.EndTurn && hookResult.IsError {
						return finishFailedToolHandoff(turnCtx, ts, exec, messages, normalizedToolCalls[i+1:], hookResult.ForUser)
					}
					if hookResult.EndTurn {
						return finishToolHandoff(turnCtx, ts, exec, messages, normalizedToolCalls[i+1:])
					}

					// A message the person sent joins the work: the rest of the
					// batch still runs, and the message is read right after it.
					// (seucaranguejo fork)
					if steerMsgs := al.steeringForLiveTurn(turnCtx, ts.sessionKey); len(steerMsgs) > 0 {
						exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
					}

					skipReason := ""
					skipMessage := ""
					if gracefulPending, _ := ts.gracefulInterruptRequested(); gracefulPending {
						skipReason = "graceful interrupt requested"
						skipMessage = "Skipped due to graceful interrupt."
					}

					if skipReason != "" {
						remaining := len(normalizedToolCalls) - i - 1
						if remaining > 0 {
							logger.InfoCF("agent", "Turn checkpoint: skipping remaining tools after hook respond",
								map[string]any{
									"agent_id":  ts.agent.ID,
									"completed": i + 1,
									"skipped":   remaining,
									"reason":    skipReason,
								})
							messages = append(messages,
								al.skipToolCalls(turnCtx, ts, normalizedToolCalls[i+1:], skipReason, skipMessage)...)
						}
						break toolLoop
					}

					if ts.pendingResults != nil {
						select {
						case result, ok := <-ts.pendingResults:
							if ok && result != nil && result.ForLLM != "" {
								content := al.cfg.FilterSensitiveData(result.ForLLM)
								msg := subTurnResultPromptMessage(content)
								messages = append(messages, msg)
								if !ts.opts.NoHistory {
									ts.appendHistoryMessage(msg)
								}
							}
						default:
						}
					}

					continue
				}
				logger.WarnCF("agent", "Hook returned respond action but no HookResult provided",
					map[string]any{
						"agent_id": ts.agent.ID,
						"tool":     toolName,
						"action":   "respond",
					})
			case HookActionDenyTool:
				skipToolCall(hookDeniedToolContent("Tool execution denied by hook", decision.Reason))
				continue
			case HookActionAbortTurn:
				exec.abortedByHook = true
				return ToolControlBreak
			case HookActionHardAbort:
				_ = ts.requestHardAbort()
				exec.abortedByHardAbort = true
				return ToolControlBreak
			}
		}

		// Repeat guard (seucaranguejo fork, repeat_guard.go): runs before the
		// approval hook, so no one is asked to approve a call that won't run.
		effect := classifyCall(ts.agent.Tools, toolName)
		repeatKey := ""
		if effect == effectGuarded {
			repeatKey = callKey(ts.agent.Tools, toolName, toolArgs)
			if ts.repeats.refuses(repeatKey) {
				logger.WarnCF("agent", "Refused unchanged repeat of a side-effecting tool call",
					map[string]any{
						"agent_id":    ts.agent.ID,
						"session_key": ts.sessionKey,
						"tool":        toolName,
						"iteration":   iteration,
					})
				skipToolCall(repeatedSideEffectContent)
				if !ts.repeats.recordRefusal(iteration) {
					continue
				}
				logger.WarnCF("agent", "Turn ended: the model kept repeating a refused tool call",
					map[string]any{
						"agent_id":    ts.agent.ID,
						"session_key": ts.sessionKey,
						"tool":        toolName,
						"iteration":   iteration,
					})
				messages = append(messages, al.skipToolCalls(
					turnCtx, ts, normalizedToolCalls[i+1:], "repeated refused call", repeatStopSkipContent)...)
				exec.messages = messages
				if providerForTurn(turnCtx, ts.turnID) != nil {
					exec.incomplete = true
					return ToolControlBreak
				}
				// The coordinator finalizes with this text like any reply, so the
				// user gets it on every channel and the next turn sees it.
				exec.finalContent = al.repeatStopText(displayToolName(ts.agent.Tools, toolName))
				exec.fallbackKind = protocoltypes.FallbackRepeatStop
				p.beginSynthesizedFinalStream(turnCtx, ts, exec)
				return ToolControlBreak
			}
		}

		if al.hooks != nil {
			approval := al.hooks.ApproveTool(turnCtx, &ToolApprovalRequest{
				Meta:      ts.eventMeta("runTurn", "turn.tool.approve"),
				Context:   cloneTurnContext(ts.turnCtx),
				Tool:      toolName,
				Arguments: toolArgs,
			})
			if !approval.Approved {
				skipToolCall(hookDeniedToolContent("Tool execution denied by approval hook", approval.Reason))
				continue
			}
		}

		if denyTool() {
			continue
		}

		argsJSON, _ := json.Marshal(redact.ToolArgs(toolName, toolArgs))
		argsPreview := utils.Truncate(string(argsJSON), 200)
		logger.InfoCF("agent", fmt.Sprintf("Tool call: %s(%s)", toolName, argsPreview),
			map[string]any{
				"agent_id":  ts.agent.ID,
				"tool":      toolName,
				"iteration": iteration,
			})
		al.emitEvent(
			runtimeevents.KindAgentToolExecStart,
			ts.eventMeta("runTurn", "turn.tool.start"),
			ToolExecStartPayload{
				Tool:      toolName,
				Arguments: cloneEventArguments(toolArgs),
			},
		)

		if shouldPublishToolFeedback(al.cfg, ts) && ts.channel != "pico" {
			toolFeedbackMaxLen := al.cfg.Agents.Defaults.GetToolFeedbackMaxArgsLength()
			toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
				exec.response,
				tc,
				messages,
			)
			feedbackMsg := utils.FormatToolFeedbackMessage(
				toolName,
				toolFeedbackExplanation,
				toolFeedbackArgsPreview(toolArgs, toolFeedbackMaxLen),
			)
			fbCtx, fbCancel := context.WithTimeout(turnCtx, 3*time.Second)
			_ = al.bus.PublishOutbound(fbCtx, outboundMessageForTurnWithOptions(
				ts,
				feedbackMsg,
				outboundTurnMessageOptions{kind: messageKindToolFeedback},
			))
			fbCancel()
		}

		toolCallID := tc.ID
		asyncToolName := toolName
		launchedAt := time.Now()
		// The result answers the request that launched the work, even if the
		// person wrote again before it finished.
		launchTaskID := protocoltypes.TaskIDFromContext(turnCtx)
		launchTaskLabels := protocoltypes.TaskLabelsFromContext(turnCtx)
		asyncCallback := func(_ context.Context, result *tools.ToolResult) {
			if !result.Silent && result.ForUser != "" {
				outCtx, outCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer outCancel()
				_ = al.bus.PublishOutbound(outCtx, outboundMessageForTurn(ts, result.ForUser))
			}

			content := result.ContentForLLM()
			if content == "" {
				return
			}

			content = al.cfg.FilterSensitiveData(content)
			content = al.boundToolResultForLLM(ts, asyncToolName, content)

			logger.InfoCF("agent", "Async tool completed, publishing result",
				map[string]any{
					"tool":        asyncToolName,
					"content_len": len(content),
					"channel":     ts.channel,
				})
			al.emitEvent(
				runtimeevents.KindAgentFollowUpQueued,
				ts.scope.meta(iteration, "runTurn", "turn.follow_up.queued"),
				FollowUpQueuedPayload{
					SourceTool: asyncToolName,
					ContentLen: len(content),
				},
			)
			al.deliverAsyncResult(bus.InboundMessage{
				Context: bus.InboundContext{
					Channel:  "system",
					ChatID:   fmt.Sprintf("%s:%s", ts.channel, ts.chatID),
					ChatType: "direct",
					SenderID: fmt.Sprintf("async:%s", asyncToolName),
				},
				Content:    content,
				SessionKey: ts.originSessionKey(),
				LaunchedAt: launchedAt,
				TaskID:     launchTaskID,
				TaskLabels: launchTaskLabels,
			}, result.Err)
		}

		toolStart := time.Now()
		stepDone := ts.startStep(tc, al.cfg.Agents.Defaults.GetToolFeedbackMaxArgsLength())
		execCtx := tools.WithToolInboundContext(
			turnCtx,
			ts.channel,
			ts.chatID,
			ts.opts.Dispatch.MessageID(),
			ts.opts.Dispatch.ReplyToMessageID(),
		)
		execCtx = tools.WithToolSessionContext(
			execCtx,
			ts.agent.ID,
			ts.sessionKey,
			ts.opts.Dispatch.SessionScope,
		)
		root := ts.rootTurn()
		execCtx = tools.WithExecOrigin(execCtx, root.sessionKey, root.turnID)
		// A subagent's task is found by this id. (seucaranguejo fork)
		execCtx = tools.WithToolCallID(execCtx, tc.ID)
		executeTool := ts.agent.Tools.ExecuteWithContext
		if selectedTool != "" {
			executeTool = ts.agent.Tools.ExecuteSelectedWithContext
		} else {
			// The model can still name a deferred tool whose promotion expired.
			if revived := ts.agent.Tools.EnsureVisible([]string{toolName}, discoveryPromoteTTL(p.Cfg)); len(revived) > 0 {
				logger.InfoCF("agent", "Revived expired deferred tool called by the model",
					map[string]any{"agent_id": ts.agent.ID, "iteration": iteration, "tool": toolName})
			}
		}
		ts.offerTools([]string{toolName})
		if len(ts.connectors.retired) > 0 {
			execCtx = tools.WithUnavailableTools(execCtx, ts.isToolRetired)
		}
		toolResult := executeTool(
			execCtx,
			toolName,
			toolArgs,
			ts.channel,
			ts.chatID,
			asyncCallback,
		)
		ts.noteConnectorAccount(toolName, toolResult, iteration)
		if tools.IsToolDiscoveryToolName(toolName) && toolResult != nil {
			// What the search told the model it unlocked joins the turn's
			// tools — including a tool another session had already promoted,
			// which a before/after diff of the registry would miss — and
			// nothing promoted elsewhere in the meantime does.
			ts.offerTools(tools.ParseDiscoveryResult(toolResult.ContentForLLM()))
		}
		toolDuration := time.Since(toolStart)
		stepDone(toolResult == nil || toolResult.IsError)
		// Read before an AfterTool hook can replace the result (repeat guard).
		outcomeUnknown := toolResult != nil && toolResult.OutcomeUnknown
		// An AfterTool hook cannot turn ephemeral media into history.
		ephemeral := toolResult != nil && toolResult.EphemeralMedia

		if ts.hardAbortRequested() {
			exec.abortedByHardAbort = true
			return ToolControlBreak
		}

		if al.hooks != nil {
			toolResp, decision := al.hooks.AfterTool(turnCtx, &ToolResultHookResponse{
				Meta:      ts.eventMeta("runTurn", "turn.tool.after"),
				Context:   cloneTurnContext(ts.turnCtx),
				Tool:      toolName,
				Arguments: toolArgs,
				Result:    toolResult,
				Duration:  toolDuration,
			})
			switch decision.normalizedAction() {
			case HookActionContinue, HookActionModify:
				if toolResp != nil {
					if toolResp.Tool != "" {
						toolName = toolResp.Tool
					}
					if toolResp.Result != nil {
						toolResult = toolResp.Result
					}
				}
			case HookActionAbortTurn:
				exec.abortedByHook = true
				return ToolControlBreak
			case HookActionHardAbort:
				_ = ts.requestHardAbort()
				exec.abortedByHardAbort = true
				return ToolControlBreak
			}
		}

		if toolResult == nil {
			toolResult = tools.ErrorResult("hook returned nil tool result")
		}

		if len(toolResult.Media) > 0 && toolResult.ResponseHandled {
			parts := make([]bus.MediaPart, 0, len(toolResult.Media))
			for _, ref := range toolResult.Media {
				part := bus.MediaPart{Ref: ref}
				if al.mediaStore != nil {
					if _, meta, err := al.mediaStore.ResolveWithMeta(ref); err == nil {
						part.Filename = meta.Filename
						part.ContentType = meta.ContentType
						part.Type = inferMediaType(meta.Filename, meta.ContentType)
					}
				}
				parts = append(parts, part)
			}
			outboundMedia := bus.OutboundMediaMessage{
				Channel: ts.channel,
				ChatID:  ts.chatID,
				Context: outboundContextFromInbound(
					ts.opts.Dispatch.InboundContext,
					ts.channel,
					ts.chatID,
					ts.opts.Dispatch.ReplyToMessageID(),
				),
				AgentID:    ts.agent.ID,
				SessionKey: ts.sessionKey,
				Scope:      outboundScopeFromSessionScope(ts.opts.Dispatch.SessionScope),
				Parts:      parts,
			}
			if al.channelManager != nil && ts.channel != "" && !constants.IsInternalChannel(ts.channel) {
				if err := al.channelManager.SendMedia(ctx, outboundMedia); err != nil {
					logger.WarnCF("agent", "Failed to deliver handled tool media",
						map[string]any{
							"agent_id": ts.agent.ID,
							"tool":     toolName,
							"channel":  ts.channel,
							"chat_id":  ts.chatID,
							"error":    err.Error(),
						})
					toolResult = tools.ErrorResult(fmt.Sprintf("failed to deliver attachment: %v", err)).WithError(err)
				} else {
					handledAttachments = append(
						handledAttachments,
						buildProviderAttachments(al.mediaStore, toolResult.Media)...,
					)
					al.noteToolDelivery(ts)
				}
			} else if al.bus != nil {
				al.bus.PublishOutboundMedia(ctx, outboundMedia)
				toolResult.ResponseHandled = false
				al.noteToolDelivery(ts)
			}
		}

		if len(toolResult.Media) > 0 && !toolResult.ResponseHandled {
			toolResult.ArtifactTags = buildArtifactTags(al.mediaStore, toolResult.Media)
		}

		if !toolResult.ResponseHandled {
			exec.allResponsesHandled = false
		}

		shouldSendForUser := !toolResult.Silent &&
			toolResult.ForUser != "" &&
			(ts.opts.SendResponse || toolResult.ResponseHandled)
		// Optionally hide errors from non-mutating tools (messages.suppress_tool_errors).
		if shouldSendForUser && toolResult.IsError &&
			shouldSuppressToolErrorForUser(toolName, al.cfg.Messages.SuppressToolErrors) {
			shouldSendForUser = false
		}
		if shouldSendForUser {
			al.bus.PublishOutbound(ctx, outboundMessageForTurn(ts, toolResult.ForUser))
			al.noteToolDelivery(ts)
			logger.DebugCF("agent", "Sent tool result to user",
				map[string]any{
					"tool":        toolName,
					"content_len": len(toolResult.ForUser),
				})
		}
		contentForLLM := toolResult.ContentForLLM()

		if al.cfg.Tools.IsFilterSensitiveDataEnabled() {
			contentForLLM = al.cfg.FilterSensitiveData(contentForLLM)
		}
		contentForLLM = al.boundToolResultForLLM(ts, toolName, contentForLLM)

		var toolResultMedia []string
		if len(toolResult.Media) > 0 && !toolResult.ResponseHandled {
			toolResultMedia = append(toolResultMedia, toolResult.Media...)
		}
		toolResultMsg := toolResultPromptMessage(contentForLLM, toolCallID, toolResultMedia)
		al.emitEvent(
			runtimeevents.KindAgentToolExecEnd,
			ts.eventMeta("runTurn", "turn.tool.end"),
			ToolExecEndPayload{
				Tool:       toolName,
				Duration:   toolDuration,
				ForLLMLen:  len(contentForLLM),
				ForUserLen: len(toolResult.ForUser),
				IsError:    toolResult.IsError,
				Async:      toolResult.Async,
			},
		)
		ts.recordToolExecution(ToolExecutionRecord{
			Name:         toolName,
			Success:      !toolResult.IsError,
			ErrorSummary: toolErrorSummary(toolResult),
			SkillNames:   inferSkillNamesFromToolCall(ts, toolName, toolArgs),
			Argument:     toolStepArgument(toolName, toolArgs),
			Background:   toolStepInBackground(toolName, toolArgs),
		})
		if !toolResult.IsError || outcomeUnknown {
			ts.repeats.recordRun(effect, repeatKey)
		}
		messages = append(messages, toolResultMsg)
		if !ts.opts.NoHistory {
			persisted := persistableToolMessage(toolResultMsg, ephemeral || toolResult.EphemeralMedia)
			ts.appendHistoryMessage(persisted)
			ts.recordPersistedMessage(persisted)
			ts.ingestMessage(turnCtx, al, persisted)
		}

		// Surface the tool result as it lands (publishToolResultEvent). This is
		// the main (no post-tool-hook) execution path; the hooked path above
		// publishes the same way. (seucaranguejo fork)
		al.publishToolResultEvent(turnCtx, ts, toolCallID, contentForLLM, toolResult.IsError)

		if toolResult.EndTurn && toolResult.IsError {
			return finishFailedToolHandoff(turnCtx, ts, exec, messages, normalizedToolCalls[i+1:], toolResult.ForUser)
		}
		if toolResult.EndTurn {
			return finishToolHandoff(turnCtx, ts, exec, messages, normalizedToolCalls[i+1:])
		}

		// Loop-detection guardrail: evaluate the recorded tool call.
		if ts.loopDetector != nil {
			switch ts.loopDetector.Record(toolName, toolArgs, contentForLLM) {
			case LoopSignalBlock:
				// Inject an ephemeral nudge so the next LLM iteration changes course.
				messages = append(messages, providers.Message{
					Role:    "user",
					Content: "[System] Repetitive loop detected for " + toolName + ". Try a different approach.",
				})
			case LoopSignalAbort:
				// Circuit breaker tripped: deliver a summary and end the turn.
				summary := buildLoopAbortSummary(ts.toolExecutions, "circuit breaker")
				ts.setFinalContent(summary)
				if ts.opts.SendResponse {
					al.bus.PublishOutbound(ctx, outboundMessageForTurn(ts, summary))
				}
				logger.WarnCF("agent", "Loop detector abort — circuit breaker tripped",
					map[string]any{
						"agent_id":  ts.agent.ID,
						"tool":      toolName,
						"iteration": iteration,
					})
				exec.messages = messages
				exec.allResponsesHandled = true
				ts.setPhase(TurnPhaseCompleted)
				return ToolControlBreak
			}
		}

		// A message the person sent joins the work: the rest of the batch still
		// runs, and the message is read right after it. Skipped, the calls the
		// model made for the earlier request were lost, and it did not always
		// make them again. (seucaranguejo fork)
		if steerMsgs := al.steeringForLiveTurn(turnCtx, ts.sessionKey); len(steerMsgs) > 0 {
			exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
		}

		skipReason := ""
		skipMessage := ""
		if gracefulPending, _ := ts.gracefulInterruptRequested(); gracefulPending {
			skipReason = "graceful interrupt requested"
			skipMessage = "Skipped due to graceful interrupt."
		}

		if skipReason != "" {
			remaining := len(normalizedToolCalls) - i - 1
			if remaining > 0 {
				logger.InfoCF("agent", "Turn checkpoint: skipping remaining tools",
					map[string]any{
						"agent_id":  ts.agent.ID,
						"completed": i + 1,
						"skipped":   remaining,
						"reason":    skipReason,
					})
				messages = append(messages,
					al.skipToolCalls(turnCtx, ts, normalizedToolCalls[i+1:], skipReason, skipMessage)...)
			}
			break toolLoop
		}

		if ts.pendingResults != nil {
			select {
			case result, ok := <-ts.pendingResults:
				if ok && result != nil && result.ForLLM != "" {
					content := al.cfg.FilterSensitiveData(result.ForLLM)
					msg := subTurnResultPromptMessage(content)
					messages = append(messages, msg)
					if !ts.opts.NoHistory {
						ts.appendHistoryMessage(msg)
					}
				}
			default:
			}
		}
	}

	exec.messages = messages

	// Continue if pending steering exists (regardless of allResponsesHandled).
	// This covers the case where tools were partially executed and skipped due to steering,
	// but one tool had ResponseHandled=false (so allResponsesHandled=false).
	if len(exec.pendingMessages) > 0 {
		logger.InfoCF("agent", "Pending steering after partial tool execution; continuing turn",
			map[string]any{
				"agent_id":            ts.agent.ID,
				"pending_count":       len(exec.pendingMessages),
				"allResponsesHandled": exec.allResponsesHandled,
			})
		exec.allResponsesHandled = false
		return ToolControlContinue
	}

	// Poll for newly arrived steering
	if steerMsgs := al.steeringForLiveTurn(turnCtx, ts.sessionKey); len(steerMsgs) > 0 {
		logger.InfoCF("agent", "Steering arrived after tool delivery; continuing turn",
			map[string]any{
				"agent_id":       ts.agent.ID,
				"steering_count": len(steerMsgs),
			})
		exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
		exec.allResponsesHandled = false
		return ToolControlContinue
	}

	// No pending steering: finalize or break depending on allResponsesHandled
	if exec.allResponsesHandled {
		summaryMsg := providers.Message{
			Role:        "assistant",
			Content:     handledToolResponseSummary,
			Attachments: append([]providers.Attachment(nil), handledAttachments...),
		}
		if !ts.opts.NoHistory {
			ts.appendHistoryMessage(summaryMsg)
			ts.recordPersistedMessage(summaryMsg)
			ts.ingestMessage(turnCtx, al, summaryMsg)
			if err := ts.agent.Sessions.Save(ts.sessionKey); err != nil {
				logger.WarnCF("agent", "Failed to save session after tool delivery",
					map[string]any{
						"agent_id": ts.agent.ID,
						"error":    err.Error(),
					})
			}
		}
		if !ts.opts.NoHistory && ts.opts.EnableSummary {
			al.contextManager.Compact(turnCtx, &CompactRequest{
				SessionKey: ts.sessionKey,
				Reason:     ContextCompressReasonSummarize,
				Budget:     ts.agent.calibratedWindow(expectedTurnModel(ts), ts.agent.ContextWindow, 0),
			})
		}
		ts.setPhase(TurnPhaseCompleted)
		ts.setFinalContent("")
		if al.channelManager != nil && ts.channel != "" {
			al.channelManager.DismissToolFeedback(ctx, ts.channel, ts.chatID, ts.opts.InboundContext)
		}
		logger.InfoCF("agent", "Tool output satisfied delivery; ending turn without follow-up LLM",
			map[string]any{
				"agent_id":   ts.agent.ID,
				"iteration":  iteration,
				"tool_count": len(normalizedToolCalls),
			})
		return ToolControlBreak
	}

	// allResponsesHandled=false and no pending steering: continue so coordinator
	// makes another LLM call. The tool result is in messages and the LLM will
	// return it as finalContent in the next iteration.
	//
	// Sliding TTL (seucaranguejo fork): tools used this round get a full TTL
	// again before the tick — only IDLE promoted tools decay. Without this, a
	// long task outlives its own tools mid-flight (TTL is a global counter
	// across all of the agent's sessions) and the turn dies the way
	// EnsureVisible describes.
	if selectedTool == "" {
		roundCalls := []providers.Message{{Role: "assistant", ToolCalls: exec.normalizedToolCalls}}
		if used := toolCallNamesFromMessages(roundCalls); len(used) > 0 {
			ts.agent.Tools.TouchTools(used, discoveryPromoteTTL(p.Cfg))
		}
	}
	ts.agent.Tools.TickTTL()
	logger.DebugCF("agent", "TTL tick after tool execution", map[string]any{
		"agent_id": ts.agent.ID, "iteration": iteration,
	})
	return ToolControlContinue
}

// skipToolCalls answers calls with content instead of running them, so the
// assistant message that requested them keeps a result for each.
func (al *AgentLoop) skipToolCalls(
	ctx context.Context,
	ts *turnState,
	calls []providers.ToolCall,
	reason, content string,
) []providers.Message {
	answered := make([]providers.Message, 0, len(calls))
	for _, tc := range calls {
		al.emitEvent(
			runtimeevents.KindAgentToolExecSkipped,
			ts.eventMeta("runTurn", "turn.tool.skipped"),
			ToolExecSkippedPayload{
				Tool:   tc.Name,
				Reason: reason,
			},
		)
		skippedMsg := providers.Message{
			Role:       "tool",
			Content:    content,
			ToolCallID: tc.ID,
		}
		answered = append(answered, skippedMsg)
		if !ts.opts.NoHistory {
			ts.appendHistoryMessage(skippedMsg)
			ts.recordPersistedMessage(skippedMsg)
		}
		// The channel opened the call's card from the tool_calls message;
		// it closes as failed. The structured web channels keep what they
		// had. (seucaranguejo fork — MST-957)
		if ts.toolEvents {
			al.publishToolResultEvent(ctx, ts, tc.ID, content, true)
		}
	}
	return answered
}

// brokenArgumentsReason explains, for the model, a call whose arguments the
// provider could not decode (they arrive as a lone "raw" string). Running it
// only earns a schema error ("missing required property") that does not say
// what went wrong, and the model writes the same oversized call again. The
// usual cause is the output cap: a whole file in one write_file plus long
// reasoning ran past max_tokens and the JSON was cut (a subagent spent 258 s on
// one such call in prod, 2026-10-09). The cap can also land before the first
// byte of the arguments, and the call then arrives with none at all.
func brokenArgumentsReason(
	registry *tools.ToolRegistry,
	tool string,
	args map[string]any,
	resp *providers.LLMResponse,
	maxTokens int,
) string {
	if len(args) == 0 {
		if responseHitOutputCap(resp, maxTokens) && toolRequiresArguments(registry, tool) {
			return cutOffArgumentsReason(tool, maxTokens)
		}
		return ""
	}
	if len(args) != 1 {
		return ""
	}
	if _, ok := args["raw"].(string); !ok || toolDeclaresRawArgument(registry, tool) {
		return ""
	}
	if responseHitOutputCap(resp, maxTokens) {
		return cutOffArgumentsReason(tool, maxTokens)
	}
	return fmt.Sprintf("The arguments of this %s call were not valid JSON, so it was not run. Call it again "+
		"with complete JSON arguments.", tool)
}

func cutOffArgumentsReason(tool string, maxTokens int) string {
	return fmt.Sprintf("The arguments of this %s call were cut off at your output limit (%d tokens), so it "+
		"was not run. Split large content across several calls (write the first part, then append or patch "+
		"the rest) and keep your reasoning short before calls that carry a lot of content.", tool, maxTokens)
}

func responseHitOutputCap(resp *providers.LLMResponse, maxTokens int) bool {
	if resp == nil {
		return false
	}
	switch resp.FinishReason {
	case "length", "truncated":
		return true
	}
	return maxTokens > 0 && responseCompletionTokens(resp) >= maxTokens
}

// toolRequiresArguments reports whether the tool's schema lists a required
// argument, so a call that carries none cannot be a complete one.
func toolRequiresArguments(registry *tools.ToolRegistry, name string) bool {
	tool, ok := registry.GetRegistered(name)
	if !ok {
		return false
	}
	switch required := tool.Parameters()["required"].(type) {
	case []string:
		return len(required) > 0
	case []any:
		return len(required) > 0
	}
	return false
}

// toolDeclaresRawArgument reports whether the tool really takes an argument
// named "raw", in which case {"raw": "..."} is a legitimate call.
func toolDeclaresRawArgument(registry *tools.ToolRegistry, name string) bool {
	tool, ok := registry.GetRegistered(name)
	if !ok {
		return false
	}
	props, _ := tool.Parameters()["properties"].(map[string]any)
	_, declared := props["raw"]
	return declared
}

// startStep tells a sub-turn's recorder (spawnSubTurn) that a tool call started,
// with the arguments the web would show for it, and returns what ends the step.
// (seucaranguejo fork)
func (ts *turnState) startStep(tc providers.ToolCall, maxArgsLen int) func(failed bool) {
	visible := utils.BuildVisibleToolCalls([]providers.ToolCall{tc}, maxArgsLen)
	if ts.onStep == nil || len(visible) == 0 || visible[0].Function == nil {
		return func(bool) {}
	}
	return ts.onStep(tools.SubTurnStep{Name: visible[0].Function.Name, Arguments: visible[0].Function.Arguments})
}

// ephemeralMediaNote replaces, in the session history, the media a tool showed the model only in its turn.
const ephemeralMediaNote = "[The image from this result was shown only in this turn and is no longer available; " +
	"call the tool again to see it.]"

// persistableToolMessage is the copy of a tool result the session keeps: without ephemeral media,
// with a note in its place so a later call (or a context-overflow retry) knows to call the tool again.
// (seucaranguejo fork)
func persistableToolMessage(msg providers.Message, ephemeral bool) providers.Message {
	if !ephemeral || len(msg.Media) == 0 {
		return msg
	}
	msg.Media = nil
	msg.Content = strings.TrimSpace(msg.Content + "\n" + ephemeralMediaNote)
	return msg
}
