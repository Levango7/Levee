# Verification Gates

This document describes LEVEE's verification gates (`internal/verify`), the
LEVEELang declarations that materialise them (`internal/dsl` →
`internal/engine/step_gates.go`), and the runtime configuration each gate
type needs.

## Phases

A gate is bound to exactly one of four pipeline moments:

| Phase | Runs | Failure effect |
|---|---|---|
| `pre_apply` | before any change is applied | run aborts, nothing changed |
| `post_batch` | after each batch completes | next batch blocked, rollback triggered |
| `post_apply` | after apply finishes | rollback of the whole run |
| `grace_period` | after a configurable cool-down post-apply | rollback of the whole run |

## From workflow declaration to runnable gate

A compiled plan carries gate *declarations* (`plan.PlanStep.Gate`, a
`dsl.GateSpec` with `Pre` / `Batch` / `Post` check lists). Before a run
starts, `engine.materializeStepGates` compiles every declaration into a named
`verify.Gate` and registers it with the runner's `verify.GateManager`.
Names are deterministic per step, timing and index:

```
step:<name>:pre:<i>      dsl.GateSpec.Pre   → verify.PhasePreApply
step:<name>:batch:<i>    dsl.GateSpec.Batch → verify.PhasePostBatch
step:<name>:post:<i>     dsl.GateSpec.Post  → verify.PhasePostApply
```

Re-running a runner over the same plan overwrites registrations rather than
duplicating them.

### Fail-closed policy

A declaration this process cannot execute is refused **at plan time**, before
any target is touched: `internal/wiring` asks the engine's
`PlanGateBlockers(p, gateRuntime)` inside `GeneratePlan` — the one funnel every
plan goes through (gRPC `PlanChange`, `levee plan --local`, and the re-plan
inside apply) — and returns `engine.ErrGateNotExecutable`, which the gRPC layer
maps to `FailedPrecondition`. Materialisation applies the **same** judgement
again, so the two halves cannot disagree.

Why plan time and not just materialisation: `RunPhase` materialises gates when
its phase begins, so a post-apply or post-batch declaration that turns out to be
unexecutable kills the run **after** earlier batches already modified targets —
the operator learns about a configuration gap mid-change, with rollback to sort
out. The refusal is not a ban on the gate type: wire the capability and the same
workflow plans.

Also refused here: unknown check types, invalid params, and an `slo` check bound
to a phase the engine never evaluates. A declared-but-unexecutable gate must
never masquerade as a passing one. The same philosophy applies inside the gates
themselves: configuration errors detected at construction time are surfaced by
`Check` as `Passed=false` plus an error (mirroring `CommandGate.policyErr`).

### GateRuntime configuration

Some gates need process-level wiring beyond the workflow YAML. The deployment
builds exactly one value for it — `Engine.gateRuntime()` in `internal/wiring`,
which both the plan-time refusal and `engine.WithGateRuntime(...)` read:

| Field | Backs | Configuration pointer |
|---|---|---|
| `PrometheusURL string` | `slo` gates | `--engine-gate-prometheus` flag, or the `verify.prometheus_url` config key as the file fallback (e.g. `http://prom:9090`). The flag wins when both are set; both empty fails closed. |
| `Approver verify.HumanApprover` | `human` gates | approver transport implementation wired by the host process |

The zero `GateRuntime` is valid for plans that only declare `cmd` / `probe`
gates. A plan declaring `slo` without `PrometheusURL`, or `human` without an
`Approver`, is refused at plan time with an explicit error naming the missing
configuration.

> **A human-gate transport now ships in `levee serve`.** `cmd/levee/serve_build.go`
> installs `wiring.WithGateApprover(approval.NewGateApprover(approvalSvc))`
> whenever the approval service exists. `approval.GateApprover` opens (or
> re-attaches to) a gate approval record keyed by `(run, gate)`, polls it every
> 2s until decided, and the operator answers with
> `levee gate approve|reject <run> <gate>` (its record is isolated from the
> change approval chain; a rejection is carried on the record status, not as an
> error — see `internal/approval/gate_approver.go`). Hosts that do not install
> an approver (tests, custom wiring) still fail closed at plan time with the
> missing-configuration error above.

