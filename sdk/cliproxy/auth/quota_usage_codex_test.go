package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

// codexUsageFake stands in for ChatGPT's wham/usage: a report or an error for the Codex
// login, a count of the reads, and the clock the read limit runs on. The clock starts at
// the real time and stands still until the test advances it.
type codexUsageFake struct {
	mu     sync.Mutex
	now    time.Time
	reads  int
	report codexUsageReport
	err    error
	// during runs inside each read, before it answers.
	during func()
}

func installCodexUsageFake(rig *reserveRig) *codexUsageFake {
	fake := &codexUsageFake{now: time.Now(), err: errors.New("no report")}
	rig.manager.quotaUsage.now = fake.clock
	rig.manager.quotaUsage.readCodex = fake.read
	return fake
}

func (f *codexUsageFake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *codexUsageFake) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *codexUsageFake) read(context.Context, *Auth) (codexUsageReport, error) {
	f.mu.Lock()
	f.reads++
	during, report, err := f.during, f.report, f.err
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return report, err
}

// answer sets the windows the fake upstream reports, in percent.
func (f *codexUsageFake) answer(primary, secondary float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
	f.report = codexUsageReport{
		primary:   codexUsageWindow{known: true, used: primary / 100, resetAt: time.Now().Add(3 * time.Hour).Truncate(time.Second), seconds: 18000},
		secondary: codexUsageWindow{known: true, used: secondary / 100, resetAt: time.Now().Add(150 * time.Hour).Truncate(time.Second), seconds: 604800},
		plan:      "plus",
	}
}

func (f *codexUsageFake) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *codexUsageFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// limitCodex records a ChatGPT usage_limit_reached 429 of the Codex login as the Codex
// executor reports it: credential-wide, or for the requested model only under
// model-level cooling.
func (r *reserveRig) limitCodex(t *testing.T, retry time.Duration, credential bool) {
	t.Helper()
	r.manager.MarkResult(context.Background(), Result{
		AuthID: r.codex, Provider: "codex", Model: reserveTestGPTModel, Success: false, RetryAfter: &retry,
		CredentialScope: credential, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached"},
	})
	if !r.codexCooled() {
		t.Fatal("the Codex 429 left no quota cooldown")
	}
}

func (r *reserveRig) codexCooled() bool {
	r.manager.mu.RLock()
	defer r.manager.mu.RUnlock()
	return len(codexQuotaCooldowns(r.manager.auths[r.codex], "", time.Now())) > 0
}

func (r *reserveRig) pickCodex(t *testing.T) (*Auth, error) {
	t.Helper()
	return r.pick(reserveTestUserKey, "", reserveTestGPTModel)
}

func requireCodexRefusal(t *testing.T, rig *reserveRig, what string) {
	t.Helper()
	auth, err := rig.pickCodex(t)
	var cooldown *modelCooldownError
	if auth != nil || !errors.As(err, &cooldown) {
		t.Fatalf("%s: pick = %v, %v; want a cooldown refusal", what, auth, err)
	}
	if !rig.codexCooled() {
		t.Fatalf("%s: the Codex login lost its cooldown", what)
	}
}

func requireCodexServed(t *testing.T, rig *reserveRig, what string) {
	t.Helper()
	auth, err := rig.pickCodex(t)
	if err != nil || auth == nil || auth.ID != rig.codex {
		t.Fatalf("%s: pick = %v, %v; want the Codex login", what, auth, err)
	}
	if rig.codexCooled() {
		t.Fatalf("%s: the Codex login is still cooled", what)
	}
}

