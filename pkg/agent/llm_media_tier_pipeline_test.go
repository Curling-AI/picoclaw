package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sipeed/picoclaw/pkg/bus"
	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/media"
	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/providers/common"
)

// End-to-end checks of a tiered agent with image delegation, through
// processMessage: the user picked a tier whose model only reads text.

var (
	errVisionRefusedImage = errors.New(
		"API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":\"Provided image is not valid.\"}}")
	errVisionUnavailable = errors.New(
		"API request failed:\n  Status: 503\n  Body:   {\"error\":{\"message\":\"Service Unavailable\"}}")
	// A rejection that says nothing about the image (prod: Gemini's generic 400).
	errVisionInvalidArgument = errors.New(
		"API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":\"Request contains an invalid argument.\"}}",
	)
	// What prod's vision and main models answered for a file every model refuses.
	errVisionUnsupportedFormat = errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":" +
		"{\"message\":\"The provided file uses a format or codec that is not supported.\"}}")
	errInvalidBase64Image = errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":" +
		"{\"code\":\"InvalidParameter\",\"message\":\"Invalid base64 image_url Request id: 0217\"}}")
	// The same provider's other wording: it reads as InvalidParameter, a context error.
	errUnsupportedImageData = errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":" +
		"{\"code\":\"InvalidParameter\",\"message\":\"image data 1 failed: " +
		"Unsupported image format or invalid image data. Please upload a valid image\"}}")
)

type scriptedCall struct {
	model      string
	delegation bool
	media      bool
	content    string
	tokens     int // estimated like the pipeline does: messages + tools + max_tokens
}

// scriptedTierProvider stands in for every model of the agent: the vision
// model answers the delegation sub-calls, "text-tier" rejects any image like a
// text-only upstream, and every other call answers with its model name.
type scriptedTierProvider struct {
	mu              sync.Mutex
	visionErrs      []error
	visionResp      string
	tierContextErrs int
	visionCallErr   error  // returned by every full (non-delegation) call to the vision model
	window          int    // when set, text-tier rejects calls estimated above it
	imageErr        error  // returned by every turn call that carries an image
	acceptedImage   string // an image imageErr spares: the call carries another one or none
	toolRounds      int    // turn calls answered with a tool call before the answer
	tool            string // the tool those calls ask for; empty is read_file
	missing         string // the model the gateway no longer has (404 model_not_found)
	calls           []scriptedCall
}

func (p *scriptedTierProvider) Chat(
	_ context.Context,
	messages []providers.Message,
	tools []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	call := scriptedCall{
		model:      model,
		delegation: len(messages) > 0 && messages[0].Content == visionDelegationSystemPrompt,
		media:      messagesContainMedia(messages),
	}
	for _, m := range messages {
		call.content += m.Content + "\n"
		call.tokens += EstimateMessageTokens(m)
	}
	call.tokens += EstimateToolDefsTokens(tools)
	if maxTokens, ok := opts["max_tokens"].(int); ok {
		call.tokens += maxTokens
	}
	p.calls = append(p.calls, call)
	switch {
	case call.delegation:
		if len(p.visionErrs) > 0 {
			err := p.visionErrs[0]
			p.visionErrs = p.visionErrs[1:]
			return nil, err
		}
		return &providers.LLMResponse{Content: p.visionResp}, nil
	case model == p.missing:
		return nil, &common.HTTPError{StatusCode: 404, ErrorCode: "model_not_found", FallbackTier: "flash"}
	case model == "vision-model" && p.visionCallErr != nil:
		return nil, p.visionCallErr
	case p.imageErr != nil && slices.ContainsFunc(messages, func(m providers.Message) bool {
		return slices.ContainsFunc(m.Media, func(ref string) bool { return ref != p.acceptedImage })
	}):
		return nil, p.imageErr
	case p.toolRounds > 0:
		p.toolRounds--
		tool := p.tool
		if tool == "" {
			tool = "read_file"
		}
		return &providers.LLMResponse{ToolCalls: []providers.ToolCall{{
			ID: fmt.Sprintf("call-%d", len(p.calls)), Name: tool, Arguments: map[string]any{"path": "chart.png"},
		}}}, nil
	case model == "text-tier" && call.media:
		return nil, errors.New("API request failed: Status: 400 Body: text-tier does not support image input")
	case model == "text-tier" && p.window > 0 && call.tokens > p.window:
		return nil, errors.New("context_length_exceeded: prompt is too long")
	case model == "text-tier" && p.tierContextErrs > 0:
		p.tierContextErrs--
		return nil, errors.New("context_length_exceeded: prompt is too long")
	}
	return &providers.LLMResponse{Content: "answered by " + model}, nil
}

func (p *scriptedTierProvider) GetDefaultModel() string { return "main-model" }

func (p *scriptedTierProvider) turnCalls() []scriptedCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []scriptedCall
	for _, c := range p.calls {
		if !c.delegation {
			out = append(out, c)
		}
	}
	return out
}

