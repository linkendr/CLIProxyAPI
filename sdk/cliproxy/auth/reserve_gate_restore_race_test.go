package auth

// The session-restore refresh answers a pool the reserve gate emptied with the hold
// refusal. On that branch it must clone the affinity pool while it still holds m.mu
// (read), as the other branches do: a clone taken after RUnlock reads *Auth fields that
// MarkResult writes under m.mu. The test finds that only under -race.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestSessionRestoreRefreshHoldClonesUnderLock(t *testing.T) {
	// The race detector sees a clone after RUnlock only when a result is recorded between
	// the refresh's RUnlock and its next lock. Each tried login has its own writer, so
	// one of them is more likely to wait for m.mu at that moment.
	const rounds, tried = 20, 4
	for round := 0; round < rounds; round++ {
		sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}})
		rig := newReserveRig(t, sel, true, reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true }))
		registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
		// The tried logins stay in the refresh's affinity pool, not its candidates.
		triedIDs := make(map[string]struct{}, tried)
		for i := 0; i < tried; i++ {
			id := fmt.Sprintf("%s-tried-%d", rig.codex, i)
			if _, err := rig.manager.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}}); err != nil {
				t.Fatal(err)
			}
			registerTestAdvisorModel(t, id, "codex", reserveTestClaudeModel)
			triedIDs[id] = struct{}{}
		}

		stop := make(chan struct{})
		var writers sync.WaitGroup
		plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
		plugin.lookupHook = func(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
			// While the lookup runs, an operator disables the only ungated credential,
			// and other requests keep recording results on the tried logins.
			codex, _ := rig.manager.GetByID(rig.codex)
			codex.Disabled, codex.Status = true, StatusDisabled
			if _, err := rig.manager.Update(WithSkipPersist(context.Background()), codex); err != nil {
				t.Error(err)
			}
			// The refresh starts once each writer has recorded a result, so their next
			// results overlap the refresh.
			var writing sync.WaitGroup
			for id := range triedIDs {
				writing.Add(1)
				writers.Add(1)
				go func() {
					defer writers.Done()
					for first := true; ; first = false {
						select {
						case <-stop:
							return
						default:
						}
						rig.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: reserveTestClaudeModel, Success: true})
						if first {
							writing.Done()
						}
					}
				}()
			}
			writing.Wait()
			return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
		}
		rig.manager.SetPluginScheduler(plugin)
		opts := newExplicitSessionOpts("refresh-hold-race")
		_, _, _, err := rig.manager.pickNextMixedLegacy(context.Background(), []string{"claude", "codex"}, reserveTestClaudeModel, opts, triedIDs)
		close(stop)
		writers.Wait()
		var hold *reserveHoldError
		if !errors.As(err, &hold) {
			t.Fatalf("round %d: err = %v, want the manual-hold refusal from the refresh", round, err)
		}
	}
}

// The single-provider pick (pickNextLegacy) has the same refresh hold branch. On a Claude
// route the gate does not reach it: it either removes every candidate at the pick, which
// refuses before the restore lookup, or blocks nothing, and the refresh asks with the
// pick's check. When every Claude login is tried, a selector that never rebinds still
// gets the empty pool (canInspectUnavailableAffinity), but SessionAffinitySelector.Pick
// returns that pool's availability error before the restore lookup, which also needs a
// pool with candidates. So the refresh does not run, and the login the lookup hook would
// register is never asked. This test pins those cases. The race test above runs only the mixed
// pick; both picks clone the affinity pool before the refresh's RUnlock.
func TestSingleProviderGateRefusesBeforeRestore(t *testing.T) {
	manualHold := reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true })
	cases := []struct {
		name     string
		gate     internalconfig.ReserveGateConfig
		rebindOn string
		allTried bool
		held     bool
		before   func(*testing.T, *reserveRig)
	}{
		{name: "gate leaves the pool", gate: reserveGateOn(nil)},
		{name: "manual hold", gate: manualHold, held: true},
		{name: "every Max login held", gate: reserveGateOn(nil), held: true, before: func(t *testing.T, rig *reserveRig) {
			rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(72*time.Hour))
			rig.observe(t, rig.b, "7d", 1.00, time.Now().Add(90*time.Minute))
		}},
		{name: "manual hold, every login tried, never rebind", gate: manualHold, rebindOn: SessionAffinityRebindOnNever, allTried: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}, RebindOn: tc.rebindOn})
			rig := newReserveRig(t, sel, false, tc.gate)
			if tc.before != nil {
				tc.before(t, rig)
			}
			plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
			var tried map[string]struct{}
			if tc.allTried {
				tried = map[string]struct{}{rig.a: {}, rig.b: {}, rig.credit: {}}
				plugin.lookupHook = func(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
					late := rig.a + "-late"
					if _, err := rig.manager.Register(WithSkipPersist(context.Background()), &Auth{ID: late, Provider: "claude", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}}); err != nil {
						t.Error(err)
					}
					registerTestAdvisorModel(t, late, "claude", reserveTestClaudeModel)
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
				}
			}
			rig.manager.SetPluginScheduler(plugin)
			_, _, err := rig.manager.pickNextLegacy(context.Background(), "claude", reserveTestClaudeModel, newExplicitSessionOpts("single-provider-"+tc.name), tried)
			_, _, lookups, _, _, _ := plugin.stats()
			switch {
			case tc.allTried:
				if !isAuthNotFoundError(err) || lookups != 0 {
					t.Fatalf("err = %v, restore lookups = %d; want auth_not_found with no lookup", err, lookups)
				}
			case !tc.held:
				if err != nil || lookups != 1 {
					t.Fatalf("err = %v, restore lookups = %d; want a pick after one lookup", err, lookups)
				}
			default:
				requireReserveHold(t, err)
				if lookups != 0 {
					t.Fatalf("restore lookups = %d, want 0: the gate refuses at the pick", lookups)
				}
			}
		})
	}
}
