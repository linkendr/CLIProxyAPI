package auth

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
)

// reserveWindows are the account-wide usage windows the gate reads. Anthropic reports
// only the 7-day window now. The model-scoped 7d_oi window is not one of them: it does not
// consume the shared quota. A Codex login's weekly window is kept under the same name
// (reserve_gate_codex.go).
var reserveWindows = [...]string{"7d"}

// reserveFamily is a group of subscription logins that keep one shared reserve: the
// Claude Max logins and the ChatGPT (Codex) logins. The families are gated
// independently: every login of one held never refuses a request served by the other.
type reserveFamily int

const (
	reserveClaude reserveFamily = iota
	reserveCodex
	reserveFamilyCount
)

// reserveFamilyOf returns the family of auth's provider; ok is false for any other
// provider, which the gate never applies to.
func reserveFamilyOf(auth *Auth) (reserveFamily, bool) {
	switch {
	case auth == nil:
		return 0, false
	case isClaudeAuth(auth):
		return reserveClaude, true
	case isCodexAuth(auth):
		return reserveCodex, true
	default:
		return 0, false
	}
}

func (f reserveFamily) String() string {
	if f == reserveCodex {
		return "codex"
	}
	return "claude"
}

// loginNoun names the family's subscription logins in log lines.
func (f reserveFamily) loginNoun() string {
	if f == reserveCodex {
		return "ChatGPT (Codex) login"
	}
	return "Max login"
}

// isLogin reports whether auth is one of the family's subscription logins, the logins
// that share its reserve.
func (f reserveFamily) isLogin(auth *Auth) bool {
	if f == reserveCodex {
		return isReserveCodexLogin(auth)
	}
	return isReserveMaxLogin(auth)
}

func (f reserveFamily) reading(quota QuotaState, window string) (reserveReading, bool) {
	if f == reserveCodex {
		return codexReserveReading(quota, window)
	}
	return reserveReadingFromSignals(quota, window)
}

// atRealLimit reports a live credential-wide quota cooldown that leaves the login no
// weekly room whatever its reading says. For Claude every such cooldown counts: the
// shared window is the one a 429 hits. A Codex cooldown is most often the five-hour
// window, which must not read as no weekly headroom (the refusal would name the weekly
// release); a weekly Codex 429 carries its reading, used 100%.
func (f reserveFamily) atRealLimit(auth *Auth, now time.Time) bool {
	return f == reserveClaude && reserveAtRealLimit(auth, now)
}

// reserveGate is routing.reserve-gate compiled once per config snapshot. A nil gate
// means the feature is disabled.
type reserveGate struct {
	hold      bool
	threshold float64
	// nearReset and nearThreshold raise a login's limit once its known reset is at most
	// nearReset away; finalRelease raises it to 1 once its reset is at most that far away.
	nearReset     time.Duration
	nearThreshold float64
	finalRelease  time.Duration
	// windDown is how long after the trigger turned on running tasks are still served.
	windDown time.Duration
	// exempt holds session.CallerScope hashes of the exempt client keys, the same
	// value the request carries in CallerScopeMetadataKey. Raw keys are not kept.
	exempt map[string]struct{}
}

func compileReserveGate(cfg internalconfig.ReserveGateConfig) *reserveGate {
	if !cfg.Enabled {
		return nil
	}
	gate := &reserveGate{
		hold: cfg.Hold, threshold: cfg.EffectiveThreshold(), windDown: cfg.EffectiveWindDown(),
		nearReset: cfg.EffectiveNearReset(), nearThreshold: math.Max(cfg.EffectiveThreshold(), cfg.EffectiveNearResetThreshold()),
		finalRelease: cfg.EffectiveFinalRelease(), exempt: make(map[string]struct{}, len(cfg.ExemptAPIKeys)),
	}
	for _, key := range cfg.ExemptAPIKeys {
		if scope := cliproxysession.CallerScope(key); scope != "" {
			gate.exempt[scope] = struct{}{}
		}
	}
	return gate
}

// reserveReading is the newest utilization reading of one window of one account.
type reserveReading struct {
	utilization float64
	resetAt     time.Time // zero if the response carried no reset
	observedAt  time.Time
	// source is reserveReadingFromUsage for a usage read; empty for response headers.
	source string
}

// reserveReadingFromUsage marks a reading taken from Anthropic's usage report.
const reserveReadingFromUsage = "usage"

