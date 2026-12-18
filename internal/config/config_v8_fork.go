package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// forkV8Prefixes maps the fork's legacy keys to their v8 paths. buildV8Paths adds them
// to upstream's prefixes.
var forkV8Prefixes = []configPath{
	{"max-client-retry-after-seconds", "routing.cooldown.max-client-retry-after-seconds"},
}

// fallback-when is a shared v8 key-group field: a group may set it for all its keys.
// validateForkV8Groups refuses it outside Claude groups.
func init() {
	sharedKeyFields["fallback-when"] = true
}

// validateForkV8Groups refuses fallback-when in the groups and keys of any provider but
// Claude. OpenAI-compatibility groups are copied as they are, so they are left alone.
// Nodes of the wrong shape are skipped: ExpandV8Groups reports them with its own errors.
func validateForkV8Groups(groups *yaml.Node, provider string) error {
	if provider == "claude" || provider == "openai-compatibility" || groups.Kind != yaml.SequenceNode {
		return nil
	}
	for _, group := range groups.Content {
		if group.Kind != yaml.MappingNode {
			continue
		}
		if findMapKeyIndex(group, "fallback-when") >= 0 {
			return fmt.Errorf("api-keys.%s: unsupported group field fallback-when", provider)
		}
		keys := yamlPath(group, "keys")
		if keys == nil || keys.Kind != yaml.SequenceNode {
			continue
		}
		for _, key := range keys.Content {
			if yamlPath(key, "fallback-when") != nil {
				return fmt.Errorf("api-keys.%s: fallback-when is only supported for claude", provider)
			}
		}
	}
	return nil
}