> **`position` decides when a check runs, and all three declaration sites are
> executed.** A declaration's position keyword (`pre_apply` / `post_batch` /
> `post_apply`, spec §2.2) selects the `GateSpec` slot, and the slot is what binds
> a `verify.GatePhase`: `walkPlanGates` registers the workflow-level `gates:`
> entries, `batches.gate:`, and per-step `verify:` blocks alike. It did not used to
> work that way: `convertGate` filed every declaration in `GateSpec.Post`
> (`post_apply`), nothing populated `GateSpec.Batch` — the only slot bound to
> `PhasePostBatch` — and the walk covered step gates only, so a batch-level or
> workflow-level declaration was parsed, hashed into `plan_hash` and then run
> nowhere. Two consequences are now visible to authors: an `slo` check (which must
> run in `post_batch`) is declarable, and `examples/gate-templates/redis.yaml`
> really does run "after every batch" as its comment always claimed.
>
> That is a behaviour change, not a cleanup: a batch-level gate that has never run
> can now fail a batch that previously passed. See `CHANGELOG.md` and the
> `post_batch` routing row in `docs/product-roadmap.md`.

## Gate types

### `cmd` — command check (`command_gate.go`)

Runs a shell command through `GateInput.Channel`; judges exit code and
(optionally) stdout. No `GateRuntime` dependency; a missing channel reports
`Passed=false` ("missing channel") which fails the phase honestly.

> **执行方式（2026-10-06 起）**：run 路径会为这类门禁**逐台供通道**——`GateInput.ChannelFor`
> 由本次执行的会话缓存提供（`runExec.gateChannelProvider`），与步骤走同一条连接、同一份
> 租约、同一套凭据。规则是**目标全过才算过**：连不上的目标记失败而不是跳过，空目标集失败
> 关闭，失败结论点名每一台 offender。**升级注意**：在此之前该分支永远走 "missing channel"
> 失败关闭，即任何声明 cmd 门禁的工作流必然回滚；现在它会真正执行那条命令并按退出码判定。

| Param | Type | Default | Notes |
|---|---|---|---|
| `run` | string | — (required) | command line; subject to the verify-gate metacharacter blacklist |
| `expect_exit` | int | `0` | expected exit code |
| `expect_stdout` | string | unset | exact match after trailing-newline trim |
| `timeout` | duration | `30s` | per-attempt timeout |

### `probe` — http / tcp / script reachability probe (`probe_gate.go`)

Parameterised health probe. Needs **nothing** from `GateRuntime`: all knobs
live in the declaration's free-form `params:` mapping, validated strictly
(unknown keys are rejected fail-closed listing the valid keys).

Modes: `direct` (default) probes from the orchestrator's network position;
`remote` executes the check **from the target** and therefore needs a channel.
In a run, the engine supplies a channel *provider*, so a remote probe (and
`kind: script`, which always executes on the target) runs **once per declared
target and every target must pass** — a machine we cannot dial counts as failed,
not skipped, and the verdict lists all offenders in `failed_targets`. A probe
with no targets fails closed. `direct` probes never dial targets.

| Param | Type | Default | Applies to | Notes |
|---|---|---|---|---|
| `kind` | string | — (required) | all | `http` \| `tcp` \| `script` |
| `mode` | string | `direct` | all | `direct` \| `remote` |
| `url` | string | — (required for http) | http | supports `{target}` placeholder, expanded over **every** target (empty target list ⇒ one unexpanded request); all targets must pass or the failing target is named |
| `host_port` | string | — | tcp | `host:port` to test; `{target}` expansion supported; mutually exclusive with `port_from_target` |
| `port_from_target` | bool | `false` | tcp | parse `host:port` out of each `TargetIDs` entry instead |
| `expect_status` | string/int | `200-299` | http | range `"200-299"` or single code `"200"` / `200` |
| `body_contains` | string | unset | http direct | substring match on response body |
| `body_regex` | string | unset | http direct | regex match on response body |
| `script` | string | — (required for script) | script | multiline script, uploaded to `/tmp/.levee-probe-<8hex>` then executed; file removed either way |
| `interpreter` | string | `sh` | script | interpreter invoked as `<interpreter> <path>` |
| `timeout_seconds` | int | `10` | all | per-attempt timeout |
| `expect_exit` | int | `0` | script | expected script exit code |

