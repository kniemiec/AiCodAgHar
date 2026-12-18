package telemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/kniemiec/AiCodAgHar/internal/control-plane/domain"
)

// TracerName is the instrumentation scope of every harness-created span.
const TracerName = "github.com/kniemiec/AiCodAgHar"

// Span attribute keys (design §10, TR-5). Spans carry identifiers and
// enumerated outcomes only, never task descriptions, prompts, agent output,
// credentials or raw error text (TR-6, §9.1).
const (
	AttrTaskID            = "task_id"
	AttrRound             = "round"
	AttrPhase             = "phase"
	AttrStepID            = "step_id"
	AttrStepType          = "step_type"
	AttrInvocationID      = "invocation_id"
	AttrBlocking          = "blocking"
	AttrEffectiveTimeoutS = "effective_timeout_s"
	AttrSegmentKind       = "segment_kind"
	AttrDependency        = "dependency"
	AttrMethod            = "method"
	AttrOutcome           = "outcome"
	AttrErrorClass        = "error.class"
)

// SpanAttributeKeys is every attribute key harness code may put on a span,
// for the TR-6 negative test. Spans from otelgrpc/otelhttp add their own
// semantic-convention keys (rpc.*, http.*, server.*, network.*).
var SpanAttributeKeys = []string{
	AttrTaskID, AttrRound, AttrPhase, AttrStepID, AttrStepType, AttrInvocationID, AttrBlocking,
	AttrEffectiveTimeoutS, AttrSegmentKind, AttrDependency, AttrMethod, AttrOutcome, AttrErrorClass,
}

// Tracer returns the harness tracer from the current global provider. It
// looks the provider up on every call instead of caching a package-level
// tracer, so a test that installs its own provider sees every span.
func Tracer() trace.Tracer {
	return otel.GetTracerProvider().Tracer(TracerName)
}

// StartSpan starts a harness span as a child of ctx's span.
func StartSpan(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return Tracer().Start(ctx, name, opts...)
}

// SpanFailed marks span as failed with a failure class (TR-5). The class is
// also the status description: error text is deliberately left off spans
// because it isn't scrubbed of secrets (design Named Risks).
func SpanFailed(span trace.Span, class string) {
	span.SetAttributes(attribute.String(AttrErrorClass, class))
	span.SetStatus(codes.Error, class)
}

// TraceIDs returns the trace and span ID of ctx's active span, or empty
// strings when there is none (no tracing, or a non-sampled no-op span with
// an invalid context).
func TraceIDs(ctx context.Context) (traceID, spanID string) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", ""
	}
	return sc.TraceID().String(), sc.SpanID().String()
}

// StampEvents returns events with the IDs of ctx's active span on every
// event that has no trace ID yet (design §10), so a task_events row leads to
// its span. Both task stores call it on the events they persist. The
// caller's slice is not modified.
func StampEvents(ctx context.Context, events []domain.TaskEvent) []domain.TaskEvent {
	traceID, spanID := TraceIDs(ctx)
	if traceID == "" {
		return events
	}
	out := make([]domain.TaskEvent, len(events))
	for i, e := range events {
		if e.TraceID == "" {
			e.TraceID, e.SpanID = traceID, spanID
		}
		out[i] = e
	}
	return out
}

// AcceptedEvent is domain.TaskAcceptedEvent plus request_trace_id, the trace
// of the HTTP request that created the task (LG-8), when ctx has one.
func AcceptedEvent(ctx context.Context, task domain.Task) domain.TaskEvent {
	ev := domain.TaskAcceptedEvent(task)
	if traceID, _ := TraceIDs(ctx); traceID != "" {
		ev.Payload["request_trace_id"] = traceID
	}
	return ev
}

type requestLinkKey struct{}

// WithRequestLink records the span context of the request that triggered
// work which will run detached from it (a goroutine on
// context.Background()), so the work's first span can link back to it
// (LG-8's request-trace link) without becoming part of the request's trace.
func WithRequestLink(ctx context.Context, sc trace.SpanContext) context.Context {
	if !sc.IsValid() {
		return ctx
	}
	return context.WithValue(ctx, requestLinkKey{}, sc)
}

// RequestLink returns what WithRequestLink stored, or an invalid context.
func RequestLink(ctx context.Context) trace.SpanContext {
	sc, _ := ctx.Value(requestLinkKey{}).(trace.SpanContext)
	return sc
}
