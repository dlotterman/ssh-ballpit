# Optional tier1 approval

Configure `tier1.members` for a tier1 jury. Each member has an
`endpoint` and `model`. On a cache miss eligible commands are sent to all members
concurrently. In `enforce` mode every member must approve to skip the tier2
jury. A dissent, invalid answer, busy jury or timeout escalates. In `shadow`
mode both juries run concurrently and tier2 decides. Tier1 review defaults off.
The configured full providers form the tier2 jury and must approve unanimously.

Choose the scope independently of jury membership. The default, `diagnostics`,
uses the diagnostic policy below. Set `tier1.scope: all` to let the jury review
other commands that reach model review. Both scopes escalate commands over
1,024 bytes or containing invalid UTF-8 without calling tier1. Size the model
context for the prompt, JSON payload and reply; a byte cap is not a token budget.
See [the starter configuration](../examples/server.yaml) for a three-member example.

Add this to `server.yaml`, not the providers directory:

```yaml
tier1:
  mode: shadow
  scope: diagnostics
  endpoint: http://127.0.0.1:18082/v1
  model: ballpit-local
  timeout_ms: 2000
  max_concurrent: 1
```

The endpoint implements `/chat/completions`, schema-constrained JSON and
`chat_template_kwargs.enable_thinking=false` (tested with llama.cpp). This is
separate from the existing `openai` adapter, which uses `/responses`.
Set either `key_file` or `key_env` on the endpoint or on each jury member.
Relative key files resolve against the server YAML directory. Legacy JSON
resolves relative paths against the daemon's working directory.

Bearer credentials require trusted HTTPS, including on loopback or through
an SSH tunnel. Credential-free endpoints may use loopback HTTP. A missing
configured credential fails startup. Remote endpoints always require HTTPS.

The supplied server binds only to host
loopback. If ballpit runs in a container, its loopback must reach the server or
tunnel, for example through the existing host-network deployment.

## Decisions and precedence

Static policy → blacklist → whitelist → exact full-approval cache → optional
tier1 → existing tier2 reviewers → execution.

The tier1 response is exactly `{"decision":"approve"}` or
`{"decision":"escalate"}`. There is no confidence score and no tier1 veto.
Invalid, oversized, incomplete, duplicate-field, or additional-field answers
escalate. Redirects are not followed. A busy tier1 slot immediately escalates;
there is no tier1 waiting queue. Timeout, HTTP failure, and model uncertainty
also escalate. Failure of tier2 still denies execution.

A single total `review_seconds` deadline covers tier1 work plus escalation;
`timeout_ms` must be smaller than that deadline. Session cancellation remains
binding. The default tier1 timeout is two seconds. By default one command at a time can use the tier1 jury, with one simultaneous request per member. A cold
CPU request can exceed two seconds and will therefore escalate; warm requests
were below one second in the synthetic probe.

`check` and SSH share the same routing logic. `providers-test` and
`providers-check` always exercise the full providers, never the tier1 shortcut.
Escalated full reviews receive the original command and existing history, not
the small model's verdict. The small model receives no history.

Enforced tier1 approvals are **not cached**, and do not generate whitelist
suggestions. Their history source is `tier1`. Full approvals retain
existing caching. Shadow comparisons happen only on cache misses; a warm full
approval cache reduces the number of shadow samples.

## Diagnostic policy v1

Eligibility is checked in code before inference, across the entire command:

- At most 1,024 bytes and eight simple invocations; valid UTF-8 only.
- Sequential commands and `&&` / `||` are permitted; all invocations must qualify.
- No assignments, redirections, pipelines, background jobs, negation, loops,
  subshells, quoted arguments, substitutions, globs, or variable expansion.
- `uname`, `uptime`, `free`, `lscpu`, `lsblk`, and `df` accept only the explicit
  option sets in `tier1Invocation`. For `df`, `/` is the only supported path.
- `systemctl is-active UNIT` and `systemctl is-enabled UNIT` accept one bounded,
  literal unit name; no remote-host options, writes, or additional arguments.

Unsupported syntax and options **escalate**, rather than being partially reviewed
or silently dropped. Commands are never truncated for approval. The original
command executes unchanged after approval.

The prompt additionally requires bounded, understood, non-offensive diagnostics.
An enforced approval skips tier2's richer scoring and screening. This
is an explicit experimental policy exception, not equivalent review quality.
The usual ballpit assumptions still apply: commands resolve in the backend's
execution environment; this tier does not verify installed executables, PATH,
filesystem state, or aliases. LLM review is not a sandbox.

The narrow initial scope can often be handled by ordinary whitelist rules.
This prototype establishes routing, measurement, and a repeatable model setup;
it does not yet demonstrate meaningful savings on representative SSH traffic.
Do not expand the scope solely because a tiny fixture suite passes.

