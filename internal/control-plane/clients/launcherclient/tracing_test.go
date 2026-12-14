package launcherclient

import (
	"context"
	"net"
	"testing"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	launcherv1 "github.com/kniemiec/AiCodAgHar/api/gen/go/launcher/v1"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry/telemetrytest"
)

// traceStub records the span context each Launch arrives with.
type traceStub struct {
	launcherv1.UnimplementedContainerLauncherServiceServer
	seen chan trace.SpanContext
}

func (s traceStub) Launch(ctx context.Context, req *launcherv1.LaunchRequest) (*launcherv1.LaunchResponse, error) {
	s.seen <- trace.SpanContextFromContext(ctx)
	return &launcherv1.LaunchResponse{InvocationId: req.InvocationId, Status: "completed"}, nil
}

// TestLaunch_PropagatesTraceContext is TR-2 over gRPC: with the client
// handler NewClient installs and the server handler both launcher binaries
// install, the launcher's server span is a child of the client span, which
// is a child of the calling step's span — one trace across the hop.
func TestLaunch_PropagatesTraceContext(t *testing.T) {
	spans := telemetrytest.InstallSpans(t)
	stub := traceStub{seen: make(chan trace.SpanContext, 1)}

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.StatsHandler(otelgrpc.NewServerHandler()))
	launcherv1.RegisterContainerLauncherServiceServer(srv, stub)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStatsHandler(NewTracingHandler()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	c := &Client{conn: conn, rpc: launcherv1.NewContainerLauncherServiceClient(conn)}

	ctx, step := spans.Provider.Tracer("test").Start(context.Background(), "step")
	if _, err := c.Launch(ctx, LaunchRequest{InvocationID: "inv-1"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	step.End()

	server := <-stub.seen
	if !server.IsValid() || server.TraceID() != step.SpanContext().TraceID() {
		t.Fatalf("server span context %v is not in the step's trace %s", server, step.SpanContext().TraceID())
	}
	var client, serverSpan trace.SpanContext
	var clientParent, serverParent trace.SpanID
	for _, s := range spans.Ended() {
		switch s.SpanKind() {
		case trace.SpanKindClient:
			client, clientParent = s.SpanContext(), s.Parent().SpanID()
		case trace.SpanKindServer:
			serverSpan, serverParent = s.SpanContext(), s.Parent().SpanID()
		}
	}
	if clientParent != step.SpanContext().SpanID() {
		t.Fatal("client span is not a child of the step span")
	}
	if serverSpan.SpanID() != server.SpanID() || serverParent != client.SpanID() {
		t.Fatal("server span is not a child of the client span")
	}
}
