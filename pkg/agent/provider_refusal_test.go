package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
	"github.com/sipeed/picoclaw/pkg/turnresult"
)

// A call the provider's safety layer refused in words is refused again on the
// same context: the turn makes that one call, ends on the refusal notice,
// records its kind, and does not switch model. A bare content filter keeps its
// one retry (it passed on it in prod) and, filtered again, ends the same way.
func TestProviderRefusalEndsTheTurnOnTheRefusalNotice(t *testing.T) {
	const refusal = "Safeguards flagged this message."
	for _, tc := range []struct {
		name      string
		streaming bool
		// Vercel ends Anthropic's refusal with "content-filter"; OpenAI's comes
		// with "stop" and only the refusal field tells it apart.
		finish, refusal string
		configured      string
		calls           int
	}{
		{"anthropic stream", true, "content-filter", refusal, "", 1},
		{"anthropic", false, "content-filter", refusal, "", 1},
		{"openai stream", true, "stop", refusal, "", 1},
		{"openai", false, "stop", refusal, "Bloqueado pelo provedor.", 1},
		{"bare filter", false, "content_filter", "", "", 2},
		{"bare filter stream", true, "content-filter", "", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var models []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				models = append(models, body.Model)
				if tc.streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(
						w,
						"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"+
							"data: {\"choices\":[{\"delta\":{\"refusal\":%q},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n",
						tc.refusal,
						tc.finish,
					)
					return
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":"","refusal":%q},"finish_reason":%q}]}`,
					tc.refusal, tc.finish)
			}))
			defer server.Close()
			cfg := newConfiguredStreamingTestConfig(t, tc.streaming, tc.streaming, nil)
			cfg.ModelList[0].Model = "test-model"
			cfg.ModelList[0].APIBase = server.URL
			cfg.ModelList = append(cfg.ModelList, &config.ModelConfig{
				ModelName: "smart-model",
				Model:     "smart-model",
				Provider:  "openai",
				APIBase:   server.URL,
				Streaming: config.ModelStreamingConfig{Enabled: tc.streaming},
			})
			// A flash tier to fall back to exists, and must not be used.
			cfg.Agents.Defaults.ModelTiers = map[string]string{"flash": "smart-model", "frontier": "test-model"}
			cfg.Messages.ProviderRefused = tc.configured
			provider, _, err := providers.CreateProvider(cfg)
			if err != nil {
				t.Fatal(err)
			}
			msgBus := bus.NewMessageBus()
			if tc.streaming {
				msgBus.SetStreamDelegate(configuredStreamingDelegate{streamer: &recordingStreamer{}})
			}
			loop := NewAgentLoop(cfg, msgBus, provider)
			opts := configuredStreamingProcessOptions("grpc")
			opts.ModelTier = "frontier"
			opts.NoHistory = false
			response, err := loop.runAgentLoop(context.Background(), loop.GetRegistry().GetDefaultAgent(), opts)
			if err != nil {
				t.Fatal(err)
			}
			want := providerRefusedResponse
			if tc.configured != "" {
				want = tc.configured
			}
			if len(models) != tc.calls || models[len(models)-1] != "test-model" || response != want {
				t.Fatalf(
					"models=%v response=%q, want %d call(s) to test-model and %q",
					models,
					response,
					tc.calls,
					want,
				)
			}
			history := loop.GetRegistry().GetDefaultAgent().Sessions.GetHistory(opts.SessionKey)
			last := history[len(history)-1]
			if last.Fallback != protocoltypes.FallbackProviderRefused || !last.Notice || last.Content != want {
				t.Fatalf("last message = %+v, want the refusal notice recorded as %q",
					last, protocoltypes.FallbackProviderRefused)
			}
			for {
				select {
				case message := <-msgBus.OutboundChan():
					if message.Context.Raw[metadataKeyMessageKind] == "model_fallback" {
						t.Fatalf("unexpected model fallback event: %+v", message)
					}
					continue
				default:
				}
				break
			}
		})
	}
}

func TestProviderRefusedReadsTheRefusalAndBothFilterSpellings(t *testing.T) {
	for _, tc := range []struct {
		resp *providers.LLMResponse
		want bool
	}{
		{nil, false},
		{&providers.LLMResponse{FinishReason: "stop"}, false},
		{&providers.LLMResponse{FinishReason: "truncated"}, false},
		{&providers.LLMResponse{FinishReason: "content_filter"}, true},
		{&providers.LLMResponse{FinishReason: "content-filter"}, true},
		{&providers.LLMResponse{FinishReason: "stop", Refusal: "no"}, true},
	} {
		if got := providerRefused(tc.resp); got != tc.want {
			t.Errorf("%+v: got %v", tc.resp, got)
		}
	}
}

