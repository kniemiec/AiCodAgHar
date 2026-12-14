package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	launcherv1 "github.com/kniemiec/AiCodAgHar/api/gen/go/launcher/v1"
	"github.com/kniemiec/AiCodAgHar/internal/launcher/prompts"
	"github.com/kniemiec/AiCodAgHar/internal/logging"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
)

// errInvocationKilled is the context.Cause set on an in-flight invocation's
// context when Kill actually pre-empts it — the launcher's own way to tell
// "Kill was called" apart from any other ctx cancellation (design §6:
// RunResult.Status = "killed" specifically means this, not a generic
// "error").
var errInvocationKilled = errors.New("container-launcher: invocation killed via Kill RPC")

// stepTypeAgentStage and stepTypeDeterministicStep mirror
// internal/control-plane/executor's StepTypeAgentStage/
// StepTypeDeterministicStep constants — duplicated rather than imported,
// since this binary and the control-plane are deliberately separate
// components (design §3) that only share the wire contract
// (LaunchRequest.StepType), not Go packages.
const (
	stepTypeAgentStage        = "agent-stage"
	stepTypeDeterministicStep = "deterministic-step"
)

// vmLauncher boots one invocation's guest and reports how it went. The
// production implementation is *firecrackerLauncher (launch.go); tests
// inject a fake to exercise Launch's RPC-level bookkeeping without a real
// jailer/KVM host underneath (design §14's unit-test layer). env is
// LaunchRequest.Env, forwarded verbatim for real MMDS credential/task
// injection (design §7) — the launcher itself has no opinion on its
// contents. task and command are mutually exclusive: task is the
// already-rendered OpenHands prompt (agent-stage), command is the resolved
// fixed guest shell command (deterministic-step) — both empty for any step
// type prompts.Render/RenderCommand doesn't cover (see Launch below).
// timeoutSeconds is LaunchRequest.TimeoutSeconds, forwarded raw; resolving
// it against the launcher's own configured ceiling (design §8) is the
// implementation's job (resolveTimeout, launch.go), not this interface's.
// ctx is expected to be a context.WithCancelCause-derived context whose
// cause is set to errInvocationKilled specifically when Kill pre-empts it
// — that's how an implementation tells "killed" apart from any other
// cancellation (design §6).
type vmLauncher interface {
	Launch(ctx context.Context, invocationID string, env map[string]string, task, command string, timeoutSeconds int32) (bootOutcome, error)
}

// bootOutcome is a launch attempt's result, in RunResult.Status terms
// (including "killed", design §6), plus whatever ExtractLogs should return
// for this invocation. reachedGuest, boot and run feed the enumerated
// LaunchOutcome and its timings (observability design §7): reachedGuest is
// set once InstanceStart succeeded and the launcher started waiting on the
// guest, so an "error" before that is a boot failure and one after it a
// guest error.
type bootOutcome struct {
	exitCode             int32
	status               string
	structuredResultJSON []byte
	stdout               []byte

	reachedGuest bool
	boot, run    time.Duration
	redactions   int // secret replacements in stdout/structured result
}

// classify maps a bootOutcome onto the wire LaunchOutcome (LA-1).
func classify(o bootOutcome) launcherv1.LaunchOutcome {
	switch o.status {
	case "completed":
		return launcherv1.LaunchOutcome_LAUNCH_OUTCOME_COMPLETED
	case "timed_out":
		return launcherv1.LaunchOutcome_LAUNCH_OUTCOME_TIMEOUT
	case "killed":
		return launcherv1.LaunchOutcome_LAUNCH_OUTCOME_KILLED
	}
	if o.reachedGuest {
		return launcherv1.LaunchOutcome_LAUNCH_OUTCOME_GUEST_ERROR
	}
	return launcherv1.LaunchOutcome_LAUNCH_OUTCOME_BOOT_FAILURE
}

// outcomeLabel is the metric/log form of a LaunchOutcome ("boot_failure").
func outcomeLabel(o launcherv1.LaunchOutcome) string {
	switch o {
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_COMPLETED:
		return "completed"
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_BOOT_FAILURE:
		return "boot_failure"
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_TIMEOUT:
		return "timeout"
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_GUEST_ERROR:
		return "guest_error"
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_KILLED:
		return "killed"
	}
	return "unspecified"
}

type invocationRecord struct {
	response *launcherv1.LaunchResponse
	logs     *launcherv1.ExtractLogsResponse
}

