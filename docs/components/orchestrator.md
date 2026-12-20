# Orchestrator — developer guide

| | |
|---|---|
| **Status** | Living document — describes the current implementation; update it in the same change that makes it stale (see [`docs/components/README.md`](README.md)) |
| **Component** | `cmd/control-plane` and the `internal/control-plane/*` packages it's built from |
| **Design docs** | [`orchestrator-design.md`](../designs/completed/orchestrator-design.md) (original MVP), [`full-pipeline-async-approval-design.md`](../designs/completed/full-pipeline-async-approval-design.md) (follow-up — implementation sequence §8: all four steps landed), [`task-intent-propagation-design.md`](../designs/completed/task-intent-propagation-design.md) (retires `pr-review-round`, adds the issue-opened task-creation trigger and `Description` propagation), [`pre-generate-branch-creation.md`](../designs/completed/pre-generate-branch-creation.md) (the orchestrator creates the task branch itself, before the generate step dispatches; supersedes [`orchestrator-owned-branch-creation.md`](../designs/completed/orchestrator-owned-branch-creation.md)) |
| **Related ADRs** | [ADR-7](../architecture/week1-adr-7-multi-agent-review-workflow.md) (core loop), [ADR-9](../architecture/week2-adr-9-orchestrator-foundations.md) (foundations/test-seam interfaces), [ADR-11](../architecture/week3-adr-11-orchestrator-execution-engine.md) (execution engine) |
| **Running it locally** | [`docs/local-development.md`](../local-development.md) — this document covers the orchestrator itself, not the local dev/test stack |

## 1. What it is

The orchestrator is a control-plane that drives a fixed review/automation loop against a Git repo: given a task, it repeatedly asks a policy engine (PDP) what to do this round, dispatches the resulting steps phase by phase (steps within a phase concurrently), and stops when the result is clean, a human needs to approve, or a round cap is hit. Every decision and step outcome is written to an append-only, hash-chained audit trail and to a resumable Postgres-backed task state, so a task survives a control-plane restart at any point in its execution.

