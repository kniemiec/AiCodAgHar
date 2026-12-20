//go:build e2e

// Package e2e is Phase 6's one true end-to-end smoke test: full compose
// stack up, `make seed` already run, POST a task against the real seeded
// sample repo, and assert against the real running system — not fakes, not
// a single mock in isolation.
//
// Preconditions this test assumes (documented, not automated here, mirroring
// how test-integration assumes compose-up/bootstrap-admin/migrate already
// ran): `make compose-up && make bootstrap-admin && make migrate && make seed`.
package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	giteasdk "code.gitea.io/sdk/gitea"

	"github.com/kniemiec/AiCodAgHar/internal/control-plane/audit"
	"github.com/kniemiec/AiCodAgHar/internal/control-plane/domain"
)

type env struct {
	controlPlaneURL string
	forgejoURL      string
	forgejoToken    string
	owner           string
	auditDSN        string
}

func requireEnv(t *testing.T) env {
	t.Helper()
	e := env{
		controlPlaneURL: os.Getenv("CONTROL_PLANE_URL"),
		forgejoURL:      os.Getenv("FORGEJO_URL"),
		forgejoToken:    os.Getenv("FORGEJO_ADMIN_TOKEN"),
		owner:           os.Getenv("FORGEJO_ADMIN_USERNAME"),
		auditDSN:        os.Getenv("AUDIT_DB_DSN"),
	}
	if e.controlPlaneURL == "" {
		e.controlPlaneURL = "http://localhost:8080"
	}
	if e.forgejoURL == "" || e.forgejoToken == "" || e.owner == "" || e.auditDSN == "" {
		t.Skip("FORGEJO_URL / FORGEJO_ADMIN_TOKEN / FORGEJO_ADMIN_USERNAME / AUDIT_DB_DSN not set; source deploy/.env first, and run `make seed`")
	}
	return e
}

// createTaskRequest mirrors cmd/control-plane/handler.go's wire shape
// (Task Intent Propagation design §5): branch is optional — a task no
// longer arrives with one already pushed — and task_type/pr_title/pr_body
// are gone; the server always sets type "new-task" and no longer opens a
// PR from this request at all (coreloop does, once the generate phase
// completes).
type createTaskRequest struct {
	TargetRepo          string `json:"target_repo"`
	Branch              string `json:"branch,omitempty"`
	BaseBranch          string `json:"base_branch"`
	RiskTier            string `json:"risk_tier"`
	TriggeringPrincipal string `json:"triggering_principal"`
	BotAccount          string `json:"bot_account"`
	Description         string `json:"description"`
}

type stepRunWire struct {
	Round            int             `json:"round"`
	StepID           string          `json:"step_id"`
	StepType         string          `json:"step_type"`
	InvocationID     string          `json:"invocation_id"`
	Blocking         bool            `json:"blocking"`
	Status           string          `json:"status"`
	ExitCode         int32           `json:"exit_code"`
	HasFinding       bool            `json:"has_finding"`
	StructuredResult json.RawMessage `json:"structured_result,omitempty"`
}

// createTaskResponse is design §4.3's 202 body — just enough to start
// polling taskStatusResponse.
type createTaskResponse struct {
	TaskID string `json:"task_id"`
	Status string `json:"status"`
}

// taskStatusResponse is GET /tasks/{id}'s (design §4.3) body. Status uses
// the DB-persisted vocabulary (running/waiting_approval/stop_success/
// stop_escalate), not coreloop.Outcome's hyphenated wire vocabulary.
type taskStatusResponse struct {
	TaskID              string        `json:"task_id"`
	Status              string        `json:"status"`
	CurrentRound        int           `json:"current_round"`
	PRNumber            int           `json:"pr_number"`
	ApprovalIssueNumber *int          `json:"approval_issue_number,omitempty"`
	Reason              string        `json:"reason,omitempty"`
	StepRuns            []stepRunWire `json:"step_runs"`
}

