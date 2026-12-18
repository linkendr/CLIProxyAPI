package auth

// A session-binding restore rebuilds the candidate pool after the pick
// (refreshCandidates). These tests hold the reserve gate in that rebuilt pool, with the
// restorer off and on: a withheld credit key and a Claude credential under the manual
// hold stay out. The last test runs the refresh's hold refusal under -race.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	pluginapi "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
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

// TestSessionRestoreRefreshHoldReadsUnderLock empties the refresh pool while an exempt
// caller's results update a gated credential. The hold refusal reads the gated live
// credentials, so it must read them before the refresh releases m.mu; run with -race.
// The race detector sees the bug only when a write falls near the read, so the test
// repeats the pick. Only the mixed route reaches this branch: on a single-provider route
// the gate either gates nothing or empties the pick's own pool, which refuses before any
// restore.
func TestSessionRestoreRefreshHoldReadsUnderLock(t *testing.T) {
	const picks = 20
	sel := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}})
	rig := newReserveRig(t, sel, true, reserveGateOn(nil))
	registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
	// A Claude API key without fallback-when: gated while every Max login is held, and
	// not a Max login, so the hold refusal reads its Quota and ModelStates.
	key := rig.a + "-key"
	if _, err := rig.manager.Register(WithSkipPersist(context.Background()), &Auth{ID: key, Provider: "claude", Status: StatusActive, Attributes: map[string]string{"api_key": "key"}}); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(key, "claude", []*registry.ModelInfo{{ID: reserveTestClaudeModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(key) })
	// Every Max login held: the pick's pool is the Codex login alone.
	rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(72*time.Hour))
	rig.observe(t, rig.b, "7d", 1.00, time.Now().Add(90*time.Minute))

	plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
	plugin.lookupHook = func(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
		// The operator disables the Codex login after the pick, so the refresh pool is empty.
		rig.disable(t, rig.codex)
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
	}
	rig.manager.SetPluginScheduler(plugin)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		retry := time.Minute
		for {
			select {
			case <-stop:
				return
			default:
			}
			// An exempt caller's 429 on the gated key, as the executor result path reports it.
			rig.manager.MarkResult(context.Background(), Result{AuthID: key, Provider: "claude", Model: reserveTestClaudeModel, Success: false, RetryAfter: &retry, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit"}})
		}
	}()
	defer func() {
		close(stop)
		writer.Wait()
	}()
	for i := 0; i < picks; i++ {
		codex, ok := rig.manager.GetByID(rig.codex)
		if !ok {
			t.Fatal("missing codex")
		}
		codex.Disabled = false
		codex.Status = StatusActive
		if _, err := rig.manager.Update(WithSkipPersist(context.Background()), codex); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := rig.manager.pickNextMixedLegacy(context.Background(), []string{"claude", "codex"}, reserveTestClaudeModel, newExplicitSessionOpts(fmt.Sprintf("restore-hold-race-%d", i)), nil)
		requireReserveHold(t, err)
	}
	if _, _, lookups, _, _, _ := plugin.stats(); lookups != picks {
		t.Fatalf("restore lookups = %d, want %d: the refresh did not run on every pick", lookups, picks)
	}
}
