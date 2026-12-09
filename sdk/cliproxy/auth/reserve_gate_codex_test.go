package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	reserveTestResponsesPrompt      = `{"model":"m","input":[{"type":"message","role":"user","content":"start a task"}]}`
	reserveTestResponsesRunningTask = `{"model":"m","input":[{"type":"message","role":"user","content":"start a task"},{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"}]}`
)

// codexQuotaHeaders are the quota headers of a ChatGPT Plus response: a five-hour primary
// window and a weekly secondary window, used percents 0-100.
func codexQuotaHeaders(fiveHourPercent, weeklyPercent float64, fiveHourReset, weeklyReset time.Time) http.Header {
	headers := http.Header{}
	headers.Set("X-Codex-Plan-Type", "plus")
	headers.Set("X-Codex-Active-Limit", "premium")
	headers.Set("X-Codex-Primary-Used-Percent", strconv.FormatFloat(fiveHourPercent, 'f', -1, 64))
	headers.Set("X-Codex-Primary-Window-Minutes", "300")
	headers.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(fiveHourReset.Unix(), 10))
	headers.Set("X-Codex-Primary-Reset-After-Seconds", strconv.FormatInt(int64(time.Until(fiveHourReset).Seconds()), 10))
	headers.Set("X-Codex-Secondary-Used-Percent", strconv.FormatFloat(weeklyPercent, 'f', -1, 64))
	headers.Set("X-Codex-Secondary-Window-Minutes", "10080")
	headers.Set("X-Codex-Secondary-Reset-At", strconv.FormatInt(weeklyReset.Unix(), 10))
	headers.Set("X-Codex-Secondary-Reset-After-Seconds", strconv.FormatInt(int64(time.Until(weeklyReset).Seconds()), 10))
	return headers
}

// observeCodex records a Codex response's quota snapshot on the credential, as the
// result path does: five-hour window at 10%, weekly window at weeklyPercent.
func (r *reserveRig) observeCodex(t *testing.T, authID string, weeklyPercent float64, reset time.Time) {
	t.Helper()
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	auth := r.manager.auths[authID]
	if auth == nil {
		t.Fatalf("unknown auth %s", authID)
	}
	auth.Quota.ObserveResponseHeadersForProvider("codex", codexQuotaHeaders(10, weeklyPercent, time.Now().Add(3*time.Hour), reset), time.Now())
}

// markCodexResult records one upstream Codex response carrying headers, the way the
// executor result path does.
func markCodexResult(manager *Manager, authID string, headers http.Header) {
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: reserveTestGPTModel, Success: true})
}

// pickCodexWith picks a Codex credential on the rig's pick path with the given options and
// returns the options' metadata as the executor would see it.
func (r *reserveRig) pickCodexWith(opts cliproxyexecutor.Options) (*Auth, map[string]any, error) {
	ctx := context.Background()
	if r.mixed {
		auth, _, _, err := r.manager.pickNextMixed(ctx, []string{"codex"}, reserveTestGPTModel, opts, nil)
		return auth, opts.Metadata, err
	}
	auth, _, err := r.manager.pickNext(ctx, "codex", reserveTestGPTModel, opts, nil)
	return auth, opts.Metadata, err
}

// reserveResponsesOpts is reserveOpts for a request with an OpenAI Responses body.
func reserveResponsesOpts(clientKey, body string) cliproxyexecutor.Options {
	opts := reserveOpts(clientKey, "")
	opts.SourceFormat = sdktranslator.FormatOpenAIResponse
	opts.OriginalRequest = []byte(body)
	return opts
}