func (p *scriptedTierProvider) delegationCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, c := range p.calls {
		if c.delegation {
			n++
		}
	}
	return n
}

// tierTurn shapes the turn runTextTierTurn sends.
type tierTurn struct {
	inline     bool                // the image goes inline (data URL), not as a media-store ref
	textOnly   bool                // the turn carries no attachment
	history    []providers.Message // earlier turns of the session
	maxRetries int                 // agents.defaults.max_llm_retries; 0 keeps the default
	noTier     bool                // the user picked no tier
	tier       string              // the tier the user picked; empty is "text"
	vision     []string            // agents.defaults' VisionModels
	fallbacks  []string            // the main model's fallbacks
	sessionKey string              // empty is a direct chat
	media      []string            // more attachments, after the image
	loadImage  bool                // the load_image tool is on
	noDelegate bool                // agents.defaults.media_delegation is off
	voiceNote  bool                // an .ogg goes too, as a media-store ref
	window     int                 // agents.defaults.context_window; 0 keeps the default
}

// runTextTierTurn sends a turn to an agent whose user picked the text-only
// tier, with every model served by provider.
func runTextTierTurn(t *testing.T, provider *scriptedTierProvider, turn tierTurn) (string, error) {
	t.Helper()
	workspace := t.TempDir()
	cfg := &config.Config{
		Agents: config.AgentsConfig{
			Defaults: config.AgentDefaults{
				Workspace:         workspace,
				ModelName:         "main-model",
				ImageModel:        "vision-model",
				MediaDelegation:   !turn.noDelegate,
				MaxTokens:         4096,
				MaxToolIterations: 3,
				MaxLLMRetries:     turn.maxRetries,
				ContextWindow:     turn.window,
				ModelFallbacks:    turn.fallbacks,
				VisionModels:      turn.vision,
				ModelTiers: map[string]string{
					"flash": "main-model", "text": "text-tier", "sighted": "sighted-tier",
				},
			},
		},
		Tools: config.ToolsConfig{LoadImage: config.ToolConfig{Enabled: turn.loadImage}},
		ModelList: []*config.ModelConfig{
			{ModelName: "main-model", Model: "openai/main-model"},
			{ModelName: "vision-model", Model: "openai/vision-model"},
			{ModelName: "text-tier", Model: "openai/text-tier"},
			{ModelName: "sighted-tier", Model: "openai/sighted-tier"},
		},
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), provider)
	agent := al.registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("expected default agent")
	}
	candidates := append(append([]providers.FallbackCandidate(nil), agent.Candidates...), agent.ImageCandidates...)
	for _, tier := range agent.TierCandidates {
		candidates = append(candidates, tier...)
	}
	for _, c := range candidates {
		agent.CandidateProviders[candidateProviderKey(c)] = provider
	}

	// The attachment arrives as a media-store ref, as from the web channel, and
	// the pipeline resolves it into the call.
	pngPath := filepath.Join(workspace, "chart.png")
	if err := os.WriteFile(pngPath, []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02,
		0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xDE,
	}, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store := media.NewFileMediaStore()
	al.SetMediaStore(store)
	ref, err := store.Store(pngPath, media.MediaMeta{ContentType: "image/png"}, "test:tier-image")
	if err != nil {
		t.Fatalf("Store: %v", err)
	}

	voiceRef := ""
	if turn.voiceNote {
		oggPath := filepath.Join(workspace, "voice.ogg")
		if err = os.WriteFile(oggPath, []byte("OggS\x00\x02"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if voiceRef, err = store.Store(
			oggPath,
			media.MediaMeta{ContentType: "audio/ogg"},
			"test:tier-image",
		); err != nil {
			t.Fatalf("Store: %v", err)
		}
	}

	attachment := ref
	switch {
	case turn.textOnly:
		attachment = ""
	case turn.inline:
		// Some channels hand the image over already inline.
		attachment = testImageDataURL
	}
	media := make([]string, 0, 1+len(turn.media))
	if attachment != "" {
		media = append(media, attachment)
	}
	media = append(media, turn.media...)
	if voiceRef != "" {
		media = append(media, voiceRef)
	}

	sessionKey := "agent:main:telegram:direct:user1"
	if turn.sessionKey != "" {
		sessionKey = turn.sessionKey
	}
	if len(turn.history) > 0 {
		agent.Sessions.SetHistory(sessionKey, turn.history)
	}
	if !turn.noTier {
		tier := turn.tier
		if tier == "" {
			tier = "text"
		}
		al.SetPendingModelTier(sessionKey, tier)
	}
	ctx, cancel := context.WithTimeout(context.Background(), responseTimeout)
	defer cancel()
	return al.processMessage(ctx, testInboundMessage(bus.InboundMessage{
		Context: bus.InboundContext{
			Channel:   "telegram",
			ChatID:    "chat1",
			ChatType:  "direct",
			SenderID:  "user1",
			MessageID: "m1",
		},
		Content:    "what is in this image?",
		Media:      media,
		SessionKey: sessionKey,
	}))
}

// A vision upstream that is down for a moment does not make the image
// unreadable: the call falls back to the vision model, as before the tier
// learned about images, instead of handing the raw image to the tier.
func TestTieredImageTurn_TransientVisionFailureFallsBackToVision(t *testing.T) {
	provider := &scriptedTierProvider{visionErrs: []error{errVisionUnavailable}}
	resp, err := runTextTierTurn(t, provider, tierTurn{})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by vision-model" {
		t.Fatalf("response = %q, want the vision model to answer", resp)
	}
	for _, c := range provider.turnCalls() {
		if c.model == "text-tier" {
			t.Fatalf("text-tier was called (media=%v); the transient failure belongs to the vision model", c.media)
		}
	}
}

