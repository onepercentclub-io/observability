package observability

import (
	"context"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// filteringExporter wraps an OTel SpanExporter and drops spans tagged with
// http.route_not_found = true before export. These are bot scanner probes
// that hit non-existent routes and create useless traces in Sentry.
type filteringExporter struct {
	inner sdktrace.SpanExporter
}

func (e *filteringExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	filtered := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, s := range spans {
		if !shouldDropSpan(s) {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return e.inner.ExportSpans(ctx, filtered)
}

func (e *filteringExporter) Shutdown(ctx context.Context) error {
	return e.inner.Shutdown(ctx)
}

func shouldDropSpan(s sdktrace.ReadOnlySpan) bool {
	for _, attr := range s.Attributes() {
		if attr.Key == "http.route_not_found" && attr.Value.AsBool() {
			return true
		}
	}
	return false
}

// WithSpan creates an OTel child span, executes the function, and ends the span.
// OTel handles parent-child automatically via context.
func WithSpan(ctx context.Context, name string, data map[string]string, fn func(ctx context.Context) error) error {
	tracer := otel.Tracer("app")
	childCtx, span := tracer.Start(ctx, name)
	defer span.End()

	if attrs := spanAttributes(data); len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}

	err := fn(childCtx)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// WithHTTPSpan creates an OTel child span with SpanKindClient for outgoing HTTP calls.
// Sentry maps this to op: http.client.
func WithHTTPSpan(ctx context.Context, name string, data map[string]string, fn func(ctx context.Context) error) error {
	tracer := otel.Tracer("app")
	childCtx, span := tracer.Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindClient),
	)
	defer span.End()

	if attrs := spanAttributes(data); len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}

	err := fn(childCtx)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// spanAttributes converts span data to attributes. The "url" value, and any
// value that is an absolute URL (e.g. the tx_name consumer shims set), loses
// its query string and fragment, which can carry tokens or other secrets.
func spanAttributes(data map[string]string) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, len(data))
	for k, v := range data {
		if strings.EqualFold(k, "url") || isAbsoluteURL(v) {
			v = stripQuery(v)
		}
		attrs = append(attrs, attribute.String(k, v))
	}
	return attrs
}

// isAbsoluteURL reports whether s parses as a URL with a scheme and host.
func isAbsoluteURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme != "" && u.Host != ""
}

// PropagateTraceHeaders injects W3C traceparent and tracestate headers into
// outgoing HTTP calls for cross-service trace propagation.
func PropagateTraceHeaders(ctx context.Context, headers map[string]string) map[string]string {
	if headers == nil {
		headers = make(map[string]string)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.MapCarrier(headers))
	return headers
}