func TestParseCodexUsage(t *testing.T) {
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	// The keys of a full answer; the values are invented.
	report, err := parseCodexUsage([]byte(`{
		"user_id": "user-x", "account_id": "acct-x", "email": null, "plan_type": "plus",
		"rate_limit": {
			"allowed": true, "limit_reached": false,
			"primary_window": {"used_percent": 37, "limit_window_seconds": 18000, "reset_after_seconds": 4000, "reset_at": 1797000000},
			"secondary_window": {"used_percent": 12.5, "limit_window_seconds": 604800, "reset_after_seconds": 500000, "reset_at": 1797500000}
		},
		"code_review_rate_limit": null, "additional_rate_limits": null,
		"credits": {"has_credits": false, "unlimited": false, "balance": "0"},
		"rate_limit_reset_credits": {"available_count": 1}
	}`), at)
	if err != nil {
		t.Fatal(err)
	}
	want := codexUsageReport{
		primary:   codexUsageWindow{known: true, used: 0.37, resetAt: time.Unix(1797000000, 0).UTC(), seconds: 18000},
		secondary: codexUsageWindow{known: true, used: 0.125, resetAt: time.Unix(1797500000, 0).UTC(), seconds: 604800},
		plan:      "plus",
	}
	if report != want {
		t.Fatalf("report = %+v, want %+v", report, want)
	}
	if !report.hasRoom() || report.weekly() != want.secondary {
		t.Fatalf("room %t, weekly %+v", report.hasRoom(), report.weekly())
	}

	// Without reset_at, reset_after_seconds counts from the start of the read.
	report, err = parseCodexUsage([]byte(`{"rate_limit": {"primary_window": {"used_percent": 0, "reset_after_seconds": 60}, "secondary_window": null}}`), at)
	if err != nil || !report.primary.known || !report.primary.resetAt.Equal(at.Add(time.Minute)) || report.secondary.known || report.plan != "" {
		t.Fatalf("report with a relative reset = %+v, %v", report, err)
	}
	// One window is no proof: the cooldown does not say which window ran out.
	if report.hasRoom() {
		t.Fatal("a report without the secondary window proves room")
	}

	// Additional (per-model) limits: used up by limit_reached or a window at 100%, in
	// rate_limit or at the top level of the entry.
	main := `"rate_limit": {"primary_window": {"used_percent": 1}, "secondary_window": {"used_percent": 1}}`
	for body, want := range map[string]bool{
		`{` + main + `, "additional_rate_limits": null}`: false,
		`{` + main + `, "additional_rate_limits": []}`:   false,
		`{` + main + `, "additional_rate_limits": [{"limit_name": "Spark", "rate_limit": {"limit_reached": false, "primary_window": {"used_percent": 40}}}]}`: false,
		`{` + main + `, "additional_rate_limits": [{"limit_name": "Spark", "rate_limit": {"limit_reached": true}}]}`:                                          true,
		`{` + main + `, "additional_rate_limits": [{"limit_name": "Spark", "rate_limit": {"secondary_window": {"used_percent": 100}}}]}`:                      true,
		`{` + main + `, "additional_rate_limits": [{"limit_name": "Spark", "primary_window": {"used_percent": 100}}]}`:                                        true,
	} {
		report, errParse := parseCodexUsage([]byte(body), at)
		if errParse != nil || report.additionalUsedUp != want || report.hasRoom() == want {
			t.Errorf("%s: used up %t, room %t, %v; want used up %t", body, report.additionalUsedUp, report.hasRoom(), errParse, want)
		}
	}

	for name, body := range map[string]string{
		"additional not an array":           `{` + main + `, "additional_rate_limits": {"Spark": {}}}`,
		"additional entry not an object":    `{` + main + `, "additional_rate_limits": [4]}`,
		"additional rate_limit not object":  `{` + main + `, "additional_rate_limits": [{"rate_limit": 4}]}`,
		"additional limit_reached a string": `{` + main + `, "additional_rate_limits": [{"rate_limit": {"limit_reached": "yes"}}]}`,
		"additional used_percent a string":  `{` + main + `, "additional_rate_limits": [{"rate_limit": {"primary_window": {"used_percent": "100"}}}]}`,
		"not JSON":                          `<html>busy</html>`,
		"array":                             `[]`,
		"no rate_limit":                     `{"plan_type": "plus"}`,
		"rate_limit null":                   `{"rate_limit": null}`,
		"no window":                         `{"rate_limit": {"primary_window": null, "secondary_window": null}}`,
		"no used_percent":                   `{"rate_limit": {"primary_window": {"reset_at": 1797000000}}}`,
		"used_percent a string":             `{"rate_limit": {"primary_window": {"used_percent": "37"}}}`,
		"negative used_percent":             `{"rate_limit": {"primary_window": {"used_percent": -1}}}`,
		"window not an object":              `{"rate_limit": {"primary_window": 37}}`,
		"reset_at a string":                 `{"rate_limit": {"primary_window": {"used_percent": 3, "reset_at": "soon"}}}`,
		"negative reset_after":              `{"rate_limit": {"primary_window": {"used_percent": 3, "reset_after_seconds": -5}}}`,
		"window seconds a string":           `{"rate_limit": {"primary_window": {"used_percent": 3, "limit_window_seconds": "5h"}}}`,
		"malformed unused window":           `{"rate_limit": {"primary_window": {"used_percent": 3}, "secondary_window": {"used_percent": "x"}}}`,
		"limit_reached not a bool":          `{"rate_limit": {"limit_reached": "no", "primary_window": {"used_percent": 3}}}`,
		"plan_type not a string":            `{"plan_type": 4, "rate_limit": {"primary_window": {"used_percent": 3}}}`,
		"error answer from the edge":        `{"detail": "Unauthorized"}`,
	} {
		if _, errParse := parseCodexUsage([]byte(body), at); errParse == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
}

func TestCodexUsageReportRoom(t *testing.T) {
	room := codexUsageWindow{known: true, used: 0.5}
	full := codexUsageWindow{known: true, used: 1}
	for name, tc := range map[string]struct {
		report codexUsageReport
		want   bool
	}{
		"both with room":          {codexUsageReport{primary: room, secondary: room}, true},
		"primary full":            {codexUsageReport{primary: full, secondary: room}, false},
		"secondary full":          {codexUsageReport{primary: room, secondary: full}, false},
		"limit reached":           {codexUsageReport{primary: room, secondary: room, limitReached: true}, false},
		"secondary unknown":       {codexUsageReport{primary: room}, false},
		"primary unknown":         {codexUsageReport{secondary: room}, false},
		"just under the limit":    {codexUsageReport{primary: codexUsageWindow{known: true, used: 0.999}, secondary: room}, true},
		"over the limit (101 %)":  {codexUsageReport{primary: codexUsageWindow{known: true, used: 1.01}, secondary: room}, false},
		"per-model limit used up": {codexUsageReport{primary: room, secondary: room, additionalUsedUp: true}, false},
	} {
		if got := tc.report.hasRoom(); got != tc.want {
			t.Errorf("%s: room = %t, want %t", name, got, tc.want)
		}
	}
	at := time.Now()
	if err := (codexUsageReport{primary: codexUsageWindow{known: true, resetAt: at}}).checkAt(at); err == nil {
		t.Error("a reset that is not after the read passed the check")
	}
}

// A ChatGPT 429 left the Codex login cooled until the old reset; the upstream reset the
// quota early. The next request reads the usage once, lifts the cooldown and is served
// by the Codex login, with no manual step.
func TestCodexUsageLiftsStaleCooldown(t *testing.T) {
	for name, credential := range map[string]bool{"credential-wide": true, "model-level cooling": false} {
		t.Run(name, func(t *testing.T) {
			for selectorName, selector := range reserveSelectors() {
				t.Run(selectorName, func(t *testing.T) {
					rig := newReserveRig(t, selector(), true, reserveGateOn(nil))
					usage := installCodexUsageFake(rig)
					rig.limitCodex(t, 100*time.Hour, credential)
					usage.answer(0, 3)
					requireCodexServed(t, rig, "stale cooldown, room upstream")
					if n := usage.count(); n != 1 {
						t.Fatalf("usage reads = %d, want 1", n)
					}
					requireCodexServed(t, rig, "normal path")
					if n := usage.count(); n != 1 {
						t.Fatalf("usage reads = %d, want none on the normal path", n)
					}
				})
			}
		})
	}
}

// A failed or malformed read, or a report without room, changes nothing, and the login is
// read at most once in 60 seconds, whatever the outcome.
func TestCodexUsageFailedReadChangesNothing(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, 100*time.Hour, true)

	usage.fail(errors.New("usage endpoint answered HTTP 500"))
	requireCodexRefusal(t, rig, "failed read")
	if n := usage.count(); n != 1 {
		t.Fatalf("usage reads = %d, want 1", n)
	}
	usage.answer(0, 3)
	requireCodexRefusal(t, rig, "room upstream, under 60 s after the failed read")
	if n := usage.count(); n != 1 {
		t.Fatalf("usage reads = %d, want no second read within 60 s", n)
	}

	for _, tc := range []struct {
		what   string
		report func()
	}{
		{"secondary window full", func() { usage.answer(10, 100) }},
		{"primary window full", func() { usage.answer(100, 10) }},
		{"limit reached", func() {
			usage.answer(10, 10)
			usage.mu.Lock()
			usage.report.limitReached = true
			usage.mu.Unlock()
		}},
		{"an additional (per-model) limit used up", func() {
			usage.answer(10, 10)
			usage.mu.Lock()
			usage.report.additionalUsedUp = true
			usage.mu.Unlock()
		}},
		{"secondary window unknown", func() {
			usage.answer(10, 10)
			usage.mu.Lock()
			usage.report.secondary = codexUsageWindow{}
			usage.mu.Unlock()
		}},
		{"reset in the past", func() {
			usage.answer(10, 10)
			usage.mu.Lock()
			usage.report.secondary.resetAt = usage.now.Add(-time.Minute)
			usage.mu.Unlock()
		}},
	} {
		tc.report()
		usage.advance(quotaUsageMinInterval)
		before := usage.count()
		requireCodexRefusal(t, rig, tc.what)
		if n := usage.count(); n != before+1 {
			t.Fatalf("%s: usage reads = %d, want %d", tc.what, n, before+1)
		}
	}

	usage.answer(10, 10)
	usage.advance(quotaUsageMinInterval)
	requireCodexServed(t, rig, "room after 60 s")
}

