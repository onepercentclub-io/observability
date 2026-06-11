package observability

import (
	"context"

	"github.com/getsentry/sentry-go"
	"github.com/hibiken/asynq"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// NewAsynqMiddleware returns an asynq middleware that sets up Sentry scope
// and OTel tracing for each task. It does NOT import the logging package —
// task start/finish logging is the service's responsibility.
func NewAsynqMiddleware() asynq.MiddlewareFunc {
	return func(h asynq.Handler) asynq.Handler {
		return asynq.HandlerFunc(func(ctx context.Context, t *asynq.Task) error {
			// 1. Clone Sentry hub and set task tags on scope
			hub := sentry.GetHubFromContext(ctx)
			if hub == nil {
				hub = sentry.CurrentHub().Clone()
			} else {
				hub = hub.Clone()
			}

			hub.Scope().SetTags(map[string]string{
				"type":     "task",
				"taskId":   t.ResultWriter().TaskID(),
				"taskName": t.Type(),
			})

			// 2. Set Sentry hub on context
			sentryCtx := sentry.SetHubOnContext(ctx, hub)

			// 3. Create OTel root span (SpanKindConsumer → Sentry op: queue.process)
			tracer := otel.Tracer("app")
			otelCtx, span := tracer.Start(sentryCtx, "Task "+t.Type(),
				trace.WithSpanKind(trace.SpanKindConsumer),
			)
			defer span.End()

			// 4. Process the task
			err := h.ProcessTask(otelCtx, t)

			// 5. Set span status
			if err != nil {
				span.SetStatus(codes.Error, err.Error())
			} else {
				span.SetStatus(codes.Ok, "")
			}

			return err
		})
	}
}
