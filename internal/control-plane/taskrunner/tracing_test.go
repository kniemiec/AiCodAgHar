package taskrunner_test

import (
	"context"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/kniemiec/AiCodAgHar/internal/control-plane/approval"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/clients/policyclient"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/coreloop"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/domain"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/fakes"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/taskrunner"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry/telemetrytest"
)

// requestSpan stands in for the otelhttp server span of the request that
// starts a task.
func requestSpan(spans *telemetrytest.Spans) (context.Context, trace.Span) {
	return spans.Provider.Tracer("test").Start(context.Background(), "HTTP POST", trace.WithSpanKind(trace.SpanKindServer))
}

// parentOf finds the ended span whose span ID is child's parent.
func parentOf(t *testing.T, spans *telemetrytest.Spans, child sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	t.Helper()
	for _, s := range spans.Ended() {
		if s.SpanContext().SpanID() == child.Parent().SpanID() {
			return s
		}
	}
	t.Fatalf("parent of %q span not found", child.Name())
	return nil
}

func linkKinds(span sdktrace.ReadOnlySpan) map[string]trace.SpanContext {
	out := map[string]trace.SpanContext{}
	for _, l := range span.Links() {
		for _, kv := range l.Attributes {
			if kv.Key == "link.kind" {
				out[kv.Value.AsString()] = l.SpanContext
			}
		}
	}
	return out
}

