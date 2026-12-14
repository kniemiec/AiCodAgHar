package launcherclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/kniemiec/AiCodAgHar/internal/logging"

	launcherv1 "github.com/kniemiec/AiCodAgHar/api/gen/go/launcher/v1"
)

// Client is ContainerLauncher's production implementation: a gRPC + mTLS
// client over api/proto/launcher/v1/launcher.proto.
type Client struct {
	conn *grpc.ClientConn
	rpc  launcherv1.ContainerLauncherServiceClient
}

// TLSConfig names the dev-CA-issued client identity used to dial the
// launcher (launcher-mock in this plan; the real ADR-10 launcher later).
type TLSConfig struct {
	CACertPath     string
	ClientCertPath string
	ClientKeyPath  string
}

// NewClient dials a ContainerLauncher server at addr (host:port) over mTLS.
func NewClient(addr string, tlsCfg TLSConfig) (*Client, error) {
	creds, err := clientTLSCredentials(tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("launcherclient: TLS setup: %w", err)
	}

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds), grpc.WithUnaryInterceptor(logUnaryCall),
		grpc.WithStatsHandler(NewTracingHandler()))
	if err != nil {
		return nil, fmt.Errorf("launcherclient: dial %s: %w", addr, err)
	}
	return &Client{conn: conn, rpc: launcherv1.NewContainerLauncherServiceClient(conn)}, nil
}

// NewTracingHandler is the client-side gRPC stats handler: a client span per
// RPC and W3C Trace Context in the request metadata, so the launcher's
// server span is a child of the calling step (design §10, TR-2). Exported
// for tests that dial over bufconn.
func NewTracingHandler() stats.Handler {
	return otelgrpc.NewClientHandler()
}

// logUnaryCall logs every launcher RPC with its gRPC status code. A
// non-OK code logs at warn with the server's message, so a rejection like
// InvalidArgument is visible here even when no caller logs the error.
func logUnaryCall(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	start := time.Now()
	if r, ok := req.(interface{ GetInvocationId() string }); ok && r.GetInvocationId() != "" {
		ctx = logging.WithStep(ctx, "", r.GetInvocationId())
	}
	slog.DebugContext(ctx, "launcher rpc start", "method", method)
	err := invoker(ctx, method, req, reply, cc, opts...)
	st := status.Convert(err)
	attrs := []any{"method", method, "code", st.Code().String(), "duration", time.Since(start)}
	if st.Code() != codes.OK {
		slog.WarnContext(ctx, "launcher rpc failed", append(attrs, "message", st.Message())...)
	} else {
		slog.DebugContext(ctx, "launcher rpc done", attrs...)
	}
	return err
}

// Close releases the underlying gRPC connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

func clientTLSCredentials(cfg TLSConfig) (credentials.TransportCredentials, error) {
	cert, err := tls.LoadX509KeyPair(cfg.ClientCertPath, cfg.ClientKeyPath)
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(cfg.CACertPath)
	if err != nil {
		return nil, err
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("failed to parse CA certificate at %s", cfg.CACertPath)
	}
	return credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      caPool,
	}), nil
}

func (c *Client) Launch(ctx context.Context, req LaunchRequest) (RunResult, error) {
	resp, err := c.rpc.Launch(ctx, &launcherv1.LaunchRequest{
		InvocationId:   req.InvocationID,
		TaskId:         req.TaskID,
		StepType:       req.StepType,
		StepId:         req.StepID,
		PayloadRef:     req.PayloadRef,
		Env:            req.Env,
		TimeoutSeconds: req.TimeoutSeconds,
		GrantedScopes:  req.GrantedScopes,
	})
	if err != nil {
		wrapped := fmt.Errorf("launcherclient: launch %s: %w", req.InvocationID, err)
		// A current launcher attaches its LaunchResponse to a failed Launch
		// (design §7); an older one doesn't, and callers fall back to the
		// gRPC code alone.
		for _, d := range status.Convert(err).Details() {
			if detail, ok := d.(*launcherv1.LaunchResponse); ok {
				result := runResultFrom(detail)
				return result, &LaunchError{Result: result, Outcome: result.Outcome, Err: wrapped}
			}
		}
		return RunResult{}, wrapped
	}
	return runResultFrom(resp), nil
}

// runResultFrom converts the wire response.
func runResultFrom(resp *launcherv1.LaunchResponse) RunResult {
	result := RunResult{
		InvocationID:     resp.InvocationId,
		ExitCode:         resp.ExitCode,
		Status:           resp.Status,
		Outcome:          outcomeName(resp.Outcome),
		QueueWait:        resp.QueueWait.AsDuration(),
		Boot:             resp.Boot.AsDuration(),
		GuestRun:         resp.GuestRun.AsDuration(),
		EffectiveTimeout: time.Duration(resp.EffectiveTimeoutSeconds) * time.Second,
	}
	if resp.StartedAt != nil {
		result.StartedAt = resp.StartedAt.AsTime()
	}
	if resp.FinishedAt != nil {
		result.FinishedAt = resp.FinishedAt.AsTime()
	}
	return result
}

// outcomeName maps the wire enum to RunResult.Outcome; UNSPECIFIED (an older
// server) is "".
func outcomeName(o launcherv1.LaunchOutcome) string {
	switch o {
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_COMPLETED:
		return OutcomeCompleted
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_BOOT_FAILURE:
		return OutcomeBootFailure
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_TIMEOUT:
		return OutcomeTimeout
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_GUEST_ERROR:
		return OutcomeGuestError
	case launcherv1.LaunchOutcome_LAUNCH_OUTCOME_KILLED:
		return OutcomeKilled
	}
	return ""
}

func (c *Client) Kill(ctx context.Context, invocationID string) error {
	_, err := c.rpc.Kill(ctx, &launcherv1.KillRequest{InvocationId: invocationID})
	if err != nil {
		return fmt.Errorf("launcherclient: kill %s: %w", invocationID, err)
	}
	return nil
}

func (c *Client) ExtractLogs(ctx context.Context, invocationID string) (LogBundle, error) {
	resp, err := c.rpc.ExtractLogs(ctx, &launcherv1.ExtractLogsRequest{InvocationId: invocationID})
	if err != nil {
		return LogBundle{}, fmt.Errorf("launcherclient: extract logs %s: %w", invocationID, err)
	}
	return LogBundle{
		Stdout:               resp.Stdout,
		Stderr:               resp.Stderr,
		StructuredResultJSON: resp.StructuredResultJson,
	}, nil
}
