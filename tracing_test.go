package observability

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSpanHelpersStripURLQuery(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	// WithSpan and WithHTTPSpan use the global tracer provider.
	defer setTracerProvider(t, tp)()
	ctx, root := tp.Tracer("test").Start(context.Background(), "root")

	const rawURL = "https://api.example.com/v1/cards?search=secret-term&token=qtok-secret#frag"
	data := map[string]string{
		"method":  "GET",
		"url":     rawURL,
		"tx_name": rawURL, // pfm/cc-service common_utils.WithSpan shim
		"note":    "keep?this=as-is",
	}
	noop := func(context.Context) error { return nil }
	_ = WithHTTPSpan(ctx, "HTTP Request", data, noop)
	_ = WithSpan(ctx, "op", data, noop)
	root.End()

	want := map[attribute.Key]string{
		"url":     "https://api.example.com/v1/cards",
		"tx_name": "https://api.example.com/v1/cards",
		"note":    "keep?this=as-is",
		"method":  "GET",
	}
	checked := 0
	for _, s := range exporter.GetSpans() {
		if s.Name == "root" {
			continue
		}
		for _, a := range s.Attributes {
			if w, ok := want[a.Key]; ok {
				checked++
				if got := a.Value.AsString(); got != w {
					t.Errorf("span %q %s = %q, want %q", s.Name, a.Key, got, w)
				}
			}
		}
	}
	if checked != 2*len(want) {
		t.Fatalf("checked %d attributes, want %d", checked, 2*len(want))
	}
	if data["url"] != rawURL || data["tx_name"] != rawURL {
		t.Error("caller's map was modified")
	}
}

func setTracerProvider(t *testing.T, tp *sdktrace.TracerProvider) func() {
	t.Helper()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	return func() { otel.SetTracerProvider(prev) }
}