// requireCodexReserveHold checks the Codex refusal: a 429 that stops the request, with an
// OpenAI error body that names the reserve and the real reset, and no Anthropic headers.
func requireCodexReserveHold(t *testing.T, err error) *reserveHoldError {
	t.Helper()
	var hold *reserveHoldError
	if !errors.As(err, &hold) || hold == nil {
		t.Fatalf("error = %v (%T), want reserve hold error", err, err)
	}
	if hold.family != reserveCodex || hold.manual {
		t.Fatalf("hold = %+v, want a Codex reserve hold", hold)
	}
	if got := statusCodeFromError(err); got != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", got)
	}
	if !isRequestStopError(err) {
		t.Fatal("Codex reserve hold must stop the request, not retry it")
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type         string `json:"type"`
			Code         string `json:"code"`
			Message      string `json:"message"`
			ResetSeconds *int64 `json:"reset_seconds"`
			ResetTime    string `json:"reset_time"`
		} `json:"error"`
	}
	if errJSON := json.Unmarshal([]byte(err.Error()), &body); errJSON != nil {
		t.Fatalf("error body %q is not JSON: %v", err.Error(), errJSON)
	}
	if body.Type != "" || body.Error.Type != "rate_limit_error" || body.Error.Code != "quota_reserve_hold" ||
		!strings.HasPrefix(body.Error.Message, "Quota reserve hold: the last share of the weekly ChatGPT quota is kept for automations.") {
		t.Fatalf("error body = %s, want an OpenAI rate_limit_error with the Codex reserve message", err.Error())
	}
	if !hold.resetAt.IsZero() && (body.Error.ResetSeconds == nil || *body.Error.ResetSeconds < 1 || body.Error.ResetTime == "") {
		t.Fatalf("error body = %s, want the real reset_seconds and reset_time", err.Error())
	}
	for name := range hold.Headers() {
		if strings.HasPrefix(strings.ToLower(name), "anthropic-") {
			t.Fatalf("Codex hold sends %s", name)
		}
	}
	return hold
}

