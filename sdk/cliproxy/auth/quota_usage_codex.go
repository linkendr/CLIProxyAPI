package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Fork-owned usage read of the Codex (ChatGPT) logins. It runs at the same dead end as the
// Claude usage read (pickNextMixed), under the same limits (quotaUsageReader.limited).

// codexUsageURL is ChatGPT's usage report of one login. Reading it costs no quota.
const codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// codexUsageIdentity is the User-Agent and Originator of the Codex executor, which it
// registers at init (SetCodexUsageIdentity).
var codexUsageIdentity atomic.Pointer[[2]string]

// SetCodexUsageIdentity sets the User-Agent and Originator the Codex usage read sends. The
// Codex executor calls it with its own, so both reach ChatGPT as the same client.
func SetCodexUsageIdentity(userAgent, originator string) {
	codexUsageIdentity.Store(&[2]string{userAgent, originator})
}

// CodexUsageIdentity returns what SetCodexUsageIdentity set, or empty strings.
func CodexUsageIdentity() (userAgent, originator string) {
	if identity := codexUsageIdentity.Load(); identity != nil {
		return identity[0], identity[1]
	}
	return "", ""
}

// codexUsageWindow is one rate limit window of a Codex login.
type codexUsageWindow struct {
	known   bool
	used    float64   // fraction (0.37 is 37%)
	resetAt time.Time // zero if unknown
	seconds int64     // length of the window; 0 if unknown
}

// codexUsageReport is one reading of a Codex login: its primary and secondary window.
type codexUsageReport struct {
	primary, secondary codexUsageWindow
	limitReached       bool
	// additionalUsedUp reports an additional (per-model) limit at 100% or reached.
	additionalUsedUp bool
	plan             string
}

// parseCodexUsage reads the wham/usage body. rate_limit.primary_window and
// rate_limit.secondary_window each give used_percent, reset_at (unix seconds),
// reset_after_seconds and limit_window_seconds; a window may be absent or null. at is the
// start of the read, the base of reset_after_seconds. A body with no known window, or a
// value of the wrong type in rate_limit, a window or plan_type, is an error, so the
// caller changes nothing.
func parseCodexUsage(data []byte, at time.Time) (codexUsageReport, error) {
	if !ojson.ValidBytes(data) {
		return codexUsageReport{}, errors.New("parse codex usage: body is not JSON")
	}
	body := ojson.ParseBytes(data)
	if !body.IsObject() {
		return codexUsageReport{}, errors.New("parse codex usage: body is not a JSON object")
	}
	var report codexUsageReport
	plan := body.Get("plan_type")
	switch {
	case !plan.Exists() || plan.Type == ojson.Null:
	case plan.Type == ojson.String:
		report.plan = strings.TrimSpace(plan.String())
	default:
		return codexUsageReport{}, errors.New("parse codex usage: plan_type is not a string")
	}
	rateLimit := body.Get("rate_limit")
	if !rateLimit.IsObject() {
		return codexUsageReport{}, errors.New("parse codex usage: rate_limit is not an object")
	}
	reached := rateLimit.Get("limit_reached")
	switch {
	case !reached.Exists() || reached.Type == ojson.Null:
	case reached.Type == ojson.True || reached.Type == ojson.False:
		report.limitReached = reached.Bool()
	default:
		return codexUsageReport{}, errors.New("parse codex usage: rate_limit.limit_reached is not a boolean")
	}
	var errWindow error
	if report.primary, errWindow = codexUsageWindowOf(rateLimit, "primary_window", at); errWindow != nil {
		return codexUsageReport{}, errWindow
	}
	if report.secondary, errWindow = codexUsageWindowOf(rateLimit, "secondary_window", at); errWindow != nil {
		return codexUsageReport{}, errWindow
	}
	if !report.primary.known && !report.secondary.known {
		return codexUsageReport{}, errors.New("parse codex usage: no window with a used_percent")
	}
	usedUp, errAdditional := codexAdditionalUsedUp(body.Get("additional_rate_limits"), at)
	if errAdditional != nil {
		return codexUsageReport{}, errAdditional
	}
	report.additionalUsedUp = usedUp
	return report, nil
}

