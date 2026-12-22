package agent

import (
	"context"
	"slices"
	"strings"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// routeImagesDirect puts a call whose current turn carries only images on the
// model that answers it anyway, the picked tier or else the main one, when
// VisionModels names every candidate of it, and reports whether it did. The
// images then go raw: no description from the vision model, no swap to it.
// A turn with inline audio or video keeps today's routing, and a cron turn
// keeps its model. With no tier, a turn the light model would answer goes to
// the main one, as routeMediaTurn does with an image. (seucaranguejo fork)
func (p *Pipeline) routeImagesDirect(ts *turnState, exec *turnExecution) (bool, error) {
	if p == nil || ts == nil || ts.agent == nil || exec == nil {
		return false, nil
	}
	exec.directImages = false
	if exec.directImagesRefused || strings.HasPrefix(ts.sessionKey, CronModelSessionPrefix) ||
		!imagesOnlyMedia(currentTurnMessages(exec.callMessages, exec.currentTurnStart)) {
		return false, nil
	}
	// An unknown tier stays on the main model, as in routeModelTierTurn.
	candidates, modelName := ts.agent.Candidates, strings.TrimSpace(ts.agent.Model)
	if tier := ts.agent.TierCandidates[strings.TrimSpace(ts.modelTier)]; len(tier) > 0 {
		candidates, modelName = tier, tier[0].Model
	}
	if len(candidates) == 0 || !allReadImages(p.Cfg.Agents.Defaults.VisionModels, candidates) {
		return false, nil
	}
	if err := p.activateMediaModel(ts, exec, candidates, modelName, "model_reads_images"); err != nil {
		return false, err
	}
	exec.directImages = true
	return true, nil
}

// rerouteTurnModel picks the call's model again in the retry loop, after it
// learned the raw images cannot stay where they are. A new model gets the
// call's options fallbackToSmart gives one. (seucaranguejo fork)
func (p *Pipeline) rerouteTurnModel(ctx context.Context, ts *turnState, exec *turnExecution) error {
	from := exec.activeModel
	if err := p.routeTurnModel(ctx, ts, exec); err != nil || exec.activeModel == from {
		return err
	}
	exec.llmModel = exec.activeModel
	delete(exec.llmOpts, "reasoning_effort")
	delete(exec.llmOpts, "native_search")
	exec.useNativeSearch = false
	applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)
	return nil
}

// isRawImageRefusal reports whether a model that got raw images refused the
// call over them: no eyes, a 413, or any error ClassifyError reads as a format
// error (a 400 in any wording, BytePlus's InvalidParameter included). A
// refusal read as about the context counts too: rerouted once, the call comes
// back described and goes on to compaction, where it would be without
// VisionModels. The status decides before the wording: a transient error, a
// 401, 403, 402 or 429, a 404 and a 422 that does not read as a format error
// keep today's handling. (seucaranguejo fork)
func isRawImageRefusal(err error) bool {
	if isVisionUnsupportedError(err) || isImageRefusal(err) {
		return true
	}
	if _, transient := transientLLMRetryReason(err); transient {
		return false
	}
	failErr := providers.ClassifyError(err, "", "")
	return failErr != nil && failErr.Reason == providers.FailoverFormat
}

// allReadImages reports whether vision names every candidate by model_name: a
// fallback that does not read images would get them raw too.
func allReadImages(vision []string, candidates []providers.FallbackCandidate) bool {
	for _, c := range candidates {
		name := modelAliasFromCandidateIdentityKey(c.IdentityKey)
		if name == "" || !slices.Contains(vision, name) {
			return false
		}
	}
	return true
}

// hasRawImages reports whether messages still carry an image as it is.
// (seucaranguejo fork)
func hasRawImages(messages []providers.Message) bool {
	return slices.ContainsFunc(messages, func(m providers.Message) bool { return len(dataImages(m.Media)) > 0 })
}

// imagesOnlyMedia reports whether messages carry a loaded image and no inline
// audio or video. An attached file is a path tag by now, which goes as it does
// without VisionModels, and a path tag alone was never loaded either.
func imagesOnlyMedia(messages []providers.Message) bool {
	images := false
	for _, msg := range messages {
		for _, ref := range msg.Media {
			ref = strings.TrimSpace(ref)
			switch {
			case strings.HasPrefix(ref, dataImageURLPrefix):
				images = true
			case strings.HasPrefix(ref, "data:audio/"), strings.HasPrefix(ref, "data:video/"):
				return false
			case ref != "" && !strings.HasPrefix(ref, "data:"):
				if t := inferMediaType(ref, ""); t == "audio" || t == "video" {
					return false
				}
			}
		}
	}
	return images
}
