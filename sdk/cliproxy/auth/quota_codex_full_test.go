package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
)

// codexWindowHeaders are the quota headers of a Codex response: the primary (5 h) and
// secondary (7 d) window in percent, each resetting after the given time.
func codexWindowHeaders(primary float64, primaryReset time.Duration, secondary float64, secondaryReset time.Duration) http.Header {
	headers := http.Header{}
	headers.Set("X-Codex-Primary-Used-Percent", strconv.FormatFloat(primary, 'f', -1, 64))
	headers.Set("X-Codex-Primary-Window-Minutes", "300")
	headers.Set("X-Codex-Primary-Reset-After-Seconds", strconv.Itoa(int(primaryReset.Seconds())))
	headers.Set("X-Codex-Secondary-Used-Percent", strconv.FormatFloat(secondary, 'f', -1, 64))
	headers.Set("X-Codex-Secondary-Window-Minutes", "10080")
	headers.Set("X-Codex-Secondary-Reset-After-Seconds", strconv.Itoa(int(secondaryReset.Seconds())))
	return headers
}

// serveCodex records a served Codex response that carried headers, as the executor result
// path does.
func (r *reserveRig) serveCodex(headers http.Header) {
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	r.manager.MarkResult(ctx, Result{AuthID: r.codex, Provider: "codex", Model: reserveTestGPTModel, Success: true})
}

// codexCooldownEnd is when the credential-wide quota cooldown of the Codex login ends, or
// zero without one.
func (r *reserveRig) codexCooldownEnd() time.Time {
	r.manager.mu.RLock()
	defer r.manager.mu.RUnlock()
	quota := r.manager.auths[r.codex].Quota
	if !quota.Exceeded || quota.Reason != "credential_quota" || !quota.NextRecoverAt.After(time.Now()) {
		return time.Time{}
	}
	return quota.NextRecoverAt
}

func requireNear(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if got.IsZero() || got.Sub(want) > 5*time.Second || want.Sub(got) > 5*time.Second {
		t.Fatalf("%s = %s, want about %s", what, got, want)
	}
}

func TestCodexFullUntil(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	window := func(used float64, reset time.Time, seconds int64) codexUsageWindow {
		return codexUsageWindow{known: true, used: used, resetAt: reset, seconds: seconds}
	}
	soon, later := now.Add(2*time.Hour), now.Add(100*time.Hour)
	for name, tc := range map[string]struct {
		report codexUsageReport
		want   time.Time
	}{
		"both with room":                {codexUsageReport{primary: window(0.99, soon, 18000), secondary: window(0.5, later, 604800)}, time.Time{}},
		"primary full":                  {codexUsageReport{primary: window(1, soon, 18000), secondary: window(0.5, later, 604800)}, soon},
		"secondary full":                {codexUsageReport{primary: window(0.2, soon, 18000), secondary: window(1, later, 604800)}, later},
		"both full: the later reset":    {codexUsageReport{primary: window(1, soon, 18000), secondary: window(1, later, 604800)}, later},
		"over 100%":                     {codexUsageReport{primary: window(1.05, soon, 18000)}, soon},
		"no reset: the window length":   {codexUsageReport{primary: window(1, time.Time{}, 18000)}, now.Add(5 * time.Hour)},
		"no reset, weekly window":       {codexUsageReport{secondary: window(1, time.Time{}, 604800)}, now.Add(7 * 24 * time.Hour)},
		"no reset, no length: 5 h":      {codexUsageReport{secondary: window(1, time.Time{}, 0)}, now.Add(5 * time.Hour)},
		"past reset: the window length": {codexUsageReport{primary: window(1, now.Add(-time.Minute), 18000)}, now.Add(5 * time.Hour)},
		// Each full window decides alone: a reset of one does not shorten the other.
		"primary reset, secondary none": {codexUsageReport{primary: window(1, soon, 18000), secondary: window(1, time.Time{}, 604800)}, now.Add(7 * 24 * time.Hour)},
	} {
		got, ok := codexFullUntil(tc.report, now)
		if ok != !tc.want.IsZero() || !got.Equal(tc.want) {
			t.Errorf("%s: until = %s, %t; want %s", name, got, ok, tc.want)
		}
	}
}

// A served response whose headers show a main window at 100% cools the login until that
// window resets. The next request is refused at the dead end; the usage read there lifts
// the cooldown once ChatGPT reports room.
func TestCodexHeadersAtFullCoolLogin(t *testing.T) {
	for selectorName, selector := range reserveSelectors() {
		t.Run(selectorName, func(t *testing.T) {
			rig := newReserveRig(t, selector(), true, reserveGateOn(nil))
			usage := installCodexUsageFake(rig)
			rig.serveCodex(codexWindowHeaders(40, 2*time.Hour, 10, 100*time.Hour))
			if rig.codexCooled() {
				t.Fatal("a response with room cooled the login")
			}
			rig.serveCodex(codexWindowHeaders(100, 2*time.Hour, 10, 100*time.Hour))
			requireNear(t, "cooldown end", rig.codexCooldownEnd(), time.Now().Add(2*time.Hour))

			usage.answer(100, 10)
			requireCodexRefusal(t, rig, "primary window at 100%")
			if n := usage.count(); n != 1 {
				t.Fatalf("usage reads = %d, want 1", n)
			}
			usage.answer(0, 10)
			usage.advance(quotaUsageMinInterval)
			requireCodexServed(t, rig, "ChatGPT reset the window early")
		})
	}
}