// launcherServer implements ContainerLauncherServiceServer. Through step 6
// of the design's implementation sequence (§16): an agent-stage Launch call
// renders a real OpenHands prompt (§5) and a deterministic-step call
// resolves a real fixed guest command (§5); either way it boots one real
// jailed Firecracker microVM with that value injected via MMDS (§7) and
// waits for the guest wrapper's vsock event stream to report a completion
// record (§6). Any other/future step type prompts.Render/RenderCommand
// doesn't cover still gets step 1/2's bare boot.
//
// Launch's own gRPC call still only returns once the invocation is done
// (same as mocks/launcher-mock), but it's no longer true that "nothing is
// left in flight by the time Kill could be called": gRPC serves each RPC
// on its own goroutine, so a concurrent Kill call — from a watchdog, an
// operator, or (once the orchestrator grows one) a client-side deadline —
// can now reach a still-running Launch and actually pre-empt it (design
// §8). inFlight tracks that per-invocation cancel hook; invocations tracks
// finished ones for ExtractLogs/duplicate-Kill lookups, same as before.
type launcherServer struct {
	launcherv1.UnimplementedContainerLauncherServiceServer

	booter vmLauncher

	// failedLogDir is config.FailedLogDir; empty disables the dump.
	failedLogDir string

	// defaultTimeoutSeconds is config.DefaultTimeoutSeconds, reported back
	// as the effective timeout when a request sets none (LA-3).
	defaultTimeoutSeconds int

	// metrics is nil in tests that don't look at it (records nothing).
	metrics *telemetry.Launcher
	// waiting counts Launch calls queued for vmSlot (launcher_queue_depth).
	waiting atomic.Int64

	// vmSlot serializes VM boots: every microVM shares the one tap device,
	// guest CID and MAC (egress.DefaultConfig, launch.go), so a second
	// concurrent boot fails with EBUSY on tap0. Launch holds the slot for
	// the whole invocation; callers that fan out (coreloop.fanOut) queue
	// here instead. Waiting is cancellable by Kill.
	vmSlot chan struct{}

	mu          sync.Mutex
	invocations map[string]invocationRecord
	inFlight    map[string]context.CancelCauseFunc
}

func newLauncherServer(cfg config, mp metric.MeterProvider) *launcherServer {
	s := &launcherServer{
		booter:                newFirecrackerLauncher(cfg),
		failedLogDir:          cfg.FailedLogDir,
		defaultTimeoutSeconds: cfg.DefaultTimeoutSeconds,
		vmSlot:                make(chan struct{}, 1),
		invocations:           map[string]invocationRecord{},
		inFlight:              map[string]context.CancelCauseFunc{},
	}
	s.metrics = telemetry.NewLauncher(mp, s.waiting.Load)
	return s
}

