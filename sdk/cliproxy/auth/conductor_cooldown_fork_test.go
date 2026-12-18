package auth

import (
	"context"
	"testing"
	"time"
)

// markResult calls the release that recordQuotaResultLocked returns, and its deferred
// release runs at return. The defer holds the first release; were it to call the
// variable instead (defer func() { releaseMutation() }()), the returned release would run
// twice. Its work must still run once.
func TestRecordQuotaResultReleaseRunsOnce(t *testing.T) {
	m := NewManager(nil, nil, nil)
	auth := &Auth{ID: "login", Provider: "codex"}
	released := 0
	m.mu.Lock()
	release := m.recordQuotaResultLocked(context.Background(), auth, &Result{AuthID: auth.ID, Provider: "codex", Success: true}, "", time.Now(), CredentialResultPolicy{}, nil, &auth, func() { released++ })
	m.mu.Unlock()
	release()
	release()
	if released != 1 {
		t.Fatalf("the auth's release ran %d times, want 1", released)
	}
}
