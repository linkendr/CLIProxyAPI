package config

import "strings"

// ForkConfig holds the fork's top-level settings. Config embeds it inline, so its
// fields keep their YAML and JSON keys at the top level and read as cfg.<Field>.
type ForkConfig struct {
	// MaxClientRetryAfterSeconds caps the Retry-After header on OpenAI-compatible responses
	// (/v1/chat/completions, /v1/completions, /v1/responses and related routes). 0 disables the cap.
	// Claude routes always keep the real value. The error body keeps the real reset time.
	MaxClientRetryAfterSeconds int `yaml:"max-client-retry-after-seconds" json:"max-client-retry-after-seconds"`
}

// ForkRoutingConfig holds the fork's routing settings, embedded inline in RoutingConfig.
// The fork also adds two values for RoutingConfig.Strategy: "earliest-reset" picks the
// credential whose weekly usage window resets soonest, and "pace" spreads each credential's
// weekly quota over the time left in its window (tuned by Pace).
type ForkRoutingConfig struct {
	// Pace tunes the "pace" strategy. Hot-reloadable.
	Pace PaceConfig `yaml:"pace,omitempty" json:"pace,omitempty"`

	// ReserveGate keeps part of each Claude account's quota for exempt callers. Hot-reloadable.
	ReserveGate ReserveGateConfig `yaml:"reserve-gate,omitempty" json:"reserve-gate,omitempty"`
}

// normalizeForkRoutingStrategy is NormalizeRoutingStrategy for the fork's strategies. The
// names match coreauth.RoutingStrategyEarliestReset and coreauth.RoutingStrategyPace, which
// this package cannot import.
func normalizeForkRoutingStrategy(strategy string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "earliest-reset", "earliestreset", "er":
		return "earliest-reset", true
	case "pace":
		return "pace", true
	default:
		return "", false
	}
}

// ForkClaudeKey holds the fork's Claude API key settings, embedded inline in ClaudeKey.
type ForkClaudeKey struct {
	// FallbackWhen makes this credential a conditional fallback. Supported values:
	// "model-limit" serves a model only while every higher-priority credential that
	// supports it is blocked for that model by a model-scoped limit; "limit" also
	// accepts a credential-wide quota block (shared 5h or 7d window). Empty keeps
	// ordinary priority selection.
	FallbackWhen string `yaml:"fallback-when,omitempty" json:"fallback-when,omitempty"`
}

// validateForkConfig checks the fork's settings of a decoded config. Unknown keys under
// routing.reserve-gate are refused before decoding, by validateReserveGateYAML, so they
// keep an optional deployment in standby like any decode error.
func (cfg *Config) validateForkConfig() error {
	if err := cfg.ValidateClaudeFallbackWhen(); err != nil {
		return err
	}
	if err := cfg.Routing.ReserveGate.Validate(); err != nil {
		return err
	}
	return cfg.Routing.Pace.Validate()
}
