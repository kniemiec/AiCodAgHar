# ContainerLauncher — developer guide

| | |
|---|---|
| **Status** | Living document — describes the current implementation; update it in the same change that makes it stale (see [`docs/components/README.md`](README.md)) |
| **Component** | `cmd/container-launcher` and the `internal/launcher/*` packages it's built from |
| **Design docs** | [`container-launcher-design.md`](../designs/completed/container-launcher-design.md) (lean v1 — implementation sequence §16: all eight steps landed); [`task-intent-propagation-design.md`](../designs/completed/task-intent-propagation-design.md) §6–7 (adds `TASK_DESCRIPTION` env → `templateData.Description` threading into `implement`/`implement-with-findings`/`review-with-commit`) |
| **Related ADRs** | [ADR-4](../architecture/week1-adr-4-blast-radius-and-sandboxing.md) (isolation/kill-switch/egress requirements this implements), [ADR-10](../architecture/week2-adr-10-microvm-launch-and-lifecycle-mechanics.md) (jailer/MMDS/vsock/egress mechanics), [ADR-8](../architecture/week1-adr-8-coding-agent-runtime-selection.md) (OpenHands headless invocation) |
| **Related plans** | [Firecracker MicroVM Launch PoC](../plans/firecracker-microvm-launch-poc.md) — the hands-on validation this implementation reuses directly rather than re-deriving |
| **Running it locally** | `mocks/launcher-mock` is the default local-dev backend ([`docs/local-development.md`](../local-development.md)); this document covers the real `cmd/container-launcher` binary, which needs `/dev/kvm` + root and can't run in that stack |

## 1. What it is