It talks to four dependencies — a Git host, a Policy Decision Point (PDP), a secrets/credential issuer, and a sandboxed step launcher — entirely through interfaces (ADR-9's test-seam boundaries; see [§5](#5-contracts)). Any implementation conforming to a dependency's contract can sit behind it with no orchestrator code changes.

## 2. Modularity

| Package | Responsibility |
|---|---|
| `internal/control-plane/domain` | The nouns everything else operates on. `Task` is a request's immutable config; `TaskState` is its live, persisted status/round/approval fields — split because only `TaskState` changes as a task runs. |
| `internal/control-plane/coreloop` | `RunRound(ctx, deps, task, round, priorFindings, alreadyCompleted)` — PDP-evaluate → create/reuse the task branch → generate phase → open/reuse the review PR → review phase (phases run in sequence, the steps inside one phase concurrently) → aggregate → if no outstanding blocking findings, gate on `approve` (design §4.4) → dispatch `publish` → return `continue` / `stop-success` / `stop-escalate` / `waiting-approval` for **this round only**. No DB, no loop across rounds — everything it needs comes in through `Dependencies` or its own parameters. |
| `internal/control-plane/taskrunner` | `Runner.Start` kicks off round 1 in a goroutine and hands back a completion channel (kept for tests' benefit — `cmd/control-plane`'s handler no longer reads it, since §4.3 landed); `runLoop` calls `coreloop.RunRound` once per round, persists `TaskState` after each one via `TaskStore`, and stops at the round cap or a terminal outcome. `Runner.GetTaskStatus` composes a task's live state with its full step-run history — `GET /tasks/{id}`'s read path. `Runner.RecordApproval`/`RecordRejection` persist a webhook-verified decision (design §4.4); `Runner.Resume` then re-evaluates the same round it paused on, via `loadAlreadyCompleted`, so already-finished generate/review steps aren't redispatched — only whatever the approve gate was blocking (typically `publish`) actually runs. `Runner.Reconcile`/`ReconcileTask` — called once at startup — resumes every task left `status=running` (a paused `waiting_approval` task is untouched: nothing to reconcile until the webhook arrives), skipping steps already `completed`, resolving ones still `launched` against the launcher, and escalating (not guessing) if one can't be resolved. |
| `internal/control-plane/executor` | `Registry` is a closed map from step `type` (`agent-stage` \| `deterministic-step`) to a `StepExecutor`. Both executors mint a scoped credential, dispatch through `ContainerLauncher`, extract logs, and return a `domain.StepRun`. `InvocationID` derives each step's ID as `<task_id>-r<round>-<step_id>`, using only `[A-Za-z0-9_-]` because the real launcher embeds it in jail paths and rejects anything else. `approve`-phase steps are never dispatched through this registry at all — no container to launch for "wait until a human says yes." |
| `internal/clients/*` | One Go interface + one production implementation per dependency boundary: `gitclient` (`GitHostClient`, including `CreateOrReuseBranch`/`CreateOrUpdatePR` for the task branch and review PR, and `CreateOrReuseIssue`/`ListIssueLabels` for design §4.4), `policyclient` (`PolicyClient`), `secretsclient` (`SecretsClient`, now including `GetWebhookSecret`), `launcherclient` (`ContainerLauncher`). `gitclient` also exposes provisioning-only methods on its concrete `*Client` (repo/user/token bootstrapping), deliberately outside the `GitHostClient` interface — the orchestrator's own runtime never calls them. |
| `internal/control-plane/audit` | `AuditWriter` interface; `PostgresWriter` writes `audit.invocation_audit`, one hash-chained row per PDP decision / step / approval event (`step_type='approval'`) / task outcome. |
| `internal/control-plane/approval` | `ApprovalVerifier` interface. `NoopApprovalVerifier` always returns `Approved: false` — the fail-closed default when no webhook is configured. `RealApprovalVerifier` (design §4.4) just reads back `orchestrator.tasks.approved_by` via its narrow `TaskApprovalReader` — all the actual verification (HMAC signature, `APPROVERS`-file membership, live collaborator-role check) already happened in `cmd/control-plane`'s webhook handler. |
| `internal/logging` | `Setup(component)` installs the process-wide `log/slog` logger from `LOG_LEVEL`/`LOG_FORMAT` ([§6](#6-configuration)), shared with `cmd/container-launcher`. Correlation is carried on the context (`WithTask`/`WithRound`/`WithStep`) and appended to every record by the handler, so call sites use the `slog.*Context` variants and never repeat `task_id`/`round`/`step_id`/`invocation_id` — `callsites_test.go` fails the build on a context-less `slog.Info`/`Warn`/… or stdlib `log.Print*` outside `main.go`/`config.go`. Every line also carries `component`, `host` and `version`. A record marked `logging.Sensitive()` (the launcher's prompt prefix, guest event-log tail and structured result, the executor's structured-result debug line, guest-wrapper error messages) goes to stderr only and is never offered to additional sinks such as a future OTLP bridge. Level policy: failures that change a task's outcome → `error`; retryable degradations (credential revoke, heartbeat append, reconcile `ExtractLogs`) and authorization denials → `warn`; lifecycle → `info`; per-RPC chatter → `debug`. |
| `internal/health` | `/healthz` (always 200 while serving) and `/readyz` (503 with only the failing check *names* — details are logged, not returned). `Prober` backs the PDP/secrets checks: any HTTP response from the base URL is "reachable", a transport error is "down" (their contracts define no health endpoint). |
| `internal/buildinfo` | `Version`/`Commit`, set with `-ldflags -X` (the control-plane Dockerfile takes `VERSION`/`COMMIT` build args) and falling back to the toolchain's embedded VCS data; logged at startup and on every record as `version`. |
| `internal/config` | Parses and JSON-Schema-validates `.harness/stages.yaml` / `.harness/policy.yaml`, and (design §4.4) `.harness/APPROVERS` (`ParseApprovers` — one Forgejo username per line, `#`-comments and blank lines ignored). |

## 3. Execution model: `coreloop` vs. `taskrunner`

This split is the most important — and most recently changed — architectural boundary, so it's worth being explicit about who owns what:

```mermaid
flowchart TB
    HTTP["control-plane HTTP handler"] -->|"Runner.Start(task)"| RL

    subgraph TR["internal/control-plane/taskrunner.Runner"]
        RL["runLoop: for round := startRound..MaxRounds"]
        Store[("TaskStore\nPostgres: orchestrator schema")]
        RL -->|"EnsureRound, UpdateTaskState\nafter every round"| Store
    end

    RL -->|"RunRound(task, round, priorFindings, alreadyCompleted)"| CL

    subgraph CL["internal/control-plane/coreloop.RunRound — pure, one round"]
        PDP["Policy.Evaluate"] --> Branch["PRCreator.CreateOrReuseBranch\n(only while no PR is open)"]
        Branch --> Gen["generate phase\nfanOut: StepExecutor.Execute"]
        Gen --> PR["PRCreator.CreateOrUpdatePR\n(no PR yet + no blocking failure)"]
        PR --> Rev["review phase\nfanOut: steps concurrently"]
        Rev --> Agg{"aggregate:\nblocking finding?"}
        Agg -->|yes| Continue["continue → next round"]
        Agg -->|no| Approve{"approve phase resolved\nand unmet?"}
        Approve -->|yes| Wait["IssueOpener.CreateOrReuseIssue\n→ waiting-approval"]
        Approve -->|no| Publish["dispatch publish\n→ stop-success"]
    end

    Gen -->|"RecordLaunched / RecordCompleted"| Store
    Rev -->|"RecordLaunched / RecordCompleted"| Store
    PR -->|"SetTaskPRNumber"| Store
    Gen --> Exec["StepExecutor"]
    Rev --> Exec
    Exec --> Launcher["ContainerLauncher\ngRPC + mTLS\n(real launcher: one VM at a time)"]
```

- **`coreloop.RunRound` is a pure, single-round function.** Given `Dependencies` (the same `PolicyClient`/`ApprovalVerifier`/`IssueOpener`/`PRCreator`/`PRRecorder`/`Executors`/`Audit` every round needs) plus the round number and the previous round's findings, it always does the same thing: evaluate policy, run the generate phase, then the review phase (each phase's steps concurrently), aggregate — and only if that finds no outstanding blocking finding, check whether this round resolved an `approve`-phase step (design §4.4) and, if so, whether `ApprovalVerifier.VerifyApproval` already reports it satisfied. Satisfied (or absent) → dispatch `publish` → `stop-success`. Unmet → `IssueOpener.CreateOrReuseIssue` and return `waiting-approval` without ever dispatching `publish`. It has no idea what round it's on relative to any cap, and no idea whether this is a fresh task or a resumed one.
- **The orchestrator owns the task branch and the review PR; the sandboxed agent only pushes commits.** Both git-structural side effects stay on the trusted control-plane side of the sandbox boundary. Before the generate phase dispatches, `RunRound` calls `PRCreator.CreateOrReuseBranch(task.Branch, task.BaseBranch)`. The agent clones and pushes to that branch, so it has to exist up front, or the agent falls back to the default branch. This runs every round while `task.PRNumber == 0` and is idempotent, so a failed generate round, a retry or an approve-phase resume just reuses the branch. Once the generate phase finishes without a blocking failure and no PR is open yet, `RunRound` calls `CreateOrUpdatePR` and persists the number via `PRRecorder.SetTaskPRNumber`. That happens *before* the review phase dispatches, because the review prompt needs `task.PRNumber`. A branch or PR error fails the round with an error, which isn't the same as an escalation.
- **Phases run in sequence; the steps inside a phase run concurrently.** `fanOut` starts one goroutine per step and waits for all of them before the next phase. Against `launcher-mock`, a review phase's `review-with-commit` and `unit-tests` really do run in parallel. The real `cmd/container-launcher` runs one microVM at a time, so the second `Launch` RPC queues inside the launcher until the first finishes ([`container-launcher.md`](container-launcher.md) §4). Nothing changes on the orchestrator side for this. The launcher's timeout only starts once a step actually boots, but a phase's wall-clock time is the sum of its steps, not the max. The same goes for steps from different tasks sharing one launcher.
- **`taskrunner.Runner` owns everything RunRound doesn't**: the loop across rounds up to `coreloop.MaxRounds`, persisting `TaskState` (`status`, `current_round`, `prior_findings`, ...) after every round, writing the final "task-outcome" audit row, and resuming a task from wherever it left off — including a paused approve-phase gate, which resumes the *same* round (not the next one) once `RecordApproval` has run.
- **Crash recovery is per-step, not just per-round.** `coreloop.Dependencies.Recorder` (a narrow `StepRunRecorder`, backed by `TaskStore` when wired via `taskrunner.NewRunner`) is called by `fanOut` immediately before and after dispatching each step — so a `step_runs` row exists (`status=launched`) from the moment a step is dispatched, updated to `completed`/`failed` once it resolves. `RunRound`'s `alreadyCompleted` parameter is how a caller tells it to skip re-dispatching steps a prior attempt already finished — `taskrunner.loadAlreadyCompleted` builds it for both `Reconcile`'s crash-recovery path and `Resume`'s post-approval continuation, so a re-evaluated round only actually (re)dispatches what it hasn't already completed.
- **There is no launcher "get status by invocation ID" RPC.** Reconciling a still-`launched` step reuses `ContainerLauncher.ExtractLogs` (documented as "independently callable, decoupled from Launch"). This recovers an agent-stage step's finding correctly; a resolved deterministic-step's `HasFinding` is approximated as `false` since `ExtractLogs`' response carries no exit code — a known, deliberate simplification against today's launcher implementation.
- **A resumed round's PDP re-evaluation gets its own audit row, not a suppressed duplicate.** `coreloop`'s `pdp-decision` invocation ID includes a nanosecond disambiguator specifically because both `Resume` and `ReconcileTask` can legitimately re-evaluate an already-audited round — `invocation_audit`'s unique constraint on `invocation_id` would otherwise reject the second write.
- **A round that errors moves its task to `failed`, with a class and a retryable flag.** If `RunRound` (or any persistence step in `runLoop`) returns an error, `Runner.fail` classifies it with `internal/control-plane/failure` — `dependency` and `infrastructure` are retryable, `platform` and `agent` are terminal; anything unclassified is `platform` — and calls `TaskStore.FailTask`, which in one transaction sets `status=failed`, `error_class`, `retryable`, a bounded (512 B) `reason`, `finished_at` (terminal only) and appends a `task.failed` event. The call sites that wrap errors are the PDP/Git-host/secrets calls in `coreloop` and `executor`, and the launch result: when the launcher delivers its outcome (`*launcherclient.LaunchError`), `boot_failure`/`killed` are `infrastructure` and `timeout`/`guest_error` are `agent`; without one (an older launcher, or an unreachable one) the gRPC code decides (`Unavailable`/`DeadlineExceeded`/`Canceled` → `dependency`/`launcher`, `InvalidArgument` → `platform`, else `infrastructure`). Both executors classify the same way. A failed task is never resumed by a restart (`Reconcile` only selects `status=running`); only an operator `POST /admin/tasks/{id}/retry` resumes a retryable one ([§4](#4-api)). If `FailTask` itself can't be written (Postgres down) the task stays `running` and startup reconciliation recovers it. PDP denial, a rejected approval, the round cap and an invalid phase config are **not** failures: they stay `stop_escalate`, carrying a `reason_kind` on `task.finished`.
- **Every state change writes its event in the same transaction.** `PostgresTaskStore` runs the state SQL and the `INSERT INTO task_events` in one `BeginTx` (`CreateTask`, `EnsureRound`, `RecordStepLaunched`, `CompleteStepRun`, `UpdateTaskState`, `FailTask`, `RetryTask`), so a task's timeline can't diverge from its state. Events with no row change (`policy.decided`, `phase.*`, `step.heartbeat`, `step.reconciled`, `round.resumed`) go through `AppendEvents`; `coreloop` reaches that through the nil-safe `Dependencies.Events` (`EventAppender`), keeping `RunRound` free of any store. While a step is in flight `fanOut` appends `step.heartbeat` every `HEARTBEAT_INTERVAL`; a failed heartbeat is logged, not fatal.
- **Task, phase and step metrics come from committed events, nothing else.** `PostgresTaskStore.Observer` (and `FakeTaskStore.Observer`) is handed every event after the transaction that inserted it commits — including the ones `CreateTask`/`EnsureRound`/`RecordStepLaunched`/`CompleteStepRun` derive themselves — and `cmd/control-plane` sets it to the `internal/telemetry` EventSink (`ControlPlane.Observe`). So the counters agree with `task_events` (MT-1); a crash between commit and observe loses one increment, which is accepted. Metrics with no event behind them are recorded directly: dependency calls by the `internal/control-plane/instrumented` decorators (which only measure; they don't change errors), webhook outcomes by the handler, reconciliation results and unpersistable failures through `taskrunner.Dependencies.Observer`, and the task/approval gauges by polling `TaskStore.FleetSnapshot` on each collection.
- **A launched step that can't be reconciled at startup now fails the task** (retryable, `dependency`/`launcher`) instead of escalating with a `task-outcome` audit row: an unreachable launcher is a fault, not a decision of authority. The eventual real outcome after a retry is audited as usual.
- **`current_round` means "last *completed* round," even while `waiting_approval`.** A round paused on an unmet approve gate hasn't completed, so `current_round` still reflects the round *before* it; `Resume`/`ReconcileTask` both rely on `current_round + 1` to find their way back to the paused round.

## 4. API

Async since design §4.3 landed: `POST /tasks` starts a task and returns immediately; `GET /tasks/{id}` polls its progress.

```
POST /tasks
```

Request body:

```json
{
  "target_repo": "owner/repo",
  "branch": "optional — defaults to task/<task_id>",
  "base_branch": "main",
  "risk_tier": "low",
  "triggering_principal": "manual-test",
  "bot_account": "requesting-account",
  "description": "optional — the task's human-authored intent, propagated as untrusted context into the implement/review prompts (task-intent-propagation design §6-7)",
  "task_id": "optional — generated if omitted"
}
```

Only `target_repo` (`owner/name`) is required. `task_type` is no longer accepted — every task is `new-task`, the sole live type since `pr-review-round`'s retirement (task-intent-propagation design §4). `branch` defaults to `task/<task_id>` when omitted, `base_branch` to `main`, `risk_tier` to `low`. The branch doesn't need to exist yet. The handler **creates neither the branch nor the PR**: it calls `taskrunner.Runner.Start` directly, which persists the task row and kicks off round 1 in a goroutine. `coreloop` then creates (or reuses) the branch off `base_branch` before the generate step dispatches, and opens (or reuses) the review PR once that step completes without a blocking failure ([§3](#3-execution-model-coreloop-vs-taskrunner)). The resulting PR number is persisted back onto the task.

Response (`202`):

```json
{ "task_id": "task-...", "status": "running" }
```

Errors: `400` (bad request body, or `target_repo` missing/not `owner/name`), `500` (`Start` failed to persist the task row).

```
GET /tasks/{id}
```

Response (`200`):

```json
{
  "task_id": "task-...",
  "status": "waiting_approval",
  "current_round": 2,
  "pr_number": 7,
  "approval_issue_number": 12,
  "reason": "optional — outcome reason, or the (bounded) error message of a failed task",
  "accepted_at": "2026-10-11T10:00:00Z",
  "finished_at": "optional — set on stop_success, stop_escalate and a terminal failed",
  "error_class": "optional — platform | infrastructure | dependency | agent, while failed",
  "retryable": true,
  "retry_count": 1,
  "step_runs": [
    {
      "round": 1, "step_id": "review-with-commit", "step_type": "agent-stage",
      "invocation_id": "...", "blocking": true, "status": "completed",
      "exit_code": 0, "has_finding": false, "structured_result": {"has_blocking_finding": false}
    }
  ]
}
```

`status` is `orchestrator.tasks.status`'s own underscore vocabulary (`running` | `waiting_approval` | `stop_success` | `stop_escalate` | `failed`) — not `coreloop.Outcome`'s hyphenated wire vocabulary; `taskrunner` is what translates between the two. `step_runs` spans every round the task has run so far (`TaskStore.ListStepRunsForTask`), each carrying its own `status` (`launched` | `completed` | `failed`) since a poll can land mid-round, before a step resolves. `approval_issue_number` is set once a round's `approve`-phase gate opens an issue (design §4.4). `reason` (omitted when empty) explains a terminal outcome. On a `failed` task it holds the error message, and `error_class`/`retryable`/`retry_count` say how it failed and whether an operator may retry it ([§3](#3-execution-model-coreloop-vs-taskrunner)); `retryable` is only present while `failed`, `error_class` and `finished_at` are omitted when empty. `404` if no such task exists.

```
GET /tasks/{id}/events?type=&since=&until=&after_id=&limit=
```

**Health.** `GET /healthz` is liveness. `GET /readyz` is readiness: both Postgres pools (orchestrator and audit) answer a ping, and the background probes (every 10 s) of the PDP and secrets-issuer base URLs last succeeded. `503 {"status":"unavailable","failing":["pdp"]}` otherwise. Both are served on the main listener and log at `debug`.

The task's append-only timeline (`orchestrator.task_events`), in id order: `{"events":[{"id","at","round","step_id","invocation_id","type","payload","trace_id","span_id"}],"next_after_id":N}`. `since`/`until` are RFC 3339; `limit` defaults to 200 (max 1000); pass the response's `next_after_id` as `after_id` for the next page. Event types: `task.accepted`, `task.migrated`, `task.reconciled`, `round.started`, `round.resumed`, `policy.decided`, `phase.started`/`phase.finished`, `step.launched`, `step.heartbeat`, `step.resolved`, `step.reconciled`, `approval.requested`/`granted`/`rejected`, `round.finished`, `task.failed`, `task.retried`, `task.finished` — the vocabulary is open, so consumers ignore types they don't know. `task.finished` carries `wall_ms` and `wait_ms` (human-approval and operator-retry wait); active time is their difference. `task.finished` and `task.failed` also carry `target_repo`; `approval.granted`/`rejected` carry `wait_ms` since the matching `approval.requested`; `step.resolved` carries `step_type` and, when the launcher reported them, `launcher_outcome` (`completed|boot_failure|timeout|guest_error|killed`), `queue_wait_ms`, `boot_ms`, `run_ms` and `effective_timeout_s` (on failed launches too). `400` for a malformed filter, `404` for an unknown task.

**Admin listener** (`ADMIN_ADDR`, default `127.0.0.1:8090` — a separate listener, loopback by default, because there is no authentication yet and one of its routes changes state):

```
GET  /admin/tasks?status=<status>        → [{"task_id","status","since","age_seconds"}]
POST /admin/tasks/{id}/retry             body {"operator":"<name>"} (required, ≤64 bytes)
```

The listing's `since` is the latest `approval.requested` for `waiting_approval`, the latest `task.failed` for `failed`, else `updated_at`. Retry is a compare-and-set: only a task that is `failed`, `retryable` and under `TASK_MAX_RETRIES` is moved back to `running` (`retry_count + 1`, `task.retried` event recording `operator`, remote address and previous class); the handler answers `202` and the task continues in the background like startup reconciliation would, re-entering the same round with its approval state intact. `409` if the task isn't retryable (terminal failure, wrong status, retries exhausted, or a concurrent retry won), `404` if unknown. `operator` is self-declared and is not authentication.

**Access rights** (design §4.3): `GET /tasks/{id}` is meant to require the same access rights as the task's original `POST /tasks`, once any exist — there is no authentication/authorization layer anywhere in `control-plane` today, so both endpoints are unauthenticated in the current implementation.

```
POST /webhooks/forgejo
```

One endpoint, two independent triggers on Forgejo's `issues` webhook event category — dispatched by `action` right after signature verification. Never trusts the delivery's own claims:

1. Verify `X-Forgejo-Signature` (raw hex HMAC-SHA256 over the raw body — confirmed empirically against a real Forgejo instance, not just the design prose) against that repo's secret (`SecretsClient.GetWebhookSecret`). Bad/unprovisioned secret → `403`.
2. `action == "opened"` → task creation (task-intent-propagation design §3), handled separately from the approval flow below: `taskID := "issue-<owner>-<name>-<issue#>"` (deterministic, so a redelivery is a no-op — checked via `Runner.GetTaskStatus` first), the issue's sender must independently hold live `RoleWrite` (`VerifyCollaboratorRole` — the same check §5 below uses, but this is the *only* gate here, since creating a task isn't itself irreversible), and on success a `domain.Task` is built with `Description` set to the issue body and started via `Runner.Start`. Any check failing → `200`, no task created, fail-closed and silent either way.
3. Any other `action` (including `"label_updated"`'s own arrival here before step 4 below) falls through to the approval-decision flow; anything not `"opened"` or `"label_updated"` → `200`, no-op.
4. Look up `orchestrator.tasks WHERE target_repo = ? AND approval_issue_number = ? AND status = 'waiting_approval'` (`Runner.FindWaitingApprovalTask`). No match → `200`, no-op.
5. Independently re-read the issue's current labels (`GitHostClient.ListIssueLabels`) — the payload's own labels are never trusted. Neither `approved` nor `rejected` present → `200`, no-op.
6. Confirm the labeling user (`sender.login`) is listed in `.harness/APPROVERS` at the task's base branch (`GetFileContents` + `config.ParseApprovers`), **and** independently holds live `RoleWrite` (`VerifyCollaboratorRole`) — both required. Either fails → `200`, logged only; the task stays `waiting_approval` (fail-closed, not escalated — a misconfiguration must never manufacture a false approval or a false escalation).
7. All pass: `rejected` → `Runner.RecordRejection` (terminal `stop_escalate`, no resume). `approved` → `Runner.RecordApproval`, then `Runner.Resume` in a new goroutine so the response returns fast.

No request body/response schema beyond what Forgejo itself sends — this isn't a contract the orchestrator publishes, only one it consumes.

## 5. Contracts

The orchestrator's own dependency contracts — each is a versioned artifact, reviewable independently of whatever sits behind it:

| Dependency | Contract | Consumed via |
|---|---|---|
| Git host | No separate spec — `internal/clients/gitclient.GitHostClient` wraps `code.gitea.io/sdk/gitea`, which is Forgejo's own contract | `internal/clients/gitclient` |
| Policy Decision Point | AuthZEN + `resolved_steps` extension | `api/openapi/pdp-authzen.yaml` → `internal/control-plane/clients/policyclient` |
| Secrets / credential issuer | OpenBao-shaped subset, plus a `GetWebhookSecret` read (design §4.4/§7 — a long-lived shared secret, not a minted per-invocation credential, but still sourced from a static pre-provisioned pool) | `api/openapi/secrets.yaml` → `internal/control-plane/clients/secretsclient` |
| Step launcher | gRPC + mTLS | `api/proto/launcher/v1/launcher.proto` → generated into `api/gen/go/launcher/v1/` (`make proto-gen`, buf) → `internal/control-plane/clients/launcherclient` |

`.harness/stages.yaml` and `.harness/policy.yaml` — the config a task's target repo carries, that the PDP resolves against — are their own contracts too: `schemas/stages.schema.json` / `schemas/policy.schema.json` (+ fixtures), mirrored as Go structs in `internal/config`.

## 6. Configuration

Environment variables `cmd/control-plane/main.go` reads:

| Variable | Required | Purpose |
|---|---|---|
| `FORGEJO_URL` | Yes | Git host base URL |
| `LAUNCH_FORGEJO_URL` | No | Git host URL passed to launched steps as `FORGEJO_URL`; defaults to `FORGEJO_URL`. Set it when the launcher's guest reaches Forgejo at a different address (real Firecracker launcher: `http://172.16.0.1:3000`). In compose, only `deploy/docker-compose.real-launcher.yml` sets it; the base stack pins it empty for `launcher-mock`. Must be an absolute http(s) URL with a host, or startup fails |
| `FORGEJO_TOKEN` | Yes | Bot/admin token `GitHostClient` authenticates as |
| `PDP_MOCK_URL` | Yes | `PolicyClient` base URL |
| `SECRETS_MOCK_URL` | Yes | `SecretsClient` base URL |
| `LAUNCHER_ADDR` | Yes | `ContainerLauncher` gRPC address |
| `TLS_CA_CERT`, `TLS_CLIENT_CERT`, `TLS_CLIENT_KEY` | Yes | mTLS client identity for the launcher channel |
| `AUDIT_DB_DSN` | Yes | Postgres DSN for `audit.invocation_audit` (role `orchestrator_audit_writer`) |
| `ORCHESTRATOR_DB_DSN` | Yes | Postgres DSN for `orchestrator.{tasks,rounds,step_runs}` (role `orchestrator_app`) |
| `ADDR` | No (default `:8080`) | HTTP listen address |
| `ORCHESTRATOR_INSTANCE_ID` | No (default `control-plane-dev`) | Carried on every `PolicyRequest` |
| `LOG_LEVEL` / `LOG_FORMAT` | No (default `info`/`text`) | `internal/logging`: `debug\|info\|warn\|error` and `text\|json`. `info` logs policy decisions, phase start/finish, step dispatch/finish, branch/PR readiness and task outcomes |
| `SIGINT`/`SIGTERM` | — | Graceful shutdown: both listeners drain for up to 5 s and deferred pool closers run. In-flight task goroutines are not awaited; restart reconciliation resumes them |
| `ADMIN_ADDR` | No (default `127.0.0.1:8090`) | Admin listener ([§4](#4-api)); compose sets `0.0.0.0:8090` inside the container and publishes it on host loopback only |
| `TASK_MAX_RETRIES` | No (default `3`) | Operator retries allowed per task |
| `HEARTBEAT_INTERVAL` | No (default `5m`) | `step.heartbeat` cadence while a step runs; keep ≤ stuck-task interval / 6. `0` disables |
| `STUCK_TASK_INTERVAL` | No (default `30m`) | A `running` task whose latest event is older than this counts in `harness_tasks_stuck` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No (unset → no telemetry export) | OTLP/gRPC endpoint for metrics, logs and traces, e.g. `http://otel-collector:4317`. The other standard `OTEL_*` variables apply (`OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_RESOURCE_ATTRIBUTES` for `deployment.environment`, …) |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | No (default `parentbased_always_on`) | Trace sampling (TR-7), read by the OTel SDK; e.g. `parentbased_traceidratio` + `0.1` |
| `TELEMETRY_TARGET_REPOS`, `TELEMETRY_STEP_IDS` | No | Comma-separated allow lists for the `target_repo` / `step_id` metric labels; other values become `other`. Unset: the first 64 distinct values pass, later ones become `other` |
| `WEBHOOK_APPROVAL_ENABLED` | No (default `false`) | `"true"` wires `approval.RealApprovalVerifier`; otherwise `NoopApprovalVerifier` (fail-closed — an approve-phase gate can open an issue but can never actually clear without a webhook configured) |

**Telemetry.** `internal/telemetry` exports metrics and logs over OTLP only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set; otherwise it is a no-op. Exports are asynchronous and bounded (periodic metric reader, batch log processor), so a dead or wedged Collector drops telemetry instead of slowing a task, and shutdown flushes for at most 5 s. Logs go to stderr as before *and* to the OTLP log bridge, except records marked `logging.Sensitive()`, which stay on stderr. OTel's own export errors go to a rate-limited stderr-only logger and count in `harness_telemetry_dropped_total`. Metric labels are limited to a fixed key set (`telemetry.AllowedKeys`; no `task_id`/`invocation_id`/`trace_id`), enforced both per instrument and by an SDK view. The catalogue (`internal/telemetry/controlplane.go`) is: `harness_tasks_accepted_total`, `harness_tasks_finished_total{outcome}`, `harness_task_duration_seconds`, `harness_task_active_duration_seconds`, `harness_task_rounds`, `harness_rounds_total{round,outcome}`, `harness_policy_outcomes_total`, `harness_phase_duration_seconds`, `harness_step_duration_seconds`, `harness_step_outcomes_total`, `harness_approval_wait_seconds`, `harness_task_failures_total{error_class,retryable,dependency}`, `harness_approvals_total`, `harness_pdp_decisions_total`, `harness_pdp_allowed_steps_total`, `harness_reconcile_total`, `harness_step_reconciled_total`, `harness_resumes_total`, `harness_dependency_requests_total{dependency,method,outcome,code}`, `harness_dependency_request_duration_seconds`, `harness_webhook_events_total{outcome}`, `harness_persistence_failures_total{component}`, the gauges `harness_tasks{status}`, `harness_tasks_stuck`, `harness_approvals_waiting`, `harness_approvals_oldest_wait_seconds`, `harness_dependency_up{dependency}` (from the readiness probers), plus `harness_build_info{version,component}` and `harness_telemetry_dropped_total`. Instrument names are already the Prometheus names. Policy outcomes (`harness_policy_outcomes_total`) never touch `harness_task_failures_total`. Before a record reaches the OTLP bridge, attribute values the bridge can't represent are normalised (`logging.extraSink`): named basic types such as `failure.Class` or `coreloop.Outcome` become their underlying string/number, and durations their `String()` form (`1.5s`); stderr output is unchanged. The local compose stack sets `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_RESOURCE_ATTRIBUTES=deployment.environment=local` and `LOG_FORMAT=json` on the control-plane and runs the Collector → Prometheus/Loki/Tempo/Grafana pipeline ([`local-development.md` §7](../local-development.md#7-observability-stack)); `make task-logs TASK=<task_id>` prints one task's central log lines in time order ([runbook](../runbooks/observability.md)).

**Tracing.** With the endpoint set, both binaries also export spans (batch span processor, same failure isolation) and install the W3C Trace Context propagator. A task's work is a sequence of *segments*: each call of `Runner.Start`, `ReconcileTask`, `Resume` or the operator retry is one `task.segment` span (`task_id`, `segment_kind=start|reconcile|resume|retry`) that roots a **new trace** and ends when that call's loop returns (terminal, `waiting_approval` or `failed`), so no span is open across an approval wait. A segment links to the HTTP request that triggered it (`link.kind=request`) and, unless it is the first, to the previous segment's last span (`link.kind=previous_segment`, found through `TaskStore.LatestTraceContext`: the newest `task_events` row with a `trace_id` outside the triggering request's trace, since the webhook writes `approval.granted` and the admin retry writes `task.retried` in their own request traces). Under it: `round` (`round`, `outcome`) → `phase` (`phase`) → `step` (`step_id`, `step_type`, `invocation_id`, `blocking`, then `outcome`/`effective_timeout_s` from the launcher) → the `internal/control-plane/instrumented` client spans `pdp.evaluate`, `secrets.issue`/`secrets.revoke`/`secrets.get_webhook_secret`, `git.<method>` (e.g. `git.create_or_update_pr`), `launcher.launch`/`launcher.kill`/`launcher.extract_logs`. Under `launcher.launch`, the `otelgrpc` client span carries the trace to the launcher. The PDP and secrets HTTP clients use an `otelhttp` transport, so a `traceparent` header reaches those services too. The Gitea SDK has no context support, so nothing propagates to Forgejo; the `git.*` span still times the call. A failed span has status Error, and `error.class` holds the §2 failure class (`dependency` on a failed dependency call). The status description is the class too, never the error text, because error text isn't scrubbed of secrets. Span attributes are limited to `telemetry.SpanAttributeKeys` (ids and enumerations, never descriptions, prompts, agent output or credentials; TR-6). The `step` span is the attachment point reserved for agent observability (TR-8). Every `task_events` row takes `trace_id`/`span_id` from the span it was written in (`telemetry.StampEvents`, in both the Postgres store and the fake). So `task.accepted` is in the request's trace and also records `payload.request_trace_id`, while every later row is in its segment's trace. Both HTTP listeners run behind `otelhttp` (no spans for `/healthz`/`/readyz`), so the `http request` log line and the logs of any work it triggers carry the request's `trace_id`, which serves as the request ID (LG-8).

A missing required var makes the process `log.Fatalf` immediately (fail-fast, not fail-open). `PDP_MOCK_URL`/`SECRETS_MOCK_URL` are named for what currently sits behind them (see [`docs/local-development.md`](../local-development.md)) — the orchestrator itself only cares that something implementing `PolicyClient`/`SecretsClient` answers there.

## 7. Data model

Two Postgres schemas in the one `orchestrator` database:

**`orchestrator` schema** (role `orchestrator_app`, full CRUD) — live, resumable task state:

| Table | Key columns |
|---|---|
| `tasks` | `id` PK, `type`, `target_repo`, `branch`, `base_branch`, `pr_number`, `triggering_principal`, `bot_account`, `risk_tier`, `status` (`running`\|`waiting_approval`\|`stop_success`\|`stop_escalate`\|`failed`, enforced by a `CHECK`), `current_round`, `approval_issue_number`, `approved_by`, `prior_findings` (jsonb), `reason`, `updated_at`, `created_at` (= accepted), `error_class`, `retryable`, `retry_count`, `finished_at` |
| `rounds` | `(task_id, round_number)` PK — exists so `step_runs` has something to FK against |
| `task_events` | `id` bigserial PK, `task_id` FK, `at` (database clock), `round`, `step_id`, `invocation_id`, `type`, `payload` (jsonb), `trace_id`, `span_id` — append-only: `orchestrator_app` has `INSERT`/`SELECT` only (`UPDATE`/`DELETE` revoked) |
| `step_runs` | `id` PK, `(task_id, round_number)` FK, `step_id`, `step_type`, `invocation_id` (unique), `blocking`, `status` (`launched`\|`completed`\|`failed`), `exit_code`, `has_finding`, `structured_result` (jsonb, nullable — unknown until the step resolves) |

**`audit` schema** (role `orchestrator_audit_writer`, `SELECT`+`INSERT` only — no `UPDATE`/`DELETE`) — the append-only hash-chained trail: `audit.invocation_audit`, one row per PDP decision (`step_type='pdp-decision'`), per dispatched step (`step_type` = the step's own type), per verified approval (`step_type='approval'`, design §4.4), and per task's terminal outcome (`step_type='task-outcome'`; a verified rejection's terminal row carries `approved=false`/`approved_by`/`evidence` too). See `internal/control-plane/audit`'s package doc and `ComputeRowHash`/`VerifyChain` for the hash-chain mechanics.

Migrations: `deploy/migrations/001_roles.sql` → `002_orchestrator_schema.sql` → `003_audit_schema.sql` → `004_task_state.sql` → `005_task_description.sql` → `006_task_events_and_failure.sql` → `007_observability_roles.sql`, applied via `make migrate`. `006` adds the failure columns, the status `CHECK` and `task_events`; converts legacy `running` tasks whose `reason` starts `error:` into `failed`/`platform`/retryable; backfills `finished_at`; and writes one `task.migrated` event per task so every task has a timeline. It is idempotent, but stop the control-plane before applying it (a live `runLoop` could be flipped to `failed` mid-flight). `007` creates the read-only `grafana_reader` role for Grafana's single-task dashboard (D3): `SELECT` on `task_events` and on an operational column subset of `tasks` (not `description`, `prior_findings` or the identity columns), nothing on `rounds`/`step_runs`/`audit`, read-only sessions with a 10 s statement timeout. Its password comes from `GRAFANA_READER_DB_PASSWORD` (default `grafana_reader`), substituted by `deploy/migrate.sh`. Any Grafana viewer can send arbitrary SQL to the datasource, so this grant list is the boundary: a new `tasks` column stays invisible to Grafana until added to `007`. No new migration was needed for design §4.4 — every column it needs (`approval_issue_number`, `approved_by`, `reason`; `audit.invocation_audit`'s `approved`/`approved_by`/`evidence`) already existed, reserved but unpopulated, since `004_task_state.sql`.

A repo enabling the approve-phase gate also needs a `.harness/APPROVERS` file (one Forgejo username per line, `#`-comments/blank lines ignored) and a webhook registered against `POST /webhooks/forgejo` with a secret provisioned in `SecretsClient`'s webhook-secret pool — see [`docs/local-development.md`](../local-development.md).

## 8. Running it

`cmd/control-plane` is a standard Go binary, configured entirely by the environment variables in [§6](#6-configuration):

```sh
go build -o control-plane ./cmd/control-plane
./control-plane
```

It also builds into a container via `deploy/docker/control-plane.Dockerfile`. Either way, it expects its four dependencies (Git host, PDP, secrets service, launcher) and both Postgres schemas to already be reachable at the configured URLs/DSNs — it does not start or manage them.

For a complete local stack to develop and test against, see [`docs/local-development.md`](../local-development.md).

## 9. Testing

| Layer | Needs live dependencies? | Command |
|---|---|---|
| Unit | No | `go test ./...` |
| Integration | Yes | `make test-integration` |
| Spike (SDK coverage) | Yes | `make test-spike` |
| E2E smoke | Yes | `make test-e2e` |

Unit tests are the primary spec for `coreloop` (`internal/control-plane/coreloop/coreloop_test.go` — phase dispatch order, cardinality rules, prior-findings plumbing, the `alreadyCompleted` skip path, and the approve-phase gate's pause/skip behavior), `taskrunner` (`internal/control-plane/taskrunner/taskrunner_test.go` — round cap, blocking→advisory transitions, task-outcome auditing, reconciliation across a mix of no-row/`launched`/`completed`/unresolvable `step_runs`, and the full approve/reject pause-resume cycle using `approval.RealApprovalVerifier` against a fake store, not the scripted fake verifier), the failure model (`internal/control-plane/taskrunner/failure_test.go` — the failure-path table, retry compare-and-set and bound, policy outcomes never failing, the event sequence, heartbeats; `postgres_integration_test.go`, tag `integration`, needs `ORCHESTRATOR_DB_DSN` and optionally `ORCHESTRATOR_ADMIN_DB_DSN` to replay migration `006` — covers event atomicity, append-only grants, the concurrent-retry CAS and event trace IDs / `LatestTraceContext`; `grafana_reader_integration_test.go`, same tag, needs `GRAFANA_READER_DB_DSN` — `007`'s grants, with controls), tracing (`internal/control-plane/taskrunner/tracing_test.go` — the segment → round → phase → step tree with its identifiers, the request link, events carrying their span's IDs, the approval pause splitting segments with a previous-segment link, failed spans carrying `error.class`; `launcherclient/tracing_test.go` — trace context across the gRPC hop over `bufconn`), metrics (`internal/telemetry/*_test.go` — the label catalogue and view (CC-2), event→metric consistency on a scripted stream (MT-1), bounded labels, gauges; `internal/control-plane/instrumented/*_test.go` — decorators, MT-1 again through real runs, a run against a wedged OTLP Collector staying within noise of a no-op baseline (CC-4), and the negative test that no minted token, task description or agent output reaches the central log sink, an event payload, a metric label or a span, and that span attribute keys stay within `telemetry.SpanAttributeKeys`; `internal/telemetry/observability_config_test.go` — the checked-in dashboards and alert rules only use catalogue metrics and labels, every alert has a severity, an SLO and an existing runbook section, policy outcomes never page, and D3's SQL stays inside `007`'s grants with `task_id` escaped; the rules' own `promtool` tests run in `make lint-observability`), and the HTTP layer (`cmd/control-plane/handler_test.go` — `POST /tasks` replies `202` without waiting, `GET /tasks/{id}` reflects the eventual terminal outcome and 404s for an unknown task; `cmd/control-plane/webhook_test.go` — signature verification, the full approved/rejected paths, and both APPROVERS-membership and live-collaborator-role fail-closed cases, and one `harness_webhook_events_total` outcome per delivery), run entirely against `internal/control-plane/fakes` (one in-memory implementation per dependency interface) — no live dependency needed. See [`docs/local-development.md`](../local-development.md) for what the live-dependency layers need running and how to run them.

`internal/control-plane/e2e/smoke_test.go`'s `TestSmoke_ApprovalWebhookFlow` drives design §4.4 against the real running stack end to end: a real Forgejo label event, a real signed webhook delivery, real independent re-verification. It needs its own fixed scratch repo's webhook secret pre-provisioned in `SECRETS_MOCK_WEBHOOK_POOL_JSON` (single-quoted in `deploy/.env` — `make test-e2e`/`test-integration` source that file with real bash, which strips *unquoted* embedded double quotes, unlike Docker Compose's own `.env` parser) — see `deploy/.env.example`. `TestSmoke_MainFlow` also checks the log pipeline: the finished task's control-plane lines come back from Loki through `deploy/observability/task-logs.sh`, in time order, and `task_id`/`invocation_id`/`step_id`/`trace_id` are not Loki stream labels. It then reads the trace ID off the task's `round.started` event and polls Tempo (`TEMPO_URL`, default `http://localhost:3200`) until that trace holds the `task.segment`/`round`/`phase`/`step`/`pdp.evaluate`/`launcher.launch` spans from `control-plane` and a server span from `launcher-mock`. Finally it checks Grafana (`GRAFANA_URL`, default `http://localhost:3030`) serves dashboards D1–D6 and that D3's timeline query, run as an anonymous viewer, returns as many rows as `GET /tasks/{id}/events`. `TestSmoke_RequireHumanApprovalViaBaselinePolicy` changed meaning under this design: an approve-phase gate now dispatches its round's normal steps and reaches `waiting_approval`, not an immediate zero-launch `stop_escalate`.

## 10. Known gaps

[`full-pipeline-async-approval-design.md`](../designs/completed/full-pipeline-async-approval-design.md)'s implementation sequence (§8) is fully landed. Remaining gaps are pre-existing, not tracked by that design:

- **No launcher status-query RPC** — reconciliation approximates via `ExtractLogs` ([§3](#3-execution-model-coreloop-vs-taskrunner) above); a real implementation would want a dedicated status call.
- **A real `ContainerLauncher` now exists** (`cmd/container-launcher`, jailer/Firecracker-backed — see [`docs/components/container-launcher.md`](container-launcher.md)), but it isn't what this stack runs by default: `deploy/docker-compose.yml` still points `LAUNCHER_ADDR` at `launcher-mock`, since the real binary needs `/dev/kvm`, root, and host-level tap/nftables access that don't fit that compose file's portable, unprivileged shape. Swapping it in is a config change, not an orchestrator code change — the contract in [§5](#5-contracts) is unchanged either way. The manual steps are in [`coreloop-real-launcher-manual-run.md`](../plans/coreloop-real-launcher-manual-run.md). Expect serialized step execution with it ([§3](#3-execution-model-coreloop-vs-taskrunner)).
- **OPA policy engine and secrets backend are still mocked** — the orchestrator depends on both purely through the contracts in [§5](#5-contracts), so a conforming implementation can be substituted with no orchestrator code changes. `secrets-mock`'s webhook-secret pool (§7) is the same kind of static stand-in as its bot-token pool.
- **Observability is partly landed.** Task state/events/failure/retry, context-carrying structured logging, health endpoints, graceful shutdown, OTLP metrics and log export, and the launcher outcome contract exist; the Collector → Prometheus/Loki/Tempo/Grafana pipeline runs in the local compose stack with tracing, dashboards D1–D6 and SLO alert rules ([runbook](../runbooks/observability.md#2-dashboards-and-alerts)). Still to come (`docs/designs/active/platform-observability-design.md` PR G): the audit-chain verification job and its alert (SLO-7), ADR-5 signals such as egress denials, the `task_events` retention job, and access control in front of the observability UIs; also production Collector deployment on the hosts and real alert routing (Alertmanager has a null receiver). `harness_tasks*` gauges assume a single control-plane instance.
- **No horizontal control-plane scaling** — one process, one `TaskStore` connection pool; `Reconcile` assumes it's the only writer.
- **The solo-pilot approver/principal overlap** (ADR-9 §B's named limitation) — nothing stops the task's own `triggering_principal` from also being the one who labels the approval issue; a real second-approver requirement isn't enforced.
