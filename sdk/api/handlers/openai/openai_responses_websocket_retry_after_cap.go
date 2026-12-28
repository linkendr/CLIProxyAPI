package openai

import (
	"net/http"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

// capWebsocketRetryAfter applies the configured client Retry-After cap to the headers
// object of a websocket error frame, once every source has added its headers.
func capWebsocketRetryAfter(headers *ojson.Doc) error {
	var errSet error
	ojson.ParseBytes(headers.Bytes()).ForEach(func(key, value ojson.Result) bool {
		if http.CanonicalHeaderKey(key.String()) != "Retry-After" {
			return true
		}
		errSet = headers.Set(key.String(), handlers.CapClientRetryAfter(value.String()))
		return errSet == nil
	})
	return errSet
}

// capTrustedRetryAfter applies the cap to the Retry-After that replaces the upstream's in
// an upstream error frame passed on to the client. Other headers stay as they are.
func capTrustedRetryAfter(headers http.Header) http.Header {
	retryAfter := headers.Get("Retry-After")
	if retryAfter == "" {
		return headers
	}
	headers = headers.Clone()
	headers.Set("Retry-After", handlers.CapClientRetryAfter(retryAfter))
	return headers
}
