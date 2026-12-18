// Package instrumented decorates the control-plane's dependency clients
// with request metrics (MT-13) and, for the PDP, secrets issuer, Git host and
// launcher, a client span per call (design §10, TR-1): every call is timed
// and counted in harness_dependency_requests_total / _duration_seconds with
// its dependency and method. The decorators change nothing else — errors
// pass through unwrapped, because failure classes are assigned at the call
// sites (coreloop, executor, taskrunner) where the §2 table's context is
// known. A failed call's span is marked with class "dependency".
package instrumented

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/status"

	"github.com/kniemiec/AiCodAgHar/internal/clients/gitclient"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/audit"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/clients/launcherclient"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/clients/policyclient"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/clients/secretsclient"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/failure"
	"github.com/kniemiec/AiCodAgHar/internal/telemetry"
)

// record times one call that started at start.
func record(ctx context.Context, m *telemetry.ControlPlane, dep, method string, start time.Time, err error) {
	m.DependencyCall(ctx, dep, method, "", time.Since(start), err)
}

// startSpan starts a client span for one dependency call.
func startSpan(ctx context.Context, name, dep, method string) (context.Context, trace.Span) {
	return telemetry.StartSpan(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String(telemetry.AttrDependency, dep), attribute.String(telemetry.AttrMethod, method)))
}

// endSpan ends a dependency span, marking it failed when err is set.
func endSpan(span trace.Span, err error) {
	if err != nil {
		telemetry.SpanFailed(span, string(failure.ClassDependency))
	}
	span.End()
}

// Policy decorates a PolicyClient.
type Policy struct {
	Next    policyclient.PolicyClient
	Metrics *telemetry.ControlPlane
}

func (p Policy) Evaluate(ctx context.Context, req policyclient.PolicyRequest) (policyclient.PolicyDecision, error) {
	ctx, span := startSpan(ctx, "pdp.evaluate", failure.DepPDP, "Evaluate")
	start := time.Now()
	d, err := p.Next.Evaluate(ctx, req)
	record(ctx, p.Metrics, failure.DepPDP, "Evaluate", start, err)
	endSpan(span, err)
	return d, err
}

// Secrets decorates a SecretsClient.
type Secrets struct {
	Next    secretsclient.SecretsClient
	Metrics *telemetry.ControlPlane
}

func (s Secrets) IssueCredential(ctx context.Context, req secretsclient.CredentialRequest) (secretsclient.Credential, error) {
	ctx, span := startSpan(ctx, "secrets.issue", failure.DepSecretsIssuer, "IssueCredential")
	start := time.Now()
	c, err := s.Next.IssueCredential(ctx, req)
	record(ctx, s.Metrics, failure.DepSecretsIssuer, "IssueCredential", start, err)
	endSpan(span, err)
	return c, err
}

func (s Secrets) RevokeCredential(ctx context.Context, credentialID string) error {
	ctx, span := startSpan(ctx, "secrets.revoke", failure.DepSecretsIssuer, "RevokeCredential")
	start := time.Now()
	err := s.Next.RevokeCredential(ctx, credentialID)
	record(ctx, s.Metrics, failure.DepSecretsIssuer, "RevokeCredential", start, err)
	endSpan(span, err)
	return err
}

func (s Secrets) GetWebhookSecret(ctx context.Context, targetRepo string) (string, error) {
	ctx, span := startSpan(ctx, "secrets.get_webhook_secret", failure.DepSecretsIssuer, "GetWebhookSecret")
	start := time.Now()
	v, err := s.Next.GetWebhookSecret(ctx, targetRepo)
	record(ctx, s.Metrics, failure.DepSecretsIssuer, "GetWebhookSecret", start, err)
	endSpan(span, err)
	return v, err
}

// Launcher decorates a ContainerLauncher, recording the gRPC code as well.
type Launcher struct {
	Next    launcherclient.ContainerLauncher
	Metrics *telemetry.ControlPlane
}

