package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/constants"
	"github.com/sipeed/picoclaw/pkg/cron"
	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
	"github.com/sipeed/picoclaw/pkg/turnresult"
	"github.com/sipeed/picoclaw/pkg/utils"
)

// JobExecutor is the interface for executing cron jobs through the agent
type JobExecutor interface {
	ProcessDirectWithChannel(ctx context.Context, content, sessionKey, channel, chatID string) (string, error)
	// PublishResponseIfNeeded sends response to the outbound bus only when the
	// agent did not already deliver content through the message tool in this round.
	PublishResponseIfNeeded(ctx context.Context, channel, chatID, sessionKey, response string)
}

type resultJobExecutor interface {
	ProcessDirectWithResult(ctx context.Context, request turnresult.Request) (turnresult.Result, error)
}

// ExternalDelivery is something delivered to a chat outside a turn's own
// sends: the output a command job published, or what a script sent through the
// chat's API. (seucaranguejo fork — see agent/delivery_mirror.go)
type ExternalDelivery struct {
	// Origin is the session of the run behind it.
	Origin string
	// TurnID is the turn whose exec ran the script, when there is one: while
	// it is live, that turn writes the send after the tool round it came from.
	TurnID  string
	Channel string
	ChatID  string
	Text    string
}

// deliveryMirrorer is the executor's delivery mirror (agent.AgentLoop), for
// output a command job publishes without going through a turn.
type deliveryMirrorer interface {
	MirrorDelivery(delivery ExternalDelivery)
}

// toolFeedbackDismisser takes a chat's tool-feedback message out
// (agent.AgentLoop). The run's final outbound is what closes that message; a
// run that delivers nothing has none. (seucaranguejo fork — MST-795)
type toolFeedbackDismisser interface {
	DismissToolFeedback(ctx context.Context, channel, chatID string)
}

// toolDeliveryReporter reports whether a tool of a run delivered something to
// the chat: a message tool send, or a tool's output put in the chat on its own,
// such as send_file's file (agent.AgentLoop). (seucaranguejo fork)
type toolDeliveryReporter interface {
	DeliveredByTool(sessionKey string) bool
}

// undeliveredReporter reports the messages a run sent with the message tool
// that did not go out (agent.AgentLoop). (seucaranguejo fork)
type undeliveredReporter interface {
	TakeUndelivered(sessionKey string) error
}

// maxMirroredCommandOutput bounds what a command job's run adds to the chat's
// conversation: a job every few minutes with a long stdout would otherwise grow
// the history by that much on every run. It is one Telegram message.
const maxMirroredCommandOutput = 4096

func mirroredCommandOutput(output string) string {
	runes := []rune(output)
	if len(runes) <= maxMirroredCommandOutput {
		return output
	}
	return string(runes[:maxMirroredCommandOutput]) + "\n[output truncated in this conversation]"
}

// JobAccessPolicy lets a remote turn reach a job created in another chat.
//
// The built-in rule pairs a job with the channel/chat_id that created it, which
// assumes chat_id names the conversation. An embedder whose chat_id is not
// stable (one id per request, for instance) but who knows the turn speaks for
// the owner can widen access here. It never bypasses the command allowance and
// is never asked about jobs without a remote chat (empty or internal channel):
// those run on an internal channel, so editing one would lend the turn internal
// privileges. It runs between reading a job and writing it back, so it must be
// fast and must not block.
type JobAccessPolicy func(ctx context.Context, job *cron.CronJob) bool

// CronTool provides scheduling capabilities for the agent
type CronTool struct {
	cronService           *cron.CronService
	executor              JobExecutor
	msgBus                *bus.MessageBus
	execTool              *ExecTool
	allowCommand          bool
	execEnabled           bool
	commandAllowedRemotes []string
	accessPolicy          JobAccessPolicy
}

// NewCronTool creates a new CronTool
// execTimeout: 0 means no timeout, >0 sets the timeout duration
func NewCronTool(
	cronService *cron.CronService, executor JobExecutor, msgBus *bus.MessageBus, workspace string, restrict bool,
	execTimeout time.Duration, config *config.Config,
) (*CronTool, error) {
	allowCommand := true
	execEnabled := true
	var commandAllowedRemotes []string
	if config != nil {
		allowCommand = config.Tools.Cron.AllowCommand
		execEnabled = config.Tools.Exec.Enabled
		commandAllowedRemotes = config.Tools.Cron.CommandAllowedRemotes
	}

	var execTool *ExecTool
	if execEnabled {
		var err error
		execTool, err = NewExecToolWithConfig(workspace, restrict, config)
		if err != nil {
			return nil, fmt.Errorf("unable to configure exec tool: %w", err)
		}
	}

	if execTool != nil {
		execTool.SetTimeout(execTimeout)
		execTool.SetStrictExitStatus(true)
	}
	return &CronTool{
		cronService:           cronService,
		executor:              executor,
		msgBus:                msgBus,
		execTool:              execTool,
		allowCommand:          allowCommand,
		execEnabled:           execEnabled,
		commandAllowedRemotes: commandAllowedRemotes,
	}, nil
}

// SetJobAccessPolicy installs policy (nil restores the built-in rule). Call it
// while wiring, before the tool serves turns: the field is read unguarded.
func (t *CronTool) SetJobAccessPolicy(policy JobAccessPolicy) {
	t.accessPolicy = policy
}