// The vision model refused the image: it becomes a note for the turn, and the
// picked tier answers without ever getting the raw image.
func TestTieredImageTurn_RefusedImageReachesTheTierAsANote(t *testing.T) {
	for _, visionErr := range []error{errVisionRefusedImage, errUnsupportedImageData} {
		provider := &scriptedTierProvider{visionErrs: []error{visionErr}}
		resp, err := runTextTierTurn(t, provider, tierTurn{})
		if err != nil {
			t.Fatalf("%v: processMessage: %v", visionErr, err)
		}
		if resp != "answered by text-tier" {
			t.Fatalf("%v: response = %q, want the picked tier to answer", visionErr, resp)
		}
		for i, c := range provider.turnCalls() {
			if c.media || !strings.Contains(c.content, unreadableImageNote) {
				t.Fatalf("%v: call %d on %q: media=%v note=%v, want the note and no image",
					visionErr, i, c.model, c.media, strings.Contains(c.content, unreadableImageNote))
			}
		}
	}
}

// A context overflow rebuilds the call from the original messages. The
// rebuilt call must carry the description again, not the raw image, whether
// the image came as a media-store ref or inline.
func TestTieredImageTurn_ContextRetryKeepsTheImageDescribed(t *testing.T) {
	for _, inline := range []bool{false, true} {
		t.Run(map[bool]string{false: "media-store ref", true: "inline"}[inline], func(t *testing.T) {
			provider := &scriptedTierProvider{visionResp: "a bar chart of monthly sales", tierContextErrs: 1}
			resp, err := runTextTierTurn(t, provider, tierTurn{inline: inline})
			if err != nil {
				t.Fatalf("processMessage: %v", err)
			}
			if resp != "answered by text-tier" {
				t.Fatalf("response = %q, want the picked tier to answer", resp)
			}
			calls := provider.turnCalls()
			if len(calls) != 2 {
				t.Fatalf("turn calls = %d, want 2 (overflow + retry)", len(calls))
			}
			for i, c := range calls {
				if c.model != "text-tier" || c.media {
					t.Fatalf("call %d on %q with media=%v, want text-tier without media", i, c.model, c.media)
				}
				if !strings.Contains(c.content, "a bar chart of monthly sales") {
					t.Fatalf("call %d lost the image description", i)
				}
			}
			if n := provider.delegationCalls(); n != 1 {
				t.Fatalf("vision sub-calls = %d, want 1 (the retry reuses the description)", n)
			}
		})
	}
}

// The text-only tier refused the image, the call went on without it and then
// overflowed the context. The rebuilt call must still leave that image out.
func TestTieredImageTurn_ContextRetryKeepsTheUnreadableImageOut(t *testing.T) {
	provider := &scriptedTierProvider{visionErrs: []error{errVisionRefusedImage}, tierContextErrs: 1}
	resp, err := runTextTierTurn(t, provider, tierTurn{inline: true})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by text-tier" {
		t.Fatalf("response = %q, want the picked tier to answer", resp)
	}
	calls := provider.turnCalls()
	if last := calls[len(calls)-1]; last.media || !strings.Contains(last.content, unreadableImageNote) {
		t.Fatalf("answering call media=%v, note=%v; want the image left out with the note",
			last.media, strings.Contains(last.content, unreadableImageNote))
	}
}

// An inline image from an earlier turn is outside delegation's reach and goes
// raw to the tier. A tier that cannot see images gets the call again without
// it, and that retry does not spend the budget a context overflow then needs.
func TestTieredImageTurn_OlderInlineImageIsLeftOutWithoutSpendingRetries(t *testing.T) {
	provider := &scriptedTierProvider{tierContextErrs: 1}
	resp, err := runTextTierTurn(t, provider, tierTurn{
		textOnly:   true,
		maxRetries: 1,
		history: []providers.Message{
			{Role: "user", Content: "look at this", Media: []string{testImageDataURL}},
			{Role: "assistant", Content: "a slide"},
		},
	})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by text-tier" {
		t.Fatalf("response = %q, want the picked tier to answer", resp)
	}
	calls := provider.turnCalls()
	if len(calls) < 2 || !calls[0].media {
		t.Fatalf("turn calls = %+v, want the first one to carry the older image", calls)
	}
	if !strings.Contains(calls[1].content, imageNotSeenNote) {
		t.Fatal("the retry without the image lost the note")
	}
	for i, c := range calls[1:] {
		if c.media {
			t.Fatalf("call %d after the retry still carried the image", i+1)
		}
	}
}