// A cooldown that began or changed while the read was in flight is newer than the report
// and stays.
func TestCodexUsageKeepsCooldownNewerThanRead(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, 100*time.Hour, true)
	usage.answer(0, 3)
	usage.during = func() { rig.limitCodex(t, 120*time.Hour, true) }
	requireCodexRefusal(t, rig, "429 during the read")
	if n := usage.count(); n != 1 {
		t.Fatalf("usage reads = %d, want 1", n)
	}
}

// A 429 recorded during the read whose cooldown ends at the same time as the one the read
// started with (the same upstream resets_at) is still newer than the report: it stays.
func TestCodexUsageKeepsCooldownOfEqualDeadlineRecordedDuringRead(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, 100*time.Hour, true)
	rig.manager.mu.RLock()
	auth := rig.manager.auths[rig.codex]
	deadline := auth.Quota.NextRecoverAt
	modelDeadlines := map[string]time.Time{}
	for key, state := range auth.ModelStates {
		if state != nil {
			modelDeadlines[key] = state.Quota.NextRecoverAt
		}
	}
	rig.manager.mu.RUnlock()
	usage.answer(0, 3)
	usage.during = func() {
		rig.limitCodex(t, 100*time.Hour, true)
		// The new 429 named the same reset: its cooldown ends when the old one did.
		rig.manager.mu.Lock()
		auth := rig.manager.auths[rig.codex]
		auth.Quota.NextRecoverAt = deadline
		for key, state := range auth.ModelStates {
			if at, ok := modelDeadlines[key]; ok && state != nil {
				state.Quota.NextRecoverAt = at
			}
		}
		rig.manager.mu.Unlock()
	}
	requireCodexRefusal(t, rig, "429 with the same deadline during the read")
	if n := usage.count(); n != 1 {
		t.Fatalf("usage reads = %d, want 1", n)
	}
	// The next read, after the 60 seconds, starts after that 429 and lifts it.
	usage.mu.Lock()
	usage.during = nil
	usage.mu.Unlock()
	usage.advance(quotaUsageMinInterval)
	requireCodexServed(t, rig, "next read after 60 s")
}

