package auth

// A session-binding restore rebuilds the candidate pool after the pick
// (refreshCandidates). These tests hold the reserve gate in that rebuilt pool, with the
// restorer off and on: a withheld credit key and a Claude credential under the manual
// hold stay out. The last test runs the refresh's hold refusal under -race.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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

// refreshProbe is a selector that runs the pick's session-restore refresh
// (refreshCandidates in conductor_selection.go) once and keeps the auth IDs and the
// error it returned. It picks the first candidate it was given.
type refreshProbe struct {
	between             func() // runs after the pick, before its refresh
	ran                 bool
	available, affinity []string
	err                 error
}

func (p *refreshProbe) Pick(ctx context.Context, _, _ string, _ cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	live := sessionBindingRestoreLiveEvaluatorFromContext(ctx)
	if live == nil || live.refreshCandidates == nil {
		return nil, errors.New("the pick put no session-restore refresh in the selector context")
	}
	if len(auths) == 0 {
		return nil, errors.New("the pick gave the selector no candidate")
	}
	if p.between != nil {
		p.between()
	}
	available, affinity, _, err := live.refreshCandidates(time.Now())
	p.ran, p.available, p.affinity, p.err = true, sortedAuthIDs(available), sortedAuthIDs(affinity), err
	return auths[0], nil
}

func sortedAuthIDs(auths []*Auth) []string {
	ids := make([]string, 0, len(auths))
	for _, auth := range auths {
		ids = append(ids, auth.ID)
	}
	slices.Sort(ids)
	return ids
}

