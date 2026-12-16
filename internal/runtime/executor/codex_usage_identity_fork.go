package executor

import cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"

// Fork-owned. The auth manager's Codex usage read sends the client identity this executor
// sends, so ChatGPT's edge sees the same client for both. The auth package cannot import
// these constants (this package imports it), so they are registered here.
func init() {
	cliproxyauth.SetCodexUsageIdentity(codexUserAgent, codexOriginator)
}