// The error after the retry names the model that refused images, and only
// sends the operator to image_model when that is the model at fault.
func TestVisionUnsupportedModelError_NamesTheRightModel(t *testing.T) {
	cases := []struct {
		name         string
		onImageModel bool
		configured   bool
		want         string
		wantHint     bool
	}{
		{"tier, image model configured", false, true, `active model "m" does not support image input`, false},
		{"image model itself", true, true, `selected vision model "m" does not support image input`, true},
		{"no image model", false, false, `active model "m" does not support image input`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := visionUnsupportedModelError("m", tc.onImageModel, tc.configured).Error()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("error = %q, want %q", got, tc.want)
			}
			if hint := strings.Contains(got, "image_model"); hint != tc.wantHint {
				t.Fatalf("error = %q, image_model hint = %v, want %v", got, hint, tc.wantHint)
			}
		})
	}
}

// The vision model rejected the call for a reason that says nothing about the
// image. The image is not marked unreadable and does not go back to the
// vision model: the picked tier gets it, and one that cannot see images gets
// the call again without it.
func TestTieredImageTurn_RejectionThatIsNotAboutTheImageReachesTheTier(t *testing.T) {
	provider := &scriptedTierProvider{visionErrs: []error{errVisionInvalidArgument}}
	resp, err := runTextTierTurn(t, provider, tierTurn{})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by text-tier" {
		t.Fatalf("response = %q, want the picked tier to answer", resp)
	}
	calls := provider.turnCalls()
	if len(calls) < 2 || calls[0].model != "text-tier" || !calls[0].media {
		t.Fatalf("turn calls = %+v, want the tier to get the image first", calls)
	}
	if last := calls[len(calls)-1]; last.media || !strings.Contains(last.content, imageNotSeenNote) {
		t.Fatal("the answering call should go without the image, with the note")
	}
}

// No tier picked and the vision model rejecting calls for a reason that is not
// the image: the main model answers instead of the vision model getting the
// same call it would reject again.
func TestTieredImageTurn_RejectionWithoutTierIsAnsweredByTheMainModel(t *testing.T) {
	provider := &scriptedTierProvider{
		visionErrs:    []error{errVisionInvalidArgument},
		visionCallErr: errVisionInvalidArgument,
	}
	resp, err := runTextTierTurn(t, provider, tierTurn{noTier: true})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by main-model" {
		t.Fatalf("response = %q, want the main model to answer", resp)
	}
	for _, c := range provider.turnCalls() {
		if c.model == "vision-model" {
			t.Fatal("the call went back to the vision model that rejected the sub-call")
		}
	}
}

// The description is far longer than the estimate of the raw image it
// replaces. A context retry must measure the call it really sends, or it keeps
// history that no longer fits and overflows again. Sizes are calibrated on
// the agent's own prompt: the window fits the described turn without the
// earlier ones, not with them.
func TestTieredImageTurn_ContextRetryMakesRoomForTheDescription(t *testing.T) {
	longDescription := strings.Repeat("a dense chart with many labeled series ", 300)
	firstTokens := func(history []providers.Message) int {
		t.Helper()
		provider := &scriptedTierProvider{visionResp: longDescription}
		if _, err := runTextTierTurn(t, provider, tierTurn{history: history}); err != nil {
			t.Fatalf("calibration: %v", err)
		}
		return provider.turnCalls()[0].tokens
	}
	// Eight short earlier turns, then a long one, as in the reproduction.
	var history []providers.Message
	for i := 0; i < 8; i++ {
		history = append(history,
			providers.Message{Role: "user", Content: "short question"},
			providers.Message{Role: "assistant", Content: "short answer"})
	}
	history = append(history,
		providers.Message{Role: "user", Content: "tell me everything"},
		providers.Message{Role: "assistant", Content: strings.Repeat("a long earlier answer ", 250)})

	alone, withHistory := firstTokens(nil), firstTokens(history)
	if withHistory-alone < 600 {
		t.Fatalf("history adds %d tokens, want enough to overflow", withHistory-alone)
	}
	window := alone + 200

	provider := &scriptedTierProvider{visionResp: longDescription, window: window}
	resp, err := runTextTierTurn(t, provider, tierTurn{history: history, window: window})
	if err != nil {
		t.Fatalf("processMessage: %v (calls: %d)", err, len(provider.turnCalls()))
	}
	if resp != "answered by text-tier" {
		t.Fatalf("response = %q, want the picked tier to answer", resp)
	}
	last := provider.turnCalls()[len(provider.turnCalls())-1]
	if last.tokens > window || !strings.Contains(last.content, "a dense chart") {
		t.Fatalf("answering call: %d tokens for a %d window, description kept = %v",
			last.tokens, window, strings.Contains(last.content, "a dense chart"))
	}
}