func (l Launcher) record(ctx context.Context, method string, start time.Time, err error) {
	l.Metrics.DependencyCall(ctx, failure.DepLauncher, method, status.Code(err).String(), time.Since(start), err)
}

func (l Launcher) Launch(ctx context.Context, req launcherclient.LaunchRequest) (launcherclient.RunResult, error) {
	ctx, span := startSpan(ctx, "launcher.launch", failure.DepLauncher, "Launch")
	start := time.Now()
	r, err := l.Next.Launch(ctx, req)
	l.record(ctx, "Launch", start, err)
	endSpan(span, err)
	return r, err
}

func (l Launcher) Kill(ctx context.Context, invocationID string) error {
	ctx, span := startSpan(ctx, "launcher.kill", failure.DepLauncher, "Kill")
	start := time.Now()
	err := l.Next.Kill(ctx, invocationID)
	l.record(ctx, "Kill", start, err)
	endSpan(span, err)
	return err
}

func (l Launcher) ExtractLogs(ctx context.Context, invocationID string) (launcherclient.LogBundle, error) {
	ctx, span := startSpan(ctx, "launcher.extract_logs", failure.DepLauncher, "ExtractLogs")
	start := time.Now()
	b, err := l.Next.ExtractLogs(ctx, invocationID)
	l.record(ctx, "ExtractLogs", start, err)
	endSpan(span, err)
	return b, err
}

// Audit decorates an AuditWriter (dependency "postgres").
type Audit struct {
	Next    audit.AuditWriter
	Metrics *telemetry.ControlPlane
}

func (a Audit) WriteInvocationRecord(ctx context.Context, rec audit.InvocationAuditRecord) error {
	start := time.Now()
	err := a.Next.WriteInvocationRecord(ctx, rec)
	record(ctx, a.Metrics, failure.DepPostgres, "audit.WriteInvocationRecord", start, err)
	return err
}

func (a Audit) GetTaskChain(ctx context.Context, taskID string) ([]audit.InvocationAuditRecord, error) {
	start := time.Now()
	recs, err := a.Next.GetTaskChain(ctx, taskID)
	record(ctx, a.Metrics, failure.DepPostgres, "audit.GetTaskChain", start, err)
	return recs, err
}

// Git decorates a GitHostClient (dependency "git_host").
type Git struct {
	Next    gitclient.GitHostClient
	Metrics *telemetry.ControlPlane
}

func (g Git) rec(ctx context.Context, method string, start time.Time, err error) {
	record(ctx, g.Metrics, failure.DepGitHost, method, start, err)
}

func (g Git) GetFileContents(ctx context.Context, repo gitclient.RepoRef, path, ref string) ([]byte, error) {
	ctx, span := startSpan(ctx, "git.get_file_contents", failure.DepGitHost, "GetFileContents")
	start := time.Now()
	b, err := g.Next.GetFileContents(ctx, repo, path, ref)
	g.rec(ctx, "GetFileContents", start, err)
	endSpan(span, err)
	return b, err
}

func (g Git) CreateOrReuseBranch(ctx context.Context, repo gitclient.RepoRef, branch, base string) (gitclient.Branch, error) {
	ctx, span := startSpan(ctx, "git.create_or_reuse_branch", failure.DepGitHost, "CreateOrReuseBranch")
	start := time.Now()
	b, err := g.Next.CreateOrReuseBranch(ctx, repo, branch, base)
	g.rec(ctx, "CreateOrReuseBranch", start, err)
	endSpan(span, err)
	return b, err
}

func (g Git) CreateOrUpdatePR(ctx context.Context, repo gitclient.RepoRef, branch, base, title, body string) (gitclient.PullRequest, error) {
	ctx, span := startSpan(ctx, "git.create_or_update_pr", failure.DepGitHost, "CreateOrUpdatePR")
	start := time.Now()
	pr, err := g.Next.CreateOrUpdatePR(ctx, repo, branch, base, title, body)
	g.rec(ctx, "CreateOrUpdatePR", start, err)
	endSpan(span, err)
	return pr, err
}