// codexAdditionalUsedUp reports whether any additional (per-model) limit is used up: its
// limit_reached is true or a window is at 100%. Each entry gives its windows in rate_limit
// or, as the websocket event does, at its top level. A list that is not an array, or an
// entry or value of the wrong type, is an error.
func codexAdditionalUsedUp(additional ojson.Result, at time.Time) (bool, error) {
	if !additional.Exists() || additional.Type == ojson.Null {
		return false, nil
	}
	if !additional.IsArray() {
		return false, errors.New("parse codex usage: additional_rate_limits is not an array")
	}
	usedUp := false
	for i, entry := range additional.Array() {
		name := fmt.Sprintf("additional_rate_limits.%d", i)
		if !entry.IsObject() {
			return false, fmt.Errorf("parse codex usage: %s is not an object", name)
		}
		rateLimit := entry.Get("rate_limit")
		switch {
		case !rateLimit.Exists() || rateLimit.Type == ojson.Null:
			rateLimit = entry
		case !rateLimit.IsObject():
			return false, fmt.Errorf("parse codex usage: %s.rate_limit is not an object", name)
		}
		reached := rateLimit.Get("limit_reached")
		switch {
		case !reached.Exists() || reached.Type == ojson.Null:
		case reached.Type == ojson.True:
			usedUp = true
		case reached.Type != ojson.False:
			return false, fmt.Errorf("parse codex usage: %s limit_reached is not a boolean", name)
		}
		for _, windowName := range []string{"primary_window", "secondary_window"} {
			window, errWindow := codexUsageWindowOf(rateLimit, windowName, at)
			if errWindow != nil {
				return false, fmt.Errorf("%w (in %s)", errWindow, name)
			}
			if window.known && window.used >= 1 {
				usedUp = true
			}
		}
	}
	return usedUp, nil
}

// codexUsageWindowOf reads one window of rate_limit. A window that is absent or null, or
// has no used_percent, is not known.
func codexUsageWindowOf(rateLimit ojson.Result, name string, at time.Time) (codexUsageWindow, error) {
	object := rateLimit.Get(name)
	if !object.Exists() || object.Type == ojson.Null {
		return codexUsageWindow{}, nil
	}
	path := "rate_limit." + name
	if !object.IsObject() {
		return codexUsageWindow{}, fmt.Errorf("parse codex usage: %s is not an object", path)
	}
	used, known, errUsed := quotaUsageNumber(object.Get("used_percent"), path+".used_percent")
	if errUsed != nil {
		return codexUsageWindow{}, errUsed
	}
	seconds, errSeconds := codexUsageSeconds(object.Get("limit_window_seconds"), path+".limit_window_seconds")
	if errSeconds != nil {
		return codexUsageWindow{}, errSeconds
	}
	resetAt, errResetAt := codexUsageSeconds(object.Get("reset_at"), path+".reset_at")
	if errResetAt != nil {
		return codexUsageWindow{}, errResetAt
	}
	resetAfter, errResetAfter := codexUsageSeconds(object.Get("reset_after_seconds"), path+".reset_after_seconds")
	if errResetAfter != nil {
		return codexUsageWindow{}, errResetAfter
	}
	window := codexUsageWindow{known: known, used: used, seconds: seconds}
	switch {
	case resetAt > 0:
		window.resetAt = time.Unix(resetAt, 0).UTC()
	case object.Get("reset_after_seconds").Type == ojson.Number:
		window.resetAt = at.Add(time.Duration(resetAfter) * time.Second).Truncate(time.Second)
	}
	return window, nil
}

// codexUsageSeconds reads a whole number of seconds. Absent or null is 0; a value that is
// not a number of 0 or more is an error.
func codexUsageSeconds(value ojson.Result, name string) (int64, error) {
	if !value.Exists() || value.Type == ojson.Null {
		return 0, nil
	}
	if value.Type != ojson.Number {
		return 0, fmt.Errorf("parse codex usage: %s is not a number", name)
	}
	number := value.Float()
	if math.IsNaN(number) || math.IsInf(number, 0) || number < 0 || number > 1<<53 {
		return 0, fmt.Errorf("parse codex usage: %s is out of range", name)
	}
	return int64(number), nil
}