// reserveHold is the hold state of one window of one account.
type reserveHold struct {
	held  bool
	until time.Time // when the hold lifts without a new reading (a limit step or the reset); zero if unknown
}

// limit returns the utilization at or above which a login whose window resets at resetAt
// is held: 1 in the final release, nearThreshold near the reset, threshold otherwise and
// when the reset is unknown.
func (g *reserveGate) limit(resetAt, now time.Time) float64 {
	if resetAt.IsZero() {
		return g.threshold
	}
	left := resetAt.Sub(now)
	switch {
	case g.finalRelease > 0 && left <= g.finalRelease:
		return 1
	case g.nearReset > 0 && left <= g.nearReset:
		return g.nearThreshold
	default:
		return g.threshold
	}
}

// reserveEpsilon absorbs float error when a share is compared with a headroom: both are
// differences of readings that carry two decimals.
const reserveEpsilon = 1e-9

// reservePoolEntry is one Max login's window in the shared reserve.
type reservePoolEntry struct {
	id       string
	headroom float64   // 1 - utilization, at least 0; 0 at a real limit
	resetAt  time.Time // zero if unknown
}

// reserveAt returns the shared reserve when the next reset of any Max login is at next:
// 1 - limit, so a pool of one login is held exactly at its own limit.
func (g *reserveGate) reserveAt(next, now time.Time) float64 {
	return 1 - g.limit(next, now)
}

// placeReserve places reserve on the entries that reset last (an unknown reset counts as
// latest), each taking up to its headroom, and reports per entry whether all its headroom
// is reserve: held.
func placeReserve(entries []reservePoolEntry, reserve float64) []bool {
	held, _ := placeReserveShares(entries, reserve)
	return held
}

// placeReserveShares is placeReserve that also returns the share of the reserve each
// entry carries.
func placeReserveShares(entries []reservePoolEntry, reserve float64) ([]bool, []float64) {
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(x, y int) bool {
		a, b := entries[order[x]], entries[order[y]]
		switch {
		case a.resetAt.Equal(b.resetAt):
			return a.id < b.id
		case a.resetAt.IsZero() || b.resetAt.IsZero():
			return a.resetAt.IsZero()
		default:
			return a.resetAt.After(b.resetAt)
		}
	})
	held := make([]bool, len(entries))
	shares := make([]float64, len(entries))
	left := reserve
	for _, i := range order {
		share := math.Min(entries[i].headroom, math.Max(left, 0))
		held[i] = entries[i].headroom <= share+reserveEpsilon
		shares[i] = share
		left -= share
	}
	return held, shares
}

// nextReserveReset returns the earliest known reset among entries; zero if none is known.
func nextReserveReset(entries []reservePoolEntry) time.Time {
	var next time.Time
	for _, entry := range entries {
		if !entry.resetAt.IsZero() && (next.IsZero() || entry.resetAt.Before(next)) {
			next = entry.resetAt
		}
	}
	return next
}

// reserveEntryOf is the pool entry of a login with reading. A login at a real limit has
// no headroom whatever its reading says; a reading whose reset has passed describes a
// window that already rolled over, so it has all its headroom.
func reserveEntryOf(id string, reading reserveReading, atLimit bool, now time.Time) reservePoolEntry {
	entry := reservePoolEntry{id: id, headroom: math.Max(0, 1-reading.utilization), resetAt: reading.resetAt}
	if !entry.resetAt.IsZero() && !entry.resetAt.After(now) {
		entry.headroom, entry.resetAt = 1, time.Time{}
	}
	if atLimit {
		entry.headroom = 0
	}
	return entry
}

// poolHolds decides the hold of every entry of one window. The reserve follows the time
// left to the next known reset of any entry, since that reset brings fresh capacity. A
// held entry is released at the first limit step that frees it, else at that next reset;
// its release is unknown when no entry has a known reset.
func (g *reserveGate) poolHolds(entries []reservePoolEntry, now time.Time) []reserveHold {
	next := nextReserveReset(entries)
	held := placeReserve(entries, g.reserveAt(next, now))
	var steps []time.Time
	if !next.IsZero() {
		for _, before := range []time.Duration{g.nearReset, g.finalRelease} {
			if step := next.Add(-before); before > 0 && step.After(now) {
				steps = append(steps, step)
			}
		}
	}
	holds := make([]reserveHold, len(entries))
	for i := range entries {
		if !held[i] {
			continue
		}
		holds[i] = reserveHold{held: true, until: next}
		for _, step := range steps {
			if !placeReserve(entries, g.reserveAt(next, step))[i] {
				holds[i].until = step
				break
			}
		}
	}
	return holds
}

