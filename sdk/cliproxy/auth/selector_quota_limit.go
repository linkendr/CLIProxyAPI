package auth

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// namedQuotaLimit is the fork's part of modelCooldownError, embedded as its first field
// so upstream's field list stays as upstream has it. limited is set when a cooled Max
// login is behind the refusal (nameQuotaRefusal): the message then names limit ("" if
// unknown) and its reset limitResetAt, as seen at now.
//
// A limited refusal keeps the headers of its named limit: its reset is the Max login's,
// not the route's, so Headers does not add the route's unified headers.
type namedQuotaLimit struct {
	limited      bool
	limit        string
	limitResetAt time.Time
	now          time.Time
}

// limitMessage replaces message with the named limit and its countdown for a limited
// refusal.
func (n namedQuotaLimit) limitMessage(message string) string {
	if !n.limited {
		return message
	}
	return quotaRefusalSentence(n.limit, n.limitResetAt, time.Local) + quotaRefusalCountdown(n.limitResetAt, n.now)
}

const resetTimePrefix = ". Resets at "

// resetTimeSuffix ends the message of a refusal that names no limit with its reset. T3 Code
// resumes a stopped OpenCode thread only when the message ends in "Resets at <RFC 3339 time>".
// A limited refusal already states its reset (limitMessage).
func (e *modelCooldownError) resetTimeSuffix() string {
	if e.limited || e.resetIn <= 0 {
		return ""
	}
	// Rounded up to the second, so the time is never before the reset.
	resetAt := time.Now().Add(e.resetIn + time.Second - time.Nanosecond)
	return resetTimePrefix + resetAt.UTC().Format(time.RFC3339)
}

// InsertBeforeResetTime adds text to a refusal's message and keeps a reset time that
// resetTimeSuffix wrote last.
func InsertBeforeResetTime(message, text string) string {
	at := strings.LastIndex(message, resetTimePrefix)
	if at < 0 {
		return message + text
	}
	if _, err := time.Parse(time.RFC3339, message[at+len(resetTimePrefix):]); err != nil {
		return message + text
	}
	return message[:at] + text + message[at:]
}

// setLimitHeaders adds, for a limited refusal, the unified headers a Claude Code session
// with a subscription login reads the reset from. They reach the client whatever
// passthrough-headers says.
func (e *modelCooldownError) setLimitHeaders(headers http.Header) {
	if e == nil || !e.limited {
		return
	}
	resetAt := e.limitResetAt
	if resetAt.IsZero() {
		resetAt = time.Now().Add(e.resetIn)
	}
	headers.Set("anthropic-ratelimit-unified-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-reset", strconv.FormatInt(resetAt.Unix(), 10))
	if claim := quotaRefusalClaim(e.limit); claim != "" {
		headers.Set("anthropic-ratelimit-unified-representative-claim", claim)
	}
}
