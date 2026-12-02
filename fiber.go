package observability

import (
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gofiber/fiber/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// FiberAPMConfig holds configuration for the Fiber APM middleware.
type FiberAPMConfig struct {
	Repanic         bool          // re-panic after Sentry capture (default: false)
	WaitForDelivery bool          // block until Sentry event sent (default: false)
	Timeout         time.Duration // Sentry flush timeout (default: 2s)

	// UserIDExtractor extracts the authenticated user ID from the Fiber context.
	// Called after the handler completes, before setting the Sentry user.
	// If nil, falls back to c.Locals("user").(string) / .(fmt.Stringer).
	UserIDExtractor func(c *fiber.Ctx) string
}

func defaultFiberConfig(configs ...FiberAPMConfig) FiberAPMConfig {
	cfg := FiberAPMConfig{
		Timeout: 2 * time.Second,
	}
	if len(configs) > 0 {
		cfg = configs[0]
		if cfg.Timeout == 0 {
			cfg.Timeout = 2 * time.Second
		}
	}
	return cfg
}

// NewFiberMiddleware returns a Fiber middleware that sets up Sentry scope,
// OTel tracing, and panic recovery for each request.
func NewFiberMiddleware(config ...FiberAPMConfig) fiber.Handler {
	cfg := defaultFiberConfig(config...)

	return func(c *fiber.Ctx) error {
		// 1. Build *http.Request from Fiber context
		r := convertFiberRequest(c)

		// 2. Clone Sentry hub and set request/tags on scope
		hub := sentry.GetHubFromContext(c.UserContext())
		if hub == nil {
			hub = sentry.CurrentHub().Clone()
		} else {
			hub = hub.Clone()
		}

		// The body is never attached: it can carry PINs, passwords or payment
		// details. Headers and query are scrubbed in BeforeSend (scrubRequest).
		hub.Scope().SetRequest(r)
		hub.Scope().SetTags(map[string]string{
			"type":   "request",
			"path":   c.Path(),
			"method": c.Method(),
		})

		// 3. Set Sentry hub on context
		sentryCtx := sentry.SetHubOnContext(c.UserContext(), hub)

		// 4. Extract incoming traceparent header for cross-service tracing
		ctx := otel.GetTextMapPropagator().Extract(sentryCtx, propagation.HeaderCarrier(r.Header))

		// 5. Create OTel root span (SpanKindServer → Sentry op: http.server)
		tracer := otel.Tracer("app")
		otelCtx, span := tracer.Start(ctx, c.Method()+" "+c.Path(),
			trace.WithSpanKind(trace.SpanKindServer),
		)
		defer span.End()

		// 6. Set user context on Fiber
		c.SetUserContext(otelCtx)

		// 7. Panic recovery
		defer func() {
			if rcv := recover(); rcv != nil {
				hub.RecoverWithContext(otelCtx, rcv)
				if cfg.WaitForDelivery {
					hub.Flush(cfg.Timeout)
				}
				if cfg.Repanic {
					panic(rcv)
				}
			}
		}()

		// 8. Call next handler
		handlerErr := c.Next()

		// 9. Post-handler logic
		if c.Response().StatusCode() == http.StatusNotFound {
			span.SetAttributes(attribute.Bool("http.route_not_found", true))
			return nil
		}

		if handlerErr != nil {
			hub.Scope().SetContext("error", map[string]interface{}{
				"message": handlerErr.Error(),
			})
			span.SetStatus(codes.Error, handlerErr.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}

		// 10. Set user from auth middleware if available
		if cfg.UserIDExtractor != nil {
			if uid := cfg.UserIDExtractor(c); uid != "" {
				hub.Scope().SetUser(sentry.User{ID: uid})
			}
		} else if userID, ok := c.Locals("user").(string); ok && userID != "" {
			hub.Scope().SetUser(sentry.User{ID: userID})
		} else if userID, ok := c.Locals("user").(fmt.Stringer); ok {
			hub.Scope().SetUser(sentry.User{ID: userID.String()})
		}

		return handlerErr
	}
}

// convertFiberRequest builds an *http.Request from a Fiber context.
// The body is left out on purpose so Sentry's scope cannot buffer it.
func convertFiberRequest(c *fiber.Ctx) *http.Request {
	r := &http.Request{
		Method: c.Method(),
		URL: &url.URL{
			Scheme:   c.Protocol(),
			Host:     c.Hostname(),
			Path:     c.Path(),
			RawQuery: string(c.Request().URI().QueryString()),
		},
		Header:     make(http.Header),
		Host:       c.Hostname(),
		RequestURI: c.OriginalURL(),
	}

	c.Request().Header.VisitAll(func(key, value []byte) {
		r.Header.Set(string(key), string(value))
	})

	return r
}