// latestReserveReading returns the newest reading of window in the snapshots of auth, a
// Claude or Codex credential. Every upstream response replaces the credential snapshot
// (auth.Quota) and the snapshot of the model it served, so the readings of the shared
// window can sit in either; the snapshot with the newest ObservedAt that carries the
// window's utilization wins, whatever model it came from. The hold book keeps a reading
// the snapshots lost.
func latestReserveReading(auth *Auth, window string) (reserveReading, bool) {
	family, okFamily := reserveFamilyOf(auth)
	if !okFamily {
		return reserveReading{}, false
	}
	var best reserveReading
	found := false
	consider := func(quota QuotaState) {
		reading, ok := family.reading(quota, window)
		if ok && (!found || reading.observedAt.After(best.observedAt)) {
			best, found = reading, true
		}
	}
	consider(auth.Quota)
	for _, state := range auth.ModelStates {
		if state != nil {
			consider(state.Quota)
		}
	}
	return best, found
}

func reserveReadingFromSignals(quota QuotaState, window string) (reserveReading, bool) {
	utilizationName := "anthropic-ratelimit-unified-" + window + "-utilization"
	resetName := "anthropic-ratelimit-unified-" + window + "-reset"
	reading := reserveReading{observedAt: quota.ObservedAt}
	found := false
	for name, value := range quota.Signals {
		switch strings.ToLower(name) {
		case utilizationName:
			utilization, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || math.IsNaN(utilization) || utilization < 0 {
				return reserveReading{}, false
			}
			reading.utilization, found = utilization, true
		case resetName:
			reading.resetAt = parseResetEpoch(value)
		}
	}
	return reading, found
}

// reserveKey names one usage window of one account.
type reserveKey struct {
	authID string
	window string
}

// reserveHoldBook keeps, per account and window, the gate's last known reading and its
// hold. A response that lacks a window's utilization does not erase the known reading
// of that window. With a state file set, every change of a reading's utilization or
// reset, or of a hold, is written to it, and it is read when the gate starts, so a
// restart keeps known readings and holds. An account with no reading at all is not
// held: its first response fills the book.
type reserveHoldBook struct {
	mu       sync.Mutex
	readings map[reserveKey]reserveReading
	holds    map[reserveKey]reserveHold
	// dirty reports a reading or hold change the state file does not have yet.
	dirty bool
	// path is the state file; empty means the book is kept in memory only.
	path string
	// saveMu orders state file writes so the last write carries the newest book.
	saveMu sync.Mutex
}

// mergeLocked merges a live reading into the book and returns the newest known reading
// of key. The newer of the live and the known reading wins. The caller holds b.mu.
func (b *reserveHoldBook) mergeLocked(key reserveKey, live reserveReading, liveOK bool) (reserveReading, bool) {
	reading, ok := b.readings[key]
	if !liveOK || (ok && live.observedAt.Before(reading.observedAt)) {
		return reading, ok
	}
	if !ok || live.utilization != reading.utilization || !live.resetAt.Equal(reading.resetAt) || live.source != reading.source {
		b.dirty = true
	}
	if b.readings == nil {
		b.readings = make(map[reserveKey]reserveReading)
	}
	b.readings[key] = live
	return live, true
}

// merge merges a live reading of one account window into the book. It reports whether
// the book's utilization or reset of that window changed.
func (b *reserveHoldBook) merge(authID, window string, live reserveReading) bool {
	key := reserveKey{authID: authID, window: window}
	b.mu.Lock()
	defer b.mu.Unlock()
	before, known := b.readings[key]
	after, _ := b.mergeLocked(key, live, true)
	return !known || after.utilization != before.utilization || !after.resetAt.Equal(before.resetAt)
}

// reading returns the book's reading of one account window.
func (b *reserveHoldBook) reading(authID, window string) (reserveReading, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	reading, ok := b.readings[reserveKey{authID: authID, window: window}]
	return reading, ok
}