// postTask kicks off a task and returns its ID once control-plane accepts
// it (202) — it does not wait for the task to run at all; pollUntilTerminal
// does that.
func postTask(t *testing.T, controlPlaneURL string, req createTaskRequest) string {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp, err := http.Post(controlPlaneURL+"/tasks", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /tasks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		var msg bytes.Buffer
		msg.ReadFrom(resp.Body)
		t.Fatalf("POST /tasks: unexpected status %d: %s", resp.StatusCode, msg.String())
	}
	var out createTaskResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return out.TaskID
}

// pollUntilStatus polls GET /tasks/{id} until status is one of want, or
// fails the test after 2 minutes — generous for a mocked world whose
// launcher fixtures return in milliseconds, but enough headroom for a real
// compose stack under load.
func pollUntilStatus(t *testing.T, controlPlaneURL, taskID string, want ...string) taskStatusResponse {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		resp, err := http.Get(controlPlaneURL + "/tasks/" + taskID)
		if err != nil {
			t.Fatalf("GET /tasks/%s: %v", taskID, err)
		}
		var status taskStatusResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&status)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /tasks/%s: unexpected status %d", taskID, resp.StatusCode)
		}
		if decodeErr != nil {
			t.Fatalf("decode GET /tasks/%s response: %v", taskID, decodeErr)
		}
		if slices.Contains(want, status.Status) {
			return status
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("task %s did not reach status in %v within the deadline", taskID, want)
	return taskStatusResponse{}
}

// pollUntilTerminal is pollUntilStatus scoped to the two terminal statuses.
func pollUntilTerminal(t *testing.T, controlPlaneURL, taskID string) taskStatusResponse {
	t.Helper()
	return pollUntilStatus(t, controlPlaneURL, taskID, domain.TaskStatusStopSuccess, domain.TaskStatusStopEscalate)
}

// webhookSecretForRepo reads targetRepo's entry out of
// SECRETS_MOCK_WEBHOOK_POOL_JSON (exported into this process's environment
// by `make test-e2e` sourcing deploy/.env — see deploy/.env.example) —
// design §4.4/§7's per-repo webhook secret can't be handed to a running
// secrets-mock at test time the way everything else here is created fresh
// per run, so it must already be pre-provisioned out of band.
func webhookSecretForRepo(t *testing.T, targetRepo string) string {
	t.Helper()
	raw := os.Getenv("SECRETS_MOCK_WEBHOOK_POOL_JSON")
	if raw == "" {
		t.Skip("SECRETS_MOCK_WEBHOOK_POOL_JSON not set; see deploy/.env.example for how to provision this scenario's scratch-repo secret")
	}
	var pool map[string]string
	if err := json.Unmarshal([]byte(raw), &pool); err != nil {
		t.Fatalf("parse SECRETS_MOCK_WEBHOOK_POOL_JSON: %v", err)
	}
	secret, ok := pool[targetRepo]
	if !ok {
		t.Skipf("SECRETS_MOCK_WEBHOOK_POOL_JSON has no entry for %s; see deploy/.env.example", targetRepo)
	}
	return secret
}

