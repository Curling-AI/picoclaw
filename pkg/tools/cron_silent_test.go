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

// sendingJobExecutor reports whether a tool of the run delivered something, as
// agent.AgentLoop does.
type sendingJobExecutor struct {
	typedJobExecutor
	sent bool
}

func (e *sendingJobExecutor) DeliveredByTool(string) bool { return e.sent }

// A run is silent, so the user gets no "completed" alert, only when it said
// NO_REPLY and delivered nothing else. (seucaranguejo fork)
func TestAutomationRunIsSilentOnlyWhenItDeliversNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status turnresult.Status
		answer string
		sent   bool
		silent bool
	}{
		{"nothing to deliver", turnresult.Completed, "NO_REPLY", false, true},
		{"delivered by a tool", turnresult.Completed, "NO_REPLY", true, false},
		{"news", turnresult.Completed, "Passagem GRU-LIS por R$ 2.890", false, false},
		{"token mixed with news", turnresult.Completed, "NO_REPLY\nPassagem por R$ 2.890", false, false},
		{"empty answer", turnresult.Completed, "", false, false},
		{"failed run", turnresult.Failed, "NO_REPLY", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var executor sendingJobExecutor
			executor.status, executor.response, executor.sent = tc.status, tc.answer, tc.sent
			if got := runAutomationOn(t, &executor); got.Silent != tc.silent {
				t.Fatalf("result = %+v, want silent %v", got, tc.silent)
			}
		})
	}
}

// An executor that cannot tell whether a tool delivered never makes a run silent.
func TestAutomationRunIsNotSilentWhenTheExecutorCannotTellWhatItSent(t *testing.T) {
	if got, _ := runAutomation(t, turnresult.Completed, "NO_REPLY"); got.Silent {
		t.Fatalf("result = %+v, want not silent", got)
	}
}

func runCommandJobResult(t *testing.T, executor *mirroringJobExecutor, command string) (turnresult.Result, *CronTool) {
	t.Helper()
	tool := newTestCronToolWithExecutorAndConfig(t, executor, config.DefaultConfig())
	var job cron.CronJob
	job.ID = "cmd-job"
	job.Payload.Command = command
	job.Payload.Channel = "telegram"
	job.Payload.To = "123"
	result, err := tool.ExecuteJobWithResult(
		context.Background(),
		cron.Execution{Progress: nil, RunID: uuid.NewString(), Trigger: cron.Scheduled, Job: &job},
	)
	if err != nil {
		t.Fatalf("ExecuteJobWithResult: %v", err)
	}
	return result, tool
}

// A command that prints nothing has nothing to deliver: no message in the
// chat and a silent run. One that prints still delivers. (seucaranguejo fork)
func TestCronCommandWithoutOutputDeliversNothing(t *testing.T) {
	var executor mirroringJobExecutor
	result, tool := runCommandJobResult(t, &executor, "exit 0")
	if !result.Silent || result.Status != turnresult.Completed {
		t.Fatalf("result = %+v, want a silent completed run", result)
	}
	if len(executor.mirrored) != 0 {
		t.Fatalf("mirrored %+v, want nothing", executor.mirrored)
	}
	select {
	case msg := <-tool.msgBus.OutboundChan():
		t.Fatalf("published %q, want nothing", msg.Content)
	default:
	}

	var printing mirroringJobExecutor
	result, _ = runCommandJobResult(t, &printing, "echo passagem-por-2890")
	if result.Silent || len(printing.mirrored) != 1 {
		t.Fatalf("result = %+v, mirrored %d, want a delivered run", result, len(printing.mirrored))
	}

	// A command that prints the empty-output placeholder itself printed something.
	var literal mirroringJobExecutor
	result, _ = runCommandJobResult(t, &literal, "printf '(no output)'")
	if result.Silent || len(literal.mirrored) != 1 {
		t.Fatalf("result = %+v, mirrored %d, want the literal output delivered", result, len(literal.mirrored))
	}
}

// The chat gets the start of a long output, not the start and end the model gets.
func TestCronCommandLongOutputDeliversItsStart(t *testing.T) {
	var executor mirroringJobExecutor
	_, tool := runCommandJobResult(t, &executor, "seq 1 5000")
	select {
	case msg := <-tool.msgBus.OutboundChan():
		if !strings.Contains(msg.Content, "more chars)") || strings.Contains(msg.Content, "5000\n") {
			t.Fatalf("published %d characters ending %q", len(msg.Content), msg.Content[max(0, len(msg.Content)-60):])
		}
	default:
		t.Fatal("published nothing")
	}
}

func TestCronCommandRefusedByTheGuardSaysWhy(t *testing.T) {
	var executor mirroringJobExecutor
	tool := newTestCronToolWithExecutorAndConfig(t, &executor, config.DefaultConfig())
	var job cron.CronJob
	job.ID = "cmd-job"
	job.Payload.Command = "echo reboot"
	job.Payload.Channel = "telegram"
	job.Payload.To = "123"
	_, _ = tool.ExecuteJobWithResult(
		context.Background(),
		cron.Execution{Progress: nil, RunID: uuid.NewString(), Trigger: cron.Scheduled, Job: &job},
	)
	select {
	case msg := <-tool.msgBus.OutboundChan():
		if !strings.Contains(msg.Content, "blocked by safety guard") {
			t.Fatalf("published %q, want the reason", msg.Content)
		}
	default:
		t.Fatal("published nothing")
	}
}
