package auth

// The session-restore refresh answers a pool the reserve gate emptied with the hold
// refusal. On that branch it must clone the affinity pool while it still holds m.mu
// (read), as the other branches do: a clone taken after RUnlock reads *Auth fields that
// MarkResult writes under m.mu. The test finds that only under -race.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSessionRestoreRefreshHoldClonesUnderLock(t *testing.T) {
	for round := 0; round < 20; round++ {
		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}})
		rig := newReserveRig(t, sel, true, reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true }))
		registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
		// codex2 was tried already: it stays in the refresh's affinity pool, not its candidates.
		codex2 := rig.codex + "-2"
		if _, err := rig.manager.Register(WithSkipPersist(context.Background()), &Auth{ID: codex2, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}}); err != nil {
			t.Fatal(err)
		}
		registerTestAdvisorModel(t, codex2, "codex", reserveTestClaudeModel)

		stop := make(chan struct{})
		var writers sync.WaitGroup
		plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
		plugin.lookupHook = func(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			// While the lookup runs, an operator disables the only ungated credential,
			// and other requests keep recording results on codex2.
			codex, _ := rig.manager.GetByID(rig.codex)
			codex.Disabled, codex.Status = true, StatusDisabled
			if _, err := rig.manager.Update(WithSkipPersist(context.Background()), codex); err != nil {
				t.Error(err)
			}
			writers.Add(1)
			go func() {
				defer writers.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					rig.manager.MarkResult(context.Background(), Result{AuthID: codex2, Provider: "codex", Model: reserveTestClaudeModel, Success: true})
				}
			}()
			time.Sleep(2 * time.Millisecond)
			return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
		}
		rig.manager.SetPluginScheduler(plugin)
		opts := newExplicitSessionOpts("refresh-hold-race")
		_, _, _, err := rig.manager.pickNextMixedLegacy(context.Background(), []string{"claude", "codex"}, reserveTestClaudeModel, opts, map[string]struct{}{codex2: {}})
		close(stop)
		writers.Wait()
		var hold *reserveHoldError
		if !errors.As(err, &hold) {
			t.Fatalf("round %d: err = %v, want the manual-hold refusal from the refresh", round, err)
		}
	}
}
