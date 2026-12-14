package telemetrytest

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Spans records every span the process ends while a test runs.
type Spans struct {
	*tracetest.SpanRecorder
	Provider *sdktrace.TracerProvider
}

// InstallSpans makes a recording TracerProvider (and the W3C propagator) the
// global ones for the rest of t, restoring the previous ones afterwards.
// Tests using it must not run in parallel with other tracing tests.
func InstallSpans(t testing.TB) *Spans {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})
	return &Spans{SpanRecorder: sr, Provider: tp}
}

// Named returns the ended spans called name, in end order.
func (s *Spans) Named(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, sp := range s.Ended() {
		if sp.Name() == name {
			out = append(out, sp)
		}
	}
	return out
}

// WaitFor waits until at least n spans called name have ended and returns
// them. Some spans end just after the result a test waits on is delivered
// (a task's segment span ends after its Result is sent), so tests poll.
func (s *Spans) WaitFor(t testing.TB, name string, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := s.Named(name); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d %q span(s); have %d", n, name, len(s.Named(name)))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Attr returns span's attribute key as a string ("" when absent).
func Attr(span sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.Emit()
		}
	}
	return ""
}

// Attrs returns all of span's attributes as strings.
func Attrs(span sdktrace.ReadOnlySpan) map[string]string {
	out := map[string]string{}
	for _, kv := range span.Attributes() {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}
