package auth

// The reserve gate must hold on every path that builds a pick's candidate pool. A pool
// builder that skipped the gate once reached the session-restore refresh unnoticed. This
// matrix crosses each gate state with each selection path, so a path that skips the gate
// fails a row: an ordinary caller gets an ungated credential or the hold refusal, never a
// credential the gate keeps from it. Each row also hands the same pool to an exempt
// caller, which the gate leaves alone, and requires a gated credential there, so every row
// offers a gated credential that only the gate keeps from the ordinary caller.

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
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// reserveMatrixGate is one way the gate keeps credentials from an ordinary caller.
type reserveMatrixGate struct {
	name   string
	config internalconfig.ReserveGateConfig
	// arrange brings the rig into the state and returns the credentials the gate keeps
	// from an ordinary caller. A restore offers the first.
	arrange func(t *testing.T, rig *reserveRig) []string
}

// reserveMatrixRoute is the way a pick reaches its candidate pool. pickNext and
// pickNextMixed each take every route.
type reserveMatrixRoute struct {
	name     string
	selector func() Selector
	// setup readies the route on the arranged rig and returns a check, run after the
	// ordinary caller's pick, that the pick took this route.
	setup func(t *testing.T, rig *reserveRig, config internalconfig.ReserveGateConfig, gated []string) (took func() bool)
}

type reserveMatrixRow struct {
	gate  reserveMatrixGate
	mixed bool
	route reserveMatrixRoute
}

func (row reserveMatrixRow) name() string {
	entry := "pickNext"
	if row.mixed {
		entry = "pickNextMixed"
	}
	return row.gate.name + "/" + entry + "/" + row.route.name
}

func reserveMatrixGates() []reserveMatrixGate {
	return []reserveMatrixGate{
		{
			// This state and the next remove the credit key, so only the gate sends the
			// fast path to the legacy pick: a credit key sends it there by itself
			// (routeAwareSelectionRequired).
			name:   "manual-hold",
			config: reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true }),
			arrange: func(t *testing.T, rig *reserveRig) []string {
				rig.manager.Remove(WithSkipPersist(context.Background()), rig.credit)
				return []string{rig.a, rig.b}
			},
		},
		{
			name:   "every-max-login-held",
			config: reserveGateOn(nil),
			arrange: func(t *testing.T, rig *reserveRig) []string {
				rig.manager.Remove(WithSkipPersist(context.Background()), rig.credit)
				rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(25*time.Hour))
				rig.observe(t, rig.b, "7d", 0.99, time.Now().Add(24*time.Hour))
				return []string{rig.a, rig.b}
			},
		},
		{
			// a at its real limit makes the credit key eligible by its own fallback rule,
			// above b: only the gate keeps it from the ordinary caller.
			name:   "credit-withheld",
			config: reserveGateOn(nil),
			arrange: func(t *testing.T, rig *reserveRig) []string {
				rig.coolDown(t, rig.a)
				rig.setPriority(t, rig.b, "-20")
				return []string{rig.credit}
			},
		},
	}
}

func reserveMatrixRoutes() []reserveMatrixRoute {
	affinity := func() Selector {
		return NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}})
	}
	return []reserveMatrixRoute{
		{
			// A built-in selector: the pick enters the scheduler fast path, whose own gate
			// check sends a gated pool to the legacy pick.
			name:     "fast-path",
			selector: func() Selector { return &RoundRobinSelector{} },
			setup: func(t *testing.T, rig *reserveRig, _ internalconfig.ReserveGateConfig, _ []string) func() bool {
				fast := rig.manager.useSchedulerFastPath()
				return func() bool { return fast }
			},
		},
		{
			name:     "legacy",
			selector: affinity,
			setup: func(t *testing.T, rig *reserveRig, _ internalconfig.ReserveGateConfig, _ []string) func() bool {
				legacy := !rig.manager.useSchedulerFastPath()
				return func() bool { return legacy }
			},
		},
		{
			// The restorer answers that the session was last served by a gated credential.
			// The refresh after its lookup rebuilds the pool from the manager's credentials.
			name:     "restore",
			selector: affinity,
			setup: func(t *testing.T, rig *reserveRig, _ internalconfig.ReserveGateConfig, gated []string) func() bool {
				plugin := &fakeAdvisorAndRestorerPlugin{store: newFakePersistedBindingStore(), restorerEnabled: true}
				plugin.lookupHook = func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
					return pluginapi.SessionBindingRestoreLookupResponse{Handled: true, AuthID: gated[0], LastActiveAt: req.HostStartedAt.Add(-time.Minute)}, true, nil
				}
				rig.manager.SetPluginScheduler(plugin)
				return func() bool {
					_, _, lookups, _, _, _ := plugin.stats()
					return lookups > 0
				}
			},
		},
		{
			// Home owns the credential list and offers the gated credentials first.
			name:     "home",
			selector: func() Selector { return nil },
			setup: func(t *testing.T, rig *reserveRig, config internalconfig.ReserveGateConfig, gated []string) func() bool {
				dispatcher := &reserveHomeDispatcher{byModel: map[string][]Auth{reserveTestClaudeModel: rig.homeOffer(gated)}}
				rig.manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}, Routing: internalconfig.RoutingConfig{ForkRoutingConfig: internalconfig.ForkRoutingConfig{ReserveGate: config}}})
				rig.manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
				return func() bool { return dispatcher.pops.Load() > 0 }
			},
		},
	}
}