// TestSmoke_MainFlow drives the five numbered assertions from the plan's
// Testing Strategy against the real seeded sample repo.
func TestSmoke_MainFlow(t *testing.T) {
	e := requireEnv(t)
	raw, err := giteasdk.NewClient(e.forgejoURL, giteasdk.SetToken(e.forgejoToken))
	if err != nil {
		t.Fatalf("raw SDK client: %v", err)
	}

	taskID := postTask(t, e.controlPlaneURL, createTaskRequest{
		TargetRepo:          e.owner + "/sample-repo",
		BaseBranch:          "main",
		RiskTier:            "low",
		TriggeringPrincipal: "e2e-smoke-test",
		BotAccount:          "requesting-account",
		Description:         "Driven by internal/control-plane/e2e/smoke_test.go",
	})
	// Task Intent Propagation design §3/§5: a task no longer arrives with a
	// branch already pushed — the server generates one (task/<task_id>) and
	// the generate-phase step ("implement") creates it fresh off main.
	branch := "task/" + taskID
	resp := pollUntilTerminal(t, e.controlPlaneURL, taskID)

	// (5) task status is stop_success.
	if resp.Status != domain.TaskStatusStopSuccess {
		t.Fatalf("expected stop_success, got %q (reason: %s)", resp.Status, resp.Reason)
	}

	// (1) a new PR exists with a commit trailer containing invocation_id.
	pr, _, err := raw.GetPullRequest(e.owner, "sample-repo", int64(resp.PRNumber))
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.State != "open" {
		t.Fatalf("expected PR #%d to be open, got %q", resp.PRNumber, pr.State)
	}
	commits, _, err := raw.ListRepoCommits(e.owner, "sample-repo", giteasdk.ListCommitOptions{SHA: branch})
	if err != nil {
		t.Fatalf("ListRepoCommits: %v", err)
	}
	var reviewInvocationID string
	for _, sr := range resp.StepRuns {
		if sr.StepID == "review-with-commit" {
			reviewInvocationID = sr.InvocationID
		}
	}
	if reviewInvocationID == "" {
		t.Fatal("expected a review-with-commit step_run in the response")
	}
	foundTrailer := false
	for _, c := range commits {
		if c.RepoCommit != nil && strings.Contains(c.RepoCommit.Message, "Invocation-Id: "+reviewInvocationID) {
			foundTrailer = true
			break
		}
	}
	if !foundTrailer {
		t.Fatalf("expected a commit on %s with trailer \"Invocation-Id: %s\"", branch, reviewInvocationID)
	}

	// (2) the PR has >=1 review comment from the agent-stage review executor.
	comments, _, err := raw.ListIssueComments(e.owner, "sample-repo", int64(resp.PRNumber), giteasdk.ListIssueCommentOptions{})
	if err != nil {
		t.Fatalf("ListIssueComments: %v", err)
	}
	if len(comments) < 1 {
		t.Fatal("expected >=1 review comment on the PR")
	}

	// (3) the deterministic-step executor's structured result is present on
	// its step_run.
	var unitTestsResult json.RawMessage
	for _, sr := range resp.StepRuns {
		if sr.StepID == "unit-tests" {
			unitTestsResult = sr.StructuredResult
		}
	}
	if len(unitTestsResult) == 0 {
		t.Fatal("expected a non-empty structured_result on the unit-tests step_run")
	}
	var parsed struct {
		TestsRun int `json:"tests_run"`
	}
	if err := json.Unmarshal(unitTestsResult, &parsed); err != nil || parsed.TestsRun == 0 {
		t.Fatalf("expected a parseable, non-trivial structured result, got: %s", unitTestsResult)
	}

	// (4) invocation_audit has >=3 rows under one task_id with a valid hash
	// chain, queryable well within ADR-5's 5-minute target.
	w, err := audit.NewPostgresWriter(e.auditDSN)
	if err != nil {
		t.Fatalf("NewPostgresWriter: %v", err)
	}
	defer w.Close()
	start := time.Now()
	chain, err := w.GetTaskChain(context.Background(), resp.TaskID)
	if elapsed := time.Since(start); elapsed > 5*time.Minute {
		t.Fatalf("GetTaskChain took %s, exceeding ADR-5's 5-minute target", elapsed)
	}
	if err != nil {
		t.Fatalf("GetTaskChain: %v", err)
	}
	if len(chain) < 3 {
		t.Fatalf("expected >=3 audit rows under task_id %s, got %d", resp.TaskID, len(chain))
	}
	if err := audit.VerifyChain(chain); err != nil {
		t.Fatalf("expected a valid hash chain, got: %v", err)
	}

	// (6) the task's control-plane lines reached Loki through the Collector
	// and come back, in time order, from the single-step runbook action
	// (platform-observability design §11, LG-3/LG-5).
	assertTaskLogsInLoki(t, resp.TaskID)

	// (7) the task's trace reached Tempo with the span tree of design §10,
	// including the launcher-side span across the gRPC hop (criterion 9's
	// trace half, TR-1/TR-2).
	assertTaskTraceInTempo(t, e.controlPlaneURL, resp.TaskID)

	// (8) Grafana serves D1–D6, and D3's own timeline query, run through
	// Grafana as an anonymous viewer, returns the task's events (criterion
	// 9's dashboard half; grafana_reader from migration 007).
	assertTaskInGrafana(t, e.controlPlaneURL, resp.TaskID)
}