`ContainerLauncherService`'s production implementation: a gRPC+mTLS server, wire-compatible with `mocks/launcher-mock`, that runs each step invocation inside its own jailer-wrapped Firecracker microVM — real hardware-enforced isolation, not a container and not a mock. Per invocation it boots a real guest kernel/rootfs copied from a golden image, injects credentials and task data via Firecracker's MMDS device (never on the boot-time/image surface — ADR-1/ADR-2's requirement), captures the guest's structured result and event log over `vsock` (decoupled from the guest's own network path, so a network-level failure doesn't also blind the host), enforces a single-invocation egress allowlist via a host tap device + forward proxy + nftables rule, and tears the microVM down on completion, timeout, or an explicit `Kill`.

v1 runs **one invocation at a time**, and `launcherServer` enforces that itself: concurrent `Launch` calls queue for a single VM slot instead of colliding ([§4](#4-api--contracts)). [§8](#8-known-gaps) covers what that trades away.

## 2. Modularity

| Package | Responsibility |
|---|---|
| `cmd/container-launcher` | gRPC+mTLS entrypoint (`main.go`, runs `logging.Setup` and `egress.Setup` once at startup; `health.go` serves `/healthz` and `/readyz` on `LAUNCHER_HEALTH_ADDR`); `launcherServer` (`server.go`) implements the RPC surface, validates the invocation ID, resolves `PayloadRef` to a rendered prompt/command, serializes boots through its `vmSlot`, and tracks in-flight (running or queued) invocations for `Kill`; `firecrackerLauncher` (`launch.go`) is the real `vmLauncher` — boots the jailed microVM and drives it through to a result; `status.go` derives `RunResult.Status` and the fail-closed defaults from a `vsock` result |
| `internal/launcher/jailer` | `jailer` argv/path construction — `--chroot-base-dir`, `--cgroup-version 2` explicit (required on cgroup-v2-only hosts, PoC Step 5 finding) |
| `internal/launcher/fcapi` | Firecracker's own HTTP-over-unix-socket API client: `/boot-source`, `/drives`, `/machine-config`, `/network-interfaces`, `/mmds/config`, `/mmds`, `/vsock`, `/actions` |
| `internal/launcher/mmds` | V2 session-token-required MMDS config/injection on top of `fcapi` — the only mode exposed, since V1 has no guest-side authentication at all |
| `internal/launcher/vsock` | Host-side `vsock` listener, guest event-envelope decoding, and `Redact` — the literal-secret scrub every captured byte stream runs through before it can leave the launcher |
| `internal/launcher/prompts` | `PayloadRef` (== `StepID`, unchanged) → an OpenHands task prompt (`Render`, "openhands-prompt" mode) or a fixed guest shell command (`RenderCommand`, "command" mode) |
| `internal/launcher/egress` | Static, idempotent host-level tap device + nftables rule + forward-proxy setup, run once at launcher startup — not per invocation |
| `internal/launcher/guest` | `guest_wrapper.py` + its systemd unit — the guest-side half of every real invocation; baked into the golden image manually (there's no build automation for this — [§6](#6-running-it)) |

## 3. Lifecycle of one invocation

```mermaid
flowchart TB
    Launch["Launch RPC"] --> Render["PayloadRef -> prompt or command\n(prompts.Render / RenderCommand)\nunmapped -> InvalidArgument"]
    Render --> Slot["wait for vmSlot\n(one boot at a time;\nKill while queued -> killed)"]
    Slot --> Jailer["jailer starts: chroot + cgroup v2 + uid drop"]
    Jailer --> Stage["stage golden kernel/rootfs\n(plain copy, never hardlink+chown\n- PoC Step 5 ownership-mutation finding)"]
    Stage --> BootCfg["boot-source / drives / machine-config"]
    BootCfg --> Net["network-interfaces\n(the one static tap device egress.Setup owns)"]
    Net --> VsockCfg["vsock\n(only when a task or command was rendered)"]
    VsockCfg --> MmdsCfg["mmds/config + mmds\n(TASK/LLM_* or COMMAND, + HTTP(S)_PROXY;\nnever boot args)"]
    MmdsCfg --> Start["InstanceStart"]
    Start --> Wait{"task or command\nrendered?"}
    Wait -->|no| Grace["grace-period alive-check\n(the bare-boot trivial payload)"]
    Wait -->|yes| Guest["guest_wrapper.py:\nMMDS fetch -> OpenHands or command"]
    Guest --> Result["vsock: structured_result\nor command_result"]
    Grace --> Teardown["kill (if not already dead)\n+ remove jail directory tree"]
    Result --> Teardown
```

The guest's only route out is the host forward proxy on the tap gateway, so `launch.go` adds `HTTP_PROXY`/`HTTPS_PROXY` (`egress.Config.ProxyURL()`, i.e. `http://172.16.0.1:8888`) to every agent-stage and command MMDS payload. Callers don't supply it. Without it OpenHands fails every LLM call on name resolution and exits 0 with no structured result.

Every stage before `InstanceStart` fails closed — any error tears the microVM down and `Launch` returns `status: "error"`. Once running, an invocation ends one of four ways (`RunResult.Status`): `completed` (the guest reported a real result), `timed_out` (the launcher's own ceiling fired first), `killed` (an explicit `Kill` RPC pre-empted it — `context.WithCancelCause` distinguishes this from any other cancellation), or `error` (guest crash, or a missing/malformed result). The last three all fail closed — `has_blocking_finding: true` for agent-stage, a synthetic non-zero exit code for deterministic-step — never a false-clean default.

`vsock.Listen` `chown`s the host-side `<uds_path>_<port>` socket file to the jailed process's own uid/gid (`LAUNCHER_JAILER_UID`/`GID`) — the same treatment jailer itself gives `/dev/kvm`/`/dev/net/tun`. Without it the socket file is owned by whoever the launcher process runs as (typically root), and Firecracker's own `connect(2)` to it on the guest's behalf — issued as the unprivileged jailed uid — fails with `EACCES` (`AF_UNIX` connect requires write permission on the target for the connecting process). This doesn't surface as a visible error: the guest's own `vsock_connect()` retries just keep failing and it gives up, which looks host-side like `WaitForResult`'s `Accept()` never firing at all — confirmed against a real KVM boot, not theoretical.

When an invocation doesn't complete cleanly, the launcher logs the last 4 KiB of the guest's event log (redacted, ANSI escapes stripped) at `warn`, marked `logging.Sensitive()` so it stays on stderr and never reaches a central log store. The control-plane doesn't call `ExtractLogs` for failed launches, so this log line is often the only place the failure cause shows up. The guest wrapper reports OpenHands' `ConversationErrorEvent` (code + detail) as the failure reason, instead of only "structured result unreadable".

Both guest modes start from a wrapper-made clone: `clone_repo` builds the URL from `FORGEJO_URL` (a base URL), `TARGET_REPO` and `FORGEJO_TOKEN`, checks out `BRANCH`, and fails the invocation with an `error` envelope if the clone fails. Agent-stage mode also fails when `BRANCH` is empty rather than cloning the default branch (and `prompts.Render` refuses to render either agent prompt without it), since the agent commits. A missing or unclonable branch is therefore a failed launch, not a blocking structured result. Agent-stage clones full history and runs OpenHands with the checkout as its working directory (git identity preconfigured), so the prompts tell the agent the repo is already cloned rather than asking the LLM to assemble a clone URL. The clone only sets up git push, so the review prompt still names `FORGEJO_URL`/`FORGEJO_TOKEN` for posting PR comments through the Forgejo API. Command mode clones with `--depth 1`.

Teardown removes the invocation's jail directory tree (which covers the API socket, the `vsock` UDS, and the staged image copies — all nested under it) and kills the guest process if it isn't already dead. The tap device is **not** part of per-invocation teardown: [§10](../designs/completed/container-launcher-design.md#10-egress-v1-single-static-setup-not-pooled-automation) of the design treats egress as a static, process-lifetime setup, matching what the PoC itself observed (killing a guest doesn't tear its tap device down).

## 4. API / contracts

Implements `api/proto/launcher/v1/launcher.proto`'s `ContainerLauncherService` — the exact contract `mocks/launcher-mock` implements, so nothing on the orchestrator side changes to point at this binary instead of the mock (`LAUNCHER_ADDR` + the mTLS cert SANs — see [`docs/components/orchestrator.md`](orchestrator.md) §6).

`PayloadRef` → real behavior mapping (`PayloadRef == StepID`, unchanged):

| `StepID` | Mode | Behavior |
|---|---|---|
| `implement` | `openhands-prompt` | Fresh-round or with-prior-findings template, chosen by whether `PRIOR_FINDINGS_JSON` is present; both variants also splice in `TASK_DESCRIPTION` — the human-authored task description, quoted as explicitly-untrusted context — when present |
| `review-with-commit` | `openhands-prompt` | Review template; also receives `TASK_DESCRIPTION` as untrusted background context when present — the first context ever injected into a review prompt (task-intent-propagation design §3/§7) |
| `unit-tests` | `command` | A fixed guest shell command (`internal/launcher/prompts`'s small, closed `StepID`→command map — no path yet from a repo's own `.harness/stages.yaml` to a real per-repo test command, [§8](#8-known-gaps)) |
| *(anything else)* | — | `codes.InvalidArgument` — fails closed, matching the mock's "unknown payload_ref" behavior |

`ExitCode` semantics differ by `StepType`: **agent-stage**'s is the guest wrapper's own exit code (`0` even when `has_blocking_finding: true` — a finding is information, not a launcher failure, matching the mock's existing behavior); **deterministic-step**'s is the guest command's real exit code, propagated directly (`DeterministicStepExecutor` derives `HasFinding` straight from `ExitCode != 0`).

`InvocationId` must match `[A-Za-z0-9_-]`, since it's embedded in jail paths and jailer's `--id`. Anything else gets `codes.InvalidArgument`. The orchestrator's `executor.InvocationID` produces `<task_id>-r<round>-<step_id>`, which satisfies this. `launcher-mock` doesn't validate the ID, so only the real launcher catches a bad format.

**Serialized execution.** Every microVM shares the one tap device, guest CID and MAC (`egress.DefaultConfig`, `launch.go`'s `guestCID`/`guestMAC`), so a second concurrent boot would fail with `EBUSY` on `tap0`. `launcherServer.Launch` therefore holds a single-slot `vmSlot` channel for the whole boot-to-teardown of an invocation. The orchestrator's `coreloop.fanOut` still dispatches a phase's steps concurrently (e.g. `review-with-commit` + `unit-tests`), and the extra `Launch` calls just block in the launcher until the slot frees up. If a wait lasts more than a second, `vm slot acquired` is logged with the wait time. The invocation timeout (`resolveTimeout`) starts only once the slot is acquired, so queue time doesn't count against it. Callers do see a longer RPC, though.

**Outcome and timings (LA-1…LA-3).** Every `LaunchResponse` carries, besides the legacy `status` string, an enumerated `outcome` and three durations. `classify` (`server.go`) maps `completed` → `COMPLETED`, `timed_out` → `TIMEOUT`, `killed` → `KILLED`, and `error` → `GUEST_ERROR` if the booter had reached the guest (`InstanceStart` succeeded and it was waiting on the guest; `bootOutcome.reachedGuest`), else `BOOT_FAILURE`. A guest that dies within the bare-boot grace period is still a boot failure. `queue_wait` is time spent waiting for `vmSlot`. `boot` is slot acquired → `InstanceStart`. `guest_run` is `InstanceStart` → completion, timeout, kill or crash. A request killed while queued is `KILLED` with zero `boot`/`guest_run`. `started_at` is still taken before the queue, so it includes `queue_wait`. `effective_timeout_seconds` reports the timeout actually applied: the request's if positive, else `LAUNCHER_DEFAULT_TIMEOUT_SECONDS`.

**Delivery on failure.** gRPC sends no response body with a non-OK status, so a failed `Launch` returns `codes.Internal` with the `LaunchResponse` attached as a status detail (`failedLaunch`). `launcherclient.Client.Launch` turns that into `*launcherclient.LaunchError{Result, Outcome}`, which the executors classify (`boot_failure`/`killed` → infrastructure, retryable; `timeout`/`guest_error` → agent, terminal). Old clients ignore the detail. Against an old server, new clients see no detail and fall back to the gRPC code. `InvalidArgument` and render errors carry no detail, because nothing was launched. `launcher-mock` speaks the same contract: `COMPLETED`, or `GUEST_ERROR` with the detail attached when a fixture fails, with zero durations and the request's timeout echoed.

**Metrics** (`internal/telemetry/launcher.go`, exported only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set): `launcher_invocations_total{outcome,step_type}`, `launcher_queue_depth` (requests waiting for the slot), `launcher_queue_wait_seconds`, `launcher_boot_seconds`, `launcher_guest_run_seconds`, `launcher_vm_seconds_total` (boot + run) and `launcher_redactions_total` (secret values replaced by `vsock.RedactCounted`), all by `step_type`. Step types other than `agent-stage`/`deterministic-step` are labelled `other`. Plus `harness_build_info` and `harness_telemetry_dropped_total`.

**Traces** (same endpoint condition). The gRPC server runs `otelgrpc`'s server stats handler, so a `Launch` call continues the caller's W3C trace: its server span is a child of the control-plane's `launcher.launch` client span. `Launch` puts `task_id`, `step_id`, `invocation_id`, `step_type` and the final `outcome` on it, and on a failed launch marks it Error with `error.class` = the outcome label (`boot_failure`, `timeout`, `guest_error`, `killed`). The error text is never used. Under it are sibling stage spans: `launcher.queue_wait` (`server.go`, failed with `killed` when Kill pre-empts a queued call), then `launcher.jail_setup` → `launcher.image_stage` → `launcher.vm_boot` → `launcher.guest_run` → `launcher.result_extract` (`firecrackerLauncher.Launch`, `launch.go`; the last covers the outcome mapping and `vsock.RedactCounted` after the guest finished). The stages are driven by a small sequencer (`tracing.go`, `stageSpans`): each boundary ends one span and starts the next, and whichever stage is open when `Launch` returns is the one marked failed. `jail_setup` also includes the jailer start and the API-socket wait, and `vm_boot` covers the Firecracker API calls through `InstanceStart`. The bare-boot path has no `result_extract`. Teardown runs inside the last stage. `launcher-mock` has the same server handler, plus `task_id`/`step_id`/`invocation_id` on the span. It exports only traces (service `launcher-mock`), so a local trace shows the launcher side of the hop.

`Kill` cancels a `Launch` call via a per-invocation `context.CancelCauseFunc`, registered as soon as the request is accepted. That covers an invocation that's running and one that's still queued for the slot. A queued one returns `status: "killed"` without ever booting. Called after the invocation already finished, `Kill` returns `Killed: false`. That's not an error: it's a legitimate race, not a caller mistake.

## 5. Configuration

Environment variables `cmd/container-launcher/config.go` reads:

| Variable | Required | Purpose |
|---|---|---|
| `TLS_CA_CERT` / `TLS_SERVER_CERT` / `TLS_SERVER_KEY` | Yes | mTLS server identity — unchanged from the mock's contract |
| `LAUNCHER_CHROOT_BASE_DIR` | Yes | jailer's `--chroot-base-dir`; must already exist (jailer canonicalizes it and errors if it doesn't — it does not create the base dir itself). Must be on a real (non-`nodev`) filesystem — `/tmp` is commonly `tmpfs` mounted `nodev` on Linux, which makes jailer's own `/dev/net/tun`/`/dev/kvm` device nodes inside the chroot unusable (`PUT /network-interfaces` fails with "Open tap device failed: ... Permission denied" even though ownership/mode are correct); confirmed on this host (`findmnt -T /tmp` shows `nodev`). Must also be short: this path, joined with `firecracker/<invocation-id>/root/run/firecracker.socket`, is the real host-side Unix domain socket address (unlike the jailed process's own view, which only ever sees the tiny in-chroot path) and Linux caps `sockaddr_un.sun_path` at 108 bytes total — `jailer.Config.SocketPath` fails fast with a clear error if this would be exceeded, but keeping `LAUNCHER_CHROOT_BASE_DIR` under ~40 characters avoids it entirely even with a long (e.g. UUID) invocation id |
| `LAUNCHER_IMAGE_ROOT` | Yes | Directory holding the golden `vmlinux` kernel and `rootfs.ext4` — copied (never hardlinked) into each invocation's jail |
| `LAUNCHER_JAILER_BINARY` / `LAUNCHER_FIRECRACKER_BINARY` | Yes | Paths to the `jailer`/`firecracker` binaries (v1.16.1 x86_64 is what the PoC validated) |
| `ADDR` | No (default `:9443`) | gRPC listen address, matching the mock |
| `LAUNCHER_HEALTH_ADDR` | No (default `127.0.0.1:9444`) | Plain-HTTP listener for `GET /healthz` (always 200) and `GET /readyz` (503 listing failing check names). The gRPC port is mTLS-only, so probes need their own listener. Ready = egress setup finished, `LAUNCHER_JAILER_BINARY`/`LAUNCHER_FIRECRACKER_BINARY` executable, `LAUNCHER_IMAGE_ROOT` readable, `/dev/kvm` opens. There is no database check — the launcher has none. The listener starts before egress setup, so `/readyz` reports `egress` failing while setup runs |
| `LAUNCHER_JAILER_UID` / `LAUNCHER_JAILER_GID` | No (default `123150`/`123150`) | The dedicated non-root uid/gid jailer drops privileges to, and the uid the static tap device is created for ([`internal/launcher/egress`](#2-modularity)) |
| `LAUNCHER_DEFAULT_TIMEOUT_SECONDS` | No (default `1800`) | Hard ceiling applied whenever `LaunchRequest.TimeoutSeconds <= 0` — true of both executors today; a positive caller-supplied value overrides it |
| `LAUNCHER_FAILED_LOG_DIR` | No (off when unset) | If set, a failed launch writes its full redacted guest event log to `<dir>/<invocation_id>-<UTC timestamp>.log` (always a new file, mode 0600, ANSI stripped, so a resumed step's repeat failure doesn't overwrite the first log) in addition to the 4 KiB tail logged at `warn`. Off by default because the log is sensitive agent output. Nothing prunes the directory |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | No (unset → no telemetry export) | OTLP/gRPC endpoint for metrics, non-sensitive logs and traces (`internal/telemetry`; sampling via `OTEL_TRACES_SAMPLER`/`_ARG`, default `parentbased_always_on`, so the caller's sampling decision wins; standard `OTEL_*` variables apply). Exports are asynchronous and bounded, so an unreachable Collector never slows a launch. Telemetry is flushed (≤ 5 s) when `Serve` returns. There is no signal handling, so a killed process loses its last export interval. Next to the local compose stack, use `http://127.0.0.1:4317` (the Collector's host-loopback port) and `OTEL_RESOURCE_ATTRIBUTES=deployment.environment=local`; the launcher's lines then appear in `make task-logs` beside the control-plane's ([runbook §4](../runbooks/observability.md#4-across-hosts-production-shape)) |
| `LOG_LEVEL` / `LOG_FORMAT` | No (default `info`/`text`) | `internal/logging`, shared with `cmd/control-plane`. `debug` adds every boot stage, each vsock envelope and the rendered prompt's prefix (sensitive: stderr only). Every line of an invocation — including vsock and teardown — carries `task_id`/`step_id`/`invocation_id` from the context `Launch` builds from the request. `info` logs one line per RPC plus `launch accepted`/`microVM started`/`launch finished`. `LOG_FORMAT=json` switches to JSON output. Env values are never logged, only their keys |
| `LAUNCHER_LLM_API_KEY` / `LAUNCHER_LLM_MODEL` | No | The coding agent's own LLM credentials — platform-level, not per-invocation (unlike `FORGEJO_TOKEN`, which arrives per-invocation in `LaunchRequest.Env`); only merged into MMDS for agent-stage invocations, so a deployment that only ever runs deterministic-step invocations doesn't need them |
| `LAUNCHER_LLM_BASE_URL` | No | Overrides the agent's LLM endpoint (exported to OpenHands as `LLM_BASE_URL`, agent-stage only, omitted when empty). Use it to run against a local OpenAI-compatible server, e.g. Ollama: `http://<host>:11434/v1` with `LAUNCHER_LLM_MODEL=openai/<tag>` and any non-empty `LAUNCHER_LLM_API_KEY`. Requests still go through the guest's forward proxy, so the proxy must be able to reach that address |

A missing required var makes the process `log.Fatalf` immediately, same fail-fast convention as `cmd/control-plane`.

`internal/launcher/egress.DefaultConfig` fixes the tap device name/addressing (`tap0` at `172.16.0.1/30`, guest at `172.16.0.2/30`), the guest subnet the proxy allows (`172.16.0.0/24`), the proxy (tinyproxy on port `8888`), and the nftables table name — all hardcoded, matching the PoC's own validated values exactly rather than exposed as new configuration (design §10 frames this as a fixed, reused-as-is setup).

## 6. Running it

Needs `/dev/kvm`, root (jailer requires it to set up the chroot/cgroup/uid-drop before exec'ing Firecracker), and host-level tap/nftables access — it cannot run in the existing mock `docker-compose` stack (`deploy/docker-compose.yml` stays mock-only, portable to macOS and hosted CI). Locally it runs as a root process on the Docker host. `deploy/docker-compose.real-launcher.yml` is only a control-plane overlay: it points the compose `control-plane` at that host process (the `launcher-mock` name resolves to the host gateway, matching the server cert's SAN) drops `launcher-mock`'s host port so it can't hold `:9443`, and sets the control-plane's `LAUNCH_FORGEJO_URL` to the guest-reachable tap gateway (`http://172.16.0.1:3000`, overridable via `LAUNCH_FORGEJO_URL` in `deploy/.env`; the base mock stack ignores that variable). Stop `launcher-mock` before starting the real launcher. Design §13's containerised shape (`privileged: true`, `/dev/kvm` device-mapped, `network_mode: host`) or an equivalent host-level systemd unit is **not built** — see [§8](#8-known-gaps).

Two things this repo does not automate:

- **Golden image baking.** `internal/launcher/guest/guest_wrapper.py` and `guest-wrapper.service` run from the golden rootfs, not from this repo, so a change to either does nothing until it's baked in. They must be copied into the image and the systemd unit enabled. Locally that's done by `~/firecracker-poc/rootfs/bake-guest-wrapper.sh`, a host-side script outside this repo; see step 2 of the [manual-run runbook](../plans/coreloop-real-launcher-manual-run.md). The golden-image build/update pipeline itself is out of scope for the design.
- **The guest's own static network config.** `guest_wrapper.py` assumes `eth0` already has `172.16.0.2/30` configured by the image's own boot-time network setup, matching the PoC's image exactly (there's no DHCP server on the tap side to assign one dynamically).

Once those exist and the env vars in [§5](#5-configuration) point at them:

```sh
go build -o container-launcher ./cmd/container-launcher
sudo ./container-launcher   # jailer needs root
```

## 7. Testing

| Layer | Needs live deps? | Command | What it proves |
|---|---|---|---|
| Unit | No | `go test ./...` | `fcapi` against a fake HTTP-over-UDS server; `PayloadRef`→prompt/command mapping; `RunResult.Status` derivation and fail-closed defaults; instant-exit-0 detection; redaction; `resolveTimeout`/`statusForCancellation`; `egress`'s command-building, proxy-config idempotency and `ProxyURL`; invocation-ID validation; VM-slot serialization (`TestLaunch_SerializesConcurrentInvocations`) and killing a queued invocation (`TestKill_PreemptsQueuedInvocation`); one test per `LaunchOutcome` including boot vs guest error, the response delivered as an error detail, queue wait measured across two concurrent launches, the effective timeout, and the launcher metrics (`outcome_test.go`); `RedactCounted`; the client-side detail round trip and old-server fallback (`internal/control-plane/clients/launcherclient/client_test.go`, in-memory gRPC); trace context across the gRPC hop (`launcherclient/tracing_test.go`); the server span's identifiers/outcome, the `queue_wait` span, the stage-span sequence and the real `Launch`'s early-failure `jail_setup` span (`tracing_test.go`); basic teardown |
| Integration (real KVM) | Yes — `/dev/kvm` + root | `make test-launcher-kvm` | `TestLaunchKVM_BareBootTrivialPayload`: a real jailed Firecracker microVM boots end-to-end through this package's own code (jailer/fcapi/mmds/vsock/egress) with a trivial payload, called in-process against the real `*launcherServer`. `TestLaunchKVM_AgentStageRealForgejo`: one real OpenHands agent-stage invocation against a real Forgejo repo and branch. It runs only when `LAUNCHER_LLM_*`, `FORGEJO_URL`/`FORGEJO_TOKEN`, `TARGET_REPO` and `BRANCH` are set, and skips otherwise |
| E2E (real KVM + control-plane + real Forgejo) | Yes | Manual: [`coreloop-real-launcher-manual-run.md`](../plans/coreloop-real-launcher-manual-run.md) | A real task driven through `control-plane` → real gRPC server → microVMs: branch creation, generate, PR, then review + unit-tests. Not automated ([§8](#8-known-gaps)) |

`make test-launcher-kvm` fails fast with a clear message if `/dev/kvm` isn't present and readable/writable, before ever invoking `go test` — it's gated to a self-hosted or nested-virtualization-enabled runner, never standard hosted CI or the macOS dev loop. The Go test itself (`cmd/container-launcher/launcher_kvm_test.go`, build-tagged `launcherkvm` so `go test ./...` never picks it up) skips — rather than fails — if `/dev/kvm` or any of the real-binary/golden-image env vars from [§5](#5-configuration) aren't set, so it degrades gracefully when run directly outside `make`.

## 8. Known gaps

Real, needed work the design names as deliberately out of scope for this lean v1 — see [`container-launcher-design.md`](../designs/completed/container-launcher-design.md) §15 for the full list and rationale. The concrete, currently-missing pieces:

- **No concurrency.** v1 runs one invocation at a time: a single fixed `guestCID`, MAC and tap device, and a per-invocation *full copy* of the image (not the reflink/COW mechanism named as the follow-up design's primary subject). Concurrent `Launch` calls no longer collide, because they queue on `vmSlot` ([§4](#4-api--contracts)). The cost is wall-clock time: a review phase's steps run back to back, not in parallel, and one long invocation holds up every other task's steps on the same launcher.
- **No orphan-sweep-on-restart, no retry-with-backoff on teardown failure.** Teardown is happy-path-and-explicit-kill only; a launcher crash mid-invocation can leak a jail directory.
- **`GrantedScopes` is accepted but not enforced.** The proxy currently allows a fixed CIDR, not a policy-driven per-invocation allowlist.
- **No automated end-to-end test through the control-plane.** A real OpenHands invocation is covered in-process by `TestLaunchKVM_AgentStageRealForgejo`, and the full control-plane → launcher → PR path only by the manual runbook ([§7](#7-testing)). There's no `make test-launcher-e2e`.
- **No containerised or systemd deployment of the launcher itself.** `deploy/docker-compose.real-launcher.yml` only reroutes the control-plane to a launcher run by hand on the host; design §13's privileged/KVM compose service or a host-level systemd unit isn't built.
- **Privilege confinement and the gVisor fallback** (ADR-4) are both out of scope — this is a single privileged process, and there is no documented, explicit fallback path.