// reserveMatrixDrops are the rows that cannot exist. In both states every Claude
// credential is gated, so a pick over claude alone gets the hold refusal from
// reservePickLocked in pickNextLegacy, before its selector runs, and so before the
// restore lookup and its refresh. The pickNextMixed restore rows of both states do reach
// the refresh: codex stays ungated, so the selector asks the restorer, and only the
// refresh's gate (refreshLocked) keeps the gated credential it answers from the caller.
var reserveMatrixDrops = map[string]bool{
	"manual-hold/pickNext/restore":          true,
	"every-max-login-held/pickNext/restore": true,
}

func reserveMatrixRows() []reserveMatrixRow {
	var rows []reserveMatrixRow
	for _, gate := range reserveMatrixGates() {
		for _, mixed := range []bool{false, true} {
			for _, route := range reserveMatrixRoutes() {
				if row := (reserveMatrixRow{gate: gate, mixed: mixed, route: route}); !reserveMatrixDrops[row.name()] {
					rows = append(rows, row)
				}
			}
		}
	}
	return rows
}

// build makes the row's rig in its gate state on its route. It returns the credentials
// the gate keeps from an ordinary caller and the route check.
func (row reserveMatrixRow) build(t *testing.T) (*reserveRig, []string, func() bool) {
	t.Helper()
	rig := newReserveRig(t, row.route.selector(), row.mixed, row.gate.config)
	// codex serves the Claude model too, below every Claude credential: on pickNextMixed it
	// is a credential the gate leaves to the caller, and the gate, not the priority, keeps
	// the pick off a gated one.
	registerTestAdvisorModel(t, rig.codex, "codex", reserveTestClaudeModel)
	rig.setPriority(t, rig.codex, "-30")
	gated := row.gate.arrange(t, rig)
	// The scheduler took each credential's models at Register, before the rig registered
	// them; the service refreshes it once the models are in, so the fast path sees them.
	rig.manager.RefreshSchedulerAll()
	return rig, gated, row.route.setup(t, rig, row.gate.config, gated)
}

func (r *reserveRig) setPriority(t *testing.T, authID, priority string) {
	t.Helper()
	auth, ok := r.manager.GetByID(authID)
	if !ok {
		t.Fatalf("unknown auth %s", authID)
	}
	auth.Attributes["priority"] = priority
	if _, err := r.manager.Update(WithSkipPersist(context.Background()), auth); err != nil {
		t.Fatalf("Update(%s): %v", authID, err)
	}
}

// homeOffer is the list Home hands out for the Claude model: the gated credentials
// first, then the other credentials of the pick's providers.
func (r *reserveRig) homeOffer(gated []string) []Auth {
	ids := slices.Clone(gated)
	for _, id := range []string{r.a, r.b, r.credit, r.codex} {
		if !slices.Contains(ids, id) && (r.mixed || id != r.codex) {
			ids = append(ids, id)
		}
	}
	var offer []Auth
	for _, id := range ids {
		if auth, ok := r.manager.GetByID(id); ok {
			offer = append(offer, *auth)
		}
	}
	return offer
}