// drop forgets the readings and holds of one account and writes the change to the state
// file. A quota reset uses it: the readings describe the window before the reset. A
// reading observed after keepAfter stays (zero keeps none): a reset that acts on a usage
// report must not forget what a response said after the report was asked for.
func (b *reserveHoldBook) drop(authID string, keepAfter, now time.Time) {
	b.mu.Lock()
	dropped := false
	for _, window := range reserveWindows {
		key := reserveKey{authID: authID, window: window}
		if reading, ok := b.readings[key]; ok && (keepAfter.IsZero() || !reading.observedAt.After(keepAfter)) {
			delete(b.readings, key)
			dropped = true
		}
		if _, ok := b.holds[key]; ok {
			delete(b.holds, key)
			dropped = true
		}
	}
	persist := dropped && b.path != ""
	b.mu.Unlock()
	if persist {
		b.save(now)
	}
}

// evaluate merges the live readings of logins into the book and decides the hold of each
// login from the shared reserve of their windows (poolHolds, one pool per window). A
// login with neither a reading nor a real limit takes no part and is not held. A login
// at a real limit has no headroom whatever its reading says; a reading whose reset has
// passed describes a window that already rolled over, so it has all its headroom.
// Transitions are logged so an operator can see when a login reaches and leaves the
// reserve, and a change is written to the state file.
func (b *reserveHoldBook) evaluate(gate *reserveGate, now time.Time, logins []reserveLogin) map[string]reserveAccount {
	type transition struct {
		key     reserveKey
		reading reserveReading
		held    bool
	}
	var transitions []transition
	accounts := make(map[string]reserveAccount, len(logins))
	for _, login := range logins {
		accounts[login.id] = reserveAccount{}
	}
	unknown := make(map[string]bool)
	b.mu.Lock()
	for index, window := range reserveWindows {
		var keys []reserveKey
		var readings []reserveReading
		var entries []reservePoolEntry
		for i := range logins {
			login := &logins[i]
			key := reserveKey{authID: login.id, window: window}
			reading, ok := b.mergeLocked(key, login.readings[index], login.ok[index])
			if !ok && !login.atLimit {
				if _, held := b.holds[key]; held {
					delete(b.holds, key)
					b.dirty = true
				}
				continue
			}
			keys, readings, entries = append(keys, key), append(readings, reading), append(entries, reserveEntryOf(login.id, reading, login.atLimit, now))
		}
		for i, next := range gate.poolHolds(entries, now) {
			key := keys[i]
			prev := b.holds[key]
			if next.held {
				if b.holds == nil {
					b.holds = make(map[reserveKey]reserveHold)
				}
				b.holds[key] = next
			} else {
				delete(b.holds, key)
			}
			if next.held != prev.held || !next.until.Equal(prev.until) {
				b.dirty = true
			}
			if next.held != prev.held {
				transitions = append(transitions, transition{key: key, reading: readings[i], held: next.held})
			}
			if !next.held {
				continue
			}
			account := accounts[key.authID]
			account.held = true
			if next.until.IsZero() {
				unknown[key.authID] = true
			} else if next.until.After(account.until) {
				account.until = next.until
			}
			accounts[key.authID] = account
		}
	}
	persist := b.dirty && b.path != ""
	b.dirty = b.dirty && !persist
	b.mu.Unlock()
	for id := range unknown {
		account := accounts[id]
		account.until = time.Time{}
		accounts[id] = account
	}
	for _, change := range transitions {
		state := "released"
		if change.held {
			state = "held"
		}
		log.Infof("reserve gate: %s %s window %s (utilization %.2f, resets %s); all its headroom is shared reserve, and non-exempt callers are refused only while every login of its family is held", change.key.authID, change.key.window, state, change.reading.utilization, formatReserveReset(change.reading.resetAt))
	}
	if persist {
		b.save(now)
	}
	return accounts
}

// recordReserveReadings merges the readings of a response into the book as soon as the
// response is recorded, so a reading seen only on exempt traffic is kept, and written
// to the state file, before any request of another caller looks at the account. It
// also records the reserve trigger of the credential's family, so the wind-down starts
// when the response that held the family's last login arrives, whoever sent it. The
// caller must not hold m.mu.
func (m *Manager) recordReserveReadings(auth *Auth) {
	gate := m.reserveGate.Load()
	family, ok := reserveFamilyOf(auth)
	if gate == nil || !ok {
		return
	}
	for _, window := range reserveWindows {
		if reading, okReading := latestReserveReading(auth, window); okReading {
			m.reserveHolds.merge(auth.ID, window, reading)
		}
	}
	m.observeReserveTriggerOf(gate, family, time.Now())
}

