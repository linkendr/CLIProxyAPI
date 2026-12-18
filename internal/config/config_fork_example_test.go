package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// config.fork.example.yaml must stay a valid v8 config, with its commented API-key
// examples uncommented as operators do. ValidateV8Config refuses unknown keys, so every
// example key must sit at a path the v8 layout knows.
func TestForkExampleLoadsInV8Layout(t *testing.T) {
	example, err := os.ReadFile(filepath.Join("..", "..", "config.fork.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(example), "\r\n", "\n")
	_, block, found := strings.Cut(text, "# BEGIN API KEY EXAMPLES\n")
	if !found {
		t.Fatal("config.fork.example.yaml is missing the API-key examples")
	}
	block, _, found = strings.Cut(block, "# END API KEY EXAMPLES")
	if !found {
		t.Fatal("config.fork.example.yaml is missing the end of the API-key examples")
	}
	var uncommented strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(block, "\n"), "\n") {
		if line == "" {
			continue
		}
		uncommented.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "#"), " "))
		uncommented.WriteByte('\n')
	}
	data := []byte(text + "\n" + uncommented.String())
	if err = ValidateV8Config(data); err != nil {
		t.Fatalf("fork example is not a valid v8 config: %v", err)
	}
	cfg, err := ParseConfigBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	pace := cfg.Routing.Pace
	if pace.OverrideHours == nil || *pace.OverrideHours != 24 || pace.SwitchMargin == nil || *pace.SwitchMargin != 0.10 {
		t.Fatalf("routing.pace did not load: %+v", pace)
	}
	if len(cfg.ClaudeKey) != 1 || cfg.ClaudeKey[0].FallbackWhen != ClaudeFallbackWhenModelLimit {
		t.Fatalf("claude fallback-when example did not load: %+v", cfg.ClaudeKey)
	}
}