// Name returns the tool name
func (t *CronTool) Name() string {
	return "cron"
}

// Description returns the tool description
func (t *CronTool) Description() string {
	description := `Schedule, inspect, and update reminders, tasks, or system commands. 
IMPORTANT: When user asks to be reminded or scheduled, you MUST call this tool. 
Use 'at_seconds' for one-time reminders (e.g., 'remind me in 10 minutes' → at_seconds=600). 
Use 'every_seconds' ONLY for recurring tasks (e.g., 'every 2 hours' → every_seconds=7200). 
Use 'cron_expr' for complex recurring schedules.
Use 'command' to execute shell commands directly. A command job delivers only when the command prints something: a check that finds nothing prints nothing, and the run sends no message and no alert.
When the user wants to hear only when something happens (a price drops below a value, a slot opens), set 'notify_when' to that condition; the runs where it does not hold end silently.
To CHANGE what a recurring job does, use 'list' then 'get' to find its id.
Recurring jobs may keep a reproducible script at scripts/<id>/run.sh — read/edit that script to change the behavior.`
	if minimum := t.cronService.MinInterval(); minimum > 0 {
		description += fmt.Sprintf("\nRecurring jobs must run at least %g minutes apart: every_seconds of %d or more, "+
			"and no two runs of a cron_expr closer than that. Do not offer the user a shorter interval.",
			minimum.Minutes(), int64(minimum/time.Second))
	}
	if limit := t.cronService.MaxRunsPerDay(); limit > 0 {
		description += fmt.Sprintf("\nAll recurring automations together may run at most %d times a day; "+
			"a schedule that would pass that is refused.", limit)
		description += "\n'list' shows the runs a day in use and what each job takes. A job 'paused by the daily limit' " +
			"was paused by the platform, not the user: tell the user. Resume it only with the user's agreement, and " +
			"only once its runs a day fit what is left, slowing down or removing another job if they do not."
	}
	return description
}

// Parameters returns the tool parameters schema
func (t *CronTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"add", "list", "get", "update", "remove", "enable", "disable"},
				"description": "Action to perform. Use 'get' before editing and 'update' to change existing jobs without losing their payload. Remote channels may be limited to the jobs of the current chat.",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "Job display name. For add, provide a concise topic (2-6 words) in the user's language, e.g. 'Resumo diário de notícias'. Do not prefix it with 'Rodada da automação' or describe the scheduled run. Omit only when the task message already is a concise name.",
			},
			"message": map[string]any{
				"type":        "string",
				"description": "The reminder/task message to display when triggered. If 'command' is used, this describes what the command does.",
			},
			"command": map[string]any{
				"type":        "string",
				"description": "Optional: Shell command to execute directly (e.g., 'df -h'). If set, the agent will run this command and report output instead of just showing the message. For update, omit to preserve the command or pass an empty string to clear it.",
			},
			"notify_when": map[string]any{
				"type":        "string",
				"description": "Optional condition, in the user's words, that a run's result must meet to be delivered, e.g. 'passagem GRU-LIS abaixo de R$ 3.000'. Runs where it does not hold deliver nothing: no message, no alert. Not for 'command' jobs: their command prints nothing when there is nothing to deliver. For update, omit to keep it or pass an empty string to clear it.",
			},
			"command_confirm": map[string]any{
				"type":        "boolean",
				"description": "Optional explicit confirmation flag for scheduling a shell command. Command execution must also be enabled via tools.cron.allow_command.",
			},
			"at_seconds": map[string]any{
				"type":        "integer",
				"description": "One-time reminder: seconds from now when to trigger (e.g., 600 for 10 minutes later). Use this for one-time reminders like 'remind me in 10 minutes'.",
			},
			"every_seconds": map[string]any{
				"type":        "integer",
				"description": "Recurring interval in seconds (e.g., 3600 for every hour). Use this ONLY for recurring tasks like 'every 2 hours' or 'daily reminder'.",
			},
			"cron_expr": map[string]any{
				"type":        "string",
				"description": "Cron expression for complex recurring schedules (e.g., '0 9 * * *' for daily at 9am). Use this for complex recurring schedules.",
			},
			"job_id": map[string]any{
				"type":        "string",
				"description": "Job ID (for get/update/remove/enable/disable)",
			},
			"connectors": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"maxItems":    cron.MaxConnectors,
				"description": "Canonical connector IDs this task uses. Record only: it neither grants nor removes access. For update, omit to keep the list, pass [] to clear it, or pass a list to replace it.",
			},
		},
		"required": []string{"action"},
	}
}

// Execute runs the tool with the given arguments
func (t *CronTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	action, ok := args["action"].(string)
	if !ok {
		return ErrorResult("action is required")
	}

	switch action {
	case "add":
		return t.addJob(ctx, args)
	case "list":
		return t.listJobs(ctx)
	case "get":
		return t.getJob(ctx, args)
	case "update":
		return t.updateJob(ctx, args)
	case "remove":
		return t.removeJob(ctx, args)
	case "enable":
		return t.enableJob(ctx, args, true)
	case "disable":
		return t.enableJob(ctx, args, false)
	default:
		return ErrorResult(fmt.Sprintf("unknown action: %s", action))
	}
}

