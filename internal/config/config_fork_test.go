package config

import (
	"testing"

	"github.com/MoeForge/moego/json"
)

// The fork structs are embedded, so the management API's JSON keeps every fork key
// where it was before: at the top level, under routing and in each Claude key.
func TestForkConfigJSONKeys(t *testing.T) {
	hours := 12.0
	cfg := &Config{ClaudeKey: []ClaudeKey{{APIKey: "k"}}}
	cfg.MaxClientRetryAfterSeconds = 7
	cfg.Routing.Pace.OverrideHours = &hours
	cfg.Routing.ReserveGate.Enabled = true
	cfg.ClaudeKey[0].FallbackWhen = "limit"
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		MaxClientRetryAfterSeconds int `json:"max-client-retry-after-seconds"`
		Routing                    struct {
			Pace        map[string]float64 `json:"pace"`
			ReserveGate map[string]any     `json:"reserve-gate"`
		} `json:"routing"`
		ClaudeKey []map[string]any `json:"claude-api-key"`
	}
	if err = json.Unmarshal(data, &shape); err != nil {
		t.Fatal(err)
	}
	if shape.MaxClientRetryAfterSeconds != 7 || shape.Routing.Pace["override-hours"] != 12 || shape.Routing.ReserveGate["enabled"] != true || shape.ClaudeKey[0]["fallback-when"] != "limit" {
		t.Fatalf("fork keys moved in the JSON: %s", data)
	}
	var back Config
	if err = json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.MaxClientRetryAfterSeconds != 7 || *back.Routing.Pace.OverrideHours != 12 || !back.Routing.ReserveGate.Enabled || back.ClaudeKey[0].FallbackWhen != "limit" {
		t.Fatal("fork keys did not decode from the JSON")
	}
}

// max-client-retry-after-seconds lives at routing.cooldown in the v8 layout and at the
// top level in the legacy layout; both reach the same field.
func TestForkConfigMaxClientRetryAfterLayouts(t *testing.T) {
	for name, raw := range map[string]string{
		"v8":     "routing:\n  cooldown:\n    max-client-retry-after-seconds: 30\n",
		"legacy": "max-client-retry-after-seconds: 30\n",
	} {
		cfg, err := ParseConfigBytes([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.MaxClientRetryAfterSeconds != 30 {
			t.Fatalf("%s: max-client-retry-after-seconds = %d, want 30", name, cfg.MaxClientRetryAfterSeconds)
		}
	}
	if err := ValidateV8Config([]byte("routing:\n  cooldown:\n    max-client-retry-after-seconds: 30\n")); err != nil {
		t.Fatalf("v8 layout rejected: %v", err)
	}
}