// reserveLogin is one subscription login of a family (a Claude Max login or a ChatGPT
// login that is not disabled) as reserveCheckFor saw it.
type reserveLogin struct {
	id string
	// readings are the live readings per window of reserveWindows; ok[i] reports one.
	readings [len(reserveWindows)]reserveReading
	ok       [len(reserveWindows)]bool
	// atLimit reports a live credential-wide quota cooldown: the login has no room left
	// whatever its reading says.
	atLimit bool
}

// reserveAccount is the evaluated hold of one account: until is when it is expected to
// be released (the latest release among its held windows), zero if unknown.
type reserveAccount struct {
	held  bool
	until time.Time
}

// reserveCheck applies the gate to one request of a caller that is not exempt.
//
// Each family keeps one shared reserve: one amount for all its logins, placed on the
// logins that reset last (poolHolds). A login is held when all its headroom is reserve,
// and a held login is kept from the caller only while every login of its family is held
// or at a real limit, that is while the family's logins together have no more than the
// reserve left. The logins are captured by reserveCheckFor and each family is evaluated
// against the book once, on first use, so every candidate of the request is judged by
// the same view.
type reserveCheck struct {
	gate  *reserveGate
	book  *reserveHoldBook
	now   time.Time
	pools [reserveFamilyCount]reservePool
}

// reservePool is one family's part of a check.
type reservePool struct {
	logins []reserveLogin
	// windDown reports a running task the family's wind-down still serves: the family's
	// reserve does not refuse this request.
	windDown bool

	once     sync.Once
	accounts map[string]reserveAccount
	// everyHeld is the family's reserve trigger: there is at least one login and none has
	// room, each is held or at a real limit.
	everyHeld bool
}

// reserveCheckFor returns the check for a request, or nil when the gate does not apply:
// the gate is disabled or the caller is exempt. A running task within a family's
// wind-down is not refused by that family's reserve. A Claude wind-down request is
// marked with ReserveWindDownMetadataKey in opts.Metadata (a stale mark from an earlier
// attempt is removed), so the Claude executor adds the wrap-up note; a Codex wind-down
// request gets no note. It takes m.mu (read) to capture the logins, so the caller must
// not hold m.mu; every pick path calls it before taking the lock.
//
// While a family's trigger is on, a caller that is not exempt gets, from that family:
//   - a new prompt: refused (every login held, every other credential of the family
//     blocked, Claude credit keys with fallback-when aside);
//   - a running task, for windDown after the trigger turned on: served by the logins
//     up to their real limits;
//   - a running task after that: refused like a new prompt.
//
// The manual hold refuses every Claude credential, with no wind-down; it does not touch
// Codex. Credit keys never serve such a caller (reserveWithholdsCredit).
func (m *Manager) reserveCheckFor(opts cliproxyexecutor.Options) *reserveCheck {
	delete(opts.Metadata, ReserveWindDownMetadataKey)
	check := m.reserveCallerCheck(opts.Metadata)
	if check == nil {
		return nil
	}
	logins := m.reserveLogins(check.now)
	runningTask, runningKnown := false, false
	for family := range reserveFamilyCount {
		if family == reserveClaude && check.gate.hold {
			continue
		}
		pool := &check.pools[family]
		pool.logins = logins[family]
		check.pool(family)
		since := m.reserveTriggerOf(family).observe(family, pool.everyHeld, check.now, check.gate.windDown)
		if !pool.everyHeld || check.gate.windDown <= 0 || !check.now.Before(since.Add(check.gate.windDown)) {
			continue
		}
		if !runningKnown {
			runningTask, runningKnown = reserveRequestIsRunningTask(opts.SourceFormat, opts.OriginalRequest), true
		}
		if !runningTask {
			continue
		}
		if family == reserveCodex {
			pool.windDown = true
			continue
		}
		if opts.Metadata != nil {
			pool.windDown = true
			opts.Metadata[ReserveWindDownMetadataKey] = true
		}
	}
	return check
}

