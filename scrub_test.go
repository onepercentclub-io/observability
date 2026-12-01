package observability

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gofiber/fiber/v2"
)

// Values that must never reach Sentry.
var secrets = []string{
	"48151623",      // PIN in the JSON body
	"qtok-secret",   // query string token
	"svc-secret",    // X-Service-Secret
	"int-secret",    // X-Internal-Token
	"user-secret",   // user header
	"cookie-secret", // Cookie
	"auth-secret",   // Authorization
}

// sendPinRequest runs one request through NewFiberMiddleware with a Sentry
// client built from opts. The handler reports an error and finishes a
// transaction, like a failed PIN check would. It returns every event sent.
func sendPinRequest(t *testing.T, opts sentry.ClientOptions) []*sentry.Event {
	t.Helper()

	transport := &sentry.MockTransport{}
	opts.Dsn = ""
	opts.Transport = transport
	opts.TracesSampleRate = 1.0
	opts.Integrations = nil
	client, err := sentry.NewClient(opts)
	if err != nil {
		t.Fatalf("sentry.NewClient: %v", err)
	}
	hub := sentry.NewHub(client, sentry.NewScope())

	app := fiber.New()
	app.Use(func(c *fiber.Ctx) error {
		c.SetUserContext(sentry.SetHubOnContext(c.UserContext(), hub))
		return c.Next()
	})
	app.Use(NewFiberMiddleware())
	app.Post("/users/pin/verify", func(c *fiber.Ctx) error {
		h := sentry.GetHubFromContext(c.UserContext())
		h.CaptureException(errors.New("invalid pin"))
		tx := sentry.StartTransaction(c.UserContext(), "POST /users/pin/verify")
		tx.Finish()
		return c.SendStatus(fiber.StatusBadRequest)
	})

	req := httptest.NewRequest("POST", "/users/pin/verify?token=qtok-secret", strings.NewReader(`{"pin":"48151623"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("X-Request-Id", "req-123")
	req.Header.Set("X-Service-Secret", "svc-secret")
	req.Header.Set("X-Internal-Token", "int-secret")
	req.Header.Set("user", "user-secret")
	req.Header.Set("Cookie", "sid=cookie-secret")
	req.Header.Set("Authorization", "Bearer auth-secret")
	if _, err := app.Test(req); err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	client.Flush(2 * time.Second)
	return transport.Events()
}

func TestFiberMiddlewareDoesNotAttachRequestBody(t *testing.T) {
	// No BeforeSend: checks the middleware alone.
	events := sendPinRequest(t, sentry.ClientOptions{EnableTracing: true})
	if len(events) == 0 {
		t.Fatal("no events captured")
	}
	for _, e := range events {
		if e.Request == nil {
			t.Fatalf("%s event has no request", e.Type)
		}
		if e.Request.Data != "" {
			t.Errorf("%s event carries request body %q", e.Type, e.Request.Data)
		}
	}
}

func TestInitClientOptionsScrubRequestData(t *testing.T) {
	events := sendPinRequest(t, sentryClientOptions(Config{Service: "test"}))

	var sawError, sawTransaction bool
	for _, e := range events {
		switch e.Type {
		case "transaction":
			sawTransaction = true
		default:
			sawError = true
		}

		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		for _, s := range secrets {
			if strings.Contains(string(raw), s) {
				t.Errorf("%q event leaks %q: %s", e.Type, s, raw)
			}
		}

		if e.Request == nil {
			t.Fatalf("%q event has no request", e.Type)
		}
		if e.Request.Method != "POST" || !strings.HasSuffix(e.Request.URL, "/users/pin/verify") {
			t.Errorf("%q event lost method/url: %s %s", e.Type, e.Request.Method, e.Request.URL)
		}
		for _, h := range []string{"Content-Type", "User-Agent", "X-Request-Id"} {
			if _, ok := e.Request.Headers[h]; !ok {
				t.Errorf("%q event dropped safe header %s: %v", e.Type, h, e.Request.Headers)
			}
		}
	}
	if !sawError || !sawTransaction {
		t.Fatalf("want an error and a transaction event, got error=%v transaction=%v", sawError, sawTransaction)
	}
}

func TestScrubRequest(t *testing.T) {
	event := &sentry.Event{Request: &sentry.Request{
		URL:         "https://api.example.com/v1/pay?card=4111111111111111#frag",
		Method:      "POST",
		Data:        `{"pin":"48151623"}`,
		QueryString: "token=qtok-secret",
		Cookies:     "sid=cookie-secret",
		Env:         map[string]string{"REMOTE_ADDR": "10.0.0.1"},
		Headers: map[string]string{
			"Content-Type":     "application/json",
			"content-length":   "18",
			"Accept":           "*/*",
			"Host":             "api.example.com",
			"Traceparent":      "00-abc-def-01",
			"User-Agent":       "test-agent",
			"X-App-Version":    "1.2.3",
			"X-Request-Id":     "req-123",
			"X-Service-Secret": "svc-secret",
			"X-Internal-Token": "int-secret",
			"User":             "user-secret",
			"X-Api-Key":        "key-secret",
		},
	}}

	got := scrubRequest(event).Request

	if got.URL != "https://api.example.com/v1/pay" {
		t.Errorf("URL = %q, want query and fragment stripped", got.URL)
	}
	if got.Method != "POST" {
		t.Errorf("Method = %q, want POST", got.Method)
	}
	if got.Data != "" || got.QueryString != "" || got.Cookies != "" || got.Env != nil {
		t.Errorf("body/query/cookies/env not cleared: %+v", got)
	}
	want := map[string]bool{
		"Content-Type": true, "content-length": true, "Accept": true, "Host": true,
		"Traceparent": true, "User-Agent": true, "X-App-Version": true, "X-Request-Id": true,
	}
	if len(got.Headers) != len(want) {
		t.Errorf("headers = %v, want only %v", got.Headers, want)
	}
	for k := range got.Headers {
		if !want[k] {
			t.Errorf("header %s should have been dropped", k)
		}
	}

	if scrubRequest(nil) != nil {
		t.Error("scrubRequest(nil) should return nil")
	}
	if e := scrubRequest(&sentry.Event{}); e.Request != nil {
		t.Error("event without request should be left alone")
	}
}