func (g Git) GetPR(ctx context.Context, repo gitclient.RepoRef, number int) (gitclient.PullRequest, error) {
	ctx, span := startSpan(ctx, "git.get_pr", failure.DepGitHost, "GetPR")
	start := time.Now()
	pr, err := g.Next.GetPR(ctx, repo, number)
	g.rec(ctx, "GetPR", start, err)
	endSpan(span, err)
	return pr, err
}

func (g Git) PostPRComment(ctx context.Context, repo gitclient.RepoRef, number int, body string) (gitclient.Comment, error) {
	ctx, span := startSpan(ctx, "git.post_pr_comment", failure.DepGitHost, "PostPRComment")
	start := time.Now()
	c, err := g.Next.PostPRComment(ctx, repo, number, body)
	g.rec(ctx, "PostPRComment", start, err)
	endSpan(span, err)
	return c, err
}

func (g Git) ListPRComments(ctx context.Context, repo gitclient.RepoRef, number int) ([]gitclient.Comment, error) {
	ctx, span := startSpan(ctx, "git.list_pr_comments", failure.DepGitHost, "ListPRComments")
	start := time.Now()
	cs, err := g.Next.ListPRComments(ctx, repo, number)
	g.rec(ctx, "ListPRComments", start, err)
	endSpan(span, err)
	return cs, err
}

func (g Git) GetBranchProtection(ctx context.Context, repo gitclient.RepoRef, branch string) (gitclient.BranchProtection, error) {
	ctx, span := startSpan(ctx, "git.get_branch_protection", failure.DepGitHost, "GetBranchProtection")
	start := time.Now()
	bp, err := g.Next.GetBranchProtection(ctx, repo, branch)
	g.rec(ctx, "GetBranchProtection", start, err)
	endSpan(span, err)
	return bp, err
}

func (g Git) VerifyCollaboratorRole(ctx context.Context, repo gitclient.RepoRef, username string, minRole gitclient.Role) (bool, error) {
	ctx, span := startSpan(ctx, "git.verify_collaborator_role", failure.DepGitHost, "VerifyCollaboratorRole")
	start := time.Now()
	ok, err := g.Next.VerifyCollaboratorRole(ctx, repo, username, minRole)
	g.rec(ctx, "VerifyCollaboratorRole", start, err)
	endSpan(span, err)
	return ok, err
}

func (g Git) CreateWebhook(ctx context.Context, repo gitclient.RepoRef, cfg gitclient.WebhookConfig) (gitclient.Webhook, error) {
	ctx, span := startSpan(ctx, "git.create_webhook", failure.DepGitHost, "CreateWebhook")
	start := time.Now()
	w, err := g.Next.CreateWebhook(ctx, repo, cfg)
	g.rec(ctx, "CreateWebhook", start, err)
	endSpan(span, err)
	return w, err
}

func (g Git) CreateOrReuseIssue(ctx context.Context, repo gitclient.RepoRef, title, body string) (gitclient.Issue, error) {
	ctx, span := startSpan(ctx, "git.create_or_reuse_issue", failure.DepGitHost, "CreateOrReuseIssue")
	start := time.Now()
	i, err := g.Next.CreateOrReuseIssue(ctx, repo, title, body)
	g.rec(ctx, "CreateOrReuseIssue", start, err)
	endSpan(span, err)
	return i, err
}

func (g Git) ListIssueLabels(ctx context.Context, repo gitclient.RepoRef, issueNumber int) ([]string, error) {
	ctx, span := startSpan(ctx, "git.list_issue_labels", failure.DepGitHost, "ListIssueLabels")
	start := time.Now()
	ls, err := g.Next.ListIssueLabels(ctx, repo, issueNumber)
	g.rec(ctx, "ListIssueLabels", start, err)
	endSpan(span, err)
	return ls, err
}

var (
	_ policyclient.PolicyClient        = Policy{}
	_ secretsclient.SecretsClient      = Secrets{}
	_ launcherclient.ContainerLauncher = Launcher{}
	_ audit.AuditWriter                = Audit{}
	_ gitclient.GitHostClient          = Git{}
)