// prod (MST-1058): a DWG upload sniffed as an image went to the vision model
// and to the main model in every call of a long turn, and both refused it every
// time. The main model's refusal says the image itself is bad, so it is settled
// once: no call of the turn after that carries it, and the vision model is not
// asked again either.
func TestImageTurn_InvalidImageIsRefusedOncePerTurn(t *testing.T) {
	for _, imageErr := range []error{errInvalidBase64Image, errUnsupportedImageData} {
		provider := &scriptedTierProvider{
			visionErrs: []error{errVisionUnsupportedFormat, errVisionUnsupportedFormat, errVisionUnsupportedFormat},
			imageErr:   imageErr,
			toolRounds: 2,
		}
		resp, err := runTextTierTurn(t, provider, tierTurn{noTier: true})
		if err != nil {
			t.Fatalf("%v: processMessage: %v", imageErr, err)
		}
		if resp != "answered by main-model" {
			t.Fatalf("%v: response = %q, want the main model to answer", imageErr, resp)
		}
		if n := provider.delegationCalls(); n != 1 {
			t.Fatalf("%v: vision sub-calls = %d, want 1: the refused image was sent to the vision model again",
				imageErr, n)
		}
		calls := provider.turnCalls()
		withImage := 0
		for _, c := range calls {
			if c.media {
				withImage++
			}
		}
		if withImage != 1 {
			t.Fatalf("%v: turn calls carrying the image = %d of %d, want 1", imageErr, withImage, len(calls))
		}
		if last := calls[len(calls)-1]; !strings.Contains(last.content, unreadableImageNote) {
			t.Fatalf("%v: the answering call lost the note that stands in for the image", imageErr)
		}
	}
}

// An inline image from an earlier turn never reaches delegation. Refused as
// invalid, it is left out of every later call of the turn all the same.
func TestImageTurn_InvalidOlderInlineImageIsRefusedOncePerTurn(t *testing.T) {
	provider := &scriptedTierProvider{imageErr: errInvalidBase64Image, toolRounds: 2}
	resp, err := runTextTierTurn(t, provider, tierTurn{
		textOnly: true,
		noTier:   true,
		history: []providers.Message{
			{Role: "user", Content: "look at this", Media: []string{testImageDataURL}},
			{Role: "assistant", Content: "a slide"},
		},
	})
	if err != nil {
		t.Fatalf("processMessage: %v", err)
	}
	if resp != "answered by main-model" {
		t.Fatalf("response = %q, want the main model to answer", resp)
	}
	calls := provider.turnCalls()
	withImage := 0
	for _, c := range calls {
		if c.media {
			withImage++
		}
	}
	if withImage != 1 {
		t.Fatalf("turn calls carrying the older image = %d, want 1", withImage)
	}
	if last := calls[len(calls)-1]; !strings.Contains(last.content, unreadableImageNote) {
		t.Fatal("the answering call lost the note that stands in for the older image")
	}
}

// A model VisionModels names, with every fallback, gets the image itself: no
// description from the vision model, no swap to it. Anything else keeps the
// description. (seucaranguejo fork)
func TestImageTurn_ModelThatReadsImagesGetsThemRaw(t *testing.T) {
	const description = "a bar chart of monthly sales"
	sighted := []string{"sighted-tier"}
	cases := []struct {
		name     string
		turn     tierTurn
		answerer string
		direct   bool
	}{
		{"picked tier listed", tierTurn{tier: "sighted", vision: sighted}, "sighted-tier", true},
		{"main model listed, no tier", tierTurn{noTier: true, vision: []string{"main-model"}}, "main-model", true},
		{
			"main model and its fallback listed",
			tierTurn{noTier: true, vision: []string{"main-model", "text-tier"}, fallbacks: []string{"text-tier"}},
			"main-model", true,
		},
		{
			"image from load_image",
			tierTurn{tier: "sighted", vision: sighted, textOnly: true, loadImage: true},
			"sighted-tier", true,
		},
		{"picked tier not listed", tierTurn{tier: "sighted", vision: []string{"text-tier"}}, "sighted-tier", false},
		{
			"only the main model listed",
			tierTurn{tier: "sighted", vision: []string{"main-model"}},
			"sighted-tier",
			false,
		},
		{
			"fallback not listed",
			tierTurn{noTier: true, vision: []string{"main-model"}, fallbacks: []string{"text-tier"}},
			"main-model", false,
		},
		{"cron model turn", tierTurn{
			noTier: true, vision: []string{"main-model"},
			sessionKey: CronModelSessionPrefix + "job1",
		}, "main-model", false},
		// The attached file reaches the call as an [audio:/path] tag, as it does
		// without the list: only inline audio keeps the image off the model.
		{
			"image plus an attached voice note",
			tierTurn{tier: "sighted", vision: sighted, voiceNote: true},
			"sighted-tier",
			true,
		},
		{
			"image plus inline audio",
			tierTurn{tier: "sighted", vision: sighted, media: []string{"data:audio/ogg;base64,AAAA"}},
			"sighted-tier", false,
		},
		{"no env", tierTurn{tier: "sighted"}, "sighted-tier", false},
	}
	for _, tc := range cases {
		for _, inline := range []bool{false, true} {
			name := fmt.Sprintf("%s (inline=%v)", tc.name, inline)
			tc.turn.inline = inline
			provider := &scriptedTierProvider{visionResp: description}
			if tc.turn.loadImage {
				provider.tool, provider.toolRounds = "load_image", 1
			}
			resp, err := runTextTierTurn(t, provider, tc.turn)
			if err != nil {
				t.Fatalf("%s: processMessage: %v", name, err)
			}
			if resp != "answered by "+tc.answerer {
				t.Fatalf("%s: response = %q, want %s to answer", name, resp, tc.answerer)
			}
			wantDelegations := 1
			if tc.direct {
				wantDelegations = 0
			}
			if n := provider.delegationCalls(); n != wantDelegations {
				t.Fatalf("%s: vision sub-calls = %d, want %d", name, n, wantDelegations)
			}
			calls := provider.turnCalls()
			for i, c := range calls {
				if c.model != tc.answerer {
					t.Fatalf("%s: call %d on %q, want %s", name, i, c.model, tc.answerer)
				}
			}
			last := calls[len(calls)-1]
			if tc.turn.voiceNote && !strings.Contains(last.content, "[audio:") {
				t.Fatalf("%s: answering call lost the voice note's path tag", name)
			}
			described := strings.Contains(last.content, description)
			if tc.direct != (last.media && !described) {
				t.Fatalf("%s: answering call media=%v described=%v, want the image raw=%v",
					name, last.media, described, tc.direct)
			}
		}
	}
}

