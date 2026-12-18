package auth

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// Fork-owned quota state of the Manager: the reserve gate, its hold book and trigger,
// the on-demand usage reads and the quota state file. conductor.go and
// conductor_cooldown.go keep one-line calls into this file.

// managerQuota is the fork's part of Manager, embedded in its own block after
// runtimeConfig so upstream's field lines stay as upstream has them. Not at the top:
// upstream adds Manager fields there (inFlightTracker, 2026-11-15).
type managerQuota struct {
	// reserveGate is routing.reserve-gate compiled from runtimeConfig; nil when disabled.
	reserveGate atomic.Pointer[reserveGate]
	// reserveHolds keeps the reserve gate's readings and holds per account window.
	reserveHolds reserveHoldBook
	// reserveTrigger keeps when every Max login first became held (in memory only).
	reserveTrigger reserveTriggerClock
	// quotaUsage limits the on-demand usage reads of the Max and Codex logins.
	quotaUsage quotaUsageReader
	// codexUsage keeps the last usage read of each Codex login for the quota state file.
	codexUsage codexUsageBook
	// failedResults counts the failed results MarkResult recorded per auth, under m.mu.
	// A usage read compares it at its start and at the lift: a 429 recorded during the read
	// is newer than the report, even when its cooldown ends at the same time.
	failedResults map[string]uint64
	// quotaState writes the quota state file.
	quotaState quotaStateWriter
}

// applyReserveGateConfig compiles routing.reserve-gate from cfg and points the hold book
// at its state file. A disabled gate also clears the trigger clock.
func (m *Manager) applyReserveGateConfig(cfg *internalconfig.Config) {
	compiledReserveGate := compileReserveGate(cfg.Routing.ReserveGate)
	m.reserveGate.Store(compiledReserveGate)
	if compiledReserveGate == nil {
		m.reserveTrigger.clear()
	}
	m.reserveHolds.useStateFile(reserveStatePath(cfg), time.Now())
}

// ResetQuota clears the quota cooldowns of an auth and resumes registry routing; a
// cooldown with another cause keeps its deadline. For a Claude credential it also drops
// the passive quota snapshot and the reserve gate's reading: both describe the window
// before the reset, and a stale reading would keep the login held.
//
// Its body is resetQuotaIf (conductor_cooldown.go): ResetQuota with a condition that is
// checked under m.mu, in the same critical section as the reset, so a cooldown recorded
// after the caller looked is not cleared. A nil due always resets. A reset that due
// refuses returns no auth. A reserve reading observed after keepAfter survives the reset
// (zero keeps none).
func (m *Manager) ResetQuota(ctx context.Context, authID string) (*Auth, []string, error) {
	return m.resetQuotaIf(ctx, authID, nil, time.Time{})
}

// clearReserveObservationsLocked drops the passive quota snapshot of a Claude credential
// and its models, and reports whether auth is one, so the reset also drops its reserve
// reading. The caller holds m.mu.
func clearReserveObservationsLocked(auth *Auth) bool {
	if !isClaudeAuth(auth) {
		return false
	}
	auth.Quota.ClearObservationSignals()
	for _, state := range auth.ModelStates {
		if state != nil {
			state.Quota.ClearObservationSignals()
		}
	}
	return true
}

// dropReserveReading runs after a reset released m.mu. For a Claude credential (drop) it
// drops the reserve reading now and re-observes the trigger; the returned function
// writes the quota state file, so the caller defers it.
func (m *Manager) dropReserveReading(drop bool, authID string, keepAfter, now time.Time) func() {
	if !drop {
		return func() {}
	}
	m.reserveHolds.drop(authID, keepAfter, now)
	if gate := m.reserveGate.Load(); gate != nil {
		m.observeReserveTrigger(gate, now)
	}
	return func() { m.syncQuotaState(now) }
}

// recordQuotaResultLocked is markResult's one call into the fork's quota state, made
// under m.mu once the result is applied to auth and before markResult persists auth and
// clones it into *snapshot. It counts a failed result now, in the same critical section
// as the cooldown it set, so a usage read that compares failedResults sees the two
// together, and cools a Codex login whose response headers show a full main window
// (applyCodexFullLocked). It returns release extended with the rest, which must run after
// m.mu and the auth's mutation lock are released: the reserve readings of the response
// and the quota state file (for a Claude credential or a Codex login), both read from
// *snapshot. The caller replaces release with the returned function and calls it after it
// unlocks m.mu. The returned function does its work once, however often it is called:
// markResult's defer holds the first release today, but a defer of the variable would
// call the returned function a second time.
func (m *Manager) recordQuotaResultLocked(ctx context.Context, auth *Auth, result *Result, modelKey string, now time.Time, policy CredentialResultPolicy, headers http.Header, snapshot **Auth, release func()) func() {
	if !result.Success {
		m.countFailedResultLocked(auth.ID)
	}
	m.applyCodexFullLocked(ctx, auth, result, modelKey, now, policy, headers)
	skipObservation := result.SkipQuotaObservation
	var once sync.Once
	return func() {
		once.Do(func() {
			release()
			authSnapshot := *snapshot
			if !skipObservation {
				m.recordReserveReadings(authSnapshot)
			}
			if isClaudeAuth(authSnapshot) || isCodexUsageLogin(authSnapshot) {
				m.syncQuotaState(time.Now())
			}
		})
	}
}

// countFailedResultLocked counts a failed result of authID. The caller holds m.mu.
func (m *Manager) countFailedResultLocked(authID string) {
	if m.failedResults == nil {
		m.failedResults = make(map[string]uint64)
	}
	m.failedResults[authID]++
}