// TestTracing_SpanTree is TR-1/TR-5 at the runner level: one task is one
// trace of task.segment → round → phase → step, each span carrying the
// LG-2 identifiers; the segment starts its own trace and links to the
// request that started it (LG-8); every event the task writes carries the
// trace/span IDs of the span it was written in.
func TestTracing_SpanTree(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	e := newEnv(agentStep("implement", policyclient.PhaseGenerate), agentStep("review", policyclient.PhaseReview))
	r := e.runner()

	reqCtx, req := requestSpan(spans)
	_, done, err := r.Start(reqCtx, domain.Task{ID: "task-1", TargetRepo: "acme/widgets"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	req.End()
	if res := <-done; res.Outcome != coreloop.OutcomeStopSuccess {
		t.Fatalf("outcome = %v (%v)", res.Outcome, res.Err)
	}

	seg := spans.WaitFor(t, "task.segment", 1)[0]
	if got := telemetrytest.Attrs(seg); got[telemetry.AttrTaskID] != "task-1" || got[telemetry.AttrSegmentKind] != "start" {
		t.Fatalf("segment attributes = %v", got)
	}
	traceID := seg.SpanContext().TraceID()
	if traceID == req.SpanContext().TraceID() || seg.Parent().IsValid() {
		t.Fatal("segment span must start a new trace, not join the request's")
	}
	if l := linkKinds(seg); l["request"].SpanID() != req.SpanContext().SpanID() {
		t.Fatalf("segment links = %v, want a request link to %s", l, req.SpanContext().SpanID())
	}

	rounds := spans.Named("round")
	if len(rounds) != 1 || parentOf(t, spans, rounds[0]).Name() != "task.segment" || telemetrytest.Attr(rounds[0], telemetry.AttrRound) != "1" {
		t.Fatalf("want one round span under the segment, got %d", len(rounds))
	}
	if got := telemetrytest.Attr(rounds[0], telemetry.AttrOutcome); got != string(coreloop.OutcomeStopSuccess) {
		t.Fatalf("round outcome attribute = %q", got)
	}
	phases := map[string]bool{}
	for _, p := range spans.Named("phase") {
		if parentOf(t, spans, p).Name() != "round" {
			t.Fatalf("phase %s not under round", telemetrytest.Attr(p, telemetry.AttrPhase))
		}
		phases[telemetrytest.Attr(p, telemetry.AttrPhase)] = true
	}
	if !phases["generate"] || !phases["review"] {
		t.Fatalf("phase spans = %v", phases)
	}
	steps := spans.Named("step")
	if len(steps) != 2 {
		t.Fatalf("want 2 step spans, got %d", len(steps))
	}
	for _, s := range steps {
		a := telemetrytest.Attrs(s)
		if parentOf(t, spans, s).Name() != "phase" || a[telemetry.AttrStepID] == "" || a[telemetry.AttrInvocationID] == "" ||
			a[telemetry.AttrStepType] == "" || a[telemetry.AttrTaskID] != "task-1" || a[telemetry.AttrRound] != "1" {
			t.Fatalf("step span attributes = %v", a)
		}
	}
	for _, s := range append(append(rounds, steps...), spans.Named("phase")...) {
		if s.SpanContext().TraceID() != traceID {
			t.Fatalf("%s span is in another trace", s.Name())
		}
	}

	// Events → spans (design §10): task.accepted was written in the request,
	// everything after in the task's own trace.
	for _, ev := range e.store.Events("task-1") {
		want := traceID.String()
		if ev.Type == domain.EventTaskAccepted {
			want = req.SpanContext().TraceID().String()
			if ev.Payload["request_trace_id"] != want {
				t.Fatalf("task.accepted request_trace_id = %v, want %s", ev.Payload["request_trace_id"], want)
			}
		}
		if ev.TraceID != want || ev.SpanID == "" {
			t.Fatalf("%s event trace = %q/%q, want trace %s", ev.Type, ev.TraceID, ev.SpanID, want)
		}
	}
}

// TestTracing_ApprovalPauseSplitsSegments is TR-4: the segment that reaches
// waiting_approval ends there; Resume starts a new trace whose segment links
// to the last span of the paused one (via the task's latest event) and to
// the webhook request, so no span is open across the approval wait.
func TestTracing_ApprovalPauseSplitsSegments(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	store := &fakes.FakeTaskStore{}
	deps := newDeps(&fakes.FakeContainerLauncher{}, approvePhasePolicy(), store, &fakes.FakeAuditWriter{})
	deps.Coreloop.IssueOpener = &fakes.FakeGitHostClient{}
	deps.Coreloop.Approval = &approval.RealApprovalVerifier{Reader: taskrunner.NewTaskApprovalReader(store)}
	r := taskrunner.NewRunner(deps)
	ctx := context.Background()

	_, done, err := r.Start(ctx, domain.Task{ID: "task-1", TargetRepo: "acme/widgets"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res := <-done; res.Outcome != coreloop.OutcomeWaitingApproval {
		t.Fatalf("outcome = %v", res.Outcome)
	}
	first := spans.WaitFor(t, "task.segment", 1)[0]
	var requested domain.TaskEvent
	for _, ev := range store.Events("task-1") {
		if ev.Type == domain.EventApprovalRequested {
			requested = ev
		}
	}
	if requested.TraceID != first.SpanContext().TraceID().String() {
		t.Fatalf("approval.requested trace %q is not the first segment's", requested.TraceID)
	}

	// As in the webhook handler: RecordApproval runs inside the webhook
	// request's span, so approval.granted is in the webhook's trace.
	webhookCtx, webhook := requestSpan(spans)
	if err := r.RecordApproval(webhookCtx, "task-1", "alice", "labeled"); err != nil {
		t.Fatalf("RecordApproval: %v", err)
	}
	webhook.End()
	resumeCtx := telemetry.WithRequestLink(context.Background(), trace.SpanContextFromContext(webhookCtx))
	if res, err := r.Resume(resumeCtx, "task-1"); err != nil || res.Outcome != coreloop.OutcomeStopSuccess {
		t.Fatalf("Resume = %v, %v", res.Outcome, err)
	}

	segs := spans.WaitFor(t, "task.segment", 2)
	second := segs[1]
	if telemetrytest.Attr(second, telemetry.AttrSegmentKind) != "resume" {
		t.Fatalf("second segment kind = %q", telemetrytest.Attr(second, telemetry.AttrSegmentKind))
	}
	if second.SpanContext().TraceID() == first.SpanContext().TraceID() {
		t.Fatal("resumed work must start a new trace")
	}
	if first.EndTime().After(second.StartTime()) {
		t.Fatal("first segment was still open when the resumed one started")
	}
	links := linkKinds(second)
	// The latest event before Resume is approval.granted, in the webhook's
	// trace; the newest one outside it is approval.requested, the paused
	// segment's last.
	if prev := links["previous_segment"]; prev.TraceID().String() != requested.TraceID || prev.SpanID().String() != requested.SpanID {
		t.Fatalf("previous_segment link = %v, want %s/%s", prev, requested.TraceID, requested.SpanID)
	}
	if links["request"].SpanID() != webhook.SpanContext().SpanID() {
		t.Fatalf("request link = %v", links["request"])
	}
}

// TestTracing_FailureMarksSpans is TR-5 for failures: the round and segment
// spans of a failed task carry error.class and status Error; an operator
// retry is a new "retry" segment linked to the admin request and the failed
// segment.
func TestTracing_FailureMarksSpans(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	fail := true
	e := newEnv(agentStep("review", ""))
	e.policy.EvaluateFunc = func(context.Context, policyclient.PolicyRequest) (policyclient.PolicyDecision, error) {
		if fail {
			return policyclient.PolicyDecision{}, errBoom
		}
		return policyclient.PolicyDecision{Decision: "allow", ResolvedSteps: []policyclient.ResolvedStep{agentStep("review", "")}}, nil
	}
	r := e.runner()
	if res := e.start(t, r); res.Err == nil {
		t.Fatal("expected the first run to fail")
	}

	seg := spans.WaitFor(t, "task.segment", 1)[0]
	round := spans.Named("round")[0]
	for _, s := range []sdktrace.ReadOnlySpan{seg, round} {
		if s.Status().Code.String() != "Error" || telemetrytest.Attr(s, telemetry.AttrErrorClass) != "dependency" {
			t.Fatalf("%s span status=%v error.class=%q", s.Name(), s.Status(), telemetrytest.Attr(s, telemetry.AttrErrorClass))
		}
		if s.Status().Description != "dependency" {
			t.Fatalf("%s span status description %q must be the class, not error text", s.Name(), s.Status().Description)
		}
	}

	fail = false
	adminCtx, admin := requestSpan(spans)
	if res, err := r.Retry(adminCtx, "task-1", "alice", "127.0.0.1:1"); err != nil || res.Outcome != coreloop.OutcomeStopSuccess {
		t.Fatalf("Retry = %v, %v", res.Outcome, err)
	}
	admin.End()
	retry := spans.WaitFor(t, "task.segment", 2)[1]
	links := linkKinds(retry)
	if telemetrytest.Attr(retry, telemetry.AttrSegmentKind) != "retry" || links["request"].SpanID() != admin.SpanContext().SpanID() {
		t.Fatalf("retry segment kind=%q links=%v", telemetrytest.Attr(retry, telemetry.AttrSegmentKind), links)
	}
	// task.retried is written in the admin request's trace, so the previous
	// segment's last span is task.failed's (the failed segment's).
	failed := lastEvent(e.store.Events("task-1"), domain.EventTaskFailed)
	if prev := links["previous_segment"]; prev.TraceID() != seg.SpanContext().TraceID() || prev.SpanID().String() != failed.SpanID {
		t.Fatalf("previous_segment link = %v, want task.failed's span %s in the failed segment's trace", prev, failed.SpanID)
	}
	if retry.Status().Code.String() == "Error" {
		t.Fatal("successful retry segment marked failed")
	}
}