Remote behaviour is **POSIX best-effort**: remote http shells out to
`curl -fsS -o /dev/null -w '%{http_code}' <url>` (pass = exit 0 and printed
status starts with `2`); remote tcp uses
`timeout 5 bash -c 'exec 3<>/dev/tcp/<host>/<port>'` (pass = exit 0).
Both require the corresponding tools on the target. In the run path a remote
probe is narrowed to one target per iteration, so each machine is asked about
its own address: `port_from_target` and `{target}` both resolve against that
single host, for **tcp** and **http** alike. (Remote http used to send the URL
exactly as declared, so `{target}` reached curl verbatim — an unresolvable
hostname, which made a probe written the way the param table advertises `url`
impossible to pass. It now expands into the command like remote tcp does.) A
caller that hands the gate one pre-dialed `Channel` instead of a provider keeps
the older single-machine behaviour: every address listed is checked on that one
channel and all must pass; the run path always supplies a provider.

### `slo` — Prometheus threshold query (`slo_gate.go`)

Instant PromQL query compared against a numeric threshold. Bound to the
**post_batch** phase; declaring it in any other timing is a materialisation
error. Declare it where the position reaches that phase — `batches.gate:`, a
step `verify:` block with `position: post_batch`, or a `gates:` entry with the
same position (see `examples/gate-templates/redis.yaml` for the shape).

Requires `GateRuntime.PrometheusURL`, sourced from the
`--engine-gate-prometheus` flag with the `verify.prometheus_url`
config key as the file fallback (the flag wins when both are
set); without it materialisation fails with
`slo gate "<name>" requires a Prometheus URL (--engine-gate-prometheus or verify.prometheus_url)`.

| Param | Type | Default | Notes |
|---|---|---|---|
| `query` | string | check's query field | PromQL instant expression; params override the classic field |
| `threshold` | float | — (required) | comparison operand |
| `comparison` | string | `lte` | `lt` \| `gt` \| `lte` \| `gte` (aliases `le`/`ge`/`eq` accepted); anything else is a hard error — never silently coerced |
| `timeout_seconds` | int | `5` | per-query HTTP timeout |

Behaviour: queries `{prometheus_url}/api/v1/query?query=<urlencoded>`;
a result with **zero series** fails closed; the first series' value is
compared. Query errors and threshold breaches retry per the SLOGate defaults
before reporting failure.

### `human` — blocking approval checkpoint (`human_gate.go`)

Calls `HumanApprover.RequestAndWait(ctx, runID, subject, reason)` at its
phase and passes only on explicit approval. Requires
`GateRuntime.Approver`; without one, materialisation fails naming the gate.

| Param | Type | Default | Notes |
|---|---|---|---|
| `reason` | string | `""` | presented to the approver |
| `timeout_seconds` | int | `1800` | wait budget; expiry/cancel ⇒ failed gate, not auto-pass |

Rejected / timed-out / cancelled decisions report `Passed=false` with a
clear message; approver transport failures additionally surface as errors.
The derived context honours parent cancellation, so aborting the run also
aborts the pending approval request.

**Limitations:** the MVP `HumanApprover` abstraction is single-approver and
blocking — no quorum / `min_approvers` semantics (workflow-level approvals
live in `internal/approval`) — and a slow approver delays its whole
`RunPhase` return, so give phases carrying human gates a sensible overall
deadline.

### `k8spolicy` — Kubernetes workload policy gate (`k8s_policy_gate.go`)

