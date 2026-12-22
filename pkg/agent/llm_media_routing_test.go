package agent

import (
	"errors"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// Document-only turns must NOT count as media turns: routing them swapped the
// whole agentic turn to the vision model (prod: xlsx upload → gemini driving
// a 40-tool turn → empty responses right after the upload).
func TestMessagesContainCurrentTurnMediaTurn_DocumentsDoNotRoute(t *testing.T) {
	cases := []struct {
		name string
		msgs []providers.Message
		want bool
	}{
		{"docx upload", []providers.Message{
			{Role: "user", Content: "analisa", Media: []string{"/ws/uploads/abc-Documento.docx"}},
		}, false},
		{"xlsx upload", []providers.Message{
			{Role: "user", Media: []string{"uploads/planilha.xlsx"}},
		}, false},
		{"pdf upload", []providers.Message{
			{Role: "user", Media: []string{"/ws/uploads/relatorio.pdf"}},
		}, false},
		{"image path ref", []providers.Message{
			{Role: "user", Media: []string{"/ws/uploads/foto.png"}},
		}, true},
		{"resolved image data url", []providers.Message{
			{Role: "user", Media: []string{"data:image/png;base64,AAAA"}},
		}, true},
		{"audio ref", []providers.Message{
			{Role: "user", Media: []string{"/ws/uploads/nota-de-voz.ogg"}},
		}, true},
		{"resolved image path tag in content", []providers.Message{
			userPromptMessage("veja [image:/ws/uploads/print.png]", nil),
		}, true},
		{"image path tag in a message sent mid-turn", []providers.Message{
			steeringPromptMessage(providers.Message{Role: "user", Content: "e esta [image:/ws/uploads/b.png]"}),
		}, true},
		{"image path tag in a subagent result", []providers.Message{
			subTurnResultPromptMessage("resumo: o script grava [image:/ws/out.png]"),
		}, false},
		{"image path tag in an interrupt note", []providers.Message{
			interruptPromptMessage("pare; o log cita [image:/ws/out.png]"),
		}, false},
		{"image path tag in a background note", []providers.Message{
			{Role: "user", Content: "[System] tarefa concluída: [image:/ws/out.png]"},
		}, false},
		{"image path tag in a tool output", []providers.Message{
			{Role: "user", Content: "atualize o controle"},
			{Role: "tool", Content: "out = f\"[image:{path}]\" # [image:/ws/print.png]"},
		}, false},
		{"image path tag in a reply", []providers.Message{
			{Role: "assistant", Content: "o anexo vira [image:/ws/uploads/x.png]"},
		}, false},
		{"tool image travels in a user message", []providers.Message{
			{Role: "tool", Content: "Image loaded: print.png\n[image: photo]"},
			{
				Role:    "user",
				Content: "[Loaded image from tool result above]",
				Media:   []string{"data:image/png;base64,AAAA"},
			},
		}, true},
		{"file path tag only", []providers.Message{
			{Role: "user", Content: "veja [file:/ws/uploads/doc.docx]"},
		}, false},
		{"no media", []providers.Message{
			{Role: "user", Content: "oi"},
		}, false},
		{"doc plus image routes", []providers.Message{
			{Role: "user", Media: []string{"uploads/doc.docx", "uploads/foto.jpg"}},
		}, true},
	}
	for _, tc := range cases {
		if got := messagesContainCurrentTurnMediaTurn(tc.msgs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Only a turn whose loaded media is all images goes raw to a model that reads
// them: audio and video still need the vision model. (seucaranguejo fork)
func TestImagesOnlyMedia(t *testing.T) {
	img := "data:image/png;base64,AAAA"
	cases := []struct {
		name string
		msgs []providers.Message
		want bool
	}{
		{"user image", []providers.Message{{Role: "user", Media: []string{img}}}, true},
		{"tool image follow-up", []providers.Message{
			{Role: "tool", Content: "Image loaded: print.png"},
			{Role: "user", Content: toolImageFollowUpPlaceholder, Media: []string{img}},
		}, true},
		{"image plus document", []providers.Message{
			{Role: "user", Media: []string{"/ws/uploads/doc.docx", img}},
		}, true},
		{"image plus audio", []providers.Message{
			{Role: "user", Media: []string{img, "data:audio/ogg;base64,AAAA"}},
		}, false},
		{"image plus an audio URL left in media", []providers.Message{
			{Role: "user", Media: []string{img, "https://cdn.example/nota-de-voz.ogg"}},
		}, false},
		// resolveMediaRefs turned the attached file into a path tag, as it does
		// without VisionModels.
		{"image plus an attached audio file", []providers.Message{
			{Role: "user", Content: "ouça [audio:/ws/uploads/nota-de-voz.ogg]", Media: []string{img}},
		}, true},
		{"video", []providers.Message{{Role: "user", Media: []string{"data:video/mp4;base64,AAAA"}}}, false},
		{"path tag only", []providers.Message{userPromptMessage("veja [image:/ws/uploads/print.png]", nil)}, false},
		{"no media", []providers.Message{{Role: "user", Content: "oi"}}, false},
	}
	for _, tc := range cases {
		if got := imagesOnlyMedia(tc.msgs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// On a call with raw images, a format error counts as their refusal, even one
// read as about the context; transient, auth and billing errors keep their
// own handling. (seucaranguejo fork)
func TestIsRawImageRefusal(t *testing.T) {
	apiErr := func(status, body string) error {
		return errors.New("API request failed:\n  Status: " + status + "\n  Body:   " + body)
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"format error in any wording", apiErr("400", "Could not process image"), true},
		{"413 read as context", apiErr("413", `{"error":{"message":"Request Entity Too Large"}}`), true},
		{
			"BytePlus InvalidParameter",
			apiErr("400", `{"error":{"code":"InvalidParameter","message":"The image size exceeds the limit."}}`),
			true,
		},
		{"no eyes", errors.New("model does not support image input"), true},
		{"unauthorized", apiErr("401", "invalid api key"), false},
		{"forbidden", apiErr("403", "forbidden"), false},
		{"out of credit", apiErr("429", `{"error":{"code":"insufficient_balance"}}`), false},
		{"rate limit", apiErr("429", "slow down"), false},
		{"server error", apiErr("500", "oops"), false},
		{"transient 400", apiErr("400", "upstream timed out"), false},
		{"not found", apiErr("404", "model not found"), false},
		{"plain 422", apiErr("422", "unprocessable entity"), false},
	}
	for _, tc := range cases {
		if got := isRawImageRefusal(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