func TestCodexReserveReading(t *testing.T) {
	observed := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	weeklyReset := observed.Add(80 * time.Hour)
	cases := []struct {
		name    string
		signals map[string]string
		window  string
		want    reserveReading
		ok      bool
	}{
		{
			name: "plus: weekly secondary, five-hour primary ignored",
			signals: map[string]string{
				"X-Codex-Primary-Used-Percent": "100", "X-Codex-Primary-Window-Minutes": "300", "X-Codex-Primary-Reset-At": "1796811516",
				"X-Codex-Secondary-Used-Percent": "38", "X-Codex-Secondary-Window-Minutes": "10080", "X-Codex-Secondary-Reset-At": strconv.FormatInt(weeklyReset.Unix(), 10),
			},
			window: "7d", want: reserveReading{utilization: 0.38, resetAt: weeklyReset, observedAt: observed}, ok: true,
		},
		{
			name: "weekly window reported as primary",
			signals: map[string]string{
				"X-Codex-Primary-Used-Percent": "50.5", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": strconv.FormatInt(weeklyReset.Unix(), 10),
			},
			window: "7d", want: reserveReading{utilization: 0.505, resetAt: weeklyReset, observedAt: observed}, ok: true,
		},
		{
			name: "reset after seconds when no reset-at",
			signals: map[string]string{
				"x-codex-secondary-used-percent": "20", "x-codex-secondary-window-minutes": "10080", "x-codex-secondary-reset-after-seconds": "3600",
			},
			window: "7d", want: reserveReading{utilization: 0.20, resetAt: observed.Add(time.Hour), observedAt: observed}, ok: true,
		},
		{
			name:    "no reset known",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "96", "X-Codex-Secondary-Window-Minutes": "10080"},
			window:  "7d", want: reserveReading{utilization: 0.96, observedAt: observed}, ok: true,
		},
		{
			name:    "over 100 percent is no headroom",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "104", "X-Codex-Secondary-Window-Minutes": "10080"},
			window:  "7d", want: reserveReading{utilization: 1.04, observedAt: observed}, ok: true,
		},
		{
			name:    "five-hour window only",
			signals: map[string]string{"X-Codex-Primary-Used-Percent": "99", "X-Codex-Primary-Window-Minutes": "300", "X-Codex-Primary-Reset-At": "1796811516"},
			window:  "7d",
		},
		{
			name:    "weekly window without window minutes",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "99", "X-Codex-Secondary-Reset-At": "1796811516"},
			window:  "7d",
		},
		{
			name: "additional model limit is not the account window",
			signals: map[string]string{
				"X-Codex-Bengalfox-Secondary-Used-Percent": "99", "X-Codex-Bengalfox-Secondary-Window-Minutes": "10080",
				"X-Codex-Additional-Gpt-Spark-Secondary-Used-Percent": "99", "X-Codex-Additional-Gpt-Spark-Secondary-Window-Minutes": "10080",
				"X-Codex-Code-Review-Secondary-Used-Percent": "99", "X-Codex-Code-Review-Secondary-Window-Minutes": "10080",
			},
			window: "7d",
		},
		{
			name:    "malformed used percent",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "abc", "X-Codex-Secondary-Window-Minutes": "10080"},
			window:  "7d",
		},
		{
			name:    "negative used percent",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "-1", "X-Codex-Secondary-Window-Minutes": "10080"},
			window:  "7d",
		},
		{
			name:    "window the gate does not read",
			signals: map[string]string{"X-Codex-Secondary-Used-Percent": "99", "X-Codex-Secondary-Window-Minutes": "10080"},
			window:  "5h",
		},
		{
			name:    "Claude headers are not a Codex reading",
			signals: map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0.99"},
			window:  "7d",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := codexReserveReading(QuotaState{ObservedAt: observed, Signals: tc.signals}, tc.window)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (reading %+v)", ok, tc.ok, got)
			}
			if !ok {
				return
			}
			if got.utilization != tc.want.utilization || !got.resetAt.Equal(tc.want.resetAt) || !got.observedAt.Equal(tc.want.observedAt) || got.source != "" {
				t.Fatalf("reading = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestReserveFamilyOfAuth(t *testing.T) {
	cases := []struct {
		name   string
		auth   *Auth
		family reserveFamily
		ok     bool
		login  bool
	}{
		{"claude max login", &Auth{ID: "c", Provider: "claude", Attributes: map[string]string{"auth_kind": "oauth"}}, reserveClaude, true, true},
		{"claude credit key", &Auth{ID: "k", Provider: "claude", Attributes: map[string]string{"api_key": "k", AttributeFallbackWhen: FallbackWhenLimit}}, reserveClaude, true, false},
		{"codex login", &Auth{ID: "g", Provider: "codex", Attributes: map[string]string{"auth_kind": "oauth"}}, reserveCodex, true, true},
		{"codex api key", &Auth{ID: "a", Provider: "codex", Attributes: map[string]string{"api_key": "k"}}, reserveCodex, true, false},
		{"disabled codex login", &Auth{ID: "d", Provider: "codex", Disabled: true, Attributes: map[string]string{"auth_kind": "oauth"}}, reserveCodex, true, false},
		{"gemini", &Auth{ID: "m", Provider: "gemini", Attributes: map[string]string{"auth_kind": "oauth"}}, 0, false, false},
	}
	for _, tc := range cases {
		family, ok := reserveFamilyOf(tc.auth)
		if ok != tc.ok || (ok && family != tc.family) {
			t.Errorf("%s: family = %v, %v; want %v, %v", tc.name, family, ok, tc.family, tc.ok)
		}
		if ok && family.isLogin(tc.auth) != tc.login {
			t.Errorf("%s: login = %v, want %v", tc.name, !tc.login, tc.login)
		}
	}
}

// The Codex login at 96% of its weekly window, alone in its pool, is held: an ordinary
// caller gets the Codex reserve 429 with Retry-After at the release (6 h before the
// reset, when the reserve drops to 1%); the exempt caller is served.
func TestReserveGateCodexHeldRefusesOrdinaryCaller(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		reset := time.Now().Add(72 * time.Hour).Truncate(time.Second)
		rig.observeCodex(t, rig.codex, 96, reset)
		_, err := rig.pick(reserveTestUserKey, "s1", reserveTestGPTModel)
		hold := requireCodexReserveHold(t, err)
		release := reset.Add(-6 * time.Hour)
		if !hold.resetAt.Equal(release) {
			t.Fatalf("release = %v, want %v", hold.resetAt, release)
		}
		requireRetryAfterNear(t, err, release)
		auth, errExempt := rig.pick(reserveTestExemptKey, "s2", reserveTestGPTModel)
		if errExempt != nil || auth.ID != rig.codex {
			t.Fatalf("exempt pick = %v, %v; want %s", auth, errExempt, rig.codex)
		}
	})
}