// The session-restore refresh rebuilds the selection and affinity pools from m.auths
// after the pick. These rows run it through the pick and read what it returns to the
// selector. The single-provider pick (pickNextLegacy) and the mixed pick
// (pickNextMixedLegacy) each build their own refresh. The gate keeps the pick's answer
// for each credential the pick asked, for the whole pick, and asks a credential the pick
// did not ask with the pick's check.
func TestSessionRestoreRefreshKeepsThePicksAnswers(t *testing.T) {
	everyMaxLoginHeld := func(t *testing.T, rig *reserveRig) {
		rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(72*time.Hour))
		rig.observe(t, rig.b, "7d", 1.00, time.Now().Add(90*time.Minute))
	}
	cases := []struct {
		name string
		// mixed picks on the Claude and Codex route (pickNextMixedLegacy); false picks
		// on the Claude route (pickNextLegacy).
		mixed bool
		// before runs before the pick and returns the tried logins; between runs after
		// the pick, before its refresh.
		before        func(*testing.T, *reserveRig) map[string]struct{}
		between       func(*testing.T, *reserveRig)
		wantAvailable func(*reserveRig) []string
		wantAffinity  func(*reserveRig) []string
		wantResult    string
		// wantNext, if set, is the credential that a second pick with the same tried
		// logins selects after the refresh.
		wantNext func(*reserveRig) string
	}{
		{
			// The gate withholds the credit key from the caller at the pick; the
			// refresh keeps it out of both pools.
			name: "Claude route, withheld credit key",
			before: func(*testing.T, *reserveRig) map[string]struct{} {
				return nil
			},
			wantAvailable: func(rig *reserveRig) []string { return []string{rig.a, rig.b} },
			wantAffinity:  func(rig *reserveRig) []string { return []string{rig.a, rig.b} },
			wantResult:    "pick",
		},
		{
			// The withheld credit key and the gated Max logins stay out of both pools.
			name:  "every Max login held",
			mixed: true,
			before: func(t *testing.T, rig *reserveRig) map[string]struct{} {
				everyMaxLoginHeld(t, rig)
				return nil
			},
			wantAvailable: func(rig *reserveRig) []string { return []string{rig.codex} },
			wantAffinity:  func(rig *reserveRig) []string { return []string{rig.codex} },
			wantResult:    "pick",
		},
		{
			// A Claude API key and a Codex login are added after the pick, and a config
			// reload turns the gate off. The refresh asks the key with the pick's check,
			// which gates it; the Codex login is left to the caller.
			name:  "credentials added after the pick",
			mixed: true,
			before: func(t *testing.T, rig *reserveRig) map[string]struct{} {
				everyMaxLoginHeld(t, rig)
				return nil
			},
			between: func(t *testing.T, rig *reserveRig) {
				for _, auth := range []*Auth{
					{ID: rig.a + "-new-key", Provider: "claude", Status: StatusActive, Attributes: map[string]string{"api_key": "new"}},
					{ID: rig.codex + "-new", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}},
				} {
					if _, err := rig.manager.Register(WithSkipPersist(context.Background()), auth); err != nil {
						t.Fatal(err)
					}
					registerTestAdvisorModel(t, auth.ID, auth.Provider, reserveTestClaudeModel)
				}
				rig.manager.SetConfig(&internalconfig.Config{})
			},
			wantAvailable: func(rig *reserveRig) []string { return []string{rig.codex, rig.codex + "-new"} },
			wantAffinity:  func(rig *reserveRig) []string { return []string{rig.codex, rig.codex + "-new"} },
			wantResult:    "pick",
		},
		{
			// A config reload removes fallback-when from the withheld credit key and the
			// operator disables the Codex login, both between the pick and its refresh.
			// The key keeps the pick's answer, withheld: it stays out, and it is not named
			// in a hold refusal, so the empty pool is auth_not_found. The next pick asks
			// the reloaded key again: it is a plain API key now, which the gate leaves
			// while a Max login is not held.
			name:  "the withheld credit key changes after the pick",
			mixed: true,
			before: func(_ *testing.T, rig *reserveRig) map[string]struct{} {
				return map[string]struct{}{rig.a: {}, rig.b: {}}
			},
			between: func(t *testing.T, rig *reserveRig) {
				credit, ok := rig.manager.GetByID(rig.credit)
				if !ok {
					t.Fatal("missing credit key")
				}
				delete(credit.Attributes, AttributeFallbackWhen)
				if _, err := rig.manager.Update(WithSkipPersist(context.Background()), credit); err != nil {
					t.Fatal(err)
				}
				rig.disable(t, rig.codex)
			},
			wantAvailable: func(*reserveRig) []string { return []string{} },
			wantAffinity:  func(rig *reserveRig) []string { return []string{rig.a, rig.b} },
			wantResult:    "auth_not_found",
			wantNext:      func(rig *reserveRig) string { return rig.credit },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := &refreshProbe{}
			rig := newReserveRig(t, probe, tc.mixed, reserveGateOn(nil))
			if tc.mixed {
				registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
			}
			rig.manager.SetPluginScheduler(&fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true})
			tried := tc.before(t, rig)
			pick := func() (*Auth, error) {
				opts := reserveOpts(reserveTestUserKey, "")
				if tc.mixed {
					auth, _, _, err := rig.manager.pickNextMixedLegacy(context.Background(), []string{"claude", "codex"}, reserveTestClaudeModel, opts, tried)
					return auth, err
				}
				auth, _, err := rig.manager.pickNextLegacy(context.Background(), "claude", reserveTestClaudeModel, opts, tried)
				return auth, err
			}
			if tc.between != nil {
				probe.between = func() { tc.between(t, rig) }
			}
			if _, err := pick(); err != nil {
				t.Fatalf("pick err = %v, want a pick before the refresh", err)
			}
			if !probe.ran {
				t.Fatal("the refresh did not run")
			}
			if got := pickResult(t, probe.err); got != tc.wantResult {
				t.Errorf("refresh result = %s (err %v), want %s", got, probe.err, tc.wantResult)
			}
			if want := tc.wantAvailable(rig); !slices.Equal(probe.available, want) {
				t.Errorf("refresh selection pool = %v, want %v", probe.available, want)
			}
			if want := tc.wantAffinity(rig); !slices.Equal(probe.affinity, want) {
				t.Errorf("refresh affinity pool = %v, want %v", probe.affinity, want)
			}
			if tc.wantNext == nil {
				return
			}
			probe.between = nil
			next, err := pick()
			if err != nil {
				t.Fatalf("next pick err = %v, want %s", err, tc.wantNext(rig))
			}
			if want := tc.wantNext(rig); next.ID != want {
				t.Fatalf("next pick selected %s, want %s", next.ID, want)
			}
		})
	}
}
