package observability

import (
	"context"

	"github.com/TheZeroSlave/zapsentry"
	"github.com/getsentry/sentry-go"
	sentryotlp "github.com/getsentry/sentry-go/otel/otlp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.uber.org/zap/zapcore"
)

// Config holds the configuration for observability initialization.
type Config struct {
	Service     string  // required — becomes OTel resource.service.name
	Environment string  // "local", "dev", "staging", "prod"
	SentryDSN   string  // OTLP trace export + zapsentry core creation

	// Sampling rates per span source (0.0 to 1.0).
	// Only applies to root spans — child spans inherit the parent's decision.
	RequestSampleRate float64 // HTTP request traces (default: 0.25)
	TaskSampleRate    float64 // Asynq task traces (default: 0.05)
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

	// Apply defaults for sampling rates
	if cfg.RequestSampleRate == 0 {
		cfg.RequestSampleRate = 0.25
	}
	if cfg.TaskSampleRate == 0 {
		cfg.TaskSampleRate = 0.05
	}

	// 1. Create OTLP exporter to Sentry
	exporter, err := sentryotlp.NewTraceExporter(ctx, cfg.SentryDSN)
	if err != nil {
		return nil, err
	}

	// 2. Wrap with filteringExporter — drops http.route_not_found spans
	filtered := &filteringExporter{inner: exporter}

	// 3. Create TracerProvider with per-source sampler
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(filtered),
		sdktrace.WithSampler(&routeSampler{
			requestRate: cfg.RequestSampleRate,
			taskRate:    cfg.TaskSampleRate,
		}),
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

