package auth

import (
	"context"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
)

// Fork-owned. ChatGPT refuses a Codex request once a main window (primary or secondary) is
// at 100%. When a reading shows such a window, the proxy cools the login until that window
// resets, with the cooldown a 429 usage_limit_reached leaves, so it sends no request that
// ChatGPT would refuse. The dead-end usage read (quota_usage_codex.go) lifts the cooldown
// when ChatGPT resets the window early. Two readings apply it:
//
//   - the response headers of a result, in markResult under the result's lock
//     (applyCodexFullLocked, called by recordReserveResultLocked);
//   - a dead-end usage read that lifts nothing (coolCodexAtFull).

// codexFullDefaultWindow is the cooldown of a full window with neither a reset nor a known
// length.
const codexFullDefaultWindow = 5 * time.Hour

// codexFullUntil returns when the login may serve again: for each main window at 100% or
// more, its reset, or, without a reset after now, now plus the window's length
// (codexFullDefaultWindow when the length is unknown); the latest of those. It reports
// false when no main window is full.
func codexFullUntil(report codexUsageReport, now time.Time) (time.Time, bool) {
	var until time.Time
	for _, window := range []codexUsageWindow{report.primary, report.secondary} {
		if !window.known || window.used < 1 {
			continue
		}
		end := window.resetAt
		if !end.After(now) {
			length := time.Duration(window.seconds) * time.Second
			if length <= 0 {
				length = codexFullDefaultWindow
			}
			end = now.Add(length)
		}
		if end.After(until) {
			until = end
		}
	}
	return until, !until.IsZero()
}

// codexFullResult is the state-only, credential-wide 429 that cools a login until until.
func codexFullResult(authID string, until, now time.Time, source string) Result {
	retry := until.Sub(now)
	return Result{
		AuthID: authID, Provider: "codex", Success: false, RetryAfter: &retry, CredentialScope: true, stateOnly: true,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached: a main window is at 100% (" + source + ")"},
	}
}

// applyCodexFullLocked cools a Codex login whose response headers show a main window at
// 100%, inside markResult (recordReserveResultLocked) and under m.mu, so the result never
// publishes the login as available. The observation counts as a failed result, also when
// a longer cooldown is in place, so a usage read that started before it cannot lift the
// cooldown. A longer cooldown is kept. A stale result never gets here: markResult rejects
// it first.
func (m *Manager) applyCodexFullLocked(ctx context.Context, auth *Auth, result *Result, modelKey string, now time.Time, policy CredentialResultPolicy, headers http.Header) {
	if result.stateOnly || result.SkipQuotaObservation || len(headers) == 0 || !isCodexUsageLogin(auth) {
		return
	}
	report, _, ok := codexReadingFromSignals(QuotaState{Signals: collectQuotaSignals("codex", headers), ObservedAt: now})
	if !ok {
		return
	}
	until, full := codexFullUntil(report, now)
	if !full {
		return
	}
	synthetic := codexFullResult(auth.ID, until, now, "response headers")
	applyCredentialResult(ctx, auth, synthetic, modelKey, now, nil, policy, false, m.currentExecutionSeq)
	m.countFailedResultLocked(auth.ID)
	result.CredentialScope = true
	log.Infof("codex quota: login %s has a main window at 100%% (response headers); cooled until %s", quotaAuthIndex(auth), until.UTC().Format(time.RFC3339))
}

// coolCodexAtFull cools a Codex login whose usage read shows a main window at 100%. login
// is the login as it was when the read started: the cooldown carries its credential
// version and registration epoch, so a report of a login that was replaced during the read
// is rejected as stale. The caller must not hold m.mu.
func (m *Manager) coolCodexAtFull(login *Auth, report codexUsageReport, now time.Time) {
	until, full := codexFullUntil(report, now)
	if !full {
		return
	}
	result := codexFullResult(login.ID, until, now, "usage read")
	result.CredentialVersion, result.RegistrationEpoch = login.CredentialVersion, login.RegistrationEpoch
	m.MarkResult(context.Background(), result)
	log.Infof("codex quota: login %s has a main window at 100%% (usage read); cooled until %s", quotaAuthIndex(login), until.UTC().Format(time.RFC3339))
}