func (t *CronTool) addJob(ctx context.Context, args map[string]any) *ToolResult {
	channel := ToolChannel(ctx)
	chatID := ToolChatID(ctx)

	if channel == "" || chatID == "" {
		return ErrorResult("no session context (channel/chat_id not set). Use this tool in an active conversation.")
	}

	message, ok := args["message"].(string)
	if !ok || message == "" {
		return ErrorResult("message is required for add")
	}
	name, _, nameErr := optionalNonEmptyString(args, "name")
	if nameErr != nil {
		return nameErr
	}

	var schedule cron.CronSchedule

	// Check for at_seconds (one-time), every_seconds (recurring), or cron_expr
	atSeconds, hasAt := args["at_seconds"].(float64)
	everySeconds, hasEvery := args["every_seconds"].(float64)
	cronExpr, hasCron := args["cron_expr"].(string)

	// Fix: type assertions return true for zero values, need additional validity checks
	// This prevents LLMs that fill unused optional parameters with defaults (0) from triggering wrong type
	hasAt = hasAt && atSeconds > 0
	hasEvery = hasEvery && everySeconds > 0
	hasCron = hasCron && cronExpr != ""

	// Priority: at_seconds > every_seconds > cron_expr
	if hasAt {
		atMS := time.Now().UnixMilli() + int64(atSeconds)*1000
		schedule = cron.CronSchedule{
			Kind: "at",
			AtMS: &atMS,
		}
	} else if hasEvery {
		everyMS := int64(everySeconds) * 1000
		schedule = cron.CronSchedule{
			Kind:    "every",
			EveryMS: &everyMS,
		}
	} else if hasCron {
		schedule = cron.CronSchedule{
			Kind: "cron",
			Expr: cronExpr,
		}
	} else {
		return ErrorResult("one of at_seconds, every_seconds, or cron_expr is required")
	}

	// GHSA-pv8c-p6jf-3fpp: command scheduling requires internal channel. When
	// allow_command is disabled, explicit confirmation is required as an override.
	// Non-command reminders remain open to all channels.
	command, _ := args["command"].(string)
	commandConfirm, _ := args["command_confirm"].(bool)
	if command != "" {
		if !t.execEnabled {
			return ErrorResult("command execution is disabled")
		}
		if !constants.IsInternalChannel(channel) && !isCommandAllowedRemote(channel, chatID, t.commandAllowedRemotes) {
			return ErrorResult(
				"scheduling command execution is restricted to internal channels or configured remote channels",
			)
		}
		if !t.allowCommand && !commandConfirm {
			return ErrorResult("command_confirm=true is required when allow_command is disabled")
		}
	}

	// Validate before creating: an error after AddJob makes the agent retry and duplicate the job.
	connectors, _, errResult := connectorsPatch(args)
	if errResult != nil {
		return errResult
	}
	notifyWhen, _, errResult := optionalString(args, "notify_when")
	if errResult != nil {
		return errResult
	}
	if denied := conditionOnCommand(notifyWhen, command); denied != nil {
		return denied
	}

	// One save: a second one could fail unseen, or write back a stale NextRunAtMS
	// after the scheduler already claimed a job that was due at once. Model and the
	// origin fields stay empty on purpose: only the platform sets them, never the agent.
	job, err := t.cronService.AddJobWithPayload(
		utils.AutomationName(name, message),
		schedule,
		cron.CronPayload{
			Kind:       "agent_turn",
			Message:    message,
			Command:    command,
			Channel:    channel,
			To:         chatID,
			Model:      "",
			LoopSlug:   "",
			RoundKind:  "",
			GoalID:     "",
			Connectors: connectors,
			NotifyWhen: strings.TrimSpace(notifyWhen),
		},
	)
	if err != nil {
		return ErrorResult(fmt.Sprintf("Error adding job: %v", err))
	}

	return SilentResult(fmt.Sprintf("Cron job added: %s (id: %s)", job.Name, job.ID))
}

func (t *CronTool) listJobs(ctx context.Context) *ToolResult {
	// Paused jobs are listed too: hidden, a job disabled in one turn could not be
	// found to re-enable in the next, and the agent added a new one instead.
	jobs := t.cronService.ListJobs(true)

	var accessibleJobs []cron.CronJob
	for _, job := range jobs {
		if t.canAccessJob(ctx, &job) {
			accessibleJobs = append(accessibleJobs, job)
		}
	}
	jobs = accessibleJobs

	// The cap counts every chat's jobs, so the budget shows even where none is visible.
	var budget string
	limit := t.cronService.MaxRunsPerDay()
	if limit > 0 {
		budget = fmt.Sprintf("Runs a day in use: %d of %d.\n", t.cronService.RunsPerDayInUse(), limit)
	}
	if len(jobs) == 0 {
		return SilentResult(budget + "No scheduled jobs")
	}

	var result strings.Builder
	result.WriteString("Scheduled jobs:\n")
	result.WriteString(budget)
	for _, j := range jobs {
		scheduleInfo := jobScheduleText(j.Schedule)
		switch runs := t.cronService.RunsPerDay(j); {
		case runs > limit:
			scheduleInfo += fmt.Sprintf(", more than %d runs a day", limit) // counting stops past the cap
		case runs > 0:
			scheduleInfo += fmt.Sprintf(", %d runs a day", runs)
		}
		switch {
		case !j.Enabled && j.State.PausedBy == cron.PausedByDailyLimit:
			scheduleInfo += ", paused by the daily limit"
		case !j.Enabled:
			scheduleInfo += ", disabled"
		}
		if j.State.SlowedFrom != nil {
			scheduleInfo += fmt.Sprintf(
				", slowed from %s to the minimum interval",
				jobScheduleText(*j.State.SlowedFrom),
			)
		}
		result.WriteString(fmt.Sprintf("- %s (id: %s, %s)\n", j.Name, j.ID, scheduleInfo))
	}

	return SilentResult(result.String())
}

