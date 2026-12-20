package auth

// The session-restore refresh answers a pool the reserve gate emptied with the hold
// refusal, from its one empty-pool branch. That branch returns the affinity pool cloned
// while the refresh still holds m.mu (read): a clone taken after RUnlock reads *Auth
// fields that MarkResult writes under m.mu. The test finds that only under -race.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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
// pool with candidates. So the refresh does not run. This test pins those cases. The race
// test above runs only the mixed pick; both picks clone the affinity pool before the
// refresh's RUnlock.
func TestSingleProviderGateRefusesBeforeRestore(t *testing.T) {
	// outcome is what the caller sees: the result (pickResult), the restore lookups, and
	// whether the session-affinity selector ran. SessionAffinitySelector.Pick records the
	// canonical session ID; the plain-selector row proves that the pick records none
	// itself, so a recorded ID means that the selector ran.
	type outcome struct {
		result      string
		lookups     int
		selectorRan bool
	}
	manualHold := reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true })
	affinity := func(rebindOn string) func() Selector {
		return func() Selector {
			return NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}, RebindOn: rebindOn})
		}
	}
	cases := []struct {
		name     string
		gate     internalconfig.ReserveGateConfig
		selector func() Selector // nil: the session-affinity selector, default rebind
		before   func(*testing.T, *reserveRig) (tried map[string]struct{})
		want     outcome
	}{
		{name: "gate leaves the pool", gate: reserveGateOn(nil), want: outcome{result: "pick", lookups: 1, selectorRan: true}},
		{name: "gate leaves the pool, plain selector", gate: reserveGateOn(nil), selector: func() Selector { return &FillFirstSelector{} }, want: outcome{result: "pick"}},
		{name: "manual hold", gate: manualHold, want: outcome{result: "hold"}},
		{name: "every Max login held", gate: reserveGateOn(nil), want: outcome{result: "hold"}, before: func(t *testing.T, rig *reserveRig) map[string]struct{} {
			rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(72*time.Hour))
			rig.observe(t, rig.b, "7d", 1.00, time.Now().Add(90*time.Minute))
			return nil
		}},
		// The gate withholds the credit key, and no gated credential is left to name in a
		// hold refusal.
		{name: "only a withheld credit key left", gate: reserveGateOn(nil), want: outcome{result: "auth_not_found"}, before: func(_ *testing.T, rig *reserveRig) map[string]struct{} {
			return map[string]struct{}{rig.a: {}, rig.b: {}}
		}},
		{name: "manual hold, every login tried, never rebind", gate: manualHold, selector: affinity(SessionAffinityRebindOnNever), want: outcome{result: "auth_not_found", selectorRan: true}, before: func(_ *testing.T, rig *reserveRig) map[string]struct{} {
			return map[string]struct{}{rig.a: {}, rig.b: {}, rig.credit: {}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			selector := tc.selector
			if selector == nil {
				selector = affinity("")
			}
			rig := newReserveRig(t, selector(), false, tc.gate)
			var tried map[string]struct{}
			if tc.before != nil {
				tried = tc.before(t, rig)
			}
			plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
			rig.manager.SetPluginScheduler(plugin)
			opts := newExplicitSessionOpts("single-provider-" + tc.name)
			_, _, err := rig.manager.pickNextLegacy(context.Background(), "claude", reserveTestClaudeModel, opts, tried)
			got := outcome{result: pickResult(t, err), selectorRan: opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] != nil}
			_, _, got.lookups, _, _, _ = plugin.stats()
			if got != tc.want {
				t.Fatalf("got %+v (err %v), want %+v", got, err, tc.want)
			}
		})
	}
}

// pickResult names a pick's result: "pick", "hold" for the reserve hold refusal, or the
// error code. A hold refusal must also be the 429 with the Anthropic error body.
func pickResult(t *testing.T, err error) string {
	t.Helper()
	var authErr *Error
	switch {
	case err == nil:
		return "pick"
	case errors.As(err, new(*reserveHoldError)):
		requireReserveHold(t, err)
		return "hold"
	case errors.As(err, &authErr):
		return authErr.Code
	default:
		return err.Error()
	}
}
