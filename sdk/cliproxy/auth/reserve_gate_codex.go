package auth

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// The ChatGPT (Codex) logins in the reserve gate. Every Codex response reports the
// account's usage windows as x-codex-primary-* and x-codex-secondary-* headers: used
// percent (0-100), window minutes and reset. A ChatGPT Plus login has a five-hour
// primary window and a weekly secondary window. The gate reads the weekly window, the
// counterpart of Claude's 7-day window, and keeps it in the hold book under the same
// window name. The five-hour window is not part of the reserve, as for Claude.

// codexWeeklyWindowMinutes is the length of the weekly window in minutes.
const codexWeeklyWindowMinutes = 7 * 24 * 60

// codexAccountWindows are the header names of the account-wide Codex windows. Additional
// model limits (x-codex-<name>-primary-*) and the code review limit are not among them.
var codexAccountWindows = [...]string{"x-codex-primary-", "x-codex-secondary-"}

func isCodexAuth(auth *Auth) bool {
	return canonicalSchedulingProvider(executorKeyFromAuth(auth)) == "codex"
}

// isReserveCodexLogin reports whether auth is a ChatGPT login for the Codex reserve: a
// Codex subscription (OAuth) login that is not disabled. A Codex API key never is one.
func isReserveCodexLogin(auth *Auth) bool {
	return auth != nil && !auth.Disabled && auth.Status != StatusDisabled && isCodexAuth(auth) && auth.AuthKind() == AuthKindOAuth
}

// codexQuotaWindow is one account window of a Codex response.
type codexQuotaWindow struct {
	used    float64 // percent
	minutes int64
	resetAt time.Time // zero if the response carried no reset
}

// codexQuotaWindows reads the account windows that signals report completely: a valid
// used percent and window length. A window with a malformed used percent is left out.
func codexQuotaWindows(quota QuotaState) []codexQuotaWindow {
	var windows []codexQuotaWindow
	for _, prefix := range codexAccountWindows {
		var used, minutes, resetAt, resetAfter string
		for name, value := range quota.Signals {
			lower := strings.ToLower(strings.TrimSpace(name))
			if !strings.HasPrefix(lower, prefix) {
				continue
			}
			switch strings.TrimPrefix(lower, prefix) {
			case "used-percent":
				used = value
			case "window-minutes":
				minutes = value
			case "reset-at":
				resetAt = value
			case "reset-after-seconds":
				resetAfter = value
			}
		}
		percent, errUsed := strconv.ParseFloat(strings.TrimSpace(used), 64)
		length, errMinutes := strconv.ParseInt(strings.TrimSpace(minutes), 10, 64)
		if errUsed != nil || errMinutes != nil || math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || length <= 0 {
			continue
		}
		window := codexQuotaWindow{used: percent, minutes: length, resetAt: parseResetEpoch(resetAt)}
		if after, errAfter := strconv.ParseInt(strings.TrimSpace(resetAfter), 10, 64); window.resetAt.IsZero() && errAfter == nil && after >= 0 && !quota.ObservedAt.IsZero() {
			window.resetAt = quota.ObservedAt.Add(time.Duration(after) * time.Second)
		}
		windows = append(windows, window)
	}
	return windows
}

// codexReserveReading is the reading of the weekly window in a Codex snapshot: the
// account window at least a week long (the longest, should both be). Used percent 38 is
// utilization 0.38.
func codexReserveReading(quota QuotaState, window string) (reserveReading, bool) {
	if window != reserveWindows[0] {
		return reserveReading{}, false
	}
	var weekly codexQuotaWindow
	found := false
	for _, candidate := range codexQuotaWindows(quota) {
		if candidate.minutes >= codexWeeklyWindowMinutes && (!found || candidate.minutes > weekly.minutes) {
			weekly, found = candidate, true
		}
	}
	if !found {
		return reserveReading{}, false
	}
	return reserveReading{utilization: weekly.used / 100, resetAt: weekly.resetAt, observedAt: quota.ObservedAt}, true
}

// codexQuotaLimit names the limit a Codex login is at from its newest snapshot: the
// weekly limit when the weekly window is used up, else the five-hour limit when a shorter
// window is; "" when the snapshot shows neither.
func codexQuotaLimit(auth *Auth) string {
	newest := auth.Quota
	for _, state := range auth.ModelStates {
		if state != nil && state.Quota.ObservedAt.After(newest.ObservedAt) && len(codexQuotaWindows(state.Quota)) > 0 {
			newest = state.Quota
		}
	}
	limit := ""
	for _, window := range codexQuotaWindows(newest) {
		switch {
		case window.used < 100:
		case window.minutes >= codexWeeklyWindowMinutes:
			return quotaLimitWeeklyAll
		default:
			limit = quotaLimitFiveHour
		}
	}
	return limit
}