// Requests that arrive while a read is in flight wait for it and share its outcome.
func TestCodexUsageSharesInFlightRead(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	rig.limitCodex(t, 100*time.Hour, true)
	rig.manager.mu.RLock()
	login := rig.manager.auths[rig.codex].Clone()
	rig.manager.mu.RUnlock()

	synctest.Test(t, func(t *testing.T) {
		const requests = 4
		reads := 0
		release := make(chan struct{})
		rig.manager.quotaUsage.now = time.Now
		rig.manager.quotaUsage.readCodex = func(context.Context, *Auth) (codexUsageReport, error) {
			reads++
			<-release
			room := codexUsageWindow{known: true, used: 0.02}
			return codexUsageReport{primary: room, secondary: room}, nil
		}
		results := make(chan bool, requests)
		for i := 0; i < requests; i++ {
			go func() { results <- rig.manager.refreshCodexUsageOf(context.Background(), login) }()
		}
		synctest.Wait()
		if reads != 1 || len(results) != 0 {
			t.Fatalf("with the read in flight: reads = %d, returned = %d; want 1 read and every request waiting", reads, len(results))
		}
		close(release)
		for i := 0; i < requests; i++ {
			if !<-results {
				t.Fatalf("request %d did not share the lift", i)
			}
		}
		if reads != 1 {
			t.Fatalf("reads = %d, want one shared read", reads)
		}
	})
	if rig.codexCooled() {
		t.Fatal("the shared read did not lift the cooldown")
	}
}