func jobScheduleText(schedule cron.CronSchedule) string {
	switch {
	case schedule.Kind == "every" && schedule.EveryMS != nil:
		return fmt.Sprintf("every %ds", *schedule.EveryMS/1000)
	case schedule.Kind == "cron":
		return schedule.Expr
	case schedule.Kind == "at":
		return "one-time"
	}
	return "unknown"
}

// Agents refused here used to add a replacement job, leaving the original
// running and charging for both.
func inaccessibleJobResult(jobID string) *ToolResult {
	return ErrorResult(fmt.Sprintf("Job %s is not accessible from this channel. Do not add a replacement: "+
		"if the original is enabled, it keeps running.", jobID))
}

func (t *CronTool) getJob(ctx context.Context, args map[string]any) *ToolResult {
	jobID, errResult := requiredCronJobID(args, "get")
	if errResult != nil {
		return errResult
	}

	job, ok := t.cronService.GetJob(jobID)
	if !ok {
		return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
	}
	if !t.canAccessJob(ctx, job) {
		return inaccessibleJobResult(jobID)
	}

	return SilentResult(formatCronJobJSONWithScript(job))
}

// formatCronJobJSONWithScript serializes a job PLUS the location of its
// reproducible script. The scripts/<id>/ convention is otherwise only stated in
// the scheduled-run wrapper, so a normal chat session ("change my daily report
// cron") couldn't find the script — the folder is named by the opaque id. This
// surfaces it as a first-class field so the agent can read/edit
// scripts/<id>/run.sh to change what the job does. Stays valid JSON (extra
// field is ignored by CronJob unmarshalers).
func formatCronJobJSONWithScript(job *cron.CronJob) string {
	view := struct {
		*cron.CronJob
		ReproducibleScriptPath string `json:"reproducible_script_path"`
	}{
		CronJob:                job,
		ReproducibleScriptPath: fmt.Sprintf("scripts/%s/run.sh", job.ID),
	}
	data, err := json.Marshal(view)
	if err != nil {
		return formatCronJobJSON(job)
	}
	return string(data)
}

func (t *CronTool) updateJob(ctx context.Context, args map[string]any) *ToolResult {
	jobID, errResult := requiredCronJobID(args, "update")
	if errResult != nil {
		return errResult
	}

	job, ok := t.cronService.GetJob(jobID)
	if !ok {
		return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
	}
	if !t.canAccessJob(ctx, job) {
		return inaccessibleJobResult(jobID)
	}

	patches := 0

	name, namePresent, nameErr := optionalNonEmptyString(args, "name")
	if nameErr != nil {
		return nameErr
	}
	if namePresent {
		job.Name = name
		patches++
	}

	message, messagePresent, messageErr := optionalNonEmptyString(args, "message")
	if messageErr != nil {
		return messageErr
	}
	if messagePresent {
		job.Payload.Message = message
		patches++
	}

	schedule, hasSchedule, errResult := schedulePatch(args)
	if errResult != nil {
		return errResult
	}
	if hasSchedule {
		job.Schedule = schedule
		job.DeleteAfterRun = schedule.Kind == "at"
		patches++
	}

	command, commandPresent, errResult := optionalString(args, "command")
	if errResult != nil {
		return errResult
	}
	if commandPresent {
		if denied := t.validateCommandMutation(ctx, args); denied != nil {
			return denied
		}
		job.Payload.Command = command
		patches++
	}

	connectors, connectorsPresent, errResult := connectorsPatch(args)
	if errResult != nil {
		return errResult
	}
	if connectorsPresent {
		job.Payload.Connectors = connectors
		patches++
	}

	notifyWhen, notifyWhenPresent, errResult := optionalString(args, "notify_when")
	if errResult != nil {
		return errResult
	}
	if notifyWhenPresent {
		job.Payload.NotifyWhen = strings.TrimSpace(notifyWhen)
		patches++
	}

	if patches == 0 {
		return ErrorResult("at least one update field is required")
	}
	if denied := conditionOnCommand(job.Payload.NotifyWhen, job.Payload.Command); denied != nil {
		return denied
	}

	if err := t.cronService.UpdateJob(job); err != nil {
		return ErrorResult(fmt.Sprintf("Error updating job: %v", err))
	}

	updated, _ := t.cronService.GetJob(jobID)
	return SilentResult(fmt.Sprintf("Cron job updated:\n%s", formatCronJobJSON(updated)))
}

