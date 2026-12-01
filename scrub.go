package observability

import (
	"strings"

	"github.com/getsentry/sentry-go"
)

// safeRequestHeaders is the allowlist of request headers that may be sent to
// Sentry. Every other header is dropped, because services pass secrets in
// custom headers (X-Service-Secret, X-Internal-Token, user, ...) that
// sentry-go's built-in sensitive-header list does not know about.
var safeRequestHeaders = map[string]struct{}{
	"accept":         {},
	"content-length": {},
	"content-type":   {},
	"host":           {},
	"traceparent":    {},
	"user-agent":     {},
	"x-app-version":  {},
	"x-request-id":   {},
}

// scrubRequest removes request data that may hold credentials, payment
// details or session tokens from a Sentry event: the body, the query string,
// cookies, the environment (client IP) and every header outside
// safeRequestHeaders. Method and URL (scheme, host and path, no query) are kept.
func scrubRequest(event *sentry.Event) *sentry.Event {
	if event == nil || event.Request == nil {
		return event
	}
	req := event.Request
	req.Data = ""
	req.QueryString = ""
	req.Cookies = ""
	req.Env = nil
	req.URL = stripQuery(req.URL)

	headers := make(map[string]string, len(safeRequestHeaders))
	for k, v := range req.Headers {
		if _, ok := safeRequestHeaders[strings.ToLower(k)]; ok {
			headers[k] = v
		}
	}
	req.Headers = headers
	return event
}

// stripQuery returns rawURL without its query string and fragment.
func stripQuery(rawURL string) string {
	if i := strings.IndexAny(rawURL, "?#"); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}