// A model declared to read images that refuses them, for having no eyes or
// for the image's size, dimensions or format, gets the same call again with
// the vision model's description. (seucaranguejo fork)
func TestImageTurn_DeclaredModelThatRefusesImagesGetsTheDescription(t *testing.T) {
	const description = "a bar chart of monthly sales"
	textTier := []string{"text-tier"}
	for _, refusal := range []error{
		nil, // text-tier's own "does not support image input"
		errors.New("API request failed:\n  Status: 413\n  Body:   {\"error\":{\"message\":\"Request Entity Too Large\"}}"),
		errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":" +
			"\"messages.0.content.1.image.source.base64: image exceeds 5 MB maximum: 7032940 bytes > 5242880 bytes\"}}"),
		errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":" +
			"\"messages.0.content.1.image: image dimensions exceed max allowed size: 8000 pixels\"}}"),
		errVisionUnsupportedFormat,
		// A wording no list here knows: a client error on a call with raw images.
		errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":\"Could not process image\"}}"),
		// Wordings that read as an invalid image: the vision model may still decode it.
		errUnsupportedImageData,
		errInvalidBase64Image,
	} {
		provider := &scriptedTierProvider{visionResp: description, imageErr: refusal}
		resp, err := runTextTierTurn(t, provider, tierTurn{vision: textTier})
		if err != nil {
			t.Fatalf("%v: processMessage: %v", refusal, err)
		}
		if resp != "answered by text-tier" {
			t.Fatalf("%v: response = %q, want the picked tier to answer", refusal, resp)
		}
		calls := provider.turnCalls()
		if len(calls) < 2 || !calls[0].media {
			t.Fatalf("%v: turn calls = %+v, want the first one to carry the image", refusal, calls)
		}
		for i, c := range calls[1:] {
			if c.model != "text-tier" || c.media || !strings.Contains(c.content, description) ||
				strings.Contains(c.content, imageNotSeenNote) || strings.Contains(c.content, unreadableImageNote) {
				t.Fatalf("%v: call %d on %q with media=%v, want text-tier with the description, no image and no note",
					refusal, i+1, c.model, c.media)
			}
		}
		if n := provider.delegationCalls(); n != 1 {
			t.Fatalf("%v: vision sub-calls = %d, want 1", refusal, n)
		}
	}

	// The vision model refuses the image as invalid too: the turn answers with
	// the unreadable-image note, as it does without the list.
	for name, vision := range map[string][]string{"without the list": nil, "listed": textTier} {
		provider := &scriptedTierProvider{
			visionErrs: []error{errUnsupportedImageData},
			imageErr:   errUnsupportedImageData,
		}
		resp, err := runTextTierTurn(t, provider, tierTurn{vision: vision})
		if err != nil {
			t.Fatalf("%s, invalid for the vision model too: processMessage: %v", name, err)
		}
		calls := provider.turnCalls()
		last := calls[len(calls)-1]
		if resp != "answered by text-tier" || last.media || !strings.Contains(last.content, unreadableImageNote) {
			t.Fatalf("%s, invalid for the vision model too: response = %q, last call media=%v, want text-tier "+
				"answering with the unreadable-image note", name, resp, last.media)
		}
		if n := provider.delegationCalls(); n != 1 {
			t.Fatalf("%s, invalid for the vision model too: vision sub-calls = %d, want 1", name, n)
		}
	}

	// The rest of the turn too: an image load_image brings after the refusal
	// gets its own description instead of going raw to the model that refused.
	provider := &scriptedTierProvider{
		visionResp: description,
		imageErr:   errors.New("API request failed: Status: 400 Body: text-tier does not support image input"),
		tool:       "load_image",
		toolRounds: 1,
	}
	if _, err := runTextTierTurn(t, provider, tierTurn{inline: true, loadImage: true, vision: textTier}); err != nil {
		t.Fatalf("processMessage after load_image: %v", err)
	}
	for i, c := range provider.turnCalls()[1:] {
		if c.media {
			t.Fatalf("call %d after the refusal carries an image raw, want its description", i+1)
		}
	}
	if n := provider.delegationCalls(); n != 2 {
		t.Fatalf("vision sub-calls = %d, want 2: the user's image and the loaded one", n)
	}

	// The same image inline in the history: its copy there is settled by the
	// description too, so the model that refused does not get it again.
	provider = &scriptedTierProvider{visionResp: description}
	if _, err := runTextTierTurn(t, provider, tierTurn{inline: true, vision: textTier, history: []providers.Message{
		{Role: "user", Content: "look at this", Media: []string{testImageDataURL}},
		{Role: "assistant", Content: "a chart"},
	}}); err != nil {
		t.Fatalf("processMessage with the image in the history: %v", err)
	}
	for i, c := range provider.turnCalls()[1:] {
		if c.media || strings.Contains(c.content, imageNotSeenNote) {
			t.Fatalf("call %d after the refusal: history's copy raw=%v, left out unseen=%v, want it described",
				i+1, c.media, strings.Contains(c.content, imageNotSeenNote))
		}
	}
}