func (t *CronTool) removeJob(ctx context.Context, args map[string]any) *ToolResult {
	jobID, ok := args["job_id"].(string)
	if !ok || jobID == "" {
		return ErrorResult("job_id is required for remove")
	}

	job, ok := t.cronService.GetJob(jobID)
	if !ok {
		return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
	}
	if !t.canAccessJob(ctx, job) {
		return inaccessibleJobResult(jobID)
	}

	removed, err := t.cronService.RemoveJob(jobID)
	if err != nil {
		return ErrorResult(fmt.Sprintf("Error removing job: %v", err))
	}
	if removed {
		return SilentResult(fmt.Sprintf("Cron job removed: %s", jobID))
	}
	return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
}

// conditionOnCommand refuses a notify_when on a command job: no model reads a
// command job's output, so the condition would never be checked.
func conditionOnCommand(notifyWhen, command string) *ToolResult {
	if strings.TrimSpace(notifyWhen) == "" || command == "" {
		return nil
	}
	return ErrorResult("notify_when does not apply to a command job: make the command print nothing " +
		"when the condition does not hold, and the run delivers nothing")
}

func requiredCronJobID(args map[string]any, action string) (string, *ToolResult) {
	jobID, ok := args["job_id"].(string)
	if !ok || jobID == "" {
		return "", ErrorResult(fmt.Sprintf("job_id is required for %s", action))
	}
	return jobID, nil
}

func optionalNonEmptyString(args map[string]any, key string) (string, bool, *ToolResult) {
	_, present := args[key]
	if !present {
		return "", false, nil
	}
	text, _, errResult := optionalString(args, key)
	if errResult != nil {
		return "", false, errResult
	}
	if strings.TrimSpace(text) == "" {
		return "", false, ErrorResult(fmt.Sprintf("%s cannot be empty", key))
	}
	return text, true, nil
}

func optionalString(args map[string]any, key string) (string, bool, *ToolResult) {
	value, present := args[key]
	if !present {
		return "", false, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", false, ErrorResult(fmt.Sprintf("%s must be a string", key))
	}
	return text, true, nil
}

func connectorsPatch(args map[string]any) ([]string, bool, *ToolResult) {
	value, present := args["connectors"]
	if !present {
		return nil, false, nil
	}
	values, ok := value.([]any)
	if !ok {
		return nil, false, ErrorResult("connectors must be an array of strings")
	}
	names := make([]string, 0, len(values))
	for _, item := range values {
		name, ok := item.(string)
		if !ok {
			return nil, false, ErrorResult("connectors must be an array of strings")
		}
		names = append(names, name)
	}
	connectors, err := cron.NormalizeConnectors(names)
	if err != nil {
		return nil, false, ErrorResult(err.Error())
	}
	return connectors, true, nil
}

func schedulePatch(args map[string]any) (cron.CronSchedule, bool, *ToolResult) {
	var schedule cron.CronSchedule
	patches := 0

	if _, present := args["at_seconds"]; present {
		seconds, errResult := positiveSeconds(args, "at_seconds")
		if errResult != nil {
			return cron.CronSchedule{}, false, errResult
		}
		atMS := time.Now().UnixMilli() + seconds*1000
		schedule = cron.CronSchedule{Kind: "at", AtMS: &atMS}
		patches++
	}

	if _, present := args["every_seconds"]; present {
		seconds, errResult := positiveSeconds(args, "every_seconds")
		if errResult != nil {
			return cron.CronSchedule{}, false, errResult
		}
		everyMS := seconds * 1000
		schedule = cron.CronSchedule{Kind: "every", EveryMS: &everyMS}
		patches++
	}

	if _, present := args["cron_expr"]; present {
		cronExpr, ok := args["cron_expr"].(string)
		if !ok {
			return cron.CronSchedule{}, false, ErrorResult("cron_expr must be a string")
		}
		if strings.TrimSpace(cronExpr) == "" {
			return cron.CronSchedule{}, false, ErrorResult("cron_expr cannot be empty")
		}
		schedule = cron.CronSchedule{Kind: "cron", Expr: cronExpr}
		patches++
	}

	if patches > 1 {
		return cron.CronSchedule{}, false, ErrorResult("only one of at_seconds, every_seconds, or cron_expr can be set")
	}
	return schedule, patches == 1, nil
}

func positiveSeconds(args map[string]any, key string) (int64, *ToolResult) {
	value := args[key]
	var seconds int64
	switch v := value.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, ErrorResult(fmt.Sprintf("%s must be a positive integer", key))
		}
		seconds = int64(v)
	case int:
		seconds = int64(v)
	case int64:
		seconds = v
	default:
		return 0, ErrorResult(fmt.Sprintf("%s must be a positive integer", key))
	}
	if seconds <= 0 {
		return 0, ErrorResult(fmt.Sprintf("%s must be a positive integer", key))
	}
	return seconds, nil
}

func (t *CronTool) validateCommandMutation(ctx context.Context, args map[string]any) *ToolResult {
	channel := ToolChannel(ctx)
	chatID := ToolChatID(ctx)
	if !t.execEnabled {
		return ErrorResult("command execution is disabled")
	}
	if !constants.IsInternalChannel(channel) && !isCommandAllowedRemote(channel, chatID, t.commandAllowedRemotes) {
		return ErrorResult(
			"updating command execution is restricted to internal channels or configured remote channels",
		)
	}
	commandConfirm, _ := args["command_confirm"].(bool)
	if !t.allowCommand && !commandConfirm {
		return ErrorResult("command_confirm=true is required when allow_command is disabled")
	}
	return nil
}

