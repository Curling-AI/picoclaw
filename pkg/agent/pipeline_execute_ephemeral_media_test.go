package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/tools"
)

func screenResult(ephemeral bool) *tools.ToolResult {
	return &tools.ToolResult{
		ForLLM:         "Screenshot of Notes",
		Media:          []string{testImageDataURL},
		EphemeralMedia: ephemeral,
	}
}

// screenTool answers with an image, ephemeral or not.
type screenTool struct{ ephemeral bool }

func (screenTool) Name() string               { return "screen" }
func (screenTool) Description() string        { return "captures the screen" }
func (screenTool) Parameters() map[string]any { return map[string]any{"type": "object"} }

func (s screenTool) Execute(context.Context, map[string]any) *tools.ToolResult {
	return screenResult(s.ephemeral)
}

// resultHook answers the call itself (before) or replaces the tool's result (after).
type resultHook struct{ before, after *tools.ToolResult }

func (h resultHook) BeforeTool(
	_ context.Context, call *ToolCallHookRequest,
) (*ToolCallHookRequest, HookDecision, error) {
	if h.before == nil {
		return call, HookDecision{Action: HookActionContinue}, nil
	}
	call.HookResult = h.before
	return call, HookDecision{Action: HookActionRespond}, nil
}

func (h resultHook) AfterTool(
	_ context.Context, resp *ToolResultHookResponse,
) (*ToolResultHookResponse, HookDecision, error) {
	if h.after != nil {
		resp.Result = h.after
	}
	return resp, HookDecision{Action: HookActionContinue}, nil
}

// toolIngests records the tool messages the context manager ingests and, at that point,
// the turn's persisted copy of each (persistedMessagesSnapshot, which a retry rebuilds from).
type toolIngests struct {
	noopContextManager
	mu        sync.Mutex
	messages  []providers.Message
	persisted []providers.Message
}

func (m *toolIngests) Ingest(ctx context.Context, req *IngestRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Message.Role != "tool" {
		return nil
	}
	m.messages = append(m.messages, req.Message)
	if ts := turnStateFromContext(ctx); ts != nil {
		for _, msg := range ts.persistedMessagesSnapshot() {
			if msg.Role == "tool" {
				m.persisted = append(m.persisted, msg)
			}
		}
	}
	return nil
}

func TestEphemeralMediaReachesTheModelButNotTheHistory(t *testing.T) {
	cases := []struct {
		name      string
		ephemeral bool
		hook      *resultHook
		wantKept  bool
	}{
		{name: "without the flag the history keeps the media", wantKept: true},
		{name: "with the flag", ephemeral: true},
		{
			name:      "an AfterTool result without the flag stays ephemeral",
			ephemeral: true,
			hook:      &resultHook{after: screenResult(false)},
		},
		{name: "a BeforeTool respond with the flag", hook: &resultHook{before: screenResult(true)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			al, provider := newScriptedLoop(
				t,
				providers.LLMResponse{
					ToolCalls: []providers.ToolCall{
						{ID: "call_1", Type: "function", Name: "screen", Arguments: map[string]any{}},
					},
				},
				providers.LLMResponse{Content: "I see the notes."},
			)
			al.SetMediaStore(media.NewFileMediaStore())
			al.RegisterTool(screenTool{ephemeral: tc.ephemeral})
			if tc.hook != nil {
				if err := al.MountHook(NamedHook("result", *tc.hook)); err != nil {
					t.Fatal(err)
				}
			}
			ingests := &toolIngests{}
			al.contextManager = ingests
			const sessionKey = "ephemeral-media-session"

			if _, err := al.ProcessDirect(context.Background(), "what is on screen?", sessionKey); err != nil {
				t.Fatalf("ProcessDirect: %v", err)
			}

			if provider.calls() != 2 {
				t.Fatalf("provider calls = %d, want 2", provider.calls())
			}
			second := provider.received[1]
			if last := second[len(second)-1]; last.Role != "user" || len(last.Media) != 1 ||
				last.Media[0] != testImageDataURL {
				t.Fatalf("second call ended with %#v, want the synthetic user message with the image", last)
			}
			var history []providers.Message
			for _, m := range al.GetRegistry().GetDefaultAgent().Sessions.GetHistory(sessionKey) {
				if m.Role == "tool" {
					history = append(history, m)
				}
			}
			sinks := map[string][]providers.Message{
				"history": history, "ingest": ingests.messages, "persisted snapshot": ingests.persisted,
			}
			for sink, kept := range sinks {
				if len(kept) != 1 || !strings.Contains(kept[0].Content, "Screenshot of Notes") {
					t.Fatalf("%s tool messages = %#v, want one with the text", sink, kept)
				}
				hasMedia, hasNote := len(kept[0].Media) != 0, strings.Contains(kept[0].Content, ephemeralMediaNote)
				if hasMedia != tc.wantKept || hasNote == tc.wantKept {
					t.Fatalf("%s kept media %v with note %v, want media %v", sink, hasMedia, hasNote, tc.wantKept)
				}
			}
		})
	}
}