// A declared model refused the image and no description came: the call goes
// to the vision model with the image, as it would without the list.
// (seucaranguejo fork)
func TestImageTurn_DeclaredModelRefusalWithoutADescriptionGoesToTheVisionModel(t *testing.T) {
	for name, tc := range map[string]struct {
		turn       tierTurn
		visionErrs []error
	}{
		"vision upstream down": {tierTurn{vision: []string{"text-tier"}}, []error{errVisionUnavailable}},
		"delegation off":       {tierTurn{vision: []string{"text-tier"}, noDelegate: true}, nil},
	} {
		provider := &scriptedTierProvider{visionErrs: tc.visionErrs}
		resp, err := runTextTierTurn(t, provider, tc.turn)
		if err != nil {
			t.Fatalf("%s: processMessage: %v", name, err)
		}
		if resp != "answered by vision-model" {
			t.Fatalf("%s: response = %q, want the vision model to answer", name, resp)
		}
		calls := provider.turnCalls()
		if last := calls[len(calls)-1]; last.model != "vision-model" || !last.media {
			t.Fatalf("%s: answering call on %q with media=%v, want the vision model with the image",
				name, last.model, last.media)
		}
	}
}

// The picked model is gone and the call falls back to the flash: the raw image
// reaches it only if the list names it too. (seucaranguejo fork)
func TestImageTurn_RemovedDeclaredModelFallsBackThroughTheList(t *testing.T) {
	const description = "a bar chart of monthly sales"
	history := []providers.Message{
		{Role: "user", Content: "look at this", Media: []string{testImageDataURL}},
		{Role: "assistant", Content: "a chart"},
	}
	for name, tc := range map[string]struct {
		vision  []string
		history bool // the same image inline in the history too
		direct  bool
	}{
		"flash not listed":                   {[]string{"sighted-tier"}, false, false},
		"flash not listed, image in history": {[]string{"sighted-tier"}, true, false},
		"flash listed":                       {[]string{"sighted-tier", "main-model"}, false, true},
	} {
		turn := tierTurn{tier: "sighted", vision: tc.vision}
		if tc.history {
			turn.inline, turn.history = true, history
		}
		provider := &scriptedTierProvider{visionResp: description, missing: "sighted-tier"}
		resp, err := runTextTierTurn(t, provider, turn)
		if err != nil {
			t.Fatalf("%s: processMessage: %v", name, err)
		}
		if resp != "answered by main-model" {
			t.Fatalf("%s: response = %q, want the flash to answer", name, resp)
		}
		calls := provider.turnCalls()
		last := calls[len(calls)-1]
		described := strings.Contains(last.content, description)
		if last.media != tc.direct || described == tc.direct {
			t.Fatalf(
				"%s: flash call media=%v described=%v, want the image raw=%v",
				name,
				last.media,
				described,
				tc.direct,
			)
		}
	}
}