func isCommandAllowedRemote(channel, chatID string, allowed []string) bool {
	if channel == "" {
		return false
	}

	target := channel
	if chatID != "" {
		target = channel + ":" + chatID
	}

	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == "*" || entry == channel || entry == target {
			return true
		}
	}

	return false
}

func (t *CronTool) canAccessJob(ctx context.Context, job *cron.CronJob) bool {
	channel := ToolChannel(ctx)
	if constants.IsInternalChannel(channel) {
		return true
	}

	chatID := ToolChatID(ctx)
	if channel == "" || chatID == "" {
		return false
	}
	sameChat := job.Payload.Channel == channel && job.Payload.To == chatID
	if !sameChat && !t.policyGrants(ctx, job) {
		return false
	}
	if job.Payload.Command != "" {
		return isCommandAllowedRemote(channel, chatID, t.commandAllowedRemotes)
	}
	return true
}

func (t *CronTool) policyGrants(ctx context.Context, job *cron.CronJob) bool {
	owner := job.Payload.Channel
	if t.accessPolicy == nil || owner == "" || constants.IsInternalChannel(owner) {
		return false
	}
	return t.accessPolicy(ctx, job)
}

func formatCronJobJSON(job *cron.CronJob) string {
	data, err := json.Marshal(job)
	if err != nil {
		return fmt.Sprintf("%+v", *job)
	}
	return string(data)
}

func (t *CronTool) enableJob(ctx context.Context, args map[string]any, enable bool) *ToolResult {
	jobID, ok := args["job_id"].(string)
	if !ok || jobID == "" {
		return ErrorResult("job_id is required for enable/disable")
	}

	job, ok := t.cronService.GetJob(jobID)
	if !ok {
		return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
	}
	if !t.canAccessJob(ctx, job) {
		return inaccessibleJobResult(jobID)
	}

	updatedJob, err := t.cronService.EnableJob(jobID, enable)
	if err != nil {
		return ErrorResult(fmt.Sprintf("Error updating job: %v", err))
	}
	if updatedJob == nil {
		return ErrorResult(fmt.Sprintf("Job %s not found", jobID))
	}

	status := "enabled"
	if !enable {
		status = "disabled"
	}
	return SilentResult(fmt.Sprintf("Cron job '%s' %s", updatedJob.Name, status))
}

// ExecuteJob executes a cron job through the agent
func (t *CronTool) ExecuteJob(ctx context.Context, job *cron.CronJob) string {
	_, err := t.ExecuteJobWithResult(
		ctx,
		cron.Execution{Progress: nil, RunID: uuid.NewString(), Trigger: cron.Scheduled, Job: job},
	)
	if err != nil && job.Payload.Command == "" {
		return fmt.Sprintf("Error: %v", err)
	}
	return "ok"
}