// reserveCallerCheck returns an unevaluated check for a caller that is not exempt, or nil
// when the gate is disabled or the caller is exempt.
func (m *Manager) reserveCallerCheck(meta map[string]any) *reserveCheck {
	if m == nil {
		return nil
	}
	gate := m.reserveGate.Load()
	if gate == nil {
		return nil
	}
	scope, _ := meta[cliproxyexecutor.CallerScopeMetadataKey].(string)
	if _, exempt := gate.exempt[strings.TrimSpace(scope)]; exempt {
		return nil
	}
	return &reserveCheck{gate: gate, book: &m.reserveHolds, now: time.Now()}
}

// reserveWithholdsCredit reports whether the paid credit keys are kept from the caller in
// meta: the gate is on and the caller is not exempt. Credit keys are a reserve for
// automations, so for any other caller they are not candidates, in the wind-down too: at
// a limit of the Max logins that caller gets the limit's refusal. Under the manual hold
// the gate refuses them with every other Claude credential (blocks).
func (m *Manager) reserveWithholdsCredit(meta map[string]any) bool {
	check := m.reserveCallerCheck(meta)
	return check != nil && !check.gate.hold
}

// isClaudeCreditKey reports whether auth is a paid Claude credit key (fallback-when).
func isClaudeCreditKey(auth *Auth) bool {
	return isClaudeAuth(auth) && authFallbackWhen(auth) != ""
}

// reserveLogins captures, per family, the readings and real-limit state of every login.
// It takes m.mu (read), so the caller must not hold it.
func (m *Manager) reserveLogins(now time.Time) [reserveFamilyCount][]reserveLogin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var logins [reserveFamilyCount][]reserveLogin
	for _, auth := range m.auths {
		family, ok := reserveFamilyOf(auth)
		if !ok || !family.isLogin(auth) {
			continue
		}
		login := reserveLoginOf(auth)
		login.atLimit = family.atRealLimit(auth, now)
		logins[family] = append(logins[family], login)
	}
	return logins
}

// reserveLoginOf returns auth with its live readings, not marked at a real limit.
func reserveLoginOf(auth *Auth) reserveLogin {
	login := reserveLogin{id: auth.ID}
	for index, window := range reserveWindows {
		login.readings[index], login.ok[index] = latestReserveReading(auth, window)
	}
	return login
}

// isReserveMaxLogin reports whether auth is a Max login for the shared reserve: a Claude
// subscription (OAuth) login that is not a credit key (fallback-when) and not disabled.
// A Claude API key never is one, whatever its priority or fallback-when: the credit
// expiry drain removes fallback-when from a key it spends first, and that key must not
// count as a login with room. A disabled login never counts as having room.
func isReserveMaxLogin(auth *Auth) bool {
	return auth != nil && !auth.Disabled && auth.Status != StatusDisabled && isClaudeAuth(auth) &&
		auth.AuthKind() == AuthKindOAuth && authFallbackWhen(auth) == ""
}

// reserveAtRealLimit reports a live credential-wide quota cooldown on auth, the state an
// upstream 429 on the shared window leaves.
func reserveAtRealLimit(auth *Auth, now time.Time) bool {
	return auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
}

func isClaudeAuth(auth *Auth) bool {
	return canonicalSchedulingProvider(executorKeyFromAuth(auth)) == "claude"
}

// pool returns the family's part of the check, deciding once per check the hold of every
// captured login of the family from its shared reserve and whether any of them still has
// room. It takes only the book's lock.
func (c *reserveCheck) pool(family reserveFamily) *reservePool {
	pool := &c.pools[family]
	pool.once.Do(func() {
		pool.accounts = c.book.evaluate(c.gate, c.now, pool.logins)
		room := false
		for _, login := range pool.logins {
			if !pool.accounts[login.id].held {
				room = true
			}
		}
		// With no login there is no reserve to keep.
		pool.everyHeld = len(pool.logins) > 0 && !room
	})
	return pool
}

// accountHold returns the evaluated hold of auth: the captured one, or, for a credential
// the capture did not see, its own reserve as a pool of one.
func (c *reserveCheck) accountHold(auth *Auth) reserveAccount {
	for family := range reserveFamilyCount {
		if account, ok := c.pool(family).accounts[auth.ID]; ok {
			return account
		}
	}
	return c.book.evaluate(c.gate, c.now, []reserveLogin{reserveLoginOf(auth)})[auth.ID]
}

