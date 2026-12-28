package openai

import (
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestResponsesWebsocketErrorPayloadCapsRetryAfter(t *testing.T) {
	handlers.SetClientRetryAfterCapSeconds(120)
	t.Cleanup(func() { handlers.SetClientRetryAfterCapSeconds(0) })
	payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
		StatusCode: http.StatusTooManyRequests,
		Error:      coreauth.NewModelCooldownError("gpt-5", "codex", 50*time.Hour),
	})
	if errBuild != nil {
		t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
	}
	if got := ojson.GetBytesNoCopy(payload, "headers.Retry-After").String(); got != "120" {
		t.Fatalf("headers.Retry-After = %q, want capped 120; payload=%s", got, payload)
	}
	if !strings.Contains(string(payload), "180000") {
		t.Fatalf("payload = %s, want uncapped reset_seconds 180000", payload)
	}
}

// Each source of the frame's headers is capped: the message's own headers, whatever the
// case of the key, and a Retry-After inside the upstream error body. Other headers and a
// value within the cap pass unchanged.
func TestResponsesWebsocketErrorPayloadCapsEveryHeaderSource(t *testing.T) {
	handlers.SetClientRetryAfterCapSeconds(120)
	t.Cleanup(func() { handlers.SetClientRetryAfterCapSeconds(0) })
	tests := []struct {
		name  string
		addon http.Header
		body  string
		want  map[string]string
	}{
		{
			name:  "message headers",
			addon: http.Header{"Retry-After": {"180000"}, "X-Request-Id": {"180000"}},
			want:  map[string]string{"Retry-After": "120", "X-Request-Id": "180000"},
		},
		{
			name:  "lower-case key",
			addon: http.Header{"retry-after": {"180000"}},
			want:  map[string]string{"retry-after": "120"},
		},
		{
			name:  "within the cap",
			addon: http.Header{"Retry-After": {"30"}},
			want:  map[string]string{"Retry-After": "30"},
		},
		{
			name: "error body headers",
			body: `{"error":{"message":"slow down","headers":{"Retry-After":180000}}}`,
			want: map[string]string{"Retry-After": "120"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body
			if body == "" {
				body = "slow down"
			}
			payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{
				StatusCode: http.StatusTooManyRequests,
				Error:      errors.New(body),
				Addon:      tt.addon,
			})
			if errBuild != nil {
				t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
			}
			got := map[string]string{}
			ojson.GetBytesNoCopy(payload, "headers").ForEach(func(key, value ojson.Result) bool {
				got[key.String()] = value.String()
				return true
			})
			if !maps.Equal(got, tt.want) {
				t.Fatalf("headers = %v, want %v; payload=%s", got, tt.want, payload)
			}
		})
	}
}

// An upstream error frame that ends a turn is passed on with the proxy's own Retry-After.
// That value is capped at each place it is written; the reset in the error body is not.
func TestResponsesWebsocketTerminalErrorFrameCapsRetryAfter(t *testing.T) {
	handlers.SetClientRetryAfterCapSeconds(120)
	t.Cleanup(func() { handlers.SetClientRetryAfterCapSeconds(0) })
	for name, tc := range map[string]struct{ frame, path string }{
		"no headers in the frame": {
			`{"type":"error","status":429,"error":{"code":"usage_limit_reached","resets_in_seconds":180000}}`, "headers.Retry-After",
		},
		"headers in the error": {
			`{"type":"error","status":429,"error":{"code":"usage_limit_reached","resets_in_seconds":180000,"headers":{"retry-after":"180000"}}}`, "error.headers.retry-after",
		},
	} {
		t.Run(name, func(t *testing.T) {
			payload, err := normalizeResponsesWebsocketTerminalErrorPayload([]byte(tc.frame), &interfaces.ErrorMessage{
				StatusCode: http.StatusTooManyRequests,
				Error:      coreauth.NewModelCooldownError("gpt-5", "codex", 50*time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytesNoCopy(payload, tc.path).String(); got != "120" {
				t.Errorf("%s = %q, want capped 120; payload=%s", tc.path, got, payload)
			}
			if got := ojson.GetBytesNoCopy(payload, "error.resets_in_seconds").Int(); got != 180000 {
				t.Errorf("error.resets_in_seconds = %d, want 180000", got)
			}
		})
	}
}