// The vision model rejected the delegation and the call stays on the model that
// refused the images: it goes on as it would without the list, with no extra
// call that sends them raw again. (seucaranguejo fork)
func TestImageTurn_DeclaredModelRefusalOnTheSameModelCostsNoExtraCall(t *testing.T) {
	calls := map[bool]int{}
	for _, listed := range []bool{false, true} {
		turn := tierTurn{}
		if listed {
			turn.vision = []string{"text-tier"}
		}
		provider := &scriptedTierProvider{visionErrs: []error{errVisionInvalidArgument}}
		resp, err := runTextTierTurn(t, provider, turn)
		if err != nil {
			t.Fatalf("listed=%v: processMessage: %v", listed, err)
		}
		if resp != "answered by text-tier" {
			t.Fatalf("listed=%v: response = %q, want the picked tier to answer", listed, resp)
		}
		calls[listed] = len(provider.turnCalls())
	}
	if calls[true] != calls[false] {
		t.Fatalf("turn calls = %d with the list, %d without it, want the same", calls[true], calls[false])
	}
}

// A declared model refuses the raw image with an error the loop reads as about
// the context: a 413 on a session near its window, or BytePlus's
// InvalidParameter. The turn answers as it does without the list.
// (seucaranguejo fork)
func TestImageTurn_DeclaredModelRefusalReadAsContextGetsTheDescription(t *testing.T) {
	const description = "a bar chart of monthly sales"
	probe := &scriptedTierProvider{visionResp: description}
	if _, err := runTextTierTurn(t, probe, tierTurn{vision: []string{"text-tier"}, window: 1_000_000}); err != nil {
		t.Fatalf("probe: %v", err)
	}
	// Fits the nominal window, past the refusal window isSizeRefusal reads.
	nearWindow := probe.turnCalls()[0].tokens + 200
	for name, tc := range map[string]struct {
		refusal error
		window  int
	}{
		"413 near the window": {
			errors.New("API request failed:\n  Status: 413\n  Body:   {\"error\":{\"message\":\"Request Entity Too Large\"}}"),
			nearWindow,
		},
		"BytePlus InvalidParameter": {
			errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":{\"code\":\"InvalidParameter\"," +
				"\"message\":\"The image size exceeds the limit.\"}}"),
			1_000_000,
		},
	} {
		for _, listed := range []bool{false, true} {
			turn := tierTurn{window: tc.window}
			if listed {
				turn.vision = []string{"text-tier"}
			}
			provider := &scriptedTierProvider{visionResp: description, imageErr: tc.refusal}
			resp, err := runTextTierTurn(t, provider, turn)
			if err != nil || resp != "answered by text-tier" {
				t.Fatalf("%s, listed=%v: resp=%q err=%v, want the tier to answer", name, listed, resp, err)
			}
			calls := provider.turnCalls()
			if last := calls[len(calls)-1]; last.media || !strings.Contains(last.content, description) {
				t.Fatalf("%s, listed=%v: answering call media=%v, want the description", name, listed, last.media)
			}
		}
	}
}

// Another image inline in the history, from an earlier turn, which the model
// reads; the current one it refuses for its size. The call goes back to it
// described, with the older image still raw, as it does without the list.
// (seucaranguejo fork)
func TestImageTurn_DeclaredModelRefusalWithAnotherImageInTheHistory(t *testing.T) {
	const description = "a bar chart of monthly sales"
	const earlier = "data:image/png;base64,c21hbGwgaW1hZ2U="
	tooLarge := errors.New("API request failed:\n  Status: 400\n  Body:   {\"error\":{\"message\":" +
		"\"messages.0.content.1.image.source.base64: image exceeds 5 MB maximum: 7032940 bytes > 5242880 bytes\"}}")
	var answering [2]scriptedCall
	for i, vision := range [][]string{nil, {"sighted-tier"}} {
		provider := &scriptedTierProvider{visionResp: description, imageErr: tooLarge, acceptedImage: earlier}
		resp, err := runTextTierTurn(
			t,
			provider,
			tierTurn{tier: "sighted", vision: vision, history: []providers.Message{
				{Role: "user", Content: "and this one?", Media: []string{earlier}},
				{Role: "assistant", Content: "a small icon"},
			}},
		)
		if err != nil || resp != "answered by sighted-tier" {
			t.Fatalf("vision=%v: resp=%q err=%v, want the tier to answer", vision, resp, err)
		}
		calls := provider.turnCalls()
		answering[i] = calls[len(calls)-1]
		if !answering[i].media || !strings.Contains(answering[i].content, description) {
			t.Fatalf("vision=%v: answering call media=%v, want the older image raw and the description",
				vision, answering[i].media)
		}
	}
	// Each run has its own workspace; the conversation from the earlier turn on is the same.
	conversation := func(c scriptedCall) string {
		start := strings.Index(c.content, "and this one?")
		if start < 0 {
			t.Fatalf("answering call lost the current turn: %s", c.content)
		}
		return regexp.MustCompile(`\S*/chart\.png`).ReplaceAllString(c.content[start:], "chart.png")
	}
	if answering[0].model != answering[1].model || conversation(answering[0]) != conversation(answering[1]) {
		t.Fatalf("answering call with the list:\n%s\nwithout it:\n%s\nwant the same",
			conversation(answering[1]), conversation(answering[0]))
	}
}
