package auth

import (
	"context"
	"errors"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Fork-owned selection code. conductor_selection.go is upstream's busiest file; it keeps
// only short call blocks into this file, so upstream changes there seldom touch fork lines.
//
// The scheduler fast path in pickNext and pickNextMixedOnce does not know the reserve
// gate: a request the gate would affect (reserveCheckFor is not nil and blocks a
// candidate) takes the legacy path, which filters the candidates with reservePickLocked.

// usesPrevalidatedCandidates reports whether the selector receives manager-validated
// candidates, like the built-in selectors. The weekly-window selectors
// (EarliestResetSelector, PaceSelector) join them for candidate handling but not the
// scheduler fast path, which has no reset or pace ordering. They are not built-in
// selectors, so selectionArgForSelector still gives them the requested model, whose
// quota data they read.
func usesPrevalidatedCandidates(selector Selector) bool {
	if isWeeklyWindowSelector(selector) {
		return true
	}
	return isBuiltInSelector(selector)
}

// isWeeklyWindowSelector reports whether the selector ranks by the requested model's
// weekly quota windows.
func isWeeklyWindowSelector(selector Selector) bool {
	switch selector.(type) {
	case *EarliestResetSelector, *PaceSelector:
		return true
	default:
		return false
	}
}

// reservePick is the reserve gate's part of one legacy pick (pickNextLegacy,
// pickNextMixedLegacy): the gate's check for the caller, whether credit keys are
// withheld from it, and the answer given for each candidate, by auth ID.
type reservePick struct {
	check          *reserveCheck
	creditWithheld bool
	removed        map[string]bool
}

// reservePickLocked is the pick's one call into the reserve gate, after its candidate
// loop. It removes the credit keys withheld from the caller and the gated credentials
// from the pinned-accounting pool, then from the selection and affinity pools
// (filterLocked). The pick keeps the returned reservePick for its session-restore
// refresh (refreshLocked). The caller holds m.mu (read).
func (m *Manager) reservePickLocked(opts cliproxyexecutor.Options, candidates, accounting, affinity *[]*Auth) (*reservePick, error) {
	pick := &reservePick{check: m.reserveCheckForLocked(opts), removed: make(map[string]bool)}
	pick.creditWithheld = m.reserveWithholdsCredit(opts.Metadata)
	*accounting, _ = pick.keep(*accounting)
	return pick, pick.filterLocked(candidates, affinity)
}

// refreshLocked is filterLocked for a session-restore refresh
// (sessionBindingRestoreLiveEvaluator.refreshCandidates), which rebuilds the pools from
// m.auths after the pick: it drops what the pick dropped, so a restore never offers a
// credit key or a gated credential the pick withheld. A candidate the pick did not ask
// (one added since, or one the pick's loop passed over as tried) is asked now, with the
// pick's check. With the hold refusal it also returns a copy of the affinity pool for
// the refusal, taken here because the caller holds m.mu (read): MarkResult writes the
// live credentials once the caller releases it.
func (p *reservePick) refreshLocked(candidates, affinity *[]*Auth) ([]*Auth, error) {
	if errHold := p.filterLocked(candidates, affinity); errHold != nil {
		return cloneAuthSlice(*affinity), errHold
	}
	return nil, nil
}

// filterLocked removes what the gate keeps from the caller from the selection and
// affinity pools, and returns the hold refusal when that emptied the selection pool.
// The caller holds m.mu (read).
func (p *reservePick) filterLocked(candidates, affinity *[]*Auth) error {
	*affinity, _ = p.keep(*affinity)
	var gated []*Auth
	*candidates, gated = p.keep(*candidates)
	return p.holdError(*candidates, gated)
}

// keep filters pool in place to the candidates the gate leaves to the caller. It also
// returns the removed candidates that are not withheld credit keys, for the hold
// refusal.
func (p *reservePick) keep(pool []*Auth) (kept, gated []*Auth) {
	kept = pool[:0]
	for _, candidate := range pool {
		if !p.removes(candidate) {
			kept = append(kept, candidate)
		} else if !p.withholds(candidate) {
			gated = append(gated, candidate)
		}
	}
	return kept, gated
}

// removes reports whether the gate keeps candidate from the caller: a withheld credit
// key or a gated credential. reserveCheck.blocks can update the hold book, so it runs
// once per candidate.
func (p *reservePick) removes(candidate *Auth) bool {
	removed, seen := p.removed[candidate.ID]
	if !seen {
		removed = p.withholds(candidate) || p.check.blocks(candidate)
		p.removed[candidate.ID] = removed
	}
	return removed
}

func (p *reservePick) withholds(candidate *Auth) bool {
	return p.creditWithheld && isClaudeCreditKey(candidate)
}

// holdError returns the hold refusal when the gate removed every candidate.
func (p *reservePick) holdError(candidates, gated []*Auth) error {
	if len(candidates) > 0 || len(gated) == 0 {
		return nil
	}
	return p.check.holdError(gated)
}

// pickNextMixed selects the credential of one attempt. At a quota dead end, where no Max
// login can serve the caller, it first reads the real usage of the Max logins
// (refreshQuotaUsage) and selects once more if that lifted a cooldown or changed a
// reading: a limit the owner reset upstream is then seen without a manual step. A
// cooldown refusal behind a cooled Max login names the limit and its reset. A cooldown
// refusal on a Codex route reads the usage of the cooled Codex logins the same way
// (refreshCodexUsage). Home owns the credentials under Home dispatch, so nothing is read
// there.
func (m *Manager) pickNextMixed(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	auth, executor, provider, errPick := m.pickNextMixedOnce(ctx, providers, model, opts, tried)
	if m.HomeEnabled() {
		return auth, executor, provider, errPick
	}
	claude, codex := quotaDeadEnd(auth, providers, errPick), codexUsageDeadEnd(providers, errPick)
	if !claude && !codex {
		return auth, executor, provider, errPick
	}
	again := claude && m.refreshQuotaUsage(ctx)
	if codex && m.refreshCodexUsage(ctx, model) {
		again = true
	}
	if again {
		auth, executor, provider, errPick = m.pickNextMixedOnce(ctx, providers, model, opts, tried)
	}
	now := time.Now()
	if claude {
		errPick = m.nameQuotaRefusal(errPick, model, now)
	}
	m.syncQuotaState(now)
	return auth, executor, provider, errPick
}

// quotaDeadEnd reports whether a selection ended where no Max login can serve the
// caller: a reserve hold refusal (not the manual hold, which no reading lifts), a
// cooldown refusal on a route that includes Claude, or a Claude credit key
// (fallback-when) about to serve.
func quotaDeadEnd(selected *Auth, providers []string, errPick error) bool {
	if errPick == nil {
		return selected != nil && isClaudeAuth(selected) && authFallbackWhen(selected) != ""
	}
	var holdErr *reserveHoldError
	if errors.As(errPick, &holdErr) && holdErr != nil {
		return !holdErr.manual
	}
	var cooldownErr *modelCooldownError
	if !errors.As(errPick, &cooldownErr) || cooldownErr == nil {
		return false
	}
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) == "claude" {
			return true
		}
	}
	return false
}