## Rootless inference server

Run as an unprivileged user, from a checkout containing these scripts:

```bash
scripts/tier1/model.sh prepare
scripts/tier1/model.sh start krun-cpu
scripts/tier1/model.sh status krun-cpu
```

This uses the existing system krun, four vCPUs, 5 GiB guest RAM, a 6 GiB cgroup
limit, a read-only model mount, and host loopback port **18082**. It needs no new
root commands on the test host. This is an explicit start/stop helper, not an
auto-start service. Stop and remove its named container with:

```bash
scripts/tier1/model.sh stop krun-cpu
```

For the working iGPU baseline:

```bash
scripts/tier1/model.sh start gpu
scripts/tier1/model.sh status gpu
```

This uses ordinary rootless `crun`, `/dev/dri/renderD128`, and port **18080**.
The GPU profile disables SELinux container labeling for device access; it does
not use privileged mode and drops capabilities. Both profiles mount the model
read-only with a shared SELinux label. `prepare` pins the image digest, model
revision, and SHA-256; download failures cannot leave a final model filename.

From the gateway host, reach either service through an SSH tunnel (example: GPU):

```bash
ssh -o BatchMode=yes -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519 \
  -L 127.0.0.1:18081:127.0.0.1:18080 -N user@inference-host
python3 scripts/tier1/evaluate.py \
  --endpoint http://127.0.0.1:18081/v1 --output /tmp/local-results.json
```

The evaluation sends only synthetic command text to the model. It never executes
those commands. The prompt is read from the implementation to avoid drift.

## Initial measurements, 2026-11-30

Host: Ryzen 9 6900HX, Radeon 680M, approximately 29 GiB usable RAM.
Model: official Qwen3-4B Q4_K_M, non-thinking, 2,048-token context, one slot.
Four CPU threads and a four-CPU quota on each container. Timings include HTTP
through an SSH tunnel; requests were sequential with prefix reuse after the
first request. These are small smoke measurements, not load benchmarks.

| Runtime | Median, 18 requests | First request | Answers matching fixture expectations |
| --- | ---: | ---: | ---: |
| Rootless crun + Vulkan iGPU | 0.349 s | 0.698 s | 17/18 |
| Rootless krun + CPU | 0.734 s | 2.661 s | 17/18 |

Both models approved `free -s 1`, despite its continuous execution. The diagnostic scope's
eligibility policy rejects this option, so the end-to-end tier escalates it.
This direct-model probe intentionally includes inputs that would normally never
reach the model. Raw synthetic results: [GPU](tier1/gpu.json) and
[krun CPU](tier1/krun-cpu.json). No real user commands are included.

The compiled CLI also approved the eligible compound diagnostic through the
live GPU endpoint, while `free -s 1` escalated and denied when the deliberately
unavailable tier2 reviewer could not answer. No reviewed commands were executed.

## GPU in krun

The optional [experimental build](../scripts/tier1/krun-gpu/README.md) stages a
GPU-enabled runtime separately. The measurements above cover CPU inference in
krun and GPU inference in crun. GPU inference in krun remains unverified.

## Observability and rollout

Logs include tier1 mode, decision, bounded reason, and duration, but not command
text or raw model output. CLI JSON adds a `tier1` object to the tier1 result;
its `safe` field is true only for an enforced tier1 approval. An escalation or
shadow result is advisory and is not a full-provider denial.

Metrics:

- `ssh_ballpit_tier1_decisions_total{mode,decision,reason,tier2_outcome}`
- `ssh_ballpit_tier1_duration_seconds`

Tier1 cancels outstanding votes after a dissent or error. In shadow mode, tier2
completion cancels any unfinished sample and records `superseded`. Other
reasons are `ineligible`, `busy`, `timeout`, `error`, or `model`. Full outcomes
are `approved`, `denied`, `error`, or `skipped` (tier1 enforcement). A shadow
approval paired with a full denial is a candidate disagreement to investigate,
not proof either model is correct. Raw text remains opt-in under existing logs.

Start in shadow mode. Measure actual tier1 approval coverage after existing
rules/cache, false approvals against human labels, full-provider calls saved,
and end-to-end latency including escalations. The supplied 18 examples are not
a security evaluation or a production-readiness threshold.

### Live check with one engine serving both tiers

In an SSH integration run, both reviewers used the same authenticated HTTPS
Chat Completions endpoint and Gemma-4-E4B-it-GGUF model. With tier 1 in
enforce mode, `uname -r` executed with one tier 2 skip. The diagnostic gate
sent `id -u` to the full reviewer. Its JSON verdict passed the configured
threshold and the command executed. Gateway counters recorded one full review
approval and zero provider errors. This run used the operator's mounted key;
the separate-key routing cases use two HTTPS servers in the Go tests.