// Without a reset the cooldown runs for the window's length, else 5 hours.
func TestCodexHeadersAtFullWithoutReset(t *testing.T) {
	for name, tc := range map[string]struct {
		headers func() http.Header
		want    time.Duration
	}{
		"secondary full, no reset": {func() http.Header {
			headers := codexWindowHeaders(20, 2*time.Hour, 100, 90*time.Hour)
			headers.Del("X-Codex-Secondary-Reset-After-Seconds")
			return headers
		}, 7 * 24 * time.Hour},
		"full, no reset, no length": {func() http.Header {
			headers := http.Header{}
			headers.Set("X-Codex-Primary-Used-Percent", "100")
			return headers
		}, 5 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
			rig.serveCodex(tc.headers())
			requireNear(t, "cooldown end", rig.codexCooldownEnd(), time.Now().Add(tc.want))
		})
	}
}

// A longer cooldown is kept, but the observation still counts as a failed result; a
// shorter one is extended to the reset.
func TestCodexHeadersAtFullKeepsLongerCooldown(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	rig.limitCodex(t, 100*time.Hour, true)
	end := rig.codexCooldownEnd()
	rig.manager.mu.RLock()
	failed := rig.manager.failedResults[rig.codex]
	rig.manager.mu.RUnlock()
	rig.serveCodex(codexWindowHeaders(100, 2*time.Hour, 10, 100*time.Hour))
	if got := rig.codexCooldownEnd(); !got.Equal(end) {
		t.Fatalf("cooldown end %s, was %s: a longer cooldown was shortened", got, end)
	}
	rig.manager.mu.RLock()
	defer rig.manager.mu.RUnlock()
	if rig.manager.failedResults[rig.codex] != failed+1 {
		t.Fatalf("failed results %d, want %d", rig.manager.failedResults[rig.codex], failed+1)
	}

	rig = newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	rig.limitCodex(t, time.Hour, true)
	rig.serveCodex(codexWindowHeaders(10, 2*time.Hour, 100, 90*time.Hour))
	requireNear(t, "extended cooldown end", rig.codexCooldownEnd(), time.Now().Add(90*time.Hour))
}

// A full response that lands while a usage read is in flight keeps the cooldown, also when
// the cooldown in place outlasts the window: the read is older than the response.
func TestCodexUsageKeepsCooldownWhenFullResponseLandsDuringRead(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, 100*time.Hour, true)
	usage.answer(0, 3)
	usage.during = func() { rig.serveCodex(codexWindowHeaders(100, 2*time.Hour, 10, 100*time.Hour)) }
	requireCodexRefusal(t, rig, "full response during the read")
}

// The served response keeps its statistics: the cooldown adds no request and no failure.
func TestCodexHeadersAtFullIsStateOnly(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	rig.serveCodex(codexWindowHeaders(100, 2*time.Hour, 10, 100*time.Hour))
	rig.manager.mu.RLock()
	auth := rig.manager.auths[rig.codex]
	success, failed := auth.Success, auth.Failed
	rig.manager.mu.RUnlock()
	if success != 1 || failed != 0 || !rig.codexCooled() {
		t.Fatalf("success %d, failed %d, cooled %t; want the served response alone, cooled", success, failed, rig.codexCooled())
	}
}

// A dead-end usage read that shows a main window at 100% with a later reset extends the
// cooldown to it; a failed read changes nothing.
func TestCodexUsageReadAtFullExtendsCooldown(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, time.Hour, true)
	usage.answer(10, 100)
	requireCodexRefusal(t, rig, "secondary window at 100%")
	usage.mu.Lock()
	want := usage.report.secondary.resetAt
	usage.mu.Unlock()
	requireNear(t, "cooldown end", rig.codexCooldownEnd(), want)
}

// A usage report of a login that was replaced during the read does not cool the new one.
func TestCodexUsageReadAtFullIgnoresReplacedLogin(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	usage := installCodexUsageFake(rig)
	rig.limitCodex(t, time.Hour, true)
	rig.manager.mu.Lock()
	rig.manager.auths[rig.codex].CredentialVersion = 2
	rig.manager.mu.Unlock()
	end := rig.codexCooldownEnd()
	usage.answer(10, 100)
	usage.during = func() {
		rig.manager.mu.Lock()
		rig.manager.auths[rig.codex].CredentialVersion = 3
		rig.manager.mu.Unlock()
	}
	requireCodexRefusal(t, rig, "full report of the replaced login")
	if got := rig.codexCooldownEnd(); !got.Equal(end) {
		t.Fatalf("cooldown end %s, was %s: the old login's report cooled the new one", got, end)
	}
}
