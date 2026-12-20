# Local development environment

| | |
|---|---|
| **Status** | Living document — describes the current local dev/test setup; update it in the same change that makes it stale |
| **Scope** | Bringing up a full local stack to develop and test against: the real orchestrator ([`cmd/control-plane`](components/orchestrator.md)) plus a real Git host and Postgres, with its other three dependencies — the Policy Decision Point, secrets/credential issuer, and step launcher — currently filled by local stand-in implementations under `mocks/` (each satisfies the same contract a real implementation would; see [`docs/components/orchestrator.md`§5](components/orchestrator.md#5-contracts)) |

This is a testing/dev-environment concern, not part of the orchestrator's own architecture — for what the orchestrator *is*, see [`docs/components/orchestrator.md`](components/orchestrator.md).

## 1. What's in the stack

| Service | Stands in for | Source | Port |
|---|---|---|---|
| `control-plane` | — (the real orchestrator) | `cmd/control-plane` | `8080` (API), `127.0.0.1:8090` (admin: retry, waiting/failed listing — host loopback only) |
| `pdp-mock` | Policy Decision Point | `mocks/pdp-mock` | `8081` |
| `secrets-mock` | Secrets / credential issuer | `mocks/secrets-mock` | `8082` |
| `launcher-mock` | Step launcher | `mocks/launcher-mock` | `9443` (mTLS only) |
| `forgejo` | Git host (real) | `codeberg.org/forgejo/forgejo:16` | `3000` (UI/API), `2222` (SSH) |
| `postgres` | `orchestrator` + `audit` schemas (real) | `postgres:16-alpine` | `5432` |
| `otel-collector`, `prometheus`, `loki`, `tempo`, `grafana`, `alertmanager` | — (the real observability pipeline) | `deploy/docker-compose.observability.yml` | host loopback only — see [§7](#7-observability-stack) |

`pdp-mock` computes real decisions by reading `.harness/*.yaml` live from Forgejo. `launcher-mock` is fixture-driven but performs real Forgejo side effects (commits, comments) using the credential injected for each step. `secrets-mock` hands out a static, pre-provisioned bot-token pool. None of the three persist meaningfully beyond process lifetime.

## 2. Prerequisites

Go toolchain, Docker + Docker Compose, `openssl` (cert generation).

## 3. Bring it up

```sh
cp deploy/.env.example deploy/.env
#    (edit passwords if you want; the defaults are fine for local dev)

make compose-up          # Forgejo + Postgres + the 3 mocks + control-plane + observability pipeline; generates dev mTLS certs
make bootstrap-admin      # mints a Forgejo admin token, recreates pdp-mock/control-plane to pick it up
make migrate               # applies deploy/migrations/*.sql
make seed                  # provisions bot accounts + the global-baseline and sample-repo config repos
```

**Upgrading an existing stack across migration `007`** (read-only `grafana_reader` role for the D3 dashboard): `make migrate`, then `docker compose -f deploy/docker-compose.yml up -d grafana` so Grafana picks up the Postgres datasource and its password (`GRAFANA_READER_DB_PASSWORD`, default `grafana_reader`; change it in `deploy/.env` before both steps if you want another). No control-plane restart is needed.

**Upgrading an existing stack across migration `006`** (failed status, `task_events`): stop the control-plane first — `docker compose -f deploy/docker-compose.yml stop control-plane` — then `make migrate`, rebuild (`docker compose -f deploy/docker-compose.yml build control-plane`) and `up -d`. `006` converts tasks the old code left `running` with an `error:` reason into retryable `failed` tasks, and a live `runLoop` could otherwise be flipped mid-flight. Afterwards, `GET /tasks/{id}/events` shows a task's timeline and, for a retryable failure, `curl -X POST localhost:8090/admin/tasks/<id>/retry -d '{"operator":"you"}'` resumes it.

**Health and logs.** `curl localhost:8080/healthz` and `/readyz` (readiness needs both Postgres pools and the PDP/secrets mocks reachable; a `503` body names the failing checks, the control-plane log says why). The compose control-plane logs JSON (`LOG_FORMAT=json`), so `task_id`/`round`/`step_id`/`invocation_id`/`host`/`version` are fields, and it ships metrics and non-sensitive logs to the Collector ([§7](#7-observability-stack)); `make task-logs TASK=<task_id>` prints one task's lines. The control-plane stops cleanly on `docker compose stop` (SIGTERM, 5 s drain).

After that: Forgejo at `http://localhost:3000` (admin login `forgejo-admin` / `changeme-local-only` — **not** the reserved `admin` username), `control-plane` at `http://localhost:8080`.

**If you change code** in `cmd/control-plane`, `mocks/pdp-mock`, `mocks/launcher-mock`, `mocks/secrets-mock`, or anything they import, rebuild the relevant image(s) — `docker compose up -d` alone does not rebuild:

```sh
docker compose -f deploy/docker-compose.yml build control-plane pdp-mock launcher-mock secrets-mock
docker compose -f deploy/docker-compose.yml up -d control-plane pdp-mock launcher-mock secrets-mock
make seed   # re-seeds .harness/stages.yaml and restarts secrets-mock/pdp-mock/control-plane
```

`go test`'s result cache doesn't know about a rebuilt image — pass `-count=1` to force a real re-run of a live-stack test rather than trusting a stale "(cached) ok".

Teardown: `make compose-down`. `make seed` is idempotent and safe to re-run any time (resets the two config repos, mints fresh bot tokens).

## 4. Using it

```sh
curl -s -X POST http://localhost:8080/tasks \
  -H "Content-Type: application/json" \
  -d '{
    "target_repo": "forgejo-admin/sample-repo",
    "risk_tier": "low",
    "triggering_principal": "manual-test",
    "bot_account": "requesting-account",
    "description": "Manual test task — describe the change to implement here"
  }' | python3 -m json.tool
```

Only `target_repo` is required — `branch` defaults to `task/<task_id>`, and there's no `task_type`/`pr_title`/`pr_body` anymore (task-intent-propagation design §5 dropped upfront PR creation from `POST /tasks` entirely, along with the fields that configured it). See [`docs/components/orchestrator.md`§4](components/orchestrator.md#4-api) for the response shape (a `202` — poll `GET /tasks/{id}` for progress) and how the review PR gets opened instead. Other scenarios against the seeded sample repo:
- `"risk_tier": "high"` → the global-baseline policy repo requires human approval at that tier; the task reaches `waiting_approval` once its normal round steps finish clean (design §4.4 — an approve-phase gate doesn't imply zero launches).
- Posting a real Forgejo issue titled/bodied with the change to implement, then opening it as a `write`-collaborator, triggers the same flow via the issue-opened webhook (task-intent-propagation design §3) instead of a direct `POST /tasks` call — see [`docs/components/orchestrator.md`§4](components/orchestrator.md#4-api)'s `POST /webhooks/forgejo` section.

### Trying the approval webhook flow (design §4.4)

The seeded sample repo doesn't have `.harness/APPROVERS` or a webhook, so a `waiting_approval` task there will sit forever without one. To actually clear a gate locally:

1. Set `WEBHOOK_APPROVAL_ENABLED=true` on `control-plane` (already the default in `deploy/docker-compose.yml`).
2. Add a `.harness/APPROVERS` file to the target repo listing the Forgejo username that will label the issue.
3. Register a webhook on that repo pointing at `http://control-plane:8080/webhooks/forgejo` (in-network address — Forgejo, not your host, delivers it), `content_type: json`, with some secret.
4. Provision that same secret in `secrets-mock`: `SECRETS_MOCK_WEBHOOK_POOL_JSON='{"<owner>/<repo>":"<secret>"}'` in `deploy/.env` — **single-quote the whole value**. `make test-e2e`/`test-integration` source `deploy/.env` with real bash (`set -a; . deploy/.env`), which strips *unquoted* embedded double quotes; Docker Compose's own `.env` parser doesn't have this problem, but a value that has to work in both places needs the outer single quotes regardless.
5. `GET /tasks/{id}` for `approval_issue_number`, then label that issue `approved` or `rejected` as the user from step 2.

`internal/control-plane/e2e/smoke_test.go`'s `TestSmoke_ApprovalWebhookFlow` does exactly this against its own fixed scratch repo — read it for a fully worked example, including the `webhook.ALLOWED_HOST_LIST` note below.

Verify side effects directly:

```sh
# Forgejo
set -a; . deploy/.env; set +a
curl -s -H "Authorization: token $FORGEJO_ADMIN_TOKEN" \
  "$FORGEJO_URL/api/v1/repos/forgejo-admin/sample-repo/issues/1/comments"

# Postgres audit trail
docker compose -f deploy/docker-compose.yml exec -T postgres \
  env PGPASSWORD=orchestrator_audit_writer \
  psql -U orchestrator_audit_writer -d orchestrator -c \
  "SELECT invocation_id, step_type, policy_decision, status FROM audit.invocation_audit WHERE task_id = 'task-...' ORDER BY id;"

# Postgres task state
docker compose -f deploy/docker-compose.yml exec -T postgres \
  env PGPASSWORD=orchestrator_app \
  psql -U orchestrator_app -d orchestrator -c \
  "SELECT id, status, current_round FROM orchestrator.tasks ORDER BY created_at DESC LIMIT 5;"
```

## 5. Testing against the stack

| Layer | Needs | Command | What it proves |
|---|---|---|---|
| Integration | `compose-up` + `bootstrap-admin` + `migrate` | `make test-integration` | Each production client against its real/stand-in counterpart — incl. mTLS enforcement, the Postgres-role privilege test, and the tamper-detection test |
| Spike | `compose-up` + `bootstrap-admin` | `make test-spike` | `code.gitea.io/sdk/gitea` actually covers `GitHostClient`'s surface |
| E2E smoke | Full stack + `make seed` | `make test-e2e` | The real system, driven through its real HTTP API — see `internal/control-plane/e2e/smoke_test.go`. `TestSmoke_MainFlow` also checks that the task's control-plane lines come back from Loki via `task-logs.sh`, in time order, and that `task_id` is not a stream label (needs `curl` + `jq`; `LOKI_URL` overrides `http://localhost:3100`), that its trace is in Tempo, and that Grafana serves D1–D6 and D3's timeline query returns the task's events (`GRAFANA_URL` overrides `http://localhost:3030`) |
| Alert rules | Docker (not the stack) | `make lint-observability` | `promtool` checks `prometheus.yml` and runs the alert rules' unit tests (`deploy/observability/prometheus/tests/`): each alert fires on synthetic series, stays quiet on a near miss, and policy outcomes never page |

### Using a local LLM (Ollama on Windows) for agent steps

The compose stack uses `launcher-mock`, so it never calls an LLM. To run real agent steps without API costs, run the real launcher (see `docs/components/container-launcher.md`) against Ollama on another machine on your LAN.

**On the Windows machine**

1. Install Ollama from ollama.com (runs as a tray app) and pull a model. For a 16 GB GPU, start with `gpt-oss:20b`; `devstral:24b` (built for OpenHands-style agents) is stronger but only fits at a reduced context (~16k), and anything that spills out of VRAM becomes very slow. Pick a model with tool-calling support. Check actual sizes with `ollama show <model>`.
   ```powershell
   ollama pull gpt-oss:20b
   ```
2. Make it listen on the LAN (it binds to `127.0.0.1` by default) and raise the context length — OpenHands prompts are large and a small context truncates silently:
   ```powershell
   setx OLLAMA_HOST "0.0.0.0:11434"
   setx OLLAMA_CONTEXT_LENGTH "32768"
   setx OLLAMA_KEEP_ALIVE "30m"
   ```
   `setx` doesn't affect running processes: right-click the tray icon → **Quit**, then start Ollama again. (Newer versions also have an "Expose Ollama to the network" toggle in Settings.)
3. Open the firewall for the launcher host only (Administrator PowerShell). Ollama has no authentication.
   ```powershell
   New-NetFirewallRule -DisplayName "Ollama LAN" -Direction Inbound -Protocol TCP `
     -LocalPort 11434 -Action Allow -RemoteAddress <launcher-host-ip> -Profile Private
   ```
   If `Get-NetConnectionProfile` shows the network as Public, either switch it with `Set-NetConnectionProfile -NetworkCategory Private` or drop `-Profile Private`.
4. Find the machine's IP with `ipconfig` (a DHCP reservation keeps it stable) and disable sleep while tests run.

**On the launcher host** — verify, then configure:

```sh
curl http://<windows-ip>:11434/api/tags
curl http://<windows-ip>:11434/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"gpt-oss:20b","messages":[{"role":"user","content":"hi"}]}'
```

```sh
LAUNCHER_LLM_BASE_URL=http://<windows-ip>:11434/v1
LAUNCHER_LLM_MODEL=openai/gpt-oss:20b
LAUNCHER_LLM_API_KEY=ollama        # must be non-empty; Ollama ignores it
```

Notes: the guest reaches Ollama through the launcher's forward proxy (tinyproxy), so the proxy host must be able to route to the Windows machine. The review phase uses the same model as implement. Small local models may fail tasks for model reasons (invalid tool calls, loops) — separate that from observability problems when reading `task_events`. If Ollama runs inside WSL2 rather than natively, it isn't LAN-reachable without mirrored networking or `netsh interface portproxy`.

## 6. Troubleshooting

- **`pdp-mock` / `control-plane` crash-looping with "required env var FORGEJO_TOKEN is not set."** Expected before `make bootstrap-admin` has minted a token on a first-ever `compose-up` — it recreates both containers once the token exists. If you see this after that, check `deploy/.env` actually has `FORGEJO_ADMIN_TOKEN` set.
- **A migration you just applied doesn't seem to take effect.** Postgres client connections (including `control-plane`'s pool) can cache prepared-statement type metadata from before a schema change. Restart the affected container after altering a column type.
- **`make seed` fails with a password/auth error for a bot account.** If a bot account already exists with a different password than `cmd/seed` expects, it deletes and recreates it — expected and safe for these throwaway local accounts.
- **A webhook to `control-plane` never arrives; Forgejo logs `webhook can only call allowed HTTP servers (check your webhook.ALLOWED_HOST_LIST setting)`.** Forgejo's own SSRF guard blocks webhook delivery to private/loopback addresses by default — but `control-plane` is only ever reachable at a private compose-network address from Forgejo's side, so the default silently breaks every approval webhook in this exact topology. `deploy/docker-compose.yml` sets `FORGEJO__webhook__ALLOWED_HOST_LIST: "private,loopback"` on the `forgejo` service for this reason; if you're seeing this, that service definition changed or the container hasn't picked it up (`docker compose up -d forgejo` to recreate it).
- **`make compose-up` fails with `include` unknown / not allowed.** The stack pulls `deploy/docker-compose.observability.yml` in with a top-level `include:`, which needs Docker Compose ≥ 2.20 (`docker compose version`).
- **`make task-logs` prints nothing for a task that ran.** Logs reach Loki asynchronously (a second or two after the line); records older than 14 days are past retention; and `launcher-mock` exports no logs (only traces), so only control-plane lines appear. More in [`runbooks/observability.md` §3](runbooks/observability.md#3-when-the-pipeline-itself-is-down).

## 7. Observability stack

`deploy/docker-compose.observability.yml` (platform-observability design §11), included by `deploy/docker-compose.yml`, so `make compose-up`/`compose-down` and every `docker compose -f deploy/docker-compose.yml …` command cover it. Config is under `deploy/observability/<service>/`. Ports are published on **host loopback only**, since none of these has authentication yet. No pipeline container gets a database DSN.

| Service | Image (pinned) | Host port | Role | Retention (provisional) |
|---|---|---|---|---|
| `otel-collector` | `otel/opentelemetry-collector-contrib:0.162.0` | `127.0.0.1:4317` (OTLP/gRPC), `:4318` (OTLP/HTTP) | Receives OTLP from the binaries; logs → Loki (`/otlp`), metrics → Prometheus (remote write, `service_name`/`host_name`/`deployment_environment` labels on every series), traces → Tempo | — |
| `prometheus` | `prom/prometheus:v3.15.1` | `127.0.0.1:9090` | Metrics; also scrapes the pipeline's own components (`up{job=…}`) | 30 d (`--storage.tsdb.retention.time`) |
| `loki` | `grafana/loki:3.7.9` | `127.0.0.1:3100` | Logs. Stream labels: `service_name`, `host_name`, `deployment_environment` only; `task_id`, `round`, `step_id`, `invocation_id`, `trace_id` are structured metadata | 14 d (`limits_config.retention_period`, compactor) |
| `tempo` | `grafana/tempo:2.10.10` | `127.0.0.1:3200` | Traces: the control-plane's task/round/phase/step/dependency spans and `launcher-mock`'s server span for each `Launch` | 7 d (`compactor.compaction.block_retention`) |
| `grafana` | `grafana/grafana:13.2.4` | `127.0.0.1:3030` | Prometheus, Loki, Tempo and Postgres datasources provisioned (Postgres as the read-only `grafana_reader` role, migration `007`); dashboards D1–D6 in folder *Harness*, from `grafana/dashboards/*.json` (UI edits refused). Anonymous viewer access; admin `admin` / `GRAFANA_ADMIN_PASSWORD` (default `changeme-local-only`) | — |
| `alertmanager` | `prom/alertmanager:v0.34.1` | `127.0.0.1:9093` | Receives the SLO alerts from `prometheus/rules/harness-slo.yml`; null receiver, nothing is routed to people | — |

The audit trail's and `task_events`' retention are unchanged (ADR-5; the `task_events` retention job is PR G).

The compose `control-plane` sets `OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4317`, `OTEL_RESOURCE_ATTRIBUTES=deployment.environment=local`, `OTEL_METRIC_EXPORT_INTERVAL=15000` (15 s, quicker than the SDK's 60 s) and `hostname: control-plane-host` (the `host_name` label). It has no `depends_on` on the Collector: telemetry is lossy, a missing Collector never blocks a task. `launcher-mock` sets the same endpoint and `hostname: launcher-host`, and exports traces only (service `launcher-mock`). A process on the host (e.g. the real launcher) exports to `http://127.0.0.1:4317`.

```sh
make task-logs TASK=<task_id>      # every Loki line for one task, time order (deploy/observability/task-logs.sh)
curl -sG localhost:9090/api/v1/query --data-urlencode 'query=harness_tasks' | jq .   # a metric
curl -s localhost:8080/tasks/<task_id>/events | jq -r '.events[].trace_id' | sort -u   # the task's trace IDs (one per segment)
curl -s localhost:3200/api/traces/<trace_id> | jq '[.batches[].scopeSpans[].spans[].name]'   # one trace's spans
# Grafana: http://localhost:3030 → Dashboards → Harness (D1–D6); one task: http://localhost:3030/d/harness-task?var-task_id=<task_id>
# Grafana → Explore (Tempo: paste a trace ID; Loki: a trace_id field links to Tempo)
curl -s localhost:9090/api/v1/alerts | jq '.data.alerts[] | {alert: .labels.alertname, state}'   # active alerts
make lint-observability            # promtool: config check + alert rule unit tests
```

Finding a task's logs, timeline and traces, and what to do when the pipeline is down: [`docs/runbooks/observability.md`](runbooks/observability.md).
