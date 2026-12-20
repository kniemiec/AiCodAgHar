# Observability runbook

| | |
|---|---|
| **Status** | Living document, started in PR D of [`platform-observability-design.md`](../designs/active/platform-observability-design.md). PR E added the trace procedure, and PR F added the dashboards and one section per alert |
| **Scope** | Finding what happened to one task, the dashboards, what each alert means and how to start on it, and what to do when the pipeline itself is down (OP-2) |

The pipeline: both binaries export metrics, non-sensitive logs and traces over OTLP to a Collector on their host (`OTEL_EXPORTER_OTLP_ENDPOINT`). The Collector forwards logs to Loki, metrics to Prometheus (remote write) and traces to Tempo. Grafana reads all three. Locally the whole pipeline is part of `make compose-up` (`deploy/docker-compose.observability.yml`; ports in [`local-development.md` §7](../local-development.md#7-observability-stack)).

## 1. One task, from one ID

You need the `task_id` (`task-<n>`, from the `POST /tasks` response, `GET /admin/tasks?status=…`, or the review PR's branch name `task/<task_id>`).

| What | How | Source of truth |
|---|---|---|
| **Timeline** (state changes, rounds, steps, approvals, failure) | `curl -s localhost:8080/tasks/<task_id>/events` | `orchestrator.task_events` in Postgres; never lossy |
| **Current state** (status, `error_class`, `retryable`) | `curl -s localhost:8080/tasks/<task_id>` | `orchestrator.tasks` |
| **Logs**, both components, time order | `make task-logs TASK=<task_id>` (= `deploy/observability/task-logs.sh <task_id> [days]`) | Loki, 14-day retention; lossy |
| **Traces**, one per segment (start, each resume/retry/reconcile) | trace IDs: `curl -s localhost:8080/tasks/<task_id>/events \| jq -r '.events[].trace_id' \| sort -u`; then Grafana → Explore → Tempo, paste one | Tempo, 7-day retention; lossy |
| **Audit trail** (policy decisions, step outcomes, hash chain) | `psql` query in [`local-development.md` §4](../local-development.md#4-using-it) | `audit.invocation_audit` |

`task-logs.sh` runs `{service_name=~"control-plane|container-launcher"} | task_id="<task_id>"` against Loki (`LOKI_URL`, default `http://localhost:3100`) over the last 30 days, pages through the whole window, and prints one line per record: time, service, level, message, then the record's fields (`round`, `step_id`, `invocation_id`, `error_class`, …). In Grafana → Explore → Loki, the same query works directly; `task_id` is a field (structured metadata), not a stream label, so it goes after the `|`, never inside `{…}`.

Two things are deliberately **not** in Loki: records marked sensitive (the launcher's prompt prefix, guest event-log tail and structured results, the executor's structured-result line) stay on each process's stderr only (`docker compose -f deploy/docker-compose.yml logs control-plane`, or the launcher host's process manager). Agent output and task descriptions never reach the central store.

**Reading a trace.** A task is not one trace: each stretch of work (`segment_kind` = `start`, `resume` after approval, `retry`, `reconcile` after a restart) is its own trace rooted at a `task.segment` span. An approval wait is therefore the gap *between* two traces, never one open span. Follow a task forward or back through the segment's span links: `previous_segment` points at the last span of the stretch before, and `request` points at the HTTP request (`POST /tasks`, the approval webhook, the admin retry) that triggered it. The `task.accepted` event is in that request's trace (`payload.request_trace_id`). Under the segment: `round` → `phase` → `step` → `pdp.evaluate` / `secrets.*` / `git.*` / `launcher.launch` → the launcher's own server span, with `launcher.queue_wait`, `jail_setup`, `image_stage`, `vm_boot`, `guest_run` and `result_extract` showing where one launch's time went (real launcher only; `launcher-mock` has just the server span). A failed span is red and carries `error.class`. Use the step span's `invocation_id`, or the `trace_id` field on any log line, to jump between logs, events and traces. `trace_id` is also the request ID on the control-plane's `http request` log line (LG-8).

**All of it on one page:** Grafana → *Harness D3 · Single task* (`http://localhost:3030/d/harness-task?var-task_id=<task_id>`). It shows the task row, wall time and approval wait, the `task_events` timeline and a per-step table from Postgres, the selected segment's trace from Tempo (click a `trace_id` in the timeline to switch segments), and the task's Loki lines for the dashboard's time range. Postgres is read through the read-only `grafana_reader` role (migration `007`), which can read `task_events` and a column subset of `tasks` (never `description`, `prior_findings`, `step_runs` or the audit schema).

A task that failed: its `task.failed` event and `GET /tasks/{id}` carry `error_class`/`retryable`, and `task-logs` shows the `task failed` error line with the `dependency` and error text. A retryable failure is resumed by an operator: `curl -X POST localhost:8090/admin/tasks/<task_id>/retry -d '{"operator":"you"}'` (admin listener, host loopback only).

## 2. Dashboards and alerts

**Dashboards** (Grafana → folder *Harness*, provisioned from `deploy/observability/grafana/dashboards/`; edit the JSON in the repo, since UI edits are refused):

| Dashboard | Use it for |
|---|---|
| D1 · Fleet (`/d/harness-fleet`) | What is running, stuck, waiting or failed now; accepted/finished/failed in the range; duration percentiles; failures by class; webhook intake, resumes and reconciliation |
| D2 · Loop quality (`/d/harness-loop-quality`) | Rounds per task, first-round clean rate, round-cap hit rate, convergence by round number, trends; phase and step durations and outcomes |
| D3 · Single task (`/d/harness-task`) | One `task_id`: timeline, steps, trace, logs (§1) |
| D4 · Launcher (`/d/harness-launcher`) | Queue depth and wait, boot and guest-run time, outcomes, redactions, VM time; plus the control-plane's view of `Launch` (the only launcher data locally: `launcher-mock` exports no metrics) |
| D5 · Dependencies (`/d/harness-dependencies`) | Availability of PDP and secrets issuer; rate, error ratio and latency per dependency (Git host, PDP, secrets issuer, launcher, Postgres) and method; persistence failures and dropped telemetry |
| D6 · Governance (`/d/harness-governance`) | PDP decisions, approvals and their turnaround, policy outcomes, and the launches-vs-allowed-steps check behind SLO-8 |

Every dashboard except D3 has an *Environment* variable (`deployment_environment`, from `OTEL_RESOURCE_ATTRIBUTES`).

**Alerts** live in `deploy/observability/prometheus/rules/harness-slo.yml`, and `make lint-observability` runs their unit tests (`prometheus/tests/`) with `promtool`. Severity is a label: `page` (act now), `warn` (act today), `notify` (someone should look). Alertmanager has a null receiver, so alerts show at `http://localhost:9093` and in Prometheus → Alerts, but nothing is routed to people (ADR-5 leaves routing to process). Thresholds are provisional. Policy outcomes (PDP deny, rejected approval, round cap, invalid phase config) are never failures and never page (AL-3). Audit-chain verification (SLO-7) gets its alert with its metric in PR G.

### HarnessTaskStuck

*Page, SLO-1.* A `running` task has written no `task_events` row for longer than `STUCK_TASK_INTERVAL` (default 30m). That includes step heartbeats, which come every `HEARTBEAT_INTERVAL` (5m) while a step runs. So the control-plane's goroutine for it is gone or blocked outside a step.

1. Find it: `curl -s localhost:8080/admin/tasks?status=running` (admin listener, host loopback) and pick the oldest `since`, or use D1's *Stuck* stat.
2. Look at its last events and logs (§1). The last event tells you where it stopped: a `step.launched` with no `step.resolved` and no heartbeat means the step goroutine died; a `round.finished` with nothing after means the runner stopped between rounds.
3. Did the control-plane restart? Startup reconciliation resumes `running` tasks (`harness_reconcile_total`, D1 *Startup reconciliation*). If it did not, restart it (`docker compose -f deploy/docker-compose.yml restart control-plane`): reconciliation re-queries launched steps through the launcher and continues the round.

### HarnessTaskFailureRateHigh

*Page, SLO-2.* More than 10% of the tasks accepted in the last hour entered `failed` (at least 5 accepted). Policy outcomes are not counted.

1. D1 *Failures by class* says which class dominates. `dependency` and `infrastructure` are retryable, `platform` and `agent` are terminal.
2. `dependency`: the `dependency` label names it. Go to D5 and see [HarnessFailClosedDependencyDown](#harnessfailcloseddependencydown) / [HarnessDependencyErrorRateHigh](#harnessdependencyerrorratehigh). `infrastructure`: launcher boot failures or kills (D4 *Outcomes*). `agent`: guest timeouts or errors, usually one target repo or model. `platform`: a bug, so read the `task failed` error lines (`make task-logs`) of one or two failed tasks.
3. Once the cause is fixed, retry the retryable ones: `curl -s 'localhost:8090/admin/tasks?status=failed'`, then `curl -X POST localhost:8090/admin/tasks/<task_id>/retry -d '{"operator":"you"}'` (at most `TASK_MAX_RETRIES` times).

### HarnessLauncherQueueWaitHigh

*Warn, SLO-3.* Over 15 minutes, the p95 time a `Launch` waited for the launcher's single VM slot is above 10 minutes. Tasks still finish, just late.

1. D4: is *Queue depth* high because of volume (many launches), or are *Guest run time* / *Boot time* unusually long (each launch holds the slot longer)?
2. Long guest runs: look for steps running near `LAUNCHER_DEFAULT_TIMEOUT_SECONDS` (D4 *Outcomes* shows `timeout`). Long boots: the launcher host's own logs.
3. Sustained volume is a capacity issue: the launcher runs one VM at a time by design.

### HarnessFailClosedDependencyDown

*Page, SLO-4.* The control-plane's readiness prober (every 10s) cannot reach the PDP or the secrets issuer, and has not for 30s. Both are fail-closed, so new rounds fail with `dependency`/retryable until it is back. The control-plane's `/readyz` also returns 503 meanwhile.

1. `curl -s localhost:8080/readyz` names the failing check; D5 *Fail-closed dependencies* shows which one.
2. Check the service: locally `docker compose -f deploy/docker-compose.yml ps pdp-mock secrets-mock` and its logs. Note that the prober counts *any* HTTP answer as up, so a wedged-but-answering service shows as up (see the error-rate alert instead).
3. After recovery, retry the tasks that failed meanwhile (see [HarnessTaskFailureRateHigh](#harnesstaskfailureratehigh) step 3).

### HarnessDependencyErrorRateHigh

*Warn, SLO-4.* More than 5% of the control-plane's calls to one dependency (`git_host`, `pdp`, `secrets_issuer`, `launcher`, `postgres`) returned an error for 10 minutes.

1. D5 *By method* shows which method fails, and *Latency p95* whether it is slow too.
2. The control-plane's `warn`/`error` lines for that dependency: Grafana → Explore → Loki, `{service_name="control-plane"} | dependency="<dep>"`, or `docker compose -f deploy/docker-compose.yml logs control-plane`.
3. `launcher` errors include launches that ended in a guest error or timeout (an agent outcome). Compare with D4 *Outcomes* before blaming the launcher itself.

### HarnessApprovalWaitingTooLong

*Notify, SLO-5.* A task has been in `waiting_approval` for more than 24 hours. Nothing is broken; a human decision is pending.

1. `curl -s 'localhost:8090/admin/tasks?status=waiting_approval'` lists them oldest first, with `age_seconds`. The task's `approval_issue_number` (`GET /tasks/<task_id>`) is the issue in the target repo where an approver comments.
2. Nudge an approver listed in the repo's `APPROVERS`, or close the issue to reject.

### HarnessRoundCapRateHigh

*Warn, SLO-6.* More than 20% of the tasks accepted in the last 24 hours stopped at the round cap with blocking findings still open (at least 5 accepted). This is loop quality, not a fault.

1. D2: is it one target repo or step (*Step outcomes*, *Convergence by round*)? A step that blocks every round (e.g. a failing test the agent cannot fix) shows as low convergence at every round number.
2. Look at the reviews on a few capped tasks' PRs and their `round.finished` events (`blocking_steps`).

### HarnessLaunchesExceedPolicyAllows

*Page, SLO-8.* In the last hour the launcher ran at least one more invocation than the steps the control-plane's PDP allow decisions resolved. Something may have launched work without passing the policy gate (ADR-5). Treat it as a security event until explained.

1. D6 *Policy-gate consistency*: compare the launcher's count, the control-plane's `Launch` calls and the allowed steps. If the control-plane's `Launch` calls match the allowed steps, the extra launches did not come from this control-plane.
2. On the launcher host, list the invocations of the last hour (its logs carry `task_id`/`step_id`/`invocation_id`) and match each `invocation_id` against `task_events` (`step.launched`). An invocation with no `step.launched` row is the one to chase.
3. A control-plane restart resets its counters (the rule uses `increase`, which handles resets), but a second control-plane instance against the same launcher would cause this. Only one is supported.

### HarnessFailedTaskUnattended

*Notify, design-added D-1.* At least one task has been in `failed` for an hour, and nobody has retried or closed it. SLO-2's volume guard does not fire for a single failure, so this rule catches it.

1. `curl -s 'localhost:8090/admin/tasks?status=failed'`, then `GET /tasks/<task_id>` for `error_class`, `retryable` and `reason`.
2. Retryable and the cause is gone: `POST /admin/tasks/<task_id>/retry`. Terminal (`platform`, `agent`) or out of retries: it stays `failed`. Record the outcome where your team tracks such tasks. The gauge counts it until the task is removed, so expect this alert to keep notifying for terminal failures.

### ObservabilityComponentDown

*Warn, SLO-9.* Prometheus has not been able to scrape the Collector, Loki or Tempo for 10 minutes, so that signal (metrics, logs or traces) is being lost. Tasks are unaffected (CC-4).

1. `docker compose -f deploy/docker-compose.yml ps <service>` and its logs; restart it (§3).
2. `task_events` and the processes' stderr still hold everything in the meantime (§3).

### ObservabilityControlPlaneMetricsAbsent

*Warn, SLO-9.* No control-plane metric has reached Prometheus for 10 minutes. Either the control-plane is down, or its OTLP export or the Collector → Prometheus remote write is broken.

1. Is the control-plane up? `curl -s localhost:8080/healthz`.
2. If it is: is `OTEL_EXPORTER_OTLP_ENDPOINT` set on it? Does its stderr show `telemetry export error` lines? Does the Collector's log show remote-write errors? (§3 table.)

## 3. When the pipeline itself is down

Telemetry is lossy by design: the SDKs export asynchronously through bounded queues and drop on overflow, so a dead Collector, Loki or Prometheus never slows or fails a task (CC-4). What is lost is only what was exported while it was down.

| Symptom | First check | Still available |
|---|---|---|
| `make task-logs` says "Loki query failed" | `docker compose -f deploy/docker-compose.yml ps loki otel-collector`; `curl localhost:3100/ready` | `task_events` timeline (`/tasks/{id}/events`), stderr (`docker compose … logs control-plane`) |
| `task-logs` finds nothing for a task you know ran | The Collector's log: `docker compose … logs otel-collector`; is `OTEL_EXPORTER_OTLP_ENDPOINT` set on the process? Older than 14 days → past Loki retention | Same as above |
| Metrics missing in Prometheus/Grafana | `curl -s localhost:9090/api/v1/targets` (the pipeline's own components, `up`); `harness_telemetry_dropped_total` on the process once it is back | `task_events` and the gauges' source tables |
| A task's events have no `trace_id` / Tempo says trace not found | Is `OTEL_EXPORTER_OTLP_ENDPOINT` set on the process (events only get IDs when it traces)? `OTEL_TRACES_SAMPLER` set to drop? Spans reach Tempo a few seconds after they end, and a segment's root ends only when it stops (terminal, `waiting_approval`, `failed`); older than 7 days → past retention | `task_events` timeline, logs |
| Collector up but exporting fails | Collector log (exporter errors name the backend); the process's stderr shows rate-limited `telemetry export error` lines | — |

Restarting any pipeline service is safe: `docker compose -f deploy/docker-compose.yml restart <service>`. Their data is in named volumes (`prometheus-data`, `loki-data`, `tempo-data`, `grafana-data`, `alertmanager-data`); `make compose-down` keeps them, `docker compose … down -v` deletes them.

## 4. Across hosts (production shape)

In production each host runs its own Collector, with exporters pointed at the observability host; all traffic is outbound from the hosts (CC-8). Every log stream and metric series carries `service_name` (`control-plane` / `container-launcher`), `host_name` and `deployment_environment`, so one task's lines from both hosts merge by time in `task-logs`. Ordering across hosts assumes their clocks are synced (NTP/chrony).

The local stack runs `launcher-mock`, which exports traces but no logs, so locally `task-logs` shows control-plane lines only, and a trace shows only the mock's server span under `launcher.launch`, without the stage spans. To check the two-component path by hand on a Linux/KVM host: run the real `container-launcher` with `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4317` (the Collector publishes 4317/4318 on host loopback) and `OTEL_RESOURCE_ATTRIBUTES=deployment.environment=local`, switch the control-plane to it (`deploy/docker-compose.real-launcher.yml`), run a task, and confirm `make task-logs` shows `container-launcher` lines interleaved with `control-plane` ones. In the same run, open the task's trace in Tempo: under each `launcher.launch` there should be a `container-launcher` server span with the six `launcher.*` stage spans (TR-2/TR-3 across two hosts; not verifiable locally).