// blocks reports whether the gate keeps auth from this request: every Claude credential
// under a manual hold; and, while every login of auth's family is held or at a real
// limit, a held login and every credential of the family that is not a login, a Claude
// credit key with fallback-when aside (for Claude such a credential is an API key the
// credit expiry drain moved to the front). While one login of the family still has room,
// or a running task is in the family's wind-down, nothing of the family is blocked: the
// caller may use a held login up to its real limit. A paid Claude credit key
// (fallback-when) is blocked only by the manual hold: the pick paths drop it for this
// caller before they ask (reserveWithholdsCredit). Other providers are never blocked.
func (c *reserveCheck) blocks(auth *Auth) bool {
	if c == nil {
		return false
	}
	family, ok := reserveFamilyOf(auth)
	if !ok {
		return false
	}
	if family == reserveClaude {
		if c.gate.hold {
			return true
		}
		if authFallbackWhen(auth) != "" {
			return false
		}
	}
	pool := c.pool(family)
	if pool.windDown || !pool.everyHeld {
		return false
	}
	if !family.isLogin(auth) {
		return true
	}
	return c.accountHold(auth).held
}

// blocksHomeDispatch is blocks for a Home pick. Home owns the credential list, so the
// manager cannot see the other logins: each login Home picks keeps its own reserve as a
// pool of one, and the gate passes over a held login Home picked and asks Home again, so
// the caller is refused only once Home has no unheld login of the family left. Home does
// not apply the fallback-when rule, so a Claude credit key stays blocked there. A Codex
// credential that is not a login is not blocked: Home's pool is not known.
func (c *reserveCheck) blocksHomeDispatch(auth *Auth) bool {
	if c == nil {
		return false
	}
	family, ok := reserveFamilyOf(auth)
	if !ok {
		return false
	}
	if family == reserveClaude && (c.gate.hold || authFallbackWhen(auth) != "") {
		return true
	}
	if family == reserveCodex && !isReserveCodexLogin(auth) {
		return false
	}
	return c.book.evaluate(c.gate, c.now, []reserveLogin{reserveLoginOf(auth)})[auth.ID].held
}

// holdError builds the error for a request whose every candidate the gate removed. It
// speaks for the family of the first gated credential. The reset is the earliest
// expected release among the family's held accounts; a manual hold and credit keys have
// none.
func (c *reserveCheck) holdError(gated []*Auth) error {
	family := reserveClaude
	if len(gated) > 0 {
		if first, ok := reserveFamilyOf(gated[0]); ok {
			family = first
		}
	}
	if family == reserveClaude && c.gate.hold {
		return &reserveHoldError{manual: true, now: c.now}
	}
	var resetAt time.Time
	for _, auth := range gated {
		if other, ok := reserveFamilyOf(auth); !ok || other != family || (family == reserveClaude && authFallbackWhen(auth) != "") {
			continue
		}
		if account := c.accountHold(auth); account.held && !account.until.IsZero() && (resetAt.IsZero() || account.until.Before(resetAt)) {
			resetAt = account.until
		}
	}
	return &reserveHoldError{family: family, resetAt: resetAt, now: c.now}
}

// reserveHoldError reports that routing.reserve-gate removed every candidate of a family
// for a caller that is not exempt. It is a 429 that stops the request: retrying or
// waiting inside the proxy would only hold the client's connection open.
type reserveHoldError struct {
	// family is the family whose reserve refuses the caller.
	family reserveFamily
	// manual is true for routing.reserve-gate.hold (Claude only).
	manual bool
	// resetAt is the earliest time a held account is expected to be released (a limit step
	// or a reset); zero if unknown.
	resetAt time.Time
	now     time.Time
	// limited is set when every Max login is at a real limit (nameQuotaRefusal, Claude
	// only): the reserve is then not what refuses the caller, so the refusal names
	// realLimit ("" if unknown) and resetAt is the reset of the login that serves again
	// first.
	limited   bool
	realLimit string
}

// limit names what refuses the caller: the reserve, or the real limit behind it.
func (e *reserveHoldError) limit() string {
	if e.limited {
		return e.realLimit
	}
	return quotaLimitReserve
}

func (e *reserveHoldError) message() string {
	if e.manual {
		return "quota reserve hold: interactive Claude use is paused by the operator (routing.reserve-gate.hold) to preserve quota for automations"
	}
	return quotaRefusalSentenceFor(e.family, e.limit(), e.resetAt, time.Local) + quotaRefusalCountdown(e.resetAt, e.clock())
}