// refusalTurn runs one turn against a server that answers every call with
// body (an SSE stream when streaming) and returns the reply, the number of
// calls, the session's last message and what the stream finalized.
func refusalTurn(t *testing.T, streaming bool, body string, maxIterations int) (
	response string, calls int, last providers.Message, finalized []string,
) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if streaming {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	cfg := newConfiguredStreamingTestConfig(t, streaming, streaming, nil)
	cfg.ModelList[0].Model = "test-model"
	cfg.ModelList[0].APIBase = server.URL
	provider, _, err := providers.CreateProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	msgBus := bus.NewMessageBus()
	streamer := &recordingStreamer{}
	if streaming {
		msgBus.SetStreamDelegate(configuredStreamingDelegate{streamer: streamer})
	}
	loop := NewAgentLoop(cfg, msgBus, provider)
	opts := configuredStreamingProcessOptions("grpc")
	opts.NoHistory = false
	opts.MaxToolIterations = maxIterations
	response, err = loop.runAgentLoop(context.Background(), loop.GetRegistry().GetDefaultAgent(), opts)
	if err != nil {
		t.Fatal(err)
	}
	history := loop.GetRegistry().GetDefaultAgent().Sessions.GetHistory(opts.SessionKey)
	return response, calls, history[len(history)-1], streamer.finalized
}

// A bare content filter on the turn's last permitted iteration has no retry
// left to take: the turn ends on the refusal notice, not on the tool limit's.
func TestProviderRefusalAtTheIterationCapEndsOnTheRefusalNotice(t *testing.T) {
	response, calls, last, _ := refusalTurn(t, false,
		`{"choices":[{"message":{"content":""},"finish_reason":"content_filter"}]}`, 1)
	if calls != 1 || response != providerRefusedResponse {
		t.Fatalf("calls=%d response=%q, want 1 call and the refusal notice", calls, response)
	}
	if last.Fallback != protocoltypes.FallbackProviderRefused || !last.Notice {
		t.Fatalf("last message = %+v, want the refusal notice", last)
	}
}

