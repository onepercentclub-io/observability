package observability

import (
	"context"
	"net/url"

	"github.com/TheZeroSlave/zapsentry"
	"github.com/getsentry/sentry-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.uber.org/zap/zapcore"
)

// Config holds the configuration for observability initialization.
type Config struct {
	Service     string // required — becomes OTel resource.service.name
	Environment string // "local", "dev", "staging", "prod"
	SentryDSN   string // OTLP trace export + zapsentry core creation
}

// InitResult holds the result of observability initialization.
type InitResult struct {
	Shutdown    func(context.Context) // flushes pending spans, shuts down TracerProvider
	SentryCores []zapcore.Core       // zapsentry core(s) — pass to logging.Init via ExtraCores
}

// Init sets up OTel tracing with Sentry OTLP export and returns a zapsentry core.
func Init(ctx context.Context, cfg Config) (*InitResult, error) {
	if cfg.SentryDSN == "" {
		return &InitResult{
			Shutdown:    func(context.Context) {},
			SentryCores: nil,
		}, nil
	}

	// 1. Create OTLP HTTP exporter to Sentry
	exporter, err := newSentryOTLPExporter(ctx, cfg.SentryDSN)
	if err != nil {
		return nil, err
	}

	// 2. Wrap with filteringExporter — drops http.route_not_found spans
	filtered := &filteringExporter{inner: exporter}

	// 3. Create TracerProvider
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(filtered),
		sdktrace.WithResource(resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(cfg.Service),
		)),
	)

	// 4. Set global TracerProvider
	otel.SetTracerProvider(tp)

	// 5. Set W3C trace context propagator
	otel.SetTextMapPropagator(propagation.TraceContext{})

	// If local environment, skip zapsentry core (error forwarding is noisy during development)
	if cfg.Environment == "local" {
		return &InitResult{
			Shutdown:    func(ctx context.Context) { _ = tp.Shutdown(ctx) },
			SentryCores: nil,
		}, nil
	}

	// 6. Create sentry client and zapsentry core
	sentryClient, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:         cfg.SentryDSN,
		Environment: cfg.Environment,
	})
	if err != nil {
		return nil, err
	}

	sentryCore, err := zapsentry.NewCore(zapsentry.Configuration{
		Level:             zapcore.ErrorLevel,
		EnableBreadcrumbs: false,
		Tags: map[string]string{
			"service": cfg.Service,
		},
	}, zapsentry.NewSentryClientFromClient(sentryClient))
	if err != nil {
		return nil, err
	}

	// 7. Return result
	return &InitResult{
		Shutdown:    func(ctx context.Context) { _ = tp.Shutdown(ctx) },
		SentryCores: []zapcore.Core{sentryCore},
	}, nil
}

// newSentryOTLPExporter creates an OTLP HTTP trace exporter configured for Sentry's OTLP endpoint.
// DSN format: https://<public_key>@<host>/<project_id>
func newSentryOTLPExporter(ctx context.Context, dsn string) (sdktrace.SpanExporter, error) {
	parsed, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}

	publicKey := parsed.User.Username()
	host := parsed.Host
	projectID := parsed.Path // e.g. "/123456"

	return otlptracehttp.New(ctx,
		otlptracehttp.WithEndpoint(host),
		otlptracehttp.WithURLPath("/api"+projectID+"/otlp/v1/traces"),
		otlptracehttp.WithHeaders(map[string]string{
			"Authorization": "Bearer " + publicKey,
		}),
	)
}
