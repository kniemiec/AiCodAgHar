package main

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/trace"

	launcherv1 "github.com/kniemiec/AiCodAgHar/api/gen/go/launcher/v1"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry/telemetrytest"
)

// rpcSpan stands in for otelgrpc's server span around Launch.
func rpcSpan(spans *telemetrytest.Spans) (context.Context, trace.Span) {
	return spans.Provider.Tracer("test").Start(context.Background(), "launcher.v1.ContainerLauncherService/Launch", trace.WithSpanKind(trace.SpanKindServer))
}

// TestLaunch_ServerSpan is TR-3/TR-5 at the RPC level: queue wait is its own
// child span, and the RPC span carries the request's identifiers and the
// launch outcome — marked failed with that outcome on a failed launch.
func TestLaunch_ServerSpan(t *testing.T) {
	cases := []struct {
		name    string
		booter  *fakeBooter
		outcome string
		failed  bool
	}{
		{"completed", &fakeBooter{outcome: bootOutcome{status: "completed", reachedGuest: true}}, "completed", false},
		{"boot failure", &fakeBooter{outcome: bootOutcome{status: "error"}, err: errors.New("jailer died")}, "boot_failure", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spans := telemetrytest.InstallSpans(t)
			srv := newTestServer(tc.booter)
			ctx, rpc := rpcSpan(spans)
			_, _ = srv.Launch(ctx, &launcherv1.LaunchRequest{TaskId: "task-1", StepId: "review", InvocationId: "inv-1"})
			rpc.End()

			got := spans.Named("launcher.v1.ContainerLauncherService/Launch")[0]
			a := telemetrytest.Attrs(got)
			if a[telemetry.AttrTaskID] != "task-1" || a[telemetry.AttrStepID] != "review" || a[telemetry.AttrInvocationID] != "inv-1" || a[telemetry.AttrOutcome] != tc.outcome {
				t.Fatalf("rpc span attributes = %v", a)
			}
			if failed := got.Status().Code.String() == "Error"; failed != tc.failed || (tc.failed && a[telemetry.AttrErrorClass] != tc.outcome) {
				t.Fatalf("rpc span status = %v, error.class = %q", got.Status(), a[telemetry.AttrErrorClass])
			}
			queue := spans.Named(spanQueueWait)
			if len(queue) != 1 || queue[0].Parent().SpanID() != rpc.SpanContext().SpanID() {
				t.Fatalf("want one queue_wait span under the rpc span, got %d", len(queue))
			}
		})
	}
}

// TestLaunch_KilledWhileQueuedMarksQueueSpan: a Kill that pre-empts a queued
// invocation fails the queue_wait span with the killed outcome.
func TestLaunch_KilledWhileQueuedMarksQueueSpan(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	srv := newTestServer(&fakeBooter{})
	srv.vmSlot <- struct{}{} // slot busy: the next Launch queues
	ctx, rpc := rpcSpan(spans)
	defer rpc.End()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = srv.Launch(ctx, &launcherv1.LaunchRequest{InvocationId: "inv-q"})
	}()
	for {
		srv.mu.Lock()
		cancel, ok := srv.inFlight["inv-q"]
		srv.mu.Unlock()
		if ok {
			cancel(errInvocationKilled)
			break
		}
	}
	<-done

	q := spans.Named(spanQueueWait)
	if len(q) != 1 || q[0].Status().Code.String() != "Error" || telemetrytest.Attr(q[0], telemetry.AttrErrorClass) != "killed" {
		t.Fatalf("queue_wait spans = %d, status %v", len(q), q)
	}
}

// TestStageSpans is the TR-3 stage sequence: each next ends the previous
// stage, all stages are siblings under the launch's span, the wait helpers
// reach the same sequence through ctx, and only the stage open at a failed
// return is marked failed.
func TestStageSpans(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	parentCtx, parent := spans.Provider.Tracer("test").Start(context.Background(), "launch")
	ctx, seq := withStageSpans(parentCtx)
	seq.next(spanJailSetup)
	seq.next(spanImageStage)
	seq.next(spanVMBoot)
	seq.next(spanGuestRun)
	stageSpansFrom(ctx).next(spanResultExtract)
	seq.end("guest_error", errors.New("no result"))
	parent.End()

	want := []string{spanJailSetup, spanImageStage, spanVMBoot, spanGuestRun, spanResultExtract}
	var got []string
	for _, s := range spans.Ended() {
		if s.Name() == "launch" {
			continue
		}
		got = append(got, s.Name())
		if s.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Fatalf("%s is not a child of the launch span", s.Name())
		}
		failed := s.Status().Code.String() == "Error"
		if failed != (s.Name() == spanResultExtract) {
			t.Fatalf("%s failed=%v", s.Name(), failed)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("stages = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stages = %v, want %v", got, want)
		}
	}

	// No sequence on ctx (a test calling a wait helper directly): a no-op.
	stageSpansFrom(context.Background()).next(spanResultExtract)
}

// TestFirecrackerLaunch_EarlyFailureEndsJailSetupSpan runs the real Launch
// far enough to fail on an invalid jail config (no KVM needed): the
// jail_setup span is ended and marked as a boot failure.
func TestFirecrackerLaunch_EarlyFailureEndsJailSetupSpan(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	l := newFirecrackerLauncher(config{})
	if _, err := l.Launch(context.Background(), "inv-1", nil, "", "", 0); err == nil {
		t.Fatal("expected the empty jail config to be rejected")
	}
	got := spans.Named(spanJailSetup)
	if len(got) != 1 || telemetrytest.Attr(got[0], telemetry.AttrErrorClass) != "boot_failure" {
		t.Fatalf("jail_setup spans = %d", len(got))
	}
	if n := len(spans.Ended()); n != 1 {
		t.Fatalf("want only the jail_setup span, got %d spans", n)
	}
}
