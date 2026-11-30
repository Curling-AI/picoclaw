package agent

import (
	"context"
	"testing"

	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/tools"
)

const ephemeralImage = "data:image/jpeg;base64,c2NyZWVu"

// screenTool answers with an image the session history must not keep.
type screenTool struct{}

func (screenTool) Name() string               { return "screen" }
func (screenTool) Description() string        { return "captures the screen" }
func (screenTool) Parameters() map[string]any { return map[string]any{"type": "object"} }

func (screenTool) Execute(context.Context, map[string]any) *tools.ToolResult {
	return &tools.ToolResult{ForLLM: "Screenshot of Notes", Media: []string{ephemeralImage}, EphemeralMedia: true}
}

func TestEphemeralMediaReachesTheModelButNotTheHistory(t *testing.T) {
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
	al.RegisterTool(screenTool{})
	const sessionKey = "ephemeral-media-session"

	if _, err := al.ProcessDirect(context.Background(), "what is on screen?", sessionKey); err != nil {
		t.Fatalf("ProcessDirect: %v", err)
	}

	if provider.calls() != 2 {
		t.Fatalf("provider calls = %d, want 2", provider.calls())
	}
	second := provider.received[1]
	last := second[len(second)-1]
	if last.Role != "user" || len(last.Media) != 1 || last.Media[0] != ephemeralImage {
		t.Fatalf("second call ended with %#v, want the synthetic user message with the image", last)
	}
	var tool *providers.Message
	for _, m := range al.GetRegistry().GetDefaultAgent().Sessions.GetHistory(sessionKey) {
		if m.Role == "tool" {
			tool = &m
		}
	}
	if tool == nil || tool.Content == "" || len(tool.Media) != 0 {
		t.Fatalf("history tool message = %#v, want its text without media", tool)
	}
}