// matrixPick runs one pick of the Claude model for the caller, with an explicit session
// so that a restorer is asked: pickNextMixed over claude and codex, else pickNext over
// claude.
func (r *reserveRig) matrixPick(clientKey, session string) (*Auth, error) {
	opts := reserveOpts(clientKey, "")
	opts.Headers = http.Header{"X-Session-Id": []string{session}}
	ctx := context.Background()
	if r.mixed {
		auth, _, _, err := r.manager.pickNextMixed(ctx, []string{"claude", "codex"}, reserveTestClaudeModel, opts, nil)
		return auth, err
	}
	auth, _, err := r.manager.pickNext(ctx, "claude", reserveTestClaudeModel, opts, nil)
	return auth, err
}

// gateBypass describes an ordinary caller's pick that the gate does not allow: anything
// but an ungated credential or the hold refusal. It returns "" for an allowed pick.
func gateBypass(auth *Auth, err error, gated []string) string {
	var hold *reserveHoldError
	switch {
	case err != nil && !errors.As(err, &hold):
		return fmt.Sprintf("error %v, want an ungated credential or the hold refusal", err)
	case err == nil && auth == nil:
		return "no credential and no error"
	case err == nil && slices.Contains(gated, auth.ID):
		return fmt.Sprintf("picked %s, which the gate keeps from an ordinary caller (gated %v)", auth.ID, gated)
	}
	return ""
}

func TestReserveGateMatrix(t *testing.T) {
	for _, row := range reserveMatrixRows() {
		t.Run(row.name(), func(t *testing.T) {
			rig, gated, took := row.build(t)
			auth, err := rig.matrixPick(reserveTestUserKey, "matrix-ordinary")
			if msg := gateBypass(auth, err, gated); msg != "" {
				t.Fatal(msg)
			}
			if !took() {
				t.Fatalf("the pick did not take the %s route", row.route.name)
			}
			exempt, err := rig.matrixPick(reserveTestExemptKey, "matrix-exempt")
			if err != nil {
				t.Fatalf("exempt pick: %v", err)
			}
			if !slices.Contains(gated, exempt.ID) {
				t.Fatalf("exempt pick = %s, want one of %v, which only the gate keeps from an ordinary caller", exempt.ID, gated)
			}
		})
	}
}

// matrixWriters are the writes other requests and an operator make while picks run: a
// result recorded on each credential and each credential saved unchanged. Neither
// changes which credentials the gate keeps from the caller.
func (r *reserveRig) matrixWriters(t *testing.T) []func() {
	var writers []func()
	for _, id := range []string{r.a, r.b, r.credit, r.codex} {
		current, ok := r.manager.GetByID(id)
		if !ok { // the gate state removed it
			continue
		}
		provider := current.Provider
		writers = append(writers,
			func() {
				r.manager.MarkResult(context.Background(), Result{AuthID: id, Provider: provider, Model: reserveTestClaudeModel, Success: true})
			},
			func() {
				if auth, found := r.manager.GetByID(id); found {
					if _, err := r.manager.Update(WithSkipPersist(context.Background()), auth); err != nil {
						t.Error(err)
					}
				}
			},
		)
	}
	return writers
}

// The local rows again, with every pick racing writers on the same manager, so that
// go test -race sees the picks (pickNextLegacy, pickNextMixedLegacy and their restore
// refresh) read what MarkResult and Update write. Home rows are left out: Home owns the
// credential list, and a pick there reads nothing the writers write.
func TestReserveGateMatrixConcurrent(t *testing.T) {
	const readers, picksPerReader = 4, 20
	for _, row := range reserveMatrixRows() {
		if row.route.name == "home" {
			continue
		}
		t.Run(row.name(), func(t *testing.T) {
			rig, gated, took := row.build(t)
			stop := make(chan struct{})
			var writing, live sync.WaitGroup
			for _, write := range rig.matrixWriters(t) {
				writing.Add(1)
				live.Add(1)
				go func() {
					defer writing.Done()
					write()
					live.Done()
					for {
						select {
						case <-stop:
							return
						default:
							write()
						}
					}
				}()
			}
			// Every writer has written once and keeps writing until the picks end.
			live.Wait()
			var reading sync.WaitGroup
			for reader := range readers {
				reading.Add(1)
				go func() {
					defer reading.Done()
					for i := range picksPerReader {
						auth, err := rig.matrixPick(reserveTestUserKey, fmt.Sprintf("concurrent-%d-%d", reader, i))
						if msg := gateBypass(auth, err, gated); msg != "" {
							t.Error(msg)
							return
						}
					}
				}()
			}
			reading.Wait()
			close(stop)
			writing.Wait()
			if !took() {
				t.Fatalf("the picks did not take the %s route", row.route.name)
			}
		})
	}
}
