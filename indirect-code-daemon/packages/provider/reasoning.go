package provider

import "strings"

var reasoningLevelOrder = []string{"", "minimum", "low", "medium", "high", "xhigh", "max"}

// isExplicitReasoningAllowlist reports whether levelMap enumerates an explicit
// catalog of supported reasoning tiers (every entry maps a non-empty canonical
// level to itself, as populated from gateway reasoning_parameters.efforts).
// Maps containing remaps (e.g. "minimum":"low") or explicit removals (e.g.
// "high":"") act as delta overrides over defaultReasoningLevels instead.
func isExplicitReasoningAllowlist(levelMap map[string]string) bool {
	if len(levelMap) == 0 {
		return false
	}
	for k, v := range levelMap {
		nk := NormalizeReasoning(k)
		nv := NormalizeReasoning(v)
		if nk == "" || nv == "" || nk != nv {
			return false
		}
	}
	return true
}

// AvailableReasoningLevels returns the distinct reasoning levels supported by
// a model. Optional per-model overrides can remove, remap, or extend protocol
// defaults; identity allowlists enumerate the model's exact supported tiers.
// The empty string represents off.
func AvailableReasoningLevels(model Model) []string {
	defaults := defaultReasoningLevels(model)
	if !model.Reasoning || len(model.ReasoningLevelMap) == 0 {
		return defaults
	}

	available := map[string]bool{"": true}
	if isExplicitReasoningAllowlist(model.ReasoningLevelMap) {
		for _, mapped := range model.ReasoningLevelMap {
			if effective := NormalizeReasoning(mapped); reasoningLevelRank(effective) > 0 {
				available[effective] = true
			}
		}
	} else {
		for _, level := range reasoningLevelOrder[1:] {
			if !containsReasoningLevel(defaults, level) {
				if _, overridden := model.ReasoningLevelMap[level]; !overridden {
					continue
				}
			}
			effective := level
			if mapped, overridden := model.ReasoningLevelMap[level]; overridden {
				effective = NormalizeReasoning(mapped)
			}
			if reasoningLevelRank(effective) > 0 {
				available[effective] = true
			}
		}
	}

	levels := []string{""}
	for _, level := range reasoningLevelOrder[1:] {
		if available[level] {
			levels = append(levels, level)
		}
	}
	return levels
}

func defaultReasoningLevels(model Model) []string {
	if !model.Reasoning {
		return []string{""}
	}
	return []string{"", "low", "medium", "high"}
}

func containsReasoningLevel(levels []string, target string) bool {
	for _, level := range levels {
		if level == target {
			return true
		}
	}
	return false
}

// ClampReasoningForModel maps a configured level to the nearest level exposed
// for the active model. Ties prefer the higher level (e.g. "medium" on a model
// advertising ["low","high","xhigh","max"] maps cleanly to "high" rather than
// downgrading to "low" or forwarding an unsupported "medium" tier).
func ClampReasoningForModel(model Model, level string) string {
	normalized := NormalizeReasoning(level)
	if normalized == "" {
		return ""
	}
	available := AvailableReasoningLevels(model)
	if mapped, overridden := model.ReasoningLevelMap[normalized]; overridden {
		target := NormalizeReasoning(mapped)
		if target != "" && containsReasoningLevel(available, target) {
			return target
		}
	}
	for _, candidate := range available {
		if candidate == normalized {
			return candidate
		}
	}
	return nearestReasoningLevel(available, normalized)
}

func nearestReasoningLevel(available []string, requested string) string {
	if requested == "" || len(available) == 1 {
		return ""
	}
	requestedRank := reasoningLevelRank(requested)
	if requestedRank == 0 {
		return ""
	}
	best, bestDistance := available[1], len(reasoningLevelOrder)
	for _, candidate := range available[1:] {
		distance := reasoningLevelRank(candidate) - requestedRank
		if distance < 0 {
			distance = -distance
		}
		if distance <= bestDistance {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

func reasoningLevelRank(level string) int {
	for rank, candidate := range reasoningLevelOrder {
		if candidate == level {
			return rank
		}
	}
	return 0
}

// NormalizeReasoning canonicalizes user-facing reasoning levels.
// Empty string means reasoning is disabled. "maximum" remains
// an alias for xhigh; "max" is the separate opt-in tier above it.
func NormalizeReasoning(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "off", "none", "no", "false", "disabled":
		return ""
	case "min", "minimal", "minimum":
		return "minimum"
	case "low":
		return "low"
	case "med", "medium":
		return "medium"
	case "hi", "high":
		return "high"
	case "xhigh", "maximum":
		return "xhigh"
	case "max":
		return "max"
	default:
		return strings.ToLower(strings.TrimSpace(level))
	}
}

// ReasoningBudget returns the approximate token budget for reasoning-capable
// providers that accept explicit budgets.
func ReasoningBudget(level string) int {
	switch NormalizeReasoning(level) {
	case "minimum":
		return 1024
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high":
		return 16384
	case "xhigh", "max":
		return 32768
	default:
		return 0
	}
}

// AnthropicAdaptiveEffort maps user-facing reasoning levels onto the
// effort enum used by adaptive-thinking models. These models reject explicit
// thinking budgets; reasoning depth is controlled by output_config.effort.
func AnthropicAdaptiveEffort(level string) string {
	switch NormalizeReasoning(level) {
	case "minimum", "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}