func (t *CronTool) ExecuteJobWithResult(ctx context.Context, execution cron.Execution) (turnresult.Result, error) {
	job := execution.Job
	if job == nil || uuid.Validate(execution.RunID) != nil {
		err := errors.New("invalid cron execution identity")
		return turnresult.Failure(err), err
	}
	if _, restricted := ExecutionPolicySkills(ctx); restricted && job.Payload.Command != "" {
		err := errors.New("restricted automation cannot execute a raw command or script")
		return turnresult.Failure(err), err
	}
	// Get channel/chatID from job payload
	channel := job.Payload.Channel
	chatID := job.Payload.To

	// Default values if not set
	if channel == "" {
		channel = "cli"
	}
	if chatID == "" {
		chatID = "direct"
	}

	sessionKey := fmt.Sprintf("agent:cron-%s-%s", job.ID, execution.RunID)
	// A job with a fixed Model runs on agents.defaults.cron_model. The pipeline
	// reads the intent off the session-key prefix (the only per-turn signal it
	// already has), so encode it here. Keep "agent:cronmodel-" in sync with
	// agent.CronModelSessionPrefix.
	if strings.TrimSpace(job.Payload.Model) != "" {
		sessionKey = fmt.Sprintf("agent:cronmodel-%s-%s", job.ID, execution.RunID)
	}

	// Execute command if present
	if job.Payload.Command != "" {
		if !t.execEnabled || t.execTool == nil {
			output := "Error executing scheduled command: command execution is disabled"
			pubCtx, pubCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer pubCancel()
			t.msgBus.PublishOutbound(pubCtx, bus.OutboundMessage{
				Context: bus.NewOutboundContext(channel, chatID, ""),
				Content: output,
			})
			err := errors.New("scheduled command execution disabled")
			return turnresult.Failure(err), err
		}

		args := map[string]any{
			"action":    "run",
			"command":   job.Payload.Command,
			"__channel": channel,
			"__chat_id": chatID,
		}

		// The run's session key reaches the command like a turn's reaches its
		// exec calls, so what the command delivers on its own (a script posting
		// to the chat's API) is traced back to this run.
		result := t.execTool.Execute(WithToolSessionContext(ctx, "", sessionKey, nil), args)
		if !result.IsError && result.NoOutput && ctx.Err() == nil {
			// A command that printed nothing has nothing to deliver: no message
			// saying so, and no alert. (seucaranguejo fork)
			logger.InfoCF("cron", "Automation run had nothing to deliver",
				map[string]any{"job_id": job.ID, "session_key": sessionKey, "channel": channel})
			return turnresult.Result{Status: turnresult.Completed, Content: "", Silent: true}, nil
		}
		// A command the tool refused has only ForLLM.
		shown := cmp.Or(result.ForUser, result.ForLLM)
		var output string
		if result.IsError {
			output = fmt.Sprintf("Error executing scheduled command: %s", shown)
		} else {
			output = fmt.Sprintf("Scheduled command '%s' executed:\n%s", job.Payload.Command, shown)
		}

		pubCtx, pubCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer pubCancel()
		err := t.msgBus.PublishOutbound(pubCtx, bus.OutboundMessage{
			Context: bus.NewOutboundContext(channel, chatID, ""),
			Content: output,
		})
		// The output reached the chat, so the chat's conversation keeps it, as
		// it keeps a turn's final response. An error notice does not: it would
		// poison the conversation the way an error response would.
		if mirrorer, ok := t.executor.(deliveryMirrorer); ok && err == nil && !result.IsError {
			mirrorer.MirrorDelivery(ExternalDelivery{
				Origin:  sessionKey,
				Channel: channel,
				ChatID:  chatID,
				Text:    mirroredCommandOutput(output),
			})
		}
		if ctx.Err() != nil {
			return turnresult.Failure(ctx.Err()), ctx.Err()
		}
		if result.IsError {
			err := errors.New("scheduled command failed")
			return turnresult.Failure(err), err
		}
		return turnresult.Result{Status: turnresult.Completed, Content: ""}, nil
	}

	// System note prepended to EVERY scheduled run. Three purposes:
	//
	//  1. Anti-pollution: without it, agents dutifully log "nothing happened" to
	//     the daily notes on each tick — a 5-minute job wrote ~300 notes/day in
	//     production, and since the last 3 days of notes are injected into every
	//     prompt, cost compounds on itself. Job-level nudges proved insufficient
	//     (duplicated jobs bypass them), so the guidance is uniform here.
	//
	//  2. Reproducibility: a cron job re-derives the same task from scratch on
	//     every tick — expensive and non-deterministic. The note steers the agent
	//     to capture the task as a reusable script under scripts/<job.ID>/ on the
	//     first (setup) run and just execute it afterwards. job.ID is stable
	//     (job.Name is a mutable 30-char truncation), so the path is a durable
	//     per-job key the agent discovers by file existence.
	// Phrasing matters for cost: an earlier wording ("check whether run.sh
	// exists ... then run it") made agents spend an iteration on `test -f`,
	// another on `cat run.sh`, and only then execute — 4 LLM calls per tick
	// where 1-2 suffice, every 5 minutes, forever (observed in prod). The
	// instruction now IS the check: run it directly; only a failure reveals
	// the setup run.
	//
	//  3. Delivery: the final answer is the run's delivery. Told to "run
	//     silently", models narrated the silence ("Sem novidades.", "(No new
	//     listings — no message sent.)"), and that went out on every tick, to
	//     WhatsApp at a template's price. A run with nothing to deliver answers
	//     NO_REPLY, which AutomationDelivery takes out. The note keeps its first
	//     and last words: ethos's privacy export finds it by them.
	//     (seucaranguejo fork — MST-795)
	// The items start with "- ", not "•": the model copied the "•" into its
	// replies, and the web chat only renders "- " lines as a list.
	// (seucaranguejo fork — MST-1116)
	message := fmt.Sprintf("[Scheduled run of cron job %q]\n%s\n\n%s"+
		"(System note: this is a routine scheduled run.\n"+
		"- Reproducibility: in your FIRST tool call, execute `bash scripts/%s/run.sh` directly — do "+
		"NOT test for it, read it, or list directories first. If it runs, report only what changed "+
		"since last time. Only if it fails with \"No such file\" is this the setup run: build a "+
		"reproducible script there that captures this task end-to-end (except sending chat "+
		"messages: the script prints them and you send them with the message tool), then run it. Keep "+
		"state/watermarks (last-seen ids, offsets) in files under scripts/%s/ or state/.\n"+
		"- Delivery: your final answer is delivered to the user as this run's result. If this run has "+
		"nothing the user should receive (nothing new, nothing changed, nothing to report), your final "+
		"answer must be exactly "+noReplyToken+" and nothing else; do not write that there is nothing "+
		"new. Otherwise answer with the result itself and never mention "+noReplyToken+".\n"+
		"%s"+
		"- Notes: do NOT record routine runs in the daily notes. Only write a note when the run "+
		"produced a genuinely new fact the user would care about; never use the daily notes as a "+
		"state store.)",
		job.Name, job.Payload.Message, notifyCondition(job.Payload.NotifyWhen), job.ID, job.ID,
		notifyConditionNote(job.Payload.NotifyWhen))

	// A scheduled run is a task of its own; one a turn asked for stays in that turn's.
	if protocoltypes.TaskIDFromContext(ctx) == "" {
		kind := protocoltypes.TaskAutomation
		if job.Name == cron.MemoryRefreshJobName {
			kind = protocoltypes.TaskMemoryRefresh
		}
		ctx = protocoltypes.WithTaskID(ctx, protocoltypes.NewTraceID("task-"), kind)
	}

	// Call agent with the job message
	result, err := t.executePrompt(
		ctx,
		turnresult.Request{
			Media:      nil,
			Progress:   execution.Progress,
			Content:    message,
			SessionKey: sessionKey,
			Channel:    channel,
			ChatID:     chatID,
		},
	)
	var undelivered error
	if reporter, ok := t.executor.(undeliveredReporter); ok {
		undelivered = reporter.TakeUndelivered(sessionKey)
	}
	// Read even when the run failed: the executor keeps the record until then.
	deliveredByTool := t.deliveredByTool(sessionKey)
	if err != nil {
		return result, err
	}

	// The answer is the delivery: NO_REPLY is not delivered, the text around
	// it is. The status stays the turn's. (seucaranguejo fork — MST-795; the
	// gate is adapted from picoclaw#128)
	answer := result.Content
	delivery, mixed := AutomationDelivery(answer)
	switch {
	case delivery == "" && answer != "":
		logger.InfoCF("cron", "Automation run had nothing to deliver",
			map[string]any{"job_id": job.ID, "session_key": sessionKey, "channel": channel})
	case mixed:
		logger.WarnCF("cron", "Automation answer mixed NO_REPLY with text; delivering the text", map[string]any{
			"job_id":          job.ID,
			"channel":         channel,
			"answer_chars":    len(answer),
			"delivered_chars": len(delivery),
		})
	}
	result.Content = delivery
	// Silent only when the run said NO_REPLY and sent nothing else on its own:
	// a message sent with the message tool, or a file sent with send_file, is a
	// delivery too.
	result.Silent = result.Status == turnresult.Completed && delivery == "" && answer != "" &&
		!deliveredByTool
	if result.Content != "" {
		t.executor.PublishResponseIfNeeded(ctx, channel, chatID, sessionKey, result.Content)
	} else if dismisser, ok := t.executor.(toolFeedbackDismisser); ok {
		// No final outbound closes the chat's tool-feedback message, whose
		// animation would keep running and which the next reply would edit.
		// (seucaranguejo fork — MST-795)
		dismisser.DismissToolFeedback(ctx, channel, chatID)
	}
	// A message the run sent that did not go out fails the run, though its
	// answer reached the chat: the run did not deliver what it was asked to.
	// shortcut: only a later delivery of the same message (chat, text, number of
	// attachments) clears a failure, so a run that retried with reworded text or
	// under another channel name fails too; match more loosely if that turns out
	// common. (seucaranguejo fork)
	if undelivered != nil && result.Status == turnresult.Completed {
		logger.WarnCF("cron", "Automation run did not deliver a message it sent",
			map[string]any{"job_id": job.ID, "session_key": sessionKey, "error": undelivered.Error()})
		return turnresult.Result{Status: turnresult.Failed, Content: result.Content}, undelivered
	}
	return result, nil
}

