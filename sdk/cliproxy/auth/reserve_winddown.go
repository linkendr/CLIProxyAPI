package auth

import (
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// ReserveWindDownMetadataKey marks, in Options.Metadata, a request of a caller that is
// not exempt that the reserve gate serves only to let a running task finish. The Claude
// executor then appends ReserveWindDownNote to the last user message.
const ReserveWindDownMetadataKey = "reserve_wind_down"

// ReserveWindDownNote is the text the Claude executor appends to the last user message of
// a wind-down request.
const ReserveWindDownNote = "Quota reserve reached. Finish the current step, write a short status of what is done and what is left, and end your turn. Do not start new tool calls or subagents."

// ReserveWindDownNoteApplies reports whether the request in meta is a wind-down request
// and auth is a credential the gate would have refused it: a Claude credential that is
// not a paid credit key with fallback-when. A credit key serves exempt callers only, and
// their requests are never wind-down requests, so it gets no note.
func ReserveWindDownNoteApplies(auth *Auth, meta map[string]any) bool {
	if auth == nil || meta == nil {
		return false
	}
	flag, _ := meta[ReserveWindDownMetadataKey].(bool)
	return flag && isClaudeAuth(auth) && authFallbackWhen(auth) == ""
}

// reserveRequestIsRunningTask reports whether a request continues a running task: its
// last message hands tool results back to the model. Anything else, including a format
// this does not know, counts as a new prompt.
//
//   - Claude Messages: the last message is a user message with a tool_result block.
//   - OpenAI Chat Completions: the last message has role "tool" (or legacy "function").
//   - OpenAI Responses: the last input item is a *_call_output item.
//   - Gemini: the last content has a functionResponse part.
func reserveRequestIsRunningTask(format sdktranslator.Format, payload []byte) bool {
	if len(payload) == 0 || !ojson.ValidBytes(payload) {
		return false
	}
	switch format {
	case sdktranslator.FormatClaude:
		last := lastArrayItem(ojson.GetBytes(payload, "messages"))
		if !last.Exists() || !strings.EqualFold(last.Get("role").String(), "user") {
			return false
		}
		content := last.Get("content")
		if !content.IsArray() {
			return false
		}
		found := false
		content.ForEach(func(_, block ojson.Result) bool {
			found = block.Get("type").String() == "tool_result"
			return !found
		})
		return found
	case sdktranslator.FormatOpenAI:
		role := strings.ToLower(lastArrayItem(ojson.GetBytes(payload, "messages")).Get("role").String())
		return role == "tool" || role == "function"
	case sdktranslator.FormatOpenAIResponse:
		return strings.HasSuffix(lastArrayItem(ojson.GetBytes(payload, "input")).Get("type").String(), "_call_output")
	case sdktranslator.FormatGemini:
		found := false
		lastArrayItem(ojson.GetBytes(payload, "contents")).Get("parts").ForEach(func(_, part ojson.Result) bool {
			found = part.Get("functionResponse").Exists()
			return !found
		})
		return found
	default:
		return false
	}
}

func lastArrayItem(array ojson.Result) ojson.Result {
	if !array.IsArray() {
		return ojson.Result{}
	}
	items := array.Array()
	if len(items) == 0 {
		return ojson.Result{}
	}
	return items[len(items)-1]
}

// reserveTriggerClock keeps when the proxy first saw every login of a family held (the
// family's reserve trigger). It lives in memory only: a restart starts the wind-down
// again.
type reserveTriggerClock struct {
	mu    sync.Mutex
	since time.Time
}

// observe records the trigger's state at now and returns when it turned on (zero while
// it is off). Turning off clears the start, so the next trigger starts a new wind-down.
// family names the clock's logins in the log.
func (c *reserveTriggerClock) observe(family reserveFamily, on bool, now time.Time, windDown time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !on {
		if !c.since.IsZero() {
			log.Infof("reserve gate: a %s has room again; the wind-down that started %s is over", family.loginNoun(), formatReserveReset(c.since))
			c.since = time.Time{}
		}
		return time.Time{}
	}
	if c.since.IsZero() {
		c.since = now
		log.Infof("reserve gate: every %s is held; non-exempt new prompts are refused and running tasks are served until %s", family.loginNoun(), formatReserveReset(now.Add(windDown)))
	}
	return c.since
}

// start returns when the trigger turned on, zero while it is off.
func (c *reserveTriggerClock) start() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.since
}

func (c *reserveTriggerClock) clear() {
	c.mu.Lock()
	c.since = time.Time{}
	c.mu.Unlock()
}

// observeReserveTrigger evaluates the reserve trigger of every family from its current
// logins and records it on the family's clock. It takes m.mu (read), so the caller must
// not hold it.
func (m *Manager) observeReserveTrigger(gate *reserveGate, now time.Time) {
	logins := m.reserveLogins(now)
	check := &reserveCheck{gate: gate, book: &m.reserveHolds, now: now}
	for family := range reserveFamilyCount {
		check.pools[family].logins = logins[family]
		m.reserveTriggerOf(family).observe(family, check.pool(family).everyHeld, now, gate.windDown)
	}
}

func (m *Manager) observeReserveTriggerOf(gate *reserveGate, family reserveFamily, now time.Time) {
	check := &reserveCheck{gate: gate, book: &m.reserveHolds, now: now}
	check.pools[family].logins = m.reserveLogins(now)[family]
	m.reserveTriggerOf(family).observe(family, check.pool(family).everyHeld, now, gate.windDown)
}

func (m *Manager) reserveTriggerOf(family reserveFamily) *reserveTriggerClock {
	if family == reserveCodex {
		return &m.codexReserveTrigger
	}
	return &m.reserveTrigger
}