// checkAt rejects a report with a reset that is not after at, the start of the read: a
// fresh report of a running window names a reset to come.
func (r codexUsageReport) checkAt(at time.Time) error {
	for _, window := range []codexUsageWindow{r.primary, r.secondary} {
		if !window.resetAt.IsZero() && !window.resetAt.After(at) {
			return errors.New("codex usage report: a reset is not in the future")
		}
	}
	return nil
}

// hasRoom reports whether the report proves room: both windows known and below 100%, the
// limit not reported as reached, and no additional (per-model) limit used up. The cooldown
// of a Codex 429 does not say which limit ran out, so one window alone is no proof, and a
// used-up per-model limit leaves a model without proven room.
func (r codexUsageReport) hasRoom() bool {
	return !r.limitReached && !r.additionalUsedUp && r.primary.known && r.secondary.known &&
		r.primary.used < 1 && r.secondary.used < 1
}

// weekly is the longer of the known windows (the secondary one when their lengths are not
// known), which the quota state file gives as the login's utilization.
func (r codexUsageReport) weekly() codexUsageWindow {
	if r.primary.known && (!r.secondary.known || r.primary.seconds > r.secondary.seconds) {
		return r.primary
	}
	return r.secondary
}

// codexReadingFromSignals reads the Codex windows from the response headers the login
// last answered with (Quota.Signals), and when they were observed.
func codexReadingFromSignals(quota QuotaState) (codexUsageReport, time.Time, bool) {
	if len(quota.Signals) == 0 || quota.ObservedAt.IsZero() {
		return codexUsageReport{}, time.Time{}, false
	}
	signal := func(name string) string {
		return strings.TrimSpace(quota.Signals[http.CanonicalHeaderKey(name)])
	}
	window := func(prefix string) codexUsageWindow {
		used, errUsed := strconv.ParseFloat(signal(prefix+"-Used-Percent"), 64)
		if errUsed != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
			return codexUsageWindow{}
		}
		w := codexUsageWindow{known: true, used: used / 100}
		if minutes, errMinutes := strconv.ParseInt(signal(prefix+"-Window-Minutes"), 10, 64); errMinutes == nil && minutes > 0 {
			w.seconds = minutes * 60
		}
		if at, errAt := strconv.ParseInt(signal(prefix+"-Reset-At"), 10, 64); errAt == nil && at > 0 {
			w.resetAt = time.Unix(at, 0).UTC()
		} else if after, errAfter := strconv.ParseInt(signal(prefix+"-Reset-After-Seconds"), 10, 64); errAfter == nil && after >= 0 {
			w.resetAt = quota.ObservedAt.Add(time.Duration(after) * time.Second).Truncate(time.Second)
		}
		return w
	}
	report := codexUsageReport{
		primary:      window("X-Codex-Primary"),
		secondary:    window("X-Codex-Secondary"),
		limitReached: strings.EqualFold(signal("X-Codex-Limit-Reached"), "true"),
		plan:         signal("X-Codex-Plan-Type"),
	}
	if !report.primary.known && !report.secondary.known {
		return codexUsageReport{}, time.Time{}, false
	}
	return report, quota.ObservedAt, true
}

// codexUsageBook keeps the last usage read of each Codex login, in memory, for the quota
// state file.
type codexUsageBook struct {
	mu       sync.Mutex
	readings map[string]codexUsageReading
}

type codexUsageReading struct {
	report codexUsageReport
	at     time.Time
}

func (b *codexUsageBook) store(authID string, report codexUsageReport, at time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.readings == nil {
		b.readings = make(map[string]codexUsageReading)
	}
	b.readings[authID] = codexUsageReading{report: report, at: at}
}

func (b *codexUsageBook) reading(authID string) (codexUsageReading, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	reading, ok := b.readings[authID]
	return reading, ok
}

// isCodexUsageLogin reports whether auth is a Codex subscription (OAuth) login that is
// not disabled.
func isCodexUsageLogin(auth *Auth) bool {
	return auth != nil && !auth.Disabled && auth.Status != StatusDisabled &&
		canonicalSchedulingProvider(executorKeyFromAuth(auth)) == "codex" && auth.AuthKind() == AuthKindOAuth
}

