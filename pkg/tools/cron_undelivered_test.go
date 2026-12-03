package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/cron"
	"github.com/sipeed/picoclaw/pkg/turnresult"
)

// undeliveringJobExecutor is a run whose message tool sent something that did
// not go out.
type undeliveringJobExecutor struct {
	typedJobExecutor
	undelivered error
	takenFor    string
}

func (e *undeliveringJobExecutor) TakeUndelivered(sessionKey string) error {
	e.takenFor = sessionKey
	return e.undelivered
}

// A run that asked the message tool to post somewhere and the post did not go
// out is not recorded as delivered, though its answer still reaches the chat.
// (seucaranguejo fork)
func TestAutomationRunFailsWhenAMessageItSentDidNotGoOut(t *testing.T) {
	notDelivered := errors.New(
		`message not delivered to slack:C0TEST (channel not connected to this assistant: "slack")`,
	)
	for _, tc := range []struct {
		name        string
		status      turnresult.Status
		undelivered error
		want        turnresult.Status
	}{
		{"every message went out", turnresult.Completed, nil, turnresult.Completed},
		{"a message did not go out", turnresult.Completed, notDelivered, turnresult.Failed},
		{"a canceled run stays canceled", turnresult.Canceled, notDelivered, turnresult.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var executor undeliveringJobExecutor
			executor.status = tc.status
			executor.response = "Resumo do dia: 4 contribuições."
			executor.undelivered = tc.undelivered
			tool := newTestCronToolWithExecutorAndConfig(t, &executor, config.DefaultConfig())
			var job cron.CronJob
			job.ID = "job-daily-summary"
			job.Name = "Resumo diário"
			job.Payload.Channel = "grpc"
			job.Payload.To = "chat-1"
			job.Payload.Message = "publique o resumo no Slack"
			run := cron.Execution{Progress: nil, RunID: uuid.NewString(), Trigger: cron.Scheduled, Job: &job}

			result, err := tool.ExecuteJobWithResult(context.Background(), run)

			if result.Status != tc.want {
				t.Fatalf("status = %q, want %q", result.Status, tc.want)
			}
			wantErr := tc.want == turnresult.Failed
			if (err != nil) != wantErr || (wantErr && !errors.Is(err, notDelivered)) {
				t.Fatalf("err = %v, want the undelivered message reported: %v", err, wantErr)
			}
			if executor.takenFor != "agent:cron-job-daily-summary-"+run.RunID {
				t.Fatalf("undelivered sends taken for %q, want the run's session", executor.takenFor)
			}
			if tc.status == turnresult.Completed && executor.publishedResp != executor.response {
				t.Fatalf("published %q, want the run's answer in the chat", executor.publishedResp)
			}
		})
	}
}
