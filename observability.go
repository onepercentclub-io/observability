package observability

import (
	"context"
	"strings"
	"time"

	"github.com/TheZeroSlave/zapsentry"
	"github.com/getsentry/sentry-go"
	sentryotel "github.com/getsentry/sentry-go/otel"
	sentryotlp "github.com/getsentry/sentry-go/otel/otlp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.uber.org/zap/zapcore"
)

// ErrorKeyed is implemented by application errors that carry a classifying key
// (e.g. "Not Found", "Invalid Params"). Used by BeforeSend to drop expected
// errors from Sentry Issues and rewrite exception types for cleaner grouping.
type ErrorKeyed interface {
	error
	ErrorKey() string
	Message() string
}

// Config holds the configuration for observability initialization.
type Config struct {
	Service     string // required — becomes OTel resource.service.name and Sentry ServerName
	Environment string // "local", "dev", "staging", "prod"
	SentryDSN   string // OTLP trace export + global Sentry hub + zapsentry core

	// Sampling rates per span source (0.0 to 1.0).
	// Only applies to root spans — child spans inherit the parent's decision.
	RequestSampleRate float64 // HTTP request traces (default: 0.25)
	TaskSampleRate    float64 // Asynq task traces (default: 0.05)

	// Sentry error filtering — applied in BeforeSend.
	ErrorKeysToSkip       []string // error keys to drop (e.g. "Not Found", "Invalid Params")
	StackFramePathFilters []string // keep only stacktrace frames whose AbsPath contains any of these substrings
}

// InitResult holds the result of observability initialization.
type InitResult struct {
	Shutdown    func(context.Context) // flushes pending Sentry events and shuts down TracerProvider
	SentryCores []zapcore.Core       // zapsentry core(s) — pass to logging.Init via ExtraCores
}

// Init sets up the global Sentry hub, OTel tracing with Sentry OTLP export,
// and returns a zapsentry core for structured error logging.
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

	// 1. Initialize global Sentry hub
	if err := sentry.Init(sentryClientOptions(cfg)); err != nil {
		return nil, err
	}

	// 2. Create OTLP exporter to Sentry
	exporter, err := sentryotlp.NewTraceExporter(ctx, cfg.SentryDSN)
	if err != nil {
		return nil, err
	}

	// 3. Wrap with filteringExporter — drops http.route_not_found spans
	filtered := &filteringExporter{inner: exporter}

	// 4. Create TracerProvider with per-source sampler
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

	// 5. Set global TracerProvider and W3C propagator
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	// If local environment, skip zapsentry core (error forwarding is noisy during development)
	if cfg.Environment == "local" {
		return &InitResult{
			Shutdown: func(ctx context.Context) {
				sentry.Flush(2 * time.Second)
				_ = tp.Shutdown(ctx)
			},
			SentryCores: nil,
		}, nil
	}

	// 6. Create zapsentry core from the global Sentry client
	sentryCore, err := zapsentry.NewCore(zapsentry.Configuration{
		Level:             zapcore.ErrorLevel,
		EnableBreadcrumbs: false,
		Tags: map[string]string{
			"service": cfg.Service,
		},
	}, zapsentry.NewSentryClientFromClient(sentry.CurrentHub().Client()))
	if err != nil {
		return nil, err
	}

	// 7. Return result
	return &InitResult{
		Shutdown: func(ctx context.Context) {
			sentry.Flush(2 * time.Second)
			_ = tp.Shutdown(ctx)
		},
		SentryCores: []zapcore.Core{sentryCore},
	}, nil
}

// sentryClientOptions builds the Sentry client options used by Init.
func sentryClientOptions(cfg Config) sentry.ClientOptions {
	return sentry.ClientOptions{
		Dsn:              cfg.SentryDSN,
		ServerName:       cfg.Service,
		Environment:      cfg.Environment,
		EnableTracing:    true,
		AttachStacktrace: true,
		TracesSampleRate: 0, // OTel routeSampler handles sampling, not Sentry
		MaxErrorDepth:    5,
		MaxBreadcrumbs:   -1,
		MaxSpans:         30,
		Integrations: func(integrations []sentry.Integration) []sentry.Integration {
			return append(integrations, sentryotel.NewOtelIntegration())
		},
		BeforeSend: buildBeforeSend(cfg),
		BeforeSendTransaction: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			return scrubRequest(event)
		},
	}
}

// buildBeforeSend constructs the Sentry BeforeSend callback from config.
// It scrubs request data (see scrubRequest), drops expected application
// errors, rewrites exception types for cleaner grouping, and filters
// stacktrace frames to service-relevant code.
func buildBeforeSend(cfg Config) func(*sentry.Event, *sentry.EventHint) *sentry.Event {
	skipKeys := make(map[string]bool, len(cfg.ErrorKeysToSkip))
	for _, k := range cfg.ErrorKeysToSkip {
		skipKeys[k] = true
	}

	return func(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
		// Never send request bodies, query strings, cookies or secret headers
		event = scrubRequest(event)

		// Drop expected application errors from Sentry Issues
		if hint.OriginalException != nil {
			if ek, ok := hint.OriginalException.(ErrorKeyed); ok {
				if skipKeys[ek.ErrorKey()] {
					return nil
				}
			}
		}

		// Rewrite exception types and filter stackframes
		for i, exception := range event.Exception {
			if hint.OriginalException != nil {
				if ek, ok := hint.OriginalException.(ErrorKeyed); ok {
					event.Exception[i].Type = ek.Error()
					if ek.Message() != "" {
						event.Exception[i].Value = ek.Message()
					}
				}
			}

			if len(cfg.StackFramePathFilters) > 0 && exception.Stacktrace != nil {
				filtered := make([]sentry.Frame, 0)
				for _, frame := range exception.Stacktrace.Frames {
					for _, filter := range cfg.StackFramePathFilters {
						if strings.Contains(frame.AbsPath, filter) {
							filtered = append(filtered, frame)
							break
						}
					}
				}
				if len(filtered) > 0 {
					event.Exception[i].Stacktrace.Frames = filtered
				}
			}
		}
		return event
	}
}
