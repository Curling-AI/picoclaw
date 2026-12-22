package agent

import (
	"slices"
	"strings"

	"github.com/sipeed/picoclaw/pkg/logger"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// routeImagesDirect puts a call whose current turn carries only images on the
// model that answers it anyway, the picked tier or else the main one, when
// VisionModels names every candidate of it, and reports whether it did. The
// images then go raw: no description from the vision model, no swap to it.
// A turn with audio or video keeps today's routing, and a cron turn keeps its
// model. (seucaranguejo fork)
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
	changed, err := p.activateModel(ts, exec, candidates, modelName)
	if err != nil {
		return false, err
	}
	exec.directImages = true
	if changed {
		logger.InfoCF("agent", "Media turn routing selected model", map[string]any{
			"agent_id":   ts.agent.ID,
			"reason":     "model_reads_images",
			"model":      exec.activeModel,
			"model_name": exec.llmModelName,
		})
	}
	return true, nil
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

// imagesOnlyMedia reports whether messages carry a loaded image and no audio
// or video. A path tag alone was never loaded, so it does not count.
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