// deliveredByTool reports whether a tool of the run of sessionKey delivered
// something to the chat. An executor that cannot tell counts as having
// delivered, so its runs are never silent.
func (t *CronTool) deliveredByTool(sessionKey string) bool {
	reporter, ok := t.executor.(toolDeliveryReporter)
	return !ok || reporter.DeliveredByTool(sessionKey)
}

// notifyCondition is the run's line with a job's notify_when, in the user's
// words. It stays outside the system note, whose size the privacy export
// bounds (ethos internal/privacy).
func notifyCondition(notifyWhen string) string {
	if notifyWhen == "" {
		return ""
	}
	return "Deliver only when: " + strconv.Quote(notifyWhen) + "\n\n"
}

// notifyConditionNote is the system note's item for a job with a notify_when.
// It overrides the Reproducibility item, by which what the script prints is
// sent with the message tool: a send would reach the chat, and keep the run
// from being silent, when the condition does not hold.
func notifyConditionNote(notifyWhen string) string {
	if notifyWhen == "" {
		return ""
	}
	return "- Condition: the user wants this run's result only when the \"Deliver only when\" condition " +
		"above holds. Keep the condition out of the script: the script prints what it found, not messages " +
		"to send, and you check the condition at every run, since the user may change it. When it does " +
		"not hold, there is nothing to deliver: send nothing with the message tool and answer exactly " +
		noReplyToken + ".\n"
}

func (t *CronTool) executePrompt(ctx context.Context, request turnresult.Request) (turnresult.Result, error) {
	if executor, ok := t.executor.(resultJobExecutor); ok {
		return executor.ProcessDirectWithResult(ctx, request)
	}
	if t.executor == nil {
		err := errors.New("cron executor unavailable")
		return turnresult.Failure(err), err
	}
	response, err := t.executor.ProcessDirectWithChannel(
		ctx,
		request.Content,
		request.SessionKey,
		request.Channel,
		request.ChatID,
	)
	if err != nil {
		return turnresult.Failure(err), err
	}
	return turnresult.Result{Status: turnresult.Indeterminate, Content: response}, nil
}
