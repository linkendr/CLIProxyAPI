package auth

// A session-binding restore rebuilds the candidate pool after the pick
// (refreshCandidates). These tests hold the reserve gate in that rebuilt pool, with the
// restorer off and on: a withheld credit key and a Claude credential under the manual
// hold stay out.

import (
	"context"
	"fmt"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestSessionRestoreRefreshKeepsWithheldCreditOut(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(fmt.Sprint(restore), func(t *testing.T) {
			sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				TTL: time.Hour, Fallback: &FillFirstSelector{},
			})
			rig := newReserveRig(t, sel, false, reserveGateOn(nil))
			b, ok := rig.manager.GetByID(rig.b)
			if !ok {
				t.Fatal("missing b")
			}
			b.Attributes["priority"] = "-20"
			if _, err := rig.manager.Update(WithSkipPersist(context.Background()), b); err != nil {
				t.Fatal(err)
			}
			rig.coolDown(t, rig.a)
			plugin := &fakeAdvisorAndRestorerPlugin{
				store: newFakePersistedBindingStore(), restorerEnabled: restore,
			}
			rig.manager.SetPluginScheduler(plugin)
			opts := newExplicitSessionOpts("restore-credit-withheld")
			picked, err := rig.manager.SelectAuth(context.Background(), "claude", reserveTestClaudeModel, opts)
			if err != nil {
				t.Fatal(err)
			}
			if picked.ID != rig.b {
				t.Fatalf("restore=%v selected %s, want admitted OAuth %s; credit %s is withheld", restore, picked.ID, rig.b, rig.credit)
			}
		})
	}
}

func TestSessionRestoreRefreshKeepsManualHoldInMixedPool(t *testing.T) {
	for _, restore := range []bool{false, true} {
		t.Run(fmt.Sprint(restore), func(t *testing.T) {
			sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
				TTL: time.Hour, Fallback: &FillFirstSelector{},
			})
			rig := newReserveRig(t, sel, true, reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true }))
			registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
			plugin := &fakeAdvisorAndRestorerPlugin{
				store: newFakePersistedBindingStore(), restorerEnabled: restore,
			}
			rig.manager.SetPluginScheduler(plugin)
			opts := newExplicitSessionOpts("restore-manual-hold")
			picked, _, _, err := rig.manager.pickNextMixedLegacy(context.Background(), []string{"claude", "codex"}, reserveTestClaudeModel, opts, nil)
			if err != nil {
				t.Fatal(err)
			}
			if picked.ID != rig.codex {
				t.Fatalf("restore=%v selected %s under manual hold, want ungated Codex %s", restore, picked.ID, rig.codex)
			}
		})
	}
}
