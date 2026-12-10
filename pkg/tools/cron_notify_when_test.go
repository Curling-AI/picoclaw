package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/cron"
	"github.com/sipeed/picoclaw/pkg/turnresult"
)

func TestCronNotifyWhenIsKeptClearedAndRefusedOnCommands(t *testing.T) {
	tool := newTestCronTool(t)
	// An internal channel may schedule commands: the refusal must be the condition's.
	ctx := WithToolContext(context.Background(), "cli", "direct")
	added := tool.Execute(ctx, map[string]any{
		"action": "add", "name": "Passagem Lisboa", "message": "buscar passagem GRU-LIS em março",
		"every_seconds": float64(86_400), "notify_when": " abaixo de R$ 3.000 ",
	})
	if added.IsError {
		t.Fatalf("add: %s", added.ForLLM)
	}
	jobs := tool.cronService.ListJobs(true)
	if len(jobs) != 1 || jobs[0].Payload.NotifyWhen != "abaixo de R$ 3.000" {
		t.Fatalf("jobs = %+v, want the condition kept", jobs)
	}
	id := jobs[0].ID

	refused := tool.Execute(ctx, map[string]any{
		"action": "update", "job_id": id, "command": "echo x", "command_confirm": true,
	})
	if !refused.IsError || !strings.Contains(refused.ForLLM, "notify_when") {
		t.Fatalf("update with a command = %+v, want refused", refused)
	}
	cleared := tool.Execute(ctx, map[string]any{"action": "update", "job_id": id, "notify_when": ""})
	if job := parseCronJobResult(t, cleared); cleared.IsError || job.Payload.NotifyWhen != "" {
		t.Fatalf("update = %s, want the condition cleared", cleared.ForLLM)
	}

	before := len(tool.cronService.ListJobs(true))
	withCommand := tool.Execute(ctx, map[string]any{
		"action": "add", "message": "checar preço", "every_seconds": float64(86_400),
		"command": "./preco.sh", "command_confirm": true, "notify_when": "abaixo de R$ 3.000",
	})
	created := len(tool.cronService.ListJobs(true)) != before
	if !withCommand.IsError || !strings.Contains(withCommand.ForLLM, "notify_when") || created {
		t.Fatalf("add with a command = %+v, want refused before creating", withCommand)
	}
}

func TestAutomationRunNoteCarriesTheJobCondition(t *testing.T) {
	var executor typedJobExecutor
	executor.status, executor.response = turnresult.Completed, "NO_REPLY"
	tool := newTestCronToolWithExecutorAndConfig(t, &executor, config.DefaultConfig())
	var job cron.CronJob
	job.ID, job.Name = "job-condition", "Passagem Lisboa"
	job.Payload.Message = "buscar passagem GRU-LIS em março"
	job.Payload.NotifyWhen = "abaixo de R$ 3.000"
	run := cron.Execution{Progress: nil, RunID: uuid.NewString(), Trigger: cron.Scheduled, Job: &job}
	if _, err := tool.ExecuteJobWithResult(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	prompt := executor.request.Content
	note := strings.Index(prompt, "(System note:")
	condition := strings.Index(prompt, `Deliver only when: "abaixo de R$ 3.000"`)
	// The user's words stay out of the system note, whose size the privacy export bounds.
	if condition < 0 || condition > note || !strings.Contains(prompt[note:], "- Condition: ") {
		t.Fatalf("prompt lacks the condition before the note and its item in it:\n%s", prompt)
	}
	// ethos/internal/privacy/redact.go finds the note by its last words.
	if !strings.HasSuffix(prompt, "never use the daily notes as a state store.)") {
		t.Fatalf("prompt no longer ends where the privacy export looks for it:\n%s", prompt)
	}
	// The Reproducibility item has what the script prints sent with the message
	// tool; under a condition that does not hold, nothing is sent and the run
	// ends silent.
	item := prompt[note+strings.Index(prompt[note:], "- Condition: "):]
	item = item[:strings.Index(item, "\n")]
	if !strings.Contains(item, "send nothing with the message tool") ||
		!strings.Contains(item, "answer exactly NO_REPLY") {
		t.Fatalf("condition item does not keep the run from sending when it does not hold:\n%s", item)
	}
	// ethos/internal/privacy/redact.go redacts a note of up to 3000 bytes.
	if size := len(prompt) - note; size > 3000 {
		t.Fatalf("system note has %d bytes, more than the privacy export redacts", size)
	}
}