// codexQuotaCooldowns returns the live quota cooldowns (reason credential_quota or quota)
// of a Codex login: the credential-wide one and those of its model states. A non-empty
// model keeps only that model's state.
func codexQuotaCooldowns(auth *Auth, model string, now time.Time) []quotaCooldown {
	if auth == nil {
		return nil
	}
	live := func(quota QuotaState) bool {
		return quota.Exceeded && (quota.Reason == "credential_quota" || quota.Reason == "quota") && quota.NextRecoverAt.After(now)
	}
	var cooldowns []quotaCooldown
	if live(auth.Quota) {
		cooldowns = append(cooldowns, quotaCooldown{until: auth.Quota.NextRecoverAt})
	}
	modelKey := canonicalModelKey(model)
	for stateModel, state := range auth.ModelStates {
		if state == nil || !live(state.Quota) || (model != "" && canonicalModelKey(stateModel) != modelKey) {
			continue
		}
		cooldowns = append(cooldowns, quotaCooldown{until: state.Quota.NextRecoverAt})
	}
	return cooldowns
}

// codexUsageDeadEnd reports whether a selection ended in a cooldown refusal on a route
// that includes Codex.
func codexUsageDeadEnd(providers []string, errPick error) bool {
	var cooldownErr *modelCooldownError
	if !errors.As(errPick, &cooldownErr) || cooldownErr == nil {
		return false
	}
	for _, provider := range providers {
		if canonicalSchedulingProvider(provider) == "codex" {
			return true
		}
	}
	return false
}

// refreshCodexUsage reads the usage of every Codex login in a quota cooldown for model and
// lifts the cooldown of each that has room again. It is called only at a dead end
// (codexUsageDeadEnd). It reports whether a cooldown was lifted, so the caller selects
// again. The caller must not hold m.mu.
func (m *Manager) refreshCodexUsage(ctx context.Context, model string) bool {
	now := m.quotaUsage.clock()
	m.mu.RLock()
	var logins []*Auth
	for _, auth := range m.auths {
		if isCodexUsageLogin(auth) && len(codexQuotaCooldowns(auth, model, now)) > 0 {
			logins = append(logins, auth.Clone())
		}
	}
	m.mu.RUnlock()
	return refreshEach(logins, func(login *Auth) bool { return m.refreshCodexUsageOf(ctx, login) })
}

// refreshCodexUsageOf reads and applies the usage of one Codex login within the read
// limits.
func (m *Manager) refreshCodexUsageOf(ctx context.Context, auth *Auth) bool {
	reader := &m.quotaUsage
	return reader.limited(ctx, auth.ID, func(now time.Time) bool {
		reader.mu.Lock()
		read := reader.readCodex
		reader.mu.Unlock()
		if read == nil {
			read = func(ctx context.Context, auth *Auth) (codexUsageReport, error) {
				return m.readCodexUsage(ctx, auth, now)
			}
		}
		m.mu.RLock()
		started := quotaUsageStart{at: now, cooldowns: codexQuotaCooldowns(m.auths[auth.ID], "", now), failed: m.failedResults[auth.ID]}
		m.mu.RUnlock()
		// The read is shared, so one caller's cancellation must not end it.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reader.readTimeout())
		report, errRead := read(readCtx, auth)
		cancel()
		if errRead == nil {
			errRead = report.checkAt(now)
		}
		if errRead != nil {
			log.Warnf("codex usage: read for login %s failed, nothing changed: %v", quotaAuthIndex(auth), errRead)
			return false
		}
		if m.applyCodexUsage(context.WithoutCancel(ctx), auth.ID, report, started, reader.clock()) {
			return true
		}
		m.coolCodexAtFull(auth, report, reader.clock())
		return false
	})
}

// readCodexUsage performs the usage read of one Codex login with its own access token and
// account ID, and the User-Agent and Originator of the Codex executor.
func (m *Manager) readCodexUsage(ctx context.Context, auth *Auth, at time.Time) (codexUsageReport, error) {
	userAgent, originator := CodexUsageIdentity()
	if userAgent == "" || originator == "" {
		return codexUsageReport{}, errors.New("codex client identity not registered (SetCodexUsageIdentity)")
	}
	header := http.Header{}
	header.Set("User-Agent", userAgent)
	header.Set("Originator", originator)
	if accountID, _ := auth.Metadata["account_id"].(string); strings.TrimSpace(accountID) != "" {
		header.Set("Chatgpt-Account-Id", strings.TrimSpace(accountID))
	}
	m.quotaUsage.mu.Lock()
	testURL := m.quotaUsage.codexURL
	m.quotaUsage.mu.Unlock()
	data, errFetch := m.fetchQuotaUsage(ctx, auth, testURL, codexUsageURL, header)
	if errFetch != nil {
		return codexUsageReport{}, errFetch
	}
	return parseCodexUsage(data, at)
}