// A filter that stops the answer partway keeps the part the person got and
// adds the notice after it, recorded as a notice the model does not read.
func TestProviderRefusalAfterPartOfTheAnswerKeepsItAndAddsTheNotice(t *testing.T) {
	const part = "Aqui vai a primeira parte"
	want := part + "\n\n" + providerRefusedResponse
	for _, tc := range []struct {
		name      string
		streaming bool
		body      string
	}{
		{"stream", true, "data: {\"choices\":[{\"delta\":{\"content\":\"" + part + "\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"content-filter\"}]}\n\ndata: [DONE]\n\n"},
		{"no stream", false, `{"choices":[{"message":{"content":"` + part + `"},"finish_reason":"content_filter"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, calls, last, finalized := refusalTurn(t, tc.streaming, tc.body, 0)
			if calls != 1 || response != want {
				t.Fatalf("calls=%d response=%q, want 1 call and %q", calls, response, want)
			}
			if last.Fallback != protocoltypes.FallbackProviderRefused || !last.Notice || last.Content != want {
				t.Fatalf("last message = %+v, want the part and the notice recorded as a notice", last)
			}
			if tc.streaming && (len(finalized) == 0 || finalized[len(finalized)-1] != want) {
				t.Fatalf("stream finalized %q, want %q", finalized, want)
			}
		})
	}
}

// A refusal whose stream was cut before its end is still a refusal: it is not
// sent again, and the part that came keeps the notice after it.
func TestProviderRefusalInACutStreamIsNotRetried(t *testing.T) {
	const part = "Aqui vai a primeira parte"
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"" + part + "\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"refusal\":\"I can't help with that.\"},\"finish_reason\":null}]}\n\n"
	response, calls, last, _ := refusalTurn(t, true, body, 0)
	if calls != 1 || !strings.HasSuffix(response, providerRefusedResponse) {
		t.Fatalf("calls=%d response=%q, want 1 call ending on the refusal notice", calls, response)
	}
	if last.Fallback != protocoltypes.FallbackProviderRefused {
		t.Fatalf("last message = %+v, want the refusal notice", last)
	}
}

// A filtered reply that loops on one phrase on the turn's last iteration has
// no retry to take: the text is dropped and the turn ends on the refusal
// notice, not on the tool limit's.
func TestProviderRefusalThatDegeneratesAtTheIterationCapEndsOnTheRefusalNotice(t *testing.T) {
	wall := strings.Repeat("princípios de interação com IA / ", 60)
	if !looksDegenerate(wall) {
		t.Fatal("the test text does not look degenerate")
	}
	response, calls, last, _ := refusalTurn(t, false,
		`{"choices":[{"message":{"content":"`+wall+`"},"finish_reason":"content_filter"}]}`, 1)
	if calls != 1 || response != providerRefusedResponse {
		t.Fatalf("calls=%d response=%q, want 1 call and the refusal notice", calls, response)
	}
	if last.Fallback != protocoltypes.FallbackProviderRefused {
		t.Fatalf("last message = %+v, want the refusal notice", last)
	}
}

// A filtered reply cut right after announcing a step is no promise to retry:
// the judge would send it back, the retry would drop the part and the notice.
func TestProviderRefusalIsNotSentBackByThePromiseJudge(t *testing.T) {
	al, provider := newJudgedLoop(t, []judgeAnswer{judgedYes},
		providers.LLMResponse{Content: announcedToolCall, FinishReason: "content_filter"},
		providers.LLMResponse{Content: "outra resposta"},
	)
	resp, err := al.ProcessDirect(context.Background(), "resuma esse artigo pra mim", "refusal-promise-session")
	if err != nil {
		t.Fatalf("ProcessDirect: %v", err)
	}
	if want := announcedToolCall + "\n\n" + providerRefusedResponse; resp != want {
		t.Errorf("response = %q, want the part and the refusal notice", resp)
	}
	if got := provider.calls(); got != 1 || len(provider.judgeCalls()) != 0 {
		t.Errorf("provider calls = %d, judge calls = %d, want 1 and none", got, len(provider.judgeCalls()))
	}
}

// Cut by the filter while writing a call out as text: no retry, and the
// markup is dropped as it is out of retries, so the turn ends on the notice.
func TestProviderRefusalCutInsideACallWrittenAsTextEndsOnTheNotice(t *testing.T) {
	al, provider := newJudgedLoop(t, nil,
		providers.LLMResponse{Content: truncatedToolCallTail, FinishReason: "content_filter"},
		providers.LLMResponse{Content: "patch applied"},
	)
	resp, err := al.ProcessDirect(context.Background(), "aplica o patch", "refusal-truncated-session")
	if err != nil {
		t.Fatalf("ProcessDirect: %v", err)
	}
	if resp != providerRefusedResponse || provider.calls() != 1 {
		t.Errorf("response = %q after %d call(s), want the refusal notice after 1", resp, provider.calls())
	}
}

// An automation's answer is delivered as the run's result: one the filter cut
// fails the run, and the notice does not go out as part of the result.
func TestProviderRefusalAfterPartOfAnAutomationAnswerFailsTheRun(t *testing.T) {
	al, _ := newScriptedLoop(t, providers.LLMResponse{Content: "Resumo de hoje:", FinishReason: "content_filter"})
	result, err := al.ProcessDirectWithResult(context.Background(), automationRequest(automationRunKey))
	if err != nil {
		t.Fatalf("ProcessDirectWithResult: %v", err)
	}
	if result.Status != turnresult.Failed || result.Content != "Resumo de hoje:" {
		t.Fatalf("result = %+v, want a failed run with the part and no notice", result)
	}
}

// A call the filter stopped after it asked for tools runs none of them: the
// turn ends on the refusal notice, and the history holds no call or result.
func TestProviderRefusalWithToolCallsRunsNone(t *testing.T) {
	refused := readFileCall("call_1")
	refused.Refusal, refused.FinishReason = "Safeguards flagged this message.", "content-filter"
	al, provider := newScriptedLoop(t, refused, providers.LLMResponse{Content: "li o arquivo"})
	resp, err := al.ProcessDirect(context.Background(), "lê o README", "refusal-tools-session")
	if err != nil {
		t.Fatalf("ProcessDirect: %v", err)
	}
	if resp != providerRefusedResponse || provider.calls() != 1 {
		t.Fatalf("response = %q after %d call(s), want the refusal notice after 1", resp, provider.calls())
	}
	assertNoticeKept(t, directSessionHistory(t, al), resp, protocoltypes.FallbackProviderRefused)
}