// Under the threshold nothing is held.
func TestReserveGateCodexBelowThresholdServes(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		rig.observeCodex(t, rig.codex, 94, time.Now().Add(72*time.Hour))
		auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel)
		if err != nil || auth.ID != rig.codex {
			t.Fatalf("pick = %v, %v; want %s", auth, err, rig.codex)
		}
	})
}

// Claude and Codex keep separate reserves: every Max login held does not refuse Codex,
// and a held Codex login does not refuse Claude.
func TestReserveGateCodexAndClaudeGatedIndependently(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		rig.observe(t, rig.a, "7d", 0.99, time.Now().Add(72*time.Hour))
		rig.observe(t, rig.b, "7d", 0.99, time.Now().Add(48*time.Hour))
		rig.observeCodex(t, rig.codex, 30, time.Now().Add(72*time.Hour))
		if auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel); err != nil || auth.ID != rig.codex {
			t.Fatalf("codex pick with Claude held = %v, %v; want %s", auth, err, rig.codex)
		}
		_, err := rig.pick(reserveTestUserKey, "", reserveTestClaudeModel)
		if hold := requireReserveHold(t, err); hold.family != reserveClaude {
			t.Fatalf("Claude hold family = %v", hold.family)
		}

		rig.observe(t, rig.a, "7d", 0.30, time.Now().Add(72*time.Hour))
		rig.observeCodex(t, rig.codex, 99, time.Now().Add(72*time.Hour))
		if auth, errClaude := rig.pick(reserveTestUserKey, "", reserveTestClaudeModel); errClaude != nil || (auth.ID != rig.a && auth.ID != rig.b) {
			t.Fatalf("Claude pick with Codex held = %v, %v; want a Max login", auth, errClaude)
		}
		_, err = rig.pick(reserveTestUserKey, "", reserveTestGPTModel)
		requireCodexReserveHold(t, err)
	})
}

// The manual hold is a Claude switch: it does not refuse Codex, and it does not turn the
// Codex reserve into a manual refusal either.
func TestReserveGateCodexManualHoldLeavesCodex(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(func(g *internalconfig.ReserveGateConfig) { g.Hold = true }), func(t *testing.T, rig *reserveRig) {
		rig.observeCodex(t, rig.codex, 30, time.Now().Add(72*time.Hour))
		if auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel); err != nil || auth.ID != rig.codex {
			t.Fatalf("codex pick under the Claude hold = %v, %v; want %s", auth, err, rig.codex)
		}
		rig.observeCodex(t, rig.codex, 99, time.Now().Add(72*time.Hour))
		_, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel)
		requireCodexReserveHold(t, err)
	})
}

// The hold lifts by the clock: in the final hour before the reset no reserve is kept, and
// once the reset has passed the reading describes the window before it.
func TestReserveGateCodexLiftsAtReset(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		rig.observeCodex(t, rig.codex, 99, time.Now().Add(30*time.Minute))
		if auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel); err != nil || auth.ID != rig.codex {
			t.Fatalf("pick in the final hour = %v, %v; want %s", auth, err, rig.codex)
		}
		rig.observeCodex(t, rig.codex, 100, time.Now().Add(-time.Second))
		if auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel); err != nil || auth.ID != rig.codex {
			t.Fatalf("pick after the reset = %v, %v; want %s", auth, err, rig.codex)
		}
	})
}

// enabled: false turns the Codex gate off with the Claude one.
func TestReserveGateCodexDisabled(t *testing.T) {
	forEachReserveRig(t, internalconfig.ReserveGateConfig{ExemptAPIKeys: []string{reserveTestExemptKey}}, func(t *testing.T, rig *reserveRig) {
		rig.observeCodex(t, rig.codex, 99, time.Now().Add(72*time.Hour))
		if auth, err := rig.pick(reserveTestUserKey, "", reserveTestGPTModel); err != nil || auth.ID != rig.codex {
			t.Fatalf("pick with the gate off = %v, %v; want %s", auth, err, rig.codex)
		}
	})
}

