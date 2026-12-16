package executor

import (
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexUsageIdentityIsTheExecutorIdentity(t *testing.T) {
	userAgent, originator := cliproxyauth.CodexUsageIdentity()
	if userAgent != codexUserAgent || originator != codexOriginator {
		t.Fatalf("usage read identity = %q, %q; want the executor's %q, %q", userAgent, originator, codexUserAgent, codexOriginator)
	}
}