// assertTaskInGrafana checks the provisioned dashboards are loaded and runs
// D3's "Timeline (task_events)" panel query, taken from the dashboard Grafana
// serves, for taskID through /api/ds/query. It compares the row count with
// GET /tasks/{id}/events, so an empty or wrong result fails.
func assertTaskInGrafana(t *testing.T, controlPlaneURL, taskID string) {
	t.Helper()
	grafanaURL := os.Getenv("GRAFANA_URL")
	if grafanaURL == "" {
		grafanaURL = "http://localhost:3030"
	}

	resp, err := http.Get(grafanaURL + "/api/search?tag=harness")
	if err != nil {
		t.Fatalf("Grafana at %s unreachable (the observability services are part of `make compose-up`): %v", grafanaURL, err)
	}
	var found []struct {
		UID string `json:"uid"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&found)
	resp.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode Grafana search: %v", decodeErr)
	}
	uids := map[string]bool{}
	for _, d := range found {
		uids[d.UID] = true
	}
	for _, uid := range []string{"harness-fleet", "harness-loop-quality", "harness-task", "harness-launcher", "harness-dependencies", "harness-governance"} {
		if !uids[uid] {
			t.Errorf("Grafana has no dashboard %s (found %v)", uid, uids)
		}
	}

	resp, err = http.Get(grafanaURL + "/api/dashboards/uid/harness-task")
	if err != nil {
		t.Fatalf("GET D3: %v", err)
	}
	var d3 struct {
		Dashboard struct {
			Panels []struct {
				Title   string            `json:"title"`
				Targets []json.RawMessage `json:"targets"`
			} `json:"panels"`
		} `json:"dashboard"`
	}
	decodeErr = json.NewDecoder(resp.Body).Decode(&d3)
	resp.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode D3: %v", decodeErr)
	}
	var target map[string]any
	for _, p := range d3.Dashboard.Panels {
		if p.Title == "Timeline (task_events)" && len(p.Targets) == 1 {
			if err := json.Unmarshal(p.Targets[0], &target); err != nil {
				t.Fatal(err)
			}
		}
	}
	if target == nil {
		t.Fatal("D3 has no single-query \"Timeline (task_events)\" panel")
	}
	// The value Grafana's ${task_id:sqlstring} would produce for this ID.
	target["rawSql"] = strings.ReplaceAll(target["rawSql"].(string), "${task_id:sqlstring}", "'"+taskID+"'")

	body, _ := json.Marshal(map[string]any{"from": "now-1h", "to": "now", "queries": []any{target}})
	resp, err = http.Post(grafanaURL+"/api/ds/query", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Grafana /api/ds/query: %v", err)
	}
	var qr struct {
		Results map[string]struct {
			Error  string `json:"error"`
			Frames []struct {
				Data struct {
					Values [][]any `json:"values"`
				} `json:"data"`
			} `json:"frames"`
		} `json:"results"`
	}
	decodeErr = json.NewDecoder(resp.Body).Decode(&qr)
	resp.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode Grafana query result (HTTP %d): %v", resp.StatusCode, decodeErr)
	}
	res := qr.Results[target["refId"].(string)]
	if res.Error != "" {
		t.Fatalf("D3 timeline query failed in Grafana (is migration 007 applied and grafana_reader's password in step with GRAFANA_READER_DB_PASSWORD?): %s", res.Error)
	}
	rows := 0
	if len(res.Frames) == 1 && len(res.Frames[0].Data.Values) > 0 {
		rows = len(res.Frames[0].Data.Values[0])
	}

	resp, err = http.Get(controlPlaneURL + "/tasks/" + taskID + "/events?limit=1000")
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	var events struct {
		Events []json.RawMessage `json:"events"`
	}
	decodeErr = json.NewDecoder(resp.Body).Decode(&events)
	resp.Body.Close()
	if decodeErr != nil || len(events.Events) == 0 {
		t.Fatalf("GET /tasks/%s/events returned no events (err %v); the Grafana comparison would prove nothing", taskID, decodeErr)
	}
	if rows != len(events.Events) {
		t.Fatalf("D3 timeline shows %d rows for %s, the events API %d", rows, taskID, len(events.Events))
	}
}

// assertTaskTraceInTempo takes the trace ID from the task's round.started
// event (the events → trace link D3 uses) and polls Tempo for that trace
// until it holds the segment/round/step spans, the launcher client span and
// a server span from launcher-mock.
func assertTaskTraceInTempo(t *testing.T, controlPlaneURL, taskID string) {
	t.Helper()
	tempoURL := os.Getenv("TEMPO_URL")
	if tempoURL == "" {
		tempoURL = "http://localhost:3200"
	}

	resp, err := http.Get(controlPlaneURL + "/tasks/" + taskID + "/events?type=" + domain.EventRoundStarted)
	if err != nil {
		t.Fatalf("GET events: %v", err)
	}
	var events struct {
		Events []struct {
			TraceID string `json:"trace_id"`
		} `json:"events"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&events)
	resp.Body.Close()
	if decodeErr != nil || len(events.Events) == 0 || events.Events[0].TraceID == "" {
		t.Fatalf("round.started event has no trace_id (events %+v, err %v): the control-plane is not tracing", events.Events, decodeErr)
	}
	traceID := events.Events[0].TraceID

	want := []string{"task.segment", "round", "phase", "step", "pdp.evaluate", "launcher.launch"}
	var names map[string]bool
	var services map[string]bool
	deadline := time.Now().Add(45 * time.Second)
	for {
		names, services = tempoTrace(t, tempoURL, traceID)
		missing := false
		for _, n := range want {
			missing = missing || !names[n]
		}
		if !missing && services["launcher-mock"] && services["control-plane"] {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Tempo trace %s incomplete after 45s: spans %v, services %v (want spans %v from control-plane and a launcher-mock span)", traceID, names, services, want)
		}
		time.Sleep(2 * time.Second)
	}
}