func (e *reserveHoldError) clock() time.Time {
	if e.now.IsZero() {
		return time.Now()
	}
	return e.now
}

// retryAfterSeconds is the whole seconds until resetAt, at least 1.
func (e *reserveHoldError) retryAfterSeconds() int64 {
	seconds := int64(math.Ceil(e.resetAt.Sub(e.clock()).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// Error returns an Anthropic error body for a Claude hold, so Claude clients show the
// message as is, and an OpenAI error body for a Codex hold, which carries the real
// reset (reset_seconds, reset_time, resets_at) like the proxy's cooldown refusals: a
// capped Retry-After (max-client-retry-after-seconds) does not hide it.
func (e *reserveHoldError) Error() string {
	if e.family == reserveCodex {
		detail := map[string]any{"type": "rate_limit_error", "code": "quota_reserve_hold", "message": e.message()}
		if !e.resetAt.IsZero() {
			seconds := e.retryAfterSeconds()
			detail["reset_seconds"] = seconds
			detail["reset_time"] = (time.Duration(seconds) * time.Second).String()
			detail["resets_at"] = e.resetAt.Unix()
		}
		body, _ := json.Marshal(map[string]any{"error": detail})
		return string(body)
	}
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "rate_limit_error", "message": e.message()},
	})
	return string(body)
}

func (e *reserveHoldError) StatusCode() int { return http.StatusTooManyRequests }

func (e *reserveHoldError) IsRequestStop() bool { return true }

// Headers returns Retry-After and, for a Claude hold, the unified rate-limit headers that
// say when the limit resets and which limit it is (the representative claim). A manual
// hold has no reset, so it sends none.
func (e *reserveHoldError) Headers() http.Header {
	if e.resetAt.IsZero() {
		return nil
	}
	headers := make(http.Header)
	headers.Set("Retry-After", strconv.FormatInt(e.retryAfterSeconds(), 10))
	if e.family == reserveCodex {
		return headers
	}
	headers.Set("anthropic-ratelimit-unified-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(e.resetAt.Unix(), 10))
	if claim := quotaRefusalClaim(e.limit()); claim != "" {
		headers.Set("anthropic-ratelimit-unified-representative-claim", claim)
	}
	return headers
}

func formatReserveReset(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format(time.RFC3339)
}

// pickHomeDispatchSelection is every Home dispatch: Home picks the credential, and the
// reserve gate applies to its pick. A credential the gate keeps from the caller is
// released back to Home and excluded, and Home is asked again. When Home has nothing
// left after the gate removed at least one credential, the request gets the reserve
// hold error. Under Home the utilization readings are the quota snapshot Home sends
// with the credential, since results are reported to Home.
func (m *Manager) pickHomeDispatchSelection(ctx context.Context, model string, opts cliproxyexecutor.Options) (*HomeDispatchSelection, error) {
	// Home owns the credential list, so the trigger and the wind-down are not known here:
	// every pick keeps its own hold.
	reserve := m.reserveCallerCheck(opts.Metadata)
	if reserve == nil {
		return m.dispatchHomeSelection(ctx, model, opts)
	}
	excluded := make(map[string]struct{})
	var gated []*Auth
	for {
		selection, errSelection := m.dispatchHomeSelection(ctx, model, withHomeExcludedAuthIDs(opts, excluded))
		if errSelection != nil {
			if len(gated) > 0 && homeDispatchExhausted(errSelection) {
				return nil, reserve.holdError(gated)
			}
			return nil, errSelection
		}
		auth := selection.CloneAuth()
		if !reserve.blocksHomeDispatch(auth) {
			return selection, nil
		}
		if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, "reserve_gate"); errEnd != nil {
			return nil, errEnd
		}
		gated = append(gated, auth)
		id := strings.TrimSpace(auth.ID)
		if _, repeated := excluded[id]; repeated || id == "" {
			// Home ignored the exclusion; asking again would loop.
			return nil, reserve.holdError(gated)
		}
		excluded[id] = struct{}{}
		opts = withHomeAuthCount(opts, homeAuthCountFromMetadata(opts.Metadata)+1)
	}
}

// homeDispatchExhausted reports whether Home had no further credential for the request.
// A cooldown is not exhaustion: it passes through so the Home retry round can wait it out.
func homeDispatchExhausted(err error) bool {
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "auth_not_found"
}
