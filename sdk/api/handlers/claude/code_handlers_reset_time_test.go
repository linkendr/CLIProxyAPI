package claude

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A cooldown refusal in Claude format keeps its reset time last, after the retry hint, over
// HTTP and in a stream that has already started.
func TestClaudeCooldownErrorEndsInResetTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	want := regexp.MustCompile(` \(retry after 1h0m0s\)\. Resets at \d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`)
	for _, streaming := range []bool{false, true} {
		msg := handlers.ExecutionErrorMessage(coreauth.NewModelCooldownError("gpt-review", "codex", time.Hour))
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(nil, nil))
		body := ""
		if streaming {
			c.Header("Content-Type", "text/event-stream")
			if _, err := c.Writer.WriteString(": keep-alive\n\n"); err != nil {
				t.Fatal(err)
			}
			c.Writer.Flush()
			errs := make(chan *interfaces.ErrorMessage, 1)
			errs <- msg
			close(errs)
			handler.forwardClaudeStream(c, c.Writer, func(error) {}, nil, errs)
			_, event, _ := strings.Cut(recorder.Body.String(), "event: error\ndata: ")
			body = strings.TrimSpace(event)
		} else {
			handler.WriteErrorResponse(c, msg)
			body = recorder.Body.String()
		}
		if message := ojson.Get(body, "error.message").String(); !want.MatchString(message) {
			t.Errorf("streaming=%v: message = %q, want the retry hint, then the reset time", streaming, message)
		}
	}
}