// tempoTrace fetches one trace from Tempo's HTTP API (OTLP JSON) and returns
// its span names and service names; both are empty while it isn't there yet.
func tempoTrace(t *testing.T, tempoURL, traceID string) (names, services map[string]bool) {
	t.Helper()
	names, services = map[string]bool{}, map[string]bool{}
	resp, err := http.Get(tempoURL + "/api/traces/" + traceID)
	if err != nil {
		t.Fatalf("Tempo at %s unreachable (the observability services are part of `make compose-up`): %v", tempoURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return names, services
	}
	var body struct {
		Batches []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Spans []struct {
					Name string `json:"name"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"batches"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode Tempo trace %s (HTTP %d): %v", traceID, resp.StatusCode, err)
	}
	for _, b := range body.Batches {
		for _, a := range b.Resource.Attributes {
			if a.Key == "service.name" {
				services[a.Value.StringValue] = true
			}
		}
		for _, ss := range b.ScopeSpans {
			for _, s := range ss.Spans {
				names[s.Name] = true
			}
		}
	}
	return names, services
}

// assertTaskLogsInLoki runs deploy/observability/task-logs.sh (what `make
// task-logs` runs) for taskID until the task's round lines show up — the log
// batch processor and the Collector each buffer for a moment — and checks
// they are in time order. It also checks LG-4: task_id must be structured
// metadata, never a Loki stream label.
func assertTaskLogsInLoki(t *testing.T, taskID string) {
	t.Helper()
	lokiURL := os.Getenv("LOKI_URL")
	if lokiURL == "" {
		lokiURL = "http://localhost:3100"
	}

	resp, err := http.Get(lokiURL + "/loki/api/v1/labels")
	if err != nil {
		t.Fatalf("Loki at %s unreachable (the observability services are part of `make compose-up`): %v", lokiURL, err)
	}
	var labels struct {
		Data []string `json:"data"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&labels)
	resp.Body.Close()
	if decodeErr != nil {
		t.Fatalf("decode Loki labels: %v", decodeErr)
	}
	if !slices.Contains(labels.Data, "service_name") {
		t.Fatalf("Loki has no service_name label (labels %v): nothing has been ingested over OTLP, so the task_id check below would prove nothing", labels.Data)
	}
	for _, forbidden := range []string{"task_id", "invocation_id", "step_id", "trace_id"} {
		if slices.Contains(labels.Data, forbidden) {
			t.Fatalf("%s is a Loki stream label (labels %v); it must stay structured metadata (LG-4)", forbidden, labels.Data)
		}
	}

	var out string
	deadline := time.Now().Add(45 * time.Second)
	for {
		cmd := exec.Command("../../../deploy/observability/task-logs.sh", taskID)
		cmd.Env = append(os.Environ(), "LOKI_URL="+lokiURL)
		b, err := cmd.Output()
		out = string(b)
		if err == nil && strings.Contains(out, " control-plane INFO round started") && strings.Contains(out, " control-plane INFO round finished") {
			break
		}
		if time.Now().After(deadline) {
			var stderr string
			if ee, ok := err.(*exec.ExitError); ok {
				stderr = string(ee.Stderr)
			}
			t.Fatalf("task-logs.sh %s did not return the task's round lines within 45s (err %v, stderr %q); output:\n%s", taskID, err, stderr, out)
		}
		time.Sleep(2 * time.Second)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	stamps := make([]string, len(lines))
	for i, l := range lines {
		stamps[i], _, _ = strings.Cut(l, " ")
	}
	if !slices.IsSorted(stamps) {
		t.Fatalf("task-logs.sh output is not in time order:\n%s", out)
	}
}

// TestSmoke_RequireHumanApprovalViaBaselinePolicy proves pdp-mock's
// global-baseline-repo merge (plan Decision 7) is live: the sample repo's
// own .harness/policy.yaml does not require human approval for
// review-with-commit at any risk tier, but the seeded global-baseline
// repo's policy.yaml requires it at risk_tier "high" — so a high-risk-tier
// task must reach waiting_approval on round 1, purely from the baseline
// merge. Design §4.4 changed what "requires approval" means: it's now an
// approve-phase gate reached only after the round's normal steps (still
// dispatched — an approve gate no longer implies zero launches) find no
// blocking findings, not an immediate pre-launch escalate.
func TestSmoke_RequireHumanApprovalViaBaselinePolicy(t *testing.T) {
	e := requireEnv(t)

	taskID := postTask(t, e.controlPlaneURL, createTaskRequest{
		TargetRepo:          e.owner + "/sample-repo",
		BaseBranch:          "main",
		RiskTier:            "high",
		TriggeringPrincipal: "e2e-smoke-test-baseline",
		BotAccount:          "requesting-account",
		Description:         "Driven by internal/control-plane/e2e/smoke_test.go (baseline-policy scenario)",
	})
	resp := pollUntilStatus(t, e.controlPlaneURL, taskID,
		domain.TaskStatusWaitingApproval, domain.TaskStatusStopSuccess, domain.TaskStatusStopEscalate)

	if resp.Status != domain.TaskStatusWaitingApproval {
		t.Fatalf("expected waiting_approval (an approve-phase gate from the baseline policy), got %q (reason: %s)", resp.Status, resp.Reason)
	}
	if resp.ApprovalIssueNumber == nil {
		t.Fatal("expected a non-nil approval_issue_number while waiting_approval")
	}
}

// TestSmoke_RoundCapForcesStopEscalate is the plan's "second, narrower
// variant": a repo whose stages.yaml always reports a blocking finding
// forces all 5 rounds — cheap, since launcher-mock's fixtures return in
// milliseconds. Uses its own throwaway repo so it doesn't disturb the main
// flow's seeded sample-repo state.
func TestSmoke_RoundCapForcesStopEscalate(t *testing.T) {
	e := requireEnv(t)
	raw, err := giteasdk.NewClient(e.forgejoURL, giteasdk.SetToken(e.forgejoToken))
	if err != nil {
		t.Fatalf("raw SDK client: %v", err)
	}

	repoName := fmt.Sprintf("e2e-escalate-scratch-%d", time.Now().UnixNano())
	repo, _, err := raw.CreateRepo(giteasdk.CreateRepoOption{Name: repoName, AutoInit: true})
	if err != nil {
		t.Fatalf("CreateRepo (setup): %v", err)
	}
	t.Cleanup(func() { raw.DeleteRepo(e.owner, repoName) })

	// Task Intent Propagation design §5: every task now needs a
	// generate-phase step — coreloop only opens the review PR once it
	// completes — so this fixture's always-blocking review step needs an
	// "implement" step ahead of it, the same shape cmd/seed's sample repo
	// uses, or PR_NUMBER would never reach post-blocking-finding-comment's
	// env.
	stagesYAML := `- id: implement
  type: agent-stage
  phase: generate
  bot_account: coding-agent
  task_type: new-task
  blocking: true
- id: post-blocking-finding-comment
  type: agent-stage
  bot_account: review-bot
  task_type: new-task
  blocking: true
`
	if _, _, err := raw.CreateFile(e.owner, repo.Name, ".harness/stages.yaml", giteasdk.CreateFileOptions{
		FileOptions: giteasdk.FileOptions{Message: "add stages.yaml", BranchName: "main"},
		Content:     base64Encode(stagesYAML),
	}); err != nil {
		t.Fatalf("seed stages.yaml: %v", err)
	}
	// coding-agent needs write access to push the generate-phase step's
	// branch/commit, the same grant cmd/seed's sample repo gives it.
	writeAccess := giteasdk.AccessModeWrite
	if _, err := raw.AddCollaborator(e.owner, repo.Name, "coding-agent", giteasdk.AddCollaboratorOption{Permission: &writeAccess}); err != nil {
		t.Fatalf("add coding-agent as collaborator: %v", err)
	}

	taskID := postTask(t, e.controlPlaneURL, createTaskRequest{
		TargetRepo:          e.owner + "/" + repo.Name,
		BaseBranch:          "main",
		RiskTier:            "low",
		TriggeringPrincipal: "e2e-smoke-test-escalate",
		BotAccount:          "requesting-account",
		Description:         "Driven by internal/control-plane/e2e/smoke_test.go (round-cap scenario)",
	})
	resp := pollUntilTerminal(t, e.controlPlaneURL, taskID)

	if resp.Status != domain.TaskStatusStopEscalate {
		t.Fatalf("expected stop_escalate when a blocking finding persists through the round cap, got %q (reason: %s)", resp.Status, resp.Reason)
	}
	if resp.CurrentRound != 5 {
		t.Fatalf("expected all 5 rounds to run, got current_round=%d", resp.CurrentRound)
	}
}

// TestSmoke_ApprovalWebhookFlow is design §9's E2E scenario for §4.4: POST a
// task whose policy.yaml requires human approval, poll until
// waiting_approval, label the real approval issue "approved" on the real
// Forgejo instance (not a simulated webhook call), and assert that the
// resulting real webhook delivery resumes the task to stop-success.
//
// Uses a fixed (not timestamped) scratch repo, unlike the other scenarios'
// throwaway repos: its webhook secret has to be pre-provisioned into
// secrets-mock out of band (SECRETS_MOCK_WEBHOOK_POOL_JSON), which only
// works for a name known ahead of time.
func TestSmoke_ApprovalWebhookFlow(t *testing.T) {
	e := requireEnv(t)
	repoName := "e2e-approval-scratch"
	secret := webhookSecretForRepo(t, e.owner+"/"+repoName)

	raw, err := giteasdk.NewClient(e.forgejoURL, giteasdk.SetToken(e.forgejoToken))
	if err != nil {
		t.Fatalf("raw SDK client: %v", err)
	}
	raw.DeleteRepo(e.owner, repoName) // best-effort: a prior interrupted run may have left this behind
	repo, _, err := raw.CreateRepo(giteasdk.CreateRepoOption{Name: repoName, AutoInit: true})
	if err != nil {
		t.Fatalf("CreateRepo (setup): %v", err)
	}
	t.Cleanup(func() { raw.DeleteRepo(e.owner, repoName) })

	// Task Intent Propagation design §5: every task now needs a
	// generate-phase step ahead of any review-phase step needing PR_NUMBER
	// (post-pr-comment here) — coreloop only opens the PR once it completes.
	stagesYAML := `- id: implement
  type: agent-stage
  phase: generate
  bot_account: coding-agent
  task_type: new-task
  blocking: true
- id: post-pr-comment
  type: agent-stage
  bot_account: review-bot
  task_type: new-task
  blocking: false
`
	if _, _, err := raw.CreateFile(e.owner, repo.Name, ".harness/stages.yaml", giteasdk.CreateFileOptions{
		FileOptions: giteasdk.FileOptions{Message: "add stages.yaml", BranchName: "main"},
		Content:     base64Encode(stagesYAML),
	}); err != nil {
		t.Fatalf("seed stages.yaml: %v", err)
	}
	if _, _, err := raw.CreateFile(e.owner, repo.Name, ".harness/policy.yaml", giteasdk.CreateFileOptions{
		FileOptions: giteasdk.FileOptions{Message: "add policy.yaml", BranchName: "main"},
		Content:     base64Encode("require_human_approval:\n  - step_id: post-pr-comment\n"),
	}); err != nil {
		t.Fatalf("seed policy.yaml: %v", err)
	}
	if _, _, err := raw.CreateFile(e.owner, repo.Name, ".harness/APPROVERS", giteasdk.CreateFileOptions{
		FileOptions: giteasdk.FileOptions{Message: "add APPROVERS", BranchName: "main"},
		Content:     base64Encode(e.owner + "\n"),
	}); err != nil {
		t.Fatalf("seed APPROVERS: %v", err)
	}
	// coding-agent needs write access to push the generate-phase step's
	// branch/commit, the same grant cmd/seed's sample repo gives it. No
	// feature branch is pre-seeded anymore — the generate-phase step
	// creates the task's branch itself, fresh off main.
	writeAccess := giteasdk.AccessModeWrite
	if _, err := raw.AddCollaborator(e.owner, repo.Name, "coding-agent", giteasdk.AddCollaboratorOption{Permission: &writeAccess}); err != nil {
		t.Fatalf("add coding-agent as collaborator: %v", err)
	}

	if _, _, err := raw.CreateRepoHook(e.owner, repo.Name, giteasdk.CreateHookOption{
		Type:   giteasdk.HookTypeGitea,
		Config: map[string]string{"url": "http://control-plane:8080/webhooks/forgejo", "content_type": "json", "secret": secret},
		Events: []string{"issues"},
		Active: true,
	}); err != nil {
		t.Fatalf("CreateHook: %v", err)
	}

	approvedLabel, _, err := raw.CreateLabel(e.owner, repo.Name, giteasdk.CreateLabelOption{Name: "approved", Color: "00ff00"})
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	taskID := postTask(t, e.controlPlaneURL, createTaskRequest{
		TargetRepo:          e.owner + "/" + repoName,
		BaseBranch:          "main",
		RiskTier:            "low",
		TriggeringPrincipal: "e2e-smoke-test-approval",
		BotAccount:          "requesting-account",
		Description:         "Driven by internal/control-plane/e2e/smoke_test.go (approval-webhook scenario)",
	})

	waiting := pollUntilStatus(t, e.controlPlaneURL, taskID, domain.TaskStatusWaitingApproval)
	if waiting.ApprovalIssueNumber == nil {
		t.Fatal("expected a non-nil approval_issue_number while waiting_approval")
	}

	if _, _, err := raw.AddIssueLabels(e.owner, repo.Name, int64(*waiting.ApprovalIssueNumber), giteasdk.IssueLabelsOption{
		Labels: []int64{approvedLabel.ID},
	}); err != nil {
		t.Fatalf("AddIssueLabels: %v", err)
	}

	final := pollUntilTerminal(t, e.controlPlaneURL, taskID)
	if final.Status != domain.TaskStatusStopSuccess {
		t.Fatalf("expected stop_success after a real approval webhook, got %q (reason: %s)", final.Status, final.Reason)
	}
}

func base64Encode(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
