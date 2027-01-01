package config

import (
	"errors"
	"maps"
	"math"
	"slices"

	"switchboard/internal/usage"
)

// TierNames lists the job tiers, highest first. A run only ever moves down.
var TierNames = []string{"top", "critical", "normal", "chore"}

// DefaultTier is used when tier routing is on and no --tier is given. It must
// never be top, which is only entered by asking for it.
const DefaultTier = "normal"

// TierTools are the tools that may have a model in a tier. Metered Grok is in none.
var TierTools = []string{"claude", "codex", "agy"}

// tierModels is the one place that maps tiers to model IDs. [tiers.<name>] in
// the config overrides single entries. A missing tool has no model in the tier.
//
// Sources: Codex ~/.codex/models_cache.json, the maintained Claude list in
// internal/usage/models.go, and `agy models` (the -high effort variants).
var tierModels = map[string]map[string]string{
	"top":      {"claude": "claude-fable-5-2", "codex": "gpt-6.3-astra"},
	"critical": {"claude": "claude-opus-5-5", "codex": "gpt-6.2-sol", "agy": "gemini-4-neon-high"},
	"normal":   {"claude": "claude-sonnet-5-5", "codex": "gpt-6.1-terra", "agy": "gemini-helium-high"},
	"chore":    {"claude": "claude-haiku-5-5", "codex": "gpt-6-luna"},
}

// TierModels is a copy of the built-in table.
func TierModels() map[string]map[string]string {
	out := map[string]map[string]string{}
	for tier, models := range tierModels {
		out[tier] = maps.Clone(models)
	}
	return out
}

// TiersFrom returns tier and every tier below it, or nil for an unknown name.
func TiersFrom(tier string) []string {
	if i := slices.Index(TierNames, tier); i >= 0 {
		return TierNames[i:]
	}
	return nil
}

// TierModel is the tool's model in the tier, or "" when it has none.
func (c Config) TierModel(tier, tool string) string { return c.Tiers[tier][tool] }

// loadTiers validates [tiers] and merges it over the built-in table. An empty
// model takes the tool out of the tier.
func (c *Config) loadTiers() error {
	if math.IsNaN(c.TierStopAtPct) || c.TierStopAtPct <= 0 || c.TierStopAtPct > 100 {
		return errors.New("tier_stop_at_pct must be above 0 and at most 100")
	}
	merged := TierModels()
	for tier, models := range c.Tiers {
		if merged[tier] == nil {
			return errors.New("tiers must be top, critical, normal or chore")
		}
		for tool, model := range models {
			if !slices.Contains(TierTools, tool) {
				return errors.New("tiers may only name models for claude, codex and agy")
			}
			if model == "" {
				delete(merged[tier], tool)
				continue
			}
			if !usage.ValidModelID(model) {
				return errors.New("invalid model in tiers")
			}
			merged[tier][tool] = model
		}
	}
	c.Tiers = merged
	return nil
}