// A Claude dead end does not read Codex usage, and a Codex dead end does not read Claude
// usage; a Codex API key is never read.
func TestCodexUsageOnlyAtCodexDeadEnd(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	claude := installQuotaUsageFake(rig)
	codex := &codexUsageFake{now: claude.now, err: errors.New("no report")}
	rig.manager.quotaUsage.readCodex = codex.read
	rig.disable(t, rig.credit)
	rig.limitAt(t, rig.a, time.Now().Add(48*time.Hour))
	rig.limitAt(t, rig.b, time.Now().Add(48*time.Hour))
	rig.limitCodex(t, 100*time.Hour, true)

	if _, err := rig.pick(reserveTestUserKey, "", reserveTestClaudeModel); err == nil {
		t.Fatal("Claude pick with both logins limited was served")
	}
	if codex.count() != 0 || claude.count(rig.a) != 1 {
		t.Fatalf("reads at the Claude dead end: codex %d, claude %d; want 0, 1", codex.count(), claude.count(rig.a))
	}
	requireCodexRefusal(t, rig, "Codex dead end")
	if codex.count() != 1 || claude.count(rig.a) != 1 {
		t.Fatalf("reads at the Codex dead end: codex %d, claude %d; want 1, 1", codex.count(), claude.count(rig.a))
	}

	rig.manager.mu.Lock()
	rig.manager.auths[rig.codex].Attributes["auth_kind"] = AuthKindAPIKey
	rig.manager.mu.Unlock()
	codex.advance(quotaUsageMinInterval)
	rig.manager.quotaUsage.now = codex.clock
	requireCodexRefusal(t, rig, "Codex API key")
	if codex.count() != 1 {
		t.Fatalf("a Codex API key was read: %d reads", codex.count())
	}
}