// The Codex trigger has its own wind-down: a running task is served without the Claude
// note, a new prompt is refused, and after the wind-down the running task is refused
// too. The Claude clock does not start.
func TestReserveGateCodexWindDown(t *testing.T) {
	forEachReserveRig(t, reserveGateOn(nil), func(t *testing.T, rig *reserveRig) {
		rig.observeCodex(t, rig.codex, 99, time.Now().Add(72*time.Hour))
		_, _, err := rig.pickCodexWith(reserveResponsesOpts(reserveTestUserKey, reserveTestResponsesPrompt))
		requireCodexReserveHold(t, err)
		auth, meta, err := rig.pickCodexWith(reserveResponsesOpts(reserveTestUserKey, reserveTestResponsesRunningTask))
		if err != nil || auth.ID != rig.codex {
			t.Fatalf("running task pick = %v, %v; want %s", auth, err, rig.codex)
		}
		if windDownFlag(meta) {
			t.Fatal("Codex running task is marked for the Claude note")
		}
		if rig.manager.codexReserveTrigger.start().IsZero() {
			t.Fatal("Codex trigger clock did not start")
		}
		if !rig.manager.reserveTrigger.start().IsZero() {
			t.Fatal("Claude trigger clock started for a Codex hold")
		}
		rig.manager.codexReserveTrigger.mu.Lock()
		rig.manager.codexReserveTrigger.since = time.Now().Add(-internalconfig.DefaultReserveGateWindDownMinutes*time.Minute - time.Second)
		rig.manager.codexReserveTrigger.mu.Unlock()
		_, _, err = rig.pickCodexWith(reserveResponsesOpts(reserveTestUserKey, reserveTestResponsesRunningTask))
		requireCodexReserveHold(t, err)
		if auth, _, errExempt := rig.pickCodexWith(reserveResponsesOpts(reserveTestExemptKey, reserveTestResponsesPrompt)); errExempt != nil || auth.ID != rig.codex {
			t.Fatalf("exempt pick after the wind-down = %v, %v; want %s", auth, errExempt, rig.codex)
		}
	})
}

// A Claude wind-down does not open a held Codex login, and the reverse.
func TestReserveGateWindDownsAreSeparate(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, false, reserveGateOn(nil))
	rig.bothHeld(t)
	rig.observeCodex(t, rig.codex, 99, time.Now().Add(72*time.Hour))
	if _, _, err := rig.pickWith(reserveRequestOpts(reserveTestUserKey, reserveTestRunningTask)); err != nil {
		t.Fatalf("Claude running task in its wind-down: %v", err)
	}
	rig.manager.codexReserveTrigger.mu.Lock()
	rig.manager.codexReserveTrigger.since = time.Now().Add(-time.Hour)
	rig.manager.codexReserveTrigger.mu.Unlock()
	_, _, err := rig.pickCodexWith(reserveResponsesOpts(reserveTestUserKey, reserveTestResponsesRunningTask))
	requireCodexReserveHold(t, err)
	if _, _, errClaude := rig.pickWith(reserveRequestOpts(reserveTestUserKey, reserveTestRunningTask)); errClaude != nil {
		t.Fatalf("Claude running task after the Codex wind-down ended: %v", errClaude)
	}
}

