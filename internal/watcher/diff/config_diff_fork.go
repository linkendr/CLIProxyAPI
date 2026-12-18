package diff

import (
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// appendForkConfigChanges adds the change lines of the fork's config keys. Like
// BuildConfigChangeDetails, it compares Claude keys one by one only while their
// count is unchanged.
func appendForkConfigChanges(changes []string, oldCfg, newCfg *config.Config) []string {
	if oldCfg.MaxClientRetryAfterSeconds != newCfg.MaxClientRetryAfterSeconds {
		changes = append(changes, fmt.Sprintf("max-client-retry-after-seconds: %d -> %d", oldCfg.MaxClientRetryAfterSeconds, newCfg.MaxClientRetryAfterSeconds))
	}
	if len(oldCfg.ClaudeKey) != len(newCfg.ClaudeKey) {
		return changes
	}
	for i := range oldCfg.ClaudeKey {
		o, n := strings.TrimSpace(oldCfg.ClaudeKey[i].FallbackWhen), strings.TrimSpace(newCfg.ClaudeKey[i].FallbackWhen)
		if o != n {
			changes = append(changes, fmt.Sprintf("claude[%d].fallback-when: %s -> %s", i, o, n))
		}
	}
	return changes
}
