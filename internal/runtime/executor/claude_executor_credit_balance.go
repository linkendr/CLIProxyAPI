package executor

import (
	"net/http"
	"strings"
)

// Fork-owned: Anthropic's refusal of an API key that has no credit left or is at a
// Console spend limit. The type embeds statusErr, so it sits in this package, not helps/.

// claudeCreditBalanceRefusal reports whether an upstream 400 is the refusal of an API
// key whose prepaid credit is spent or whose spend limit is reached. Another credential
// may still serve the request, so it is returned as a credential-wide 402: the key cools
// down, the request rotates, and the reserve gate sees the key as out of credit.
func claudeCreditBalanceRefusal(statusCode int, body []byte, err statusErr) (claudeCreditBalanceError, bool) {
	if statusCode != http.StatusBadRequest || !claudeBodyIndicatesSpentKey(body) {
		return claudeCreditBalanceError{}, false
	}
	err.code = http.StatusPaymentRequired
	return claudeCreditBalanceError{err}, true
}

// claudeCreditBalanceError is Anthropic's refusal of a spent API key.
type claudeCreditBalanceError struct {
	statusErr
}

func (e claudeCreditBalanceError) IsCredentialScoped() bool {
	return true
}

func (e claudeCreditBalanceError) IsRequestScoped() bool {
	return false
}

// claudeBodyIndicatesSpentKey matches Anthropic's 400 invalid_request_error messages "Your
// credit balance is too low to access the Anthropic API" and "You have reached your
// specified API usage limits" (the organization's spend limit) or "... specified workspace
// API usage limits" (a workspace's).
func claudeBodyIndicatesSpentKey(body []byte) bool {
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "credit balance is too low") ||
		strings.Contains(lower, "you have reached your specified api usage limits") ||
		strings.Contains(lower, "you have reached your specified workspace api usage limits")
}