Evaluates Kubernetes workload manifests against the high-risk policy set in
`internal/k8spolicy` **before** the change is applied. It needs nothing from
`GateRuntime` and nothing from the cluster: the manifests travel in the
declaration, so the gate is executable in any deployment, including one that
has no Kubernetes access at all.

| Param | Type | Default | Notes |
|---|---|---|---|
| `manifests` | string list | — (required unless `manifest` is set) | workload manifests to evaluate; each entry may hold several `---`-separated documents |
| `manifest` | string | — (required unless `manifests` is set) | single-manifest form, for the common one-object case |

| Detail key | Meaning |
|---|---|
| `critical` | count of critical findings — a non-zero count **blocks** the phase |
| `warnings` | count of warning findings — reported, never blocking |
| `findings` | the findings themselves (`policy_id`, `severity`, `kind`, `name`, `path`, `message`, `remediation`) |
| `reason` | `manifest_unparsable` when a manifest could not be read |

Behaviour: a manifest that cannot be parsed is an **error, not a pass** — the
gate fails closed with `reason=manifest_unparsable`, because "the policy could
not run" and "the policy found nothing" must not look the same to the caller.
Critical findings block and name the offending field; warnings are reported
without blocking.

The policy set covers the privilege and hygiene of a workload — privileged
mode, privilege escalation, host namespaces and `hostPath`, root, added
capabilities, unpinned images, missing resource limits, `hostPort`, unmasked
`/proc`, the default service account, credentials written as literal
environment values, a writable root filesystem, capabilities that are never
dropped, missing liveness/readiness probes, and plaintext image registries.
Every finding carries a stable `policy_id`, the field path it was found at,
the reason, and the remediation.

#### Declaring it in workflow YAML

`internal/dsl` carries both declaration shapes through verbatim. A
multi-document set uses `manifests`; the common single-object case can use
`manifest`:

```yaml
gates:
  - position: pre_apply
    k8spolicy:
      manifests:
        - |
          apiVersion: apps/v1
          kind: Deployment
          metadata:
            name: api
          spec:
            template:
              spec:
                containers:
                  - name: api
                    image: registry.example.com/api:1.2.3
                    securityContext:
                      privileged: false
```

```yaml
steps:
  - name: rollout
    action: shell.exec
    args:
      cmd: "kubectl apply -f manifest.yaml"
    verify:
      position: post_apply
      k8spolicy:
        manifest: |
          apiVersion: v1
          kind: Pod
          metadata:
            name: demo
          spec:
            containers:
              - name: demo
                image: demo:1
```

Rules:

- Supply at least one of `manifests` / `manifest`; an empty block is refused
  at plan time. If both are present, `manifests` wins.
- The typed fields win over the same keys in `params`, so a `params.manifests`
  entry cannot shadow what the block declared; other `params` keys ride along.
- An empty block parses but is refused at plan time, and an unparsable
  manifest fails the gate closed (`reason=manifest_unparsable`). A gate that
  checked nothing must not look like a gate that found nothing.

## Script trust level

Probe scripts (and every other gate-authored command fragment such as probe
`url` / `host_port` / `interpreter`) are **trusted-author content**: they come
from compiled plans authored by operators, mirroring the executor's
shell-module trust level. They are deliberately **not** subject to the
verify-gate metacharacter blacklist (`validateGateCommand`) used for `cmd`
checks — a multiline script cannot express itself under those restrictions,
and plan authors already hold full control over executed step commands. Treat
plan sources with the usual supply-chain care.

## Templates

Runnable examples live under [`examples/gate-templates/`](../examples/gate-templates):

- `nginx.yaml` — cmd gate (`systemctl is-active nginx`) + direct http probe
  with `{target}` expansion;
- `mysql.yaml` — cmd gate (`mysqladmin ping` variant) + remote tcp probe of
  `3306`;
- `redis.yaml` — batch-timing remote tcp probe of port `6379`
  (`batches.gate.probe`).

They are kept parser-valid by `TestParseGateTemplates`
(`internal/dsl/parser_test.go`).
