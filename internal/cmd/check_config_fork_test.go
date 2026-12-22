package cmd

import (
	"os"
	"path/filepath"
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The preflight accepts the fork's routing strategies under the names the selectors use.
func TestCheckConfigAcceptsForkRoutingStrategies(t *testing.T) {
	for raw, want := range map[string]string{
		"earliest-reset": coreauth.RoutingStrategyEarliestReset,
		"er":             coreauth.RoutingStrategyEarliestReset,
		"Pace":           coreauth.RoutingStrategyPace,
	} {
		t.Run(raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "strategy.yaml")
			if err := os.WriteFile(path, []byte("config-version: 8\nserver:\n  port: 8317\nrouting:\n  strategy: "+raw+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			report := CheckConfig(path)
			if !report.Valid || report.Summary == nil || report.Summary.Routing.Strategy != want {
				t.Fatalf("strategy=%q: valid=%v summary=%+v errors=%+v, want %q", raw, report.Valid, report.Summary, report.Errors, want)
			}
		})
	}
}
