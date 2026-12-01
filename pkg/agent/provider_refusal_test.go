package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/protocoltypes"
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
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n"+
						"data: {\"choices\":[{\"delta\":{\"refusal\":%q},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n",
						tc.refusal, tc.finish)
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
				t.Fatalf("models=%v response=%q, want %d call(s) to test-model and %q", models, response, tc.calls, want)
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
