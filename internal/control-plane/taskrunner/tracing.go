package taskrunner

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
)

// Segment kinds (design §10): which entry point ran this stretch of a task.
const (
	segmentStart     = "start"
	segmentReconcile = "reconcile"
	segmentResume    = "resume"
	segmentRetry     = "retry"
)

// linkKind says why a segment span links to another span.
const linkKind = "link.kind"

type segmentKey struct{}

// beginSegment starts a task.segment span: the root of one invocation of a
// task's loop (Start, Reconcile, Resume or Retry), ended by the caller when
// that invocation returns — terminal, waiting_approval or failed — so no
// span stays open across an approval wait (TR-4). Every segment starts a new
// trace. It links to request, the HTTP request that triggered it (LG-8), and,
// unless it is the task's first segment, to the previous segment's last span
// as recorded on the task's latest task_events row.
func (r *Runner) beginSegment(ctx context.Context, taskID, kind string, request trace.SpanContext) (context.Context, trace.Span) {
	var links []trace.Link
	if request.IsValid() {
		links = append(links, trace.Link{SpanContext: request, Attributes: []attribute.KeyValue{attribute.String(linkKind, "request")}})
	}
	if kind != segmentStart {
		if prev, ok := r.previousSegment(ctx, taskID, request); ok {
			links = append(links, trace.Link{SpanContext: prev, Attributes: []attribute.KeyValue{attribute.String(linkKind, "previous_segment")}})
		}
	}
	ctx, span := telemetry.StartSpan(ctx, "task.segment", trace.WithNewRoot(), trace.WithLinks(links...),
		trace.WithAttributes(attribute.String(telemetry.AttrTaskID, taskID), attribute.String(telemetry.AttrSegmentKind, kind)))
	return context.WithValue(ctx, segmentKey{}, span), span
}

// previousSegment looks up the span a new segment links back to: the newest
// event outside request's trace, because the triggering request (approval
// webhook, admin retry) has itself just written events (approval.granted,
// task.retried). A failed lookup only loses the link; the task's timeline is
// still in task_events.
func (r *Runner) previousSegment(ctx context.Context, taskID string, request trace.SpanContext) (trace.SpanContext, bool) {
	var exclude string
	if request.IsValid() {
		exclude = request.TraceID().String()
	}
	traceHex, spanHex, ok, err := r.deps.Store.LatestTraceContext(ctx, taskID, exclude)
	if err != nil {
		slog.WarnContext(ctx, "segment span link skipped: latest trace context lookup failed", "error", err)
		return trace.SpanContext{}, false
	}
	if !ok {
		return trace.SpanContext{}, false
	}
	traceID, terr := trace.TraceIDFromHex(traceHex)
	spanID, serr := trace.SpanIDFromHex(spanHex)
	if terr != nil || serr != nil {
		return trace.SpanContext{}, false
	}
	return trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: spanID, TraceFlags: trace.FlagsSampled, Remote: true}), true
}

// markFailed marks ctx's current span and its segment span as failed with
// class (TR-5).
func markFailed(ctx context.Context, class string) {
	telemetry.SpanFailed(trace.SpanFromContext(ctx), class)
	if seg, ok := ctx.Value(segmentKey{}).(trace.Span); ok {
		telemetry.SpanFailed(seg, class)
	}
}
