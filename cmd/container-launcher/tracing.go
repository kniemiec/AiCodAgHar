package main

import (
	"context"

	"go.opentelemetry.io/otel/trace"

	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
)

// Launch-stage span names (design §10, TR-3). They are siblings under the
// Launch RPC's server span, in this order; result_extract covers the
// fail-closed outcome mapping and redaction after the guest finished.
const (
	spanQueueWait     = "launcher.queue_wait"
	spanJailSetup     = "launcher.jail_setup"
	spanImageStage    = "launcher.image_stage"
	spanVMBoot        = "launcher.vm_boot"
	spanGuestRun      = "launcher.guest_run"
	spanResultExtract = "launcher.result_extract"
)

// stageSpans runs one span at a time over a sequence of launch stages: next
// ends the current stage's span and starts the following one, so the boot
// code marks a boundary with one call instead of pairing Start/End on every
// early return. All spans are children of the ctx it was built from.
type stageSpans struct {
	parent context.Context
	cur    trace.Span
}

type stageSpansKey struct{}

// withStageSpans attaches a new stageSpans to ctx, so the wait helpers deeper
// in the call can mark the result_extract boundary.
func withStageSpans(ctx context.Context) (context.Context, *stageSpans) {
	s := &stageSpans{parent: ctx}
	return context.WithValue(ctx, stageSpansKey{}, s), s
}

// stageSpansFrom returns ctx's stageSpans; nil (a no-op) if there is none.
func stageSpansFrom(ctx context.Context) *stageSpans {
	s, _ := ctx.Value(stageSpansKey{}).(*stageSpans)
	return s
}

func (s *stageSpans) next(name string) {
	if s == nil {
		return
	}
	if s.cur != nil {
		s.cur.End()
	}
	_, s.cur = telemetry.StartSpan(s.parent, name)
}

// end ends the current stage, marking it failed with outcome (the launch
// outcome label, e.g. "boot_failure") when err is set.
func (s *stageSpans) end(outcome string, err error) {
	if s == nil || s.cur == nil {
		return
	}
	if err != nil {
		telemetry.SpanFailed(s.cur, outcome)
	}
	s.cur.End()
	s.cur = nil
}
