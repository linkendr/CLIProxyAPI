package synthesizer

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// applyClaudeKeyForkAttributes sets the auth attributes of the fork's Claude key settings.
func applyClaudeKeyForkAttributes(ck config.ClaudeKey, attrs map[string]string) {
	if fallback, ok := config.NormalizeClaudeFallbackWhen(ck.FallbackWhen); ok && fallback != "" {
		attrs[coreauth.AttributeFallbackWhen] = fallback
	}
}