// The real read: the login's own token and account ID, the documented URL, the body applied.
func TestCodexUsageReadSendsLoginToken(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Chatgpt-Account-Id")+
			" "+r.Header.Get("User-Agent")+" "+r.Header.Get("Originator"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"plan_type": "plus", "rate_limit": {"limit_reached": false,
			"primary_window": {"used_percent": 0, "limit_window_seconds": 18000, "reset_at": ` + strconv.FormatInt(time.Now().Add(5*time.Hour).Unix(), 10) + `},
			"secondary_window": {"used_percent": 1, "limit_window_seconds": 604800, "reset_after_seconds": 600000}}}`))
	}))
	t.Cleanup(server.Close)
	rig.manager.quotaUsage.codexURL = server.URL + "/backend-api/wham/usage"
	setCodexUsageIdentityForTest(t, "codex-test-agent/1.0", "codex-test-originator")
	rig.manager.mu.Lock()
	rig.manager.auths[rig.codex].Metadata = map[string]any{"access_token": "token-of-codex", "account_id": "acct-codex", "email": "owner@example.com"}
	rig.manager.mu.Unlock()
	rig.limitCodex(t, 100*time.Hour, true)

	requireCodexServed(t, rig, "real read with room")
	want := "GET /backend-api/wham/usage Bearer token-of-codex acct-codex codex-test-agent/1.0 codex-test-originator"
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("usage requests = %q, want one %q", seen, want)
	}
}

// setCodexUsageIdentityForTest sets the identity the Codex executor registers in the
// binary, and restores the previous one after the test.
func setCodexUsageIdentityForTest(t *testing.T, userAgent, originator string) {
	t.Helper()
	previous := codexUsageIdentity.Load()
	SetCodexUsageIdentity(userAgent, originator)
	t.Cleanup(func() { codexUsageIdentity.Store(previous) })
}

// A test binary never reaches the real endpoint; a login without a token, or a binary
// without the executor's identity, is not read.
func TestCodexUsageReadRefusedWithoutOverride(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	previous := codexUsageIdentity.Load()
	codexUsageIdentity.Store(nil)
	_, errIdentity := rig.manager.readCodexUsage(context.Background(), &Auth{ID: rig.codex, Metadata: map[string]any{"access_token": "t"}}, time.Now())
	codexUsageIdentity.Store(previous)
	if errIdentity == nil || !strings.Contains(errIdentity.Error(), "identity not registered") {
		t.Fatalf("read without the executor identity = %v", errIdentity)
	}
	setCodexUsageIdentityForTest(t, "codex-test-agent/1.0", "codex-test-originator")
	if _, err := rig.manager.readCodexUsage(context.Background(), &Auth{ID: rig.codex}, time.Now()); err == nil {
		t.Fatal("read without a token succeeded")
	}
	if _, err := rig.manager.readCodexUsage(context.Background(), &Auth{ID: rig.codex, Metadata: map[string]any{"access_token": "t"}}, time.Now()); err == nil {
		t.Fatal("read of the real endpoint from a test succeeded")
	}
}

// The quota state file lists the Codex login with its provider, from response headers
// first and from the usage read once that is newer.
func TestQuotaStateListsCodexLogin(t *testing.T) {
	path := quotaStateTestFile(t)
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	markClaudeResult(rig.manager, rig.a, unifiedHeaders(map[string]float64{"7d": 0.01}, time.Now().Add(100*time.Hour)))

	weeklyReset := time.Now().Add(120 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("X-Codex-Plan-Type", "plus")
	headers.Set("X-Codex-Primary-Used-Percent", "37")
	headers.Set("X-Codex-Primary-Window-Minutes", "300")
	headers.Set("X-Codex-Primary-Reset-After-Seconds", "3600")
	headers.Set("X-Codex-Secondary-Used-Percent", "64.5")
	headers.Set("X-Codex-Secondary-Window-Minutes", "10080")
	headers.Set("X-Codex-Secondary-Reset-At", strconv.FormatInt(weeklyReset.Unix(), 10))
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	rig.manager.MarkResult(ctx, Result{AuthID: rig.codex, Provider: "codex", Model: reserveTestGPTModel, Success: true})

	doc, raw := readQuotaStateFile(t, path)
	login := loginOf(t, doc, rig.index(rig.codex))
	if login.Provider != "codex" || login.State != "ok" || login.ReadFrom != "headers" || login.Plan != "plus" ||
		login.Utilization == nil || *login.Utilization != 0.645 || login.ResetsAt == nil || !login.ResetsAt.Equal(weeklyReset) || len(login.Windows) != 2 {
		t.Fatalf("Codex login from headers = %+v", login)
	}
	if w := login.Windows[0]; w.Name != "primary" || w.UsedPercent != 37 || w.WindowSeconds != 18000 || w.ResetsAt == nil {
		t.Fatalf("primary window = %+v", w)
	}
	if w := login.Windows[1]; w.Name != "secondary" || w.UsedPercent != 64.5 || w.WindowSeconds != 604800 || !w.ResetsAt.Equal(weeklyReset) {
		t.Fatalf("secondary window = %+v", w)
	}
	for _, secret := range []string{rig.codex, "token-of-", "acct-"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("state file contains %q", secret)
		}
	}

	// A 429 cools it; a usage read that finds room lifts it and is the newer reading.
	usage := installCodexUsageFake(rig)
	usage.advance(time.Second)
	rig.limitCodex(t, 100*time.Hour, true)
	rig.manager.syncQuotaState(time.Now())
	doc, _ = readQuotaStateFile(t, path)
	if login = loginOf(t, doc, rig.index(rig.codex)); login.State != "cooled" {
		t.Fatalf("Codex login after the 429 = %+v, want cooled", login)
	}
	usage.answer(2, 4)
	requireCodexServed(t, rig, "room upstream")
	doc, _ = readQuotaStateFile(t, path)
	login = loginOf(t, doc, rig.index(rig.codex))
	if login.State != "ok" || login.ReadFrom != "usage" || login.Utilization == nil || *login.Utilization != 0.04 || len(login.Windows) != 2 || login.Windows[0].UsedPercent != 2 {
		t.Fatalf("Codex login after the usage read = %+v", login)
	}
	if len(maxLogins(doc)) != 2 {
		t.Fatalf("Max logins = %+v", maxLogins(doc))
	}
}