// A reading arrives with a response on the result path; Execute, ExecuteStream and
// ExecuteCount all stop with the Codex hold and never reach the executor.
func TestReserveGateCodexReadingFromResponse(t *testing.T) {
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	reset := time.Now().Add(50 * time.Hour)
	markCodexResult(rig.manager, rig.codex, codexQuotaHeaders(12, 97, time.Now().Add(2*time.Hour), reset))
	if reading, ok := rig.manager.reserveHolds.reading(rig.codex, "7d"); !ok || reading.utilization != 0.97 || reading.resetAt.Unix() != reset.Unix() {
		t.Fatalf("book reading = %+v, %v; want 0.97 until %s", reading, ok, reset)
	}
	ctx := context.Background()
	req := cliproxyexecutor.Request{Model: reserveTestGPTModel}
	_, errExec := rig.manager.Execute(ctx, []string{"codex"}, req, reserveOpts(reserveTestUserKey, ""))
	requireCodexReserveHold(t, errExec)
	_, errStream := rig.manager.ExecuteStream(ctx, []string{"codex"}, req, reserveOpts(reserveTestUserKey, ""))
	requireCodexReserveHold(t, errStream)
	_, errCount := rig.manager.ExecuteCount(ctx, []string{"codex"}, req, reserveOpts(reserveTestUserKey, ""))
	requireCodexReserveHold(t, errCount)
	if calls := rig.calls.Load(); calls != 0 {
		t.Fatalf("executor called %d times for held requests", calls)
	}
	resp, err := rig.manager.Execute(ctx, []string{"codex"}, req, reserveOpts(reserveTestExemptKey, ""))
	if err != nil || string(resp.Payload) != rig.codex {
		t.Fatalf("exempt Execute = %q, %v; want %s", resp.Payload, err, rig.codex)
	}
}

// The Codex reading and hold survive a restart through the state file.
func TestReserveGateCodexRestartKeepsHold(t *testing.T) {
	authDir := t.TempDir()
	prefix := reserveStatePrefix()
	reset := time.Now().Add(26 * time.Hour).Truncate(time.Second)
	before := newReserveRigWithConfig(t, &RoundRobinSelector{}, false, reserveStateConfig(authDir), prefix)
	markCodexResult(before.manager, before.codex, codexQuotaHeaders(5, 97, time.Now().Add(time.Hour), reset))

	data, errRead := os.ReadFile(filepath.Join(authDir, internalconfig.DefaultReserveGateStateFileName))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var file reserveStateFile
	if errJSON := json.Unmarshal(data, &file); errJSON != nil {
		t.Fatal(errJSON)
	}
	if entry := file.Accounts[before.codex]["7d"]; entry.Utilization != 0.97 || entry.ResetAt != reset.Unix() || !entry.Held || entry.HeldUntil != reset.Add(-6*time.Hour).Unix() {
		t.Fatalf("state file Codex entry = %+v in %s", entry, data)
	}

	after := newReserveRigWithConfig(t, &RoundRobinSelector{}, false, reserveStateConfig(authDir), prefix)
	_, err := after.pick(reserveTestUserKey, "", reserveTestGPTModel)
	requireCodexReserveHold(t, err)
	if auth, errExempt := after.pick(reserveTestExemptKey, "", reserveTestGPTModel); errExempt != nil || auth.ID != after.codex {
		t.Fatalf("exempt pick after restart = %v, %v", auth, errExempt)
	}
}

// A Codex hold is not a Claude quota dead end: it does not trigger the Claude usage read
// and is not renamed after a Claude cooldown.
func TestReserveGateCodexHoldIsNotAClaudeDeadEnd(t *testing.T) {
	codexHold := &reserveHoldError{family: reserveCodex, resetAt: time.Now().Add(time.Hour)}
	if quotaDeadEnd(nil, []string{"codex"}, codexHold) {
		t.Fatal("a Codex reserve hold counts as a Claude quota dead end")
	}
	if !quotaDeadEnd(nil, []string{"claude"}, &reserveHoldError{family: reserveClaude, resetAt: time.Now().Add(time.Hour)}) {
		t.Fatal("a Claude reserve hold no longer counts as a quota dead end")
	}

	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	rig.coolDown(t, rig.a, rig.b)
	resetAt := codexHold.resetAt
	if got := rig.manager.nameQuotaRefusal(codexHold, reserveTestGPTModel, time.Now()); got != codexHold || codexHold.limited || !codexHold.resetAt.Equal(resetAt) {
		t.Fatalf("Codex hold renamed after the Claude cooldown: %+v", codexHold)
	}
}