// validInvocationID keeps InvocationId safe to embed directly into
// filesystem paths and jailer's own --id argument — it becomes part of the
// jail directory path (internal/launcher/jailer.Config.JailRoot).
var validInvocationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (s *launcherServer) Launch(ctx context.Context, req *launcherv1.LaunchRequest) (*launcherv1.LaunchResponse, error) {
	ctx = logging.WithStep(logging.WithTask(ctx, req.TaskId), req.StepId, req.InvocationId)
	// The RPC's server span (otelgrpc, a child of the calling step's span)
	// carries the same identifiers as the log lines (TR-5).
	rpcSpan := trace.SpanFromContext(ctx)
	rpcSpan.SetAttributes(attribute.String(telemetry.AttrTaskID, req.TaskId), attribute.String(telemetry.AttrStepID, req.StepId),
		attribute.String(telemetry.AttrInvocationID, req.InvocationId), attribute.String(telemetry.AttrStepType, req.StepType))
	log := slog.With("step_type", req.StepType, "payload_ref", req.PayloadRef)
	if !validInvocationID.MatchString(req.InvocationId) {
		log.WarnContext(ctx, "launch rejected: invalid invocation_id", "allowed_pattern", validInvocationID.String())
		return nil, status.Errorf(codes.InvalidArgument, "container-launcher: invalid invocation_id %q", req.InvocationId)
	}

	var task, command string
	switch req.StepType {
	case stepTypeAgentStage:
		rendered, ok, err := prompts.Render(req.PayloadRef, req.Env)
		if err != nil {
			log.ErrorContext(ctx, "launch rejected: prompt render failed", "error", err)
			return nil, status.Errorf(codes.Internal, "container-launcher: render prompt for %s: %v", req.PayloadRef, err)
		}
		if !ok {
			log.WarnContext(ctx, "launch rejected: unknown agent-stage payload_ref")
			return nil, status.Errorf(codes.InvalidArgument, "container-launcher: unknown payload_ref %q", req.PayloadRef)
		}
		task = rendered
		log.DebugContext(ctx, "prompt rendered", "prompt_bytes", len(task), logging.Sensitive(), "prompt_prefix", logging.Truncate(task, 500))
	case stepTypeDeterministicStep:
		rendered, ok := prompts.RenderCommand(req.PayloadRef)
		if !ok {
			log.WarnContext(ctx, "launch rejected: unknown deterministic-step payload_ref")
			return nil, status.Errorf(codes.InvalidArgument, "container-launcher: unknown payload_ref %q", req.PayloadRef)
		}
		command = rendered
		log.DebugContext(ctx, "command resolved", "command", command)
	default:
		log.WarnContext(ctx, "unrecognized step_type; falling back to bare boot")
	}

	killCtx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	s.inFlight[req.InvocationId] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, req.InvocationId)
		s.mu.Unlock()
		cancel(nil) // release killCtx's resources; no-op on the cause if Kill already set one
	}()

	// Non-secret clone coordinates, so "what is it trying to clone?" is
	// answerable from the log. FORGEJO_TOKEN is deliberately not included.
	log.InfoContext(ctx, "launch accepted", "env_keys", logging.Keys(req.Env), "timeout_seconds", req.TimeoutSeconds,
		"target_repo", req.Env["TARGET_REPO"], "branch", req.Env["BRANCH"], "base_branch", req.Env["BASE_BRANCH"], "forgejo_url", req.Env["FORGEJO_URL"])
	startedAt := time.Now()
	var outcome bootOutcome
	var bootErr error
	var queueWait time.Duration
	s.waiting.Add(1)
	_, queueSpan := telemetry.StartSpan(ctx, spanQueueWait)
	select {
	case s.vmSlot <- struct{}{}:
		s.waiting.Add(-1)
		queueWait = time.Since(startedAt)
		queueSpan.End()
		if queueWait > time.Second {
			log.InfoContext(ctx, "vm slot acquired", "waited", queueWait)
		}
		outcome, bootErr = s.booter.Launch(killCtx, req.InvocationId, req.Env, task, command, req.TimeoutSeconds)
		<-s.vmSlot
	case <-killCtx.Done():
		// Killed (or cancelled) while queued: no boot, no run.
		s.waiting.Add(-1)
		queueWait = time.Since(startedAt)
		outcome, bootErr = bootOutcome{status: statusForCancellation(killCtx)}, context.Cause(killCtx)
		telemetry.SpanFailed(queueSpan, outcomeLabel(classify(outcome)))
		queueSpan.End()
	}
	finishedAt := time.Now()

	launchOutcome := classify(outcome)
	rpcSpan.SetAttributes(attribute.String(telemetry.AttrOutcome, outcomeLabel(launchOutcome)))
	if bootErr != nil {
		telemetry.SpanFailed(rpcSpan, outcomeLabel(launchOutcome))
	}
	resp := &launcherv1.LaunchResponse{
		InvocationId:            req.InvocationId,
		ExitCode:                outcome.exitCode,
		Status:                  outcome.status,
		StartedAt:               timestamppb.New(startedAt),
		FinishedAt:              timestamppb.New(finishedAt),
		Outcome:                 launchOutcome,
		QueueWait:               durationpb.New(queueWait),
		Boot:                    durationpb.New(outcome.boot),
		GuestRun:                durationpb.New(outcome.run),
		EffectiveTimeoutSeconds: int32(resolveTimeout(req.TimeoutSeconds, s.defaultTimeoutSeconds) / time.Second),
	}
	s.metrics.Invocation(ctx, req.StepType, outcomeLabel(launchOutcome), queueWait, outcome.boot, outcome.run, outcome.redactions)

	s.mu.Lock()
	s.invocations[req.InvocationId] = invocationRecord{
		response: resp,
		logs: &launcherv1.ExtractLogsResponse{
			Stdout:               outcome.stdout,
			StructuredResultJson: outcome.structuredResultJSON,
		},
	}
	s.mu.Unlock()

	attrs := []any{"status", outcome.status, "outcome", outcomeLabel(launchOutcome), "exit_code", outcome.exitCode,
		"duration", finishedAt.Sub(startedAt), "queue_wait", queueWait, "boot", outcome.boot, "guest_run", outcome.run,
		"stdout_bytes", len(outcome.stdout), "structured_result_bytes", len(outcome.structuredResultJSON)}
	if bootErr != nil {
		log.ErrorContext(ctx, "launch failed", append(attrs, "error", bootErr)...)
		if len(outcome.stdout) > 0 {
			log.WarnContext(ctx, "guest event log tail", logging.Sensitive(), "tail", eventLogTail(outcome.stdout, eventLogTailBytes))
			if path, err := dumpFailedEventLog(s.failedLogDir, req.InvocationId, outcome.stdout); err != nil {
				log.WarnContext(ctx, "writing failed event log failed", "error", err)
			} else if path != "" {
				log.WarnContext(ctx, "full guest event log written", "path", path)
			}
		}
		return resp, failedLaunch(resp, fmt.Sprintf("container-launcher: launch %s: %v", req.InvocationId, bootErr))
	}
	log.InfoContext(ctx, "launch finished", attrs...)
	log.DebugContext(ctx, "structured result", logging.Sensitive(), "structured_result", logging.Truncate(string(outcome.structuredResultJSON), 2048))
	return resp, nil
}

