package observability

import (
	"math/rand"
	"strings"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// routeSampler applies different sampling rates to HTTP requests vs Asynq tasks.
// HTTP middleware spans start with the HTTP method (e.g. "GET /kyc").
// Asynq middleware spans start with "Task " (e.g. "Task task:investments:poll").
// Child spans (MongoDB, WithSpan, etc.) inherit the parent's sampling decision.
type routeSampler struct {
	requestRate float64
	taskRate    float64
}

func (s *routeSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	// Child spans: inherit parent's sampling decision
	psc := trace.SpanContextFromContext(p.ParentContext)
	if psc.IsValid() {
		if psc.IsSampled() {
			return sdktrace.SamplingResult{
				Decision:   sdktrace.RecordAndSample,
				Tracestate: psc.TraceState(),
			}
		}
		return sdktrace.SamplingResult{
			Decision:   sdktrace.Drop,
			Tracestate: psc.TraceState(),
		}
	}

	// Root spans: pick rate based on span name prefix
	rate := s.requestRate
	if strings.HasPrefix(p.Name, "Task ") {
		rate = s.taskRate
	}

	if rand.Float64() < rate {
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample}
	}
	return sdktrace.SamplingResult{Decision: sdktrace.Drop}
}

func (s *routeSampler) Description() string {
	return "routeSampler"
}