// Under Home each Codex login Home offers keeps its own reserve.
func TestReserveGateHomeDispatchHeldCodexLogin(t *testing.T) {
	reset := time.Now().Add(30 * time.Hour)
	codexAuth := Auth{ID: "home-codex", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"}}
	codexAuth.Quota.ObserveResponseHeadersForProvider("codex", codexQuotaHeaders(5, 98, time.Now().Add(time.Hour), reset), time.Now())
	dispatcher := &reserveHomeDispatcher{byModel: map[string][]Auth{reserveTestGPTModel: {codexAuth}}}
	manager, rig := newReserveHomeManager(t, reserveGateOn(nil), dispatcher)
	ctx := context.Background()
	req := cliproxyexecutor.Request{Model: reserveTestGPTModel}
	_, err := manager.Execute(ctx, []string{"codex"}, req, reserveOpts(reserveTestUserKey, ""))
	requireCodexReserveHold(t, err)
	if calls := rig.calls.Load(); calls != 0 {
		t.Fatalf("executor called %d times for a held Home request", calls)
	}
	resp, err := manager.Execute(ctx, []string{"codex"}, req, reserveOpts(reserveTestExemptKey, ""))
	if err != nil || string(resp.Payload) != "home-codex" {
		t.Fatalf("exempt Home Execute = %q, %v; want home-codex", resp.Payload, err)
	}
}

// The quota state file describes the Codex logins under "codex", in the shape of the
// Claude part, and leaves the Claude part as it was.
func TestQuotaStateCodex(t *testing.T) {
	path := quotaStateTestFile(t)
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	claudeReset := time.Now().Add(100 * time.Hour).Truncate(time.Second)
	markClaudeResult(rig.manager, rig.a, unifiedHeaders(map[string]float64{"7d": 0.01}, claudeReset))

	doc, raw := readQuotaStateFile(t, path)
	codexIndex := rig.index(rig.codex)
	if doc.Codex == nil || len(doc.Codex.Logins) != 1 || doc.Codex.Logins[0].AuthIndex != codexIndex || doc.Codex.Logins[0].State != "ok" || doc.Codex.Logins[0].Utilization != nil {
		t.Fatalf("codex before any Codex response = %+v\n%s", doc.Codex, raw)
	}
	if doc.Codex.Interactive.Route != "max" || doc.Codex.Automation.Route != "max" || doc.Codex.Reserve.Active || doc.Codex.Reserve.Size != 0.05 {
		t.Fatalf("codex routes before any Codex response = %+v", doc.Codex)
	}

	reset := time.Now().Add(50 * time.Hour).Truncate(time.Second)
	markCodexResult(rig.manager, rig.codex, codexQuotaHeaders(12, 97, time.Now().Add(2*time.Hour), reset))
	doc, raw = readQuotaStateFile(t, path)
	var generic map[string]any
	if errJSON := json.Unmarshal([]byte(raw), &generic); errJSON != nil {
		t.Fatal(errJSON)
	}
	routeKeys := []string{"limit", "message", "retry_at", "route", "since", "wind_down_until"}
	codex := generic["codex"].(map[string]any)
	for what, got := range map[string][]string{
		"file":        jsonKeys(t, generic),
		"codex":       jsonKeys(t, codex),
		"interactive": jsonKeys(t, codex["interactive"]),
		"automation":  jsonKeys(t, codex["automation"]),
		"reserve":     jsonKeys(t, codex["reserve"]),
		"login":       jsonKeys(t, codex["logins"].([]any)[0]),
	} {
		want := map[string][]string{
			"file":        {"automation", "codex", "interactive", "logins", "reserve", "schema", "written_at"},
			"codex":       {"automation", "interactive", "logins", "reserve"},
			"interactive": routeKeys,
			"automation":  routeKeys,
			"reserve":     {"active", "on", "size"},
			"login":       {"auth_index", "limit", "read_at", "read_from", "resets_at", "state", "utilization"},
		}[what]
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s fields = %v, want %v", what, got, want)
		}
	}
	release := reset.Add(-6 * time.Hour)
	sentence := quotaRefusalSentenceFor(reserveCodex, quotaLimitReserve, release, time.Local)
	interactive := doc.Codex.Interactive
	if interactive.Route != "refused" || interactive.Limit != "reserve" || interactive.RetryAt == nil || !interactive.RetryAt.Equal(release) ||
		interactive.Message != sentence || interactive.WindDownUntil == nil {
		t.Fatalf("codex interactive = %+v, want refused by the reserve until %s with %q and a wind-down", interactive, release, sentence)
	}
	if automation := doc.Codex.Automation; automation.Route != "max" || automation.Message != "" || automation.RetryAt != nil {
		t.Fatalf("codex automation = %+v, want max", automation)
	}
	if !doc.Codex.Reserve.Active || doc.Codex.Reserve.Size != 0.05 || !reflect.DeepEqual(doc.Codex.Reserve.On, []string{codexIndex}) {
		t.Fatalf("codex reserve = %+v", doc.Codex.Reserve)
	}
	login := doc.Codex.Logins[0]
	if login.State != "held" || login.Limit != "reserve" || login.Utilization == nil || *login.Utilization != 0.97 ||
		login.ResetsAt == nil || !login.ResetsAt.Equal(reset) || login.ReadAt == nil || login.ReadFrom != "headers" {
		t.Fatalf("codex login = %+v", login)
	}
	// The Claude part is untouched by the Codex hold.
	if doc.Interactive.Route != "max" || doc.Automation.Route != "max" || doc.Reserve.Active || len(doc.Logins) != 2 {
		t.Fatalf("Claude part = %+v / %+v / %+v / %d logins", doc.Interactive, doc.Automation, doc.Reserve, len(doc.Logins))
	}
	if strings.Contains(raw, rig.codex) {
		t.Fatalf("state file names the Codex credential:\n%s", raw)
	}

	// No Codex login: codex is null.
	rig.disable(t, rig.codex)
	rig.manager.syncQuotaState(time.Now().Add(quotaStateRefresh))
	doc, raw = readQuotaStateFile(t, path)
	if doc.Codex != nil || !strings.Contains(raw, `"codex": null`) {
		t.Fatalf("codex with no Codex login = %+v\n%s", doc.Codex, raw)
	}
}