// failedLaunch is the Internal status a failed Launch returns, carrying resp
// as an error detail: gRPC sends no response body with a non-OK status, so
// this is the only way the caller learns the outcome and timings (design §7).
// Older clients ignore the detail.
func failedLaunch(resp *launcherv1.LaunchResponse, msg string) error {
	st := status.New(codes.Internal, msg)
	if withDetail, err := st.WithDetails(resp); err == nil {
		st = withDetail
	}
	return st.Err()
}

// eventLogTailBytes is how much of a failed invocation's event log
// Launch logs. ExtractLogs still returns the whole thing, but only while
// this process runs, and the control-plane doesn't fetch logs for a launch
// that returned an error, so the log line is often the only copy.
const eventLogTailBytes = 4096

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// eventLogTail returns the last n bytes of an (already redacted) event log
// with ANSI color codes stripped. OpenHands' rich console output is full
// of them, and they make the log line unreadable.
func eventLogTail(stdout []byte, n int) string {
	clean := ansiEscape.ReplaceAll(stdout, nil)
	if len(clean) > n {
		clean = clean[len(clean)-n:]
	}
	return string(clean)
}

// dumpFailedEventLog writes the whole (already redacted) event log of a
// failed invocation to <dir>/<invocationID>-<UTC timestamp>.log, ANSI
// stripped, mode 0600. The timestamp keeps a resumed step's repeat failure
// (same invocation ID) from overwriting the first one's log, and the file
// is always freshly created so its mode is always 0600. Nothing prunes the
// directory. It returns "" with no error when dir is empty (feature off).
// The invocation ID is already validated (validInvocationID), so it is
// safe as a file name.
func dumpFailedEventLog(dir, invocationID string, stdout []byte) (string, error) {
	if dir == "" {
		return "", nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, invocationID+"-"+time.Now().UTC().Format("20060102T150405.000000000Z")+".log")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(ansiEscape.ReplaceAll(stdout, nil)); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

func (s *launcherServer) Kill(ctx context.Context, req *launcherv1.KillRequest) (*launcherv1.KillResponse, error) {
	ctx = logging.WithStep(ctx, "", req.InvocationId)
	s.mu.Lock()
	cancel, inFlight := s.inFlight[req.InvocationId]
	_, completed := s.invocations[req.InvocationId]
	s.mu.Unlock()

	if !inFlight && !completed {
		return nil, status.Errorf(codes.NotFound, "container-launcher: unknown invocation %q", req.InvocationId)
	}
	if !inFlight {
		// Known, but already finished by the time Kill arrived — nothing
		// left to pre-empt. Not an error: this is a legitimate race, not a
		// caller mistake.
		slog.InfoContext(ctx, "kill requested for already-finished invocation")
		return &launcherv1.KillResponse{Killed: false}, nil
	}

	slog.InfoContext(ctx, "killing in-flight invocation")
	cancel(errInvocationKilled)
	return &launcherv1.KillResponse{Killed: true}, nil
}

func (s *launcherServer) ExtractLogs(ctx context.Context, req *launcherv1.ExtractLogsRequest) (*launcherv1.ExtractLogsResponse, error) {
	s.mu.Lock()
	rec, ok := s.invocations[req.InvocationId]
	s.mu.Unlock()
	if !ok {
		return nil, status.Errorf(codes.NotFound, "container-launcher: unknown invocation %q", req.InvocationId)
	}
	return rec.logs, nil
}
