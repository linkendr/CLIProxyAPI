package diff

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestBuildConfigChangeDetails_ClaudeFallbackWhen(t *testing.T) {
	oldCfg := &config.Config{ClaudeKey: []config.ClaudeKey{{APIKey: "key"}}}
	newCfg := &config.Config{ClaudeKey: []config.ClaudeKey{{APIKey: "key", ForkClaudeKey: config.ForkClaudeKey{FallbackWhen: "model-limit"}}}}
	expectContains(t, BuildConfigChangeDetails(oldCfg, newCfg), "claude[0].fallback-when:  -> model-limit")
}

func TestBuildConfigChangeDetails_MaxClientRetryAfterSeconds(t *testing.T) {
	oldCfg, newCfg := &config.Config{}, &config.Config{}
	newCfg.MaxClientRetryAfterSeconds = 60
	expectContains(t, BuildConfigChangeDetails(oldCfg, newCfg), "max-client-retry-after-seconds: 0 -> 60")
}