// applyCodexUsage keeps the reading for the quota state file and, when it proves room,
// clears the quota cooldowns of the login (ResetQuota). The proof is checked again in the
// same step as the reset: a cooldown that began or changed after the read started stays,
// and so does every cooldown when a failed result was recorded during the read, since the
// report is older than the 429 behind it. It reports whether a cooldown was
// lifted. The caller must not hold m.mu.
func (m *Manager) applyCodexUsage(ctx context.Context, authID string, report codexUsageReport, started quotaUsageStart, now time.Time) bool {
	m.mu.RLock()
	auth := m.auths[authID]
	known := isCodexUsageLogin(auth)
	index := quotaAuthIndex(auth)
	m.mu.RUnlock()
	if !known {
		return false
	}
	m.codexUsage.store(authID, report, started.at)
	lift := false
	if report.hasRoom() {
		reset, _, errReset := m.resetQuotaIf(ctx, authID, func(auth *Auth) bool {
			// resetQuotaIf calls this under m.mu.
			if m.failedResults[authID] != started.failed {
				return false
			}
			cooldowns := codexQuotaCooldowns(auth, "", now)
			for _, cooldown := range cooldowns {
				if !started.had(cooldown) {
					return false
				}
			}
			return len(cooldowns) > 0
		}, started.at)
		lift = errReset == nil && reset != nil
		switch {
		case errReset != nil:
			log.Warnf("codex usage: login %s has room again but the cooldown reset failed: %v", index, errReset)
		case lift:
			log.Infof("codex usage: login %s has room again (primary %.2f, secondary %.2f); cooldown cleared", index, report.primary.used, report.secondary.used)
		}
	}
	m.syncQuotaState(now)
	return lift
}

// codexStateLoginsLocked describes the Codex logins for the quota state file, ordered by
// auth_index. A login's reading is the newer of its last response headers and its last
// usage read. The caller holds m.mu (read).
func (m *Manager) codexStateLoginsLocked(now time.Time) []quotaStateLogin {
	var logins []quotaStateLogin
	for _, auth := range m.auths {
		if !isCodexUsageLogin(auth) {
			continue
		}
		entry := quotaStateLogin{AuthIndex: quotaAuthIndex(auth), Provider: quotaProviderCodex, State: quotaLoginOK}
		if cooldowns := codexQuotaCooldowns(auth, "", now); len(cooldowns) > 0 {
			entry.State = quotaLoginCooled
		}
		report, at, ok := codexReadingFromSignals(auth.Quota)
		source := "headers"
		if usage, okUsage := m.codexUsage.reading(auth.ID); okUsage && (!ok || !usage.at.Before(at)) {
			report, at, ok, source = usage.report, usage.at, true, reserveReadingFromUsage
		}
		if ok {
			entry.Plan = report.plan
			entry.ReadAt, entry.ReadFrom = quotaStateTime(at), source
			for _, window := range []struct {
				name string
				w    codexUsageWindow
			}{{"primary", report.primary}, {"secondary", report.secondary}} {
				if !window.w.known {
					continue
				}
				// A window whose reset has passed describes the window before it rolled over.
				if !window.w.resetAt.IsZero() && !window.w.resetAt.After(now) {
					continue
				}
				entry.Windows = append(entry.Windows, quotaStateWindow{
					Name: window.name, UsedPercent: math.Round(window.w.used*1e6) / 1e4,
					ResetsAt: quotaStateTime(window.w.resetAt), WindowSeconds: window.w.seconds,
				})
			}
			if weekly := report.weekly(); weekly.known && (weekly.resetAt.IsZero() || weekly.resetAt.After(now)) {
				utilization := weekly.used
				entry.Utilization, entry.ResetsAt = &utilization, quotaStateTime(weekly.resetAt)
			}
		}
		logins = append(logins, entry)
	}
	sort.Slice(logins, func(i, j int) bool { return logins[i].AuthIndex < logins[j].AuthIndex })
	return logins
}