// A Codex login cooling down at its five-hour limit is cooled, not held: the weekly
// reserve does not read a five-hour limit as no weekly headroom, so both callers get the
// same refusal until the five-hour reset.
func TestQuotaStateCodexFiveHourLimit(t *testing.T) {
	path := quotaStateTestFile(t)
	rig := newReserveRig(t, &RoundRobinSelector{}, true, reserveGateOn(nil))
	markClaudeResult(rig.manager, rig.a, unifiedHeaders(map[string]float64{"7d": 0.01}, time.Now().Add(100*time.Hour)))
	fiveHourReset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	headers := codexQuotaHeaders(100, 40, fiveHourReset, time.Now().Add(80*time.Hour))
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers)
	retry := time.Until(fiveHourReset)
	rig.manager.MarkResult(ctx, Result{
		AuthID: rig.codex, Provider: "codex", Model: reserveTestGPTModel, Success: false, RetryAfter: &retry, CredentialScope: true,
		Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "usage_limit_reached"},
	})
	doc, raw := readQuotaStateFile(t, path)
	if doc.Codex == nil {
		t.Fatalf("no codex part:\n%s", raw)
	}
	login := doc.Codex.Logins[0]
	if login.State != "cooled" || login.Limit != "five_hour" {
		t.Fatalf("codex login = %+v, want cooled at the five-hour limit", login)
	}
	for name, route := range map[string]quotaStateRoute{"interactive": doc.Codex.Interactive, "automation": doc.Codex.Automation} {
		if route.Route != "refused" || route.Limit != "five_hour" || route.RetryAt == nil || route.RetryAt.Sub(fiveHourReset).Abs() > 2*time.Second {
			t.Fatalf("codex %s = %+v, want refused at the five-hour limit until %s", name, route, fiveHourReset)
		}
	}
	if doc.Codex.Reserve.Active {
		t.Fatalf("codex reserve active at a five-hour limit: %+v", doc.Codex.Reserve)
	}
}
