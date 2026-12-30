# CLI reference

**Status:** Authoritative current behavior. Verified through: v0.6.0.

Every flag calque's CLI accepts, sourced directly from the `flag.NewFlagSet`
calls in `cmd/calque/*.go` (mainly `main.go`, `smoke.go`, `ramp.go`,
`pool.go`, `spawnrun.go`, `session.go`) — the code, not a hand-remembered
summary. If a flag ever seems to behave differently than described here,
the Go source at the cited file wins; please file an issue against this
page rather than silently trusting either one.

**Cost/risk gating.** calque uses three distinct confirm flags, not one,
because the risk each guards against is a different *kind*:

| Flag | Guards against | Required on |
|---|---|---|
| `--i-understand-this-spends-money` | ordinary AWS billing (acquiring an instance) | `smoke`, `real`, `ramp`, `pool create`/`scale`, `spawn-run` |
| `--i-understand-this-terminates-instances` | destroying running infrastructure other commands don't touch | `pool delete` |
| `--yes` | deleting what `calque footprint` found idle | `teardown --mode reap` |
| `--i-understand-shared-gpu-has-no-isolation` | a *correctness/security* risk (no hardware isolation between tenants), not spend | `session checkout --backend mps` only — `--backend mig` needs none, since MIG is hardware-isolated |

Every billable command refuses to run at all without its flag — there is
no way to accidentally launch something expensive.

## `calque analyze <script.py> [<script.py> ...]`

No flags. Runs the static passes (parse → IR, `gpu=` swap-legality guard,
Bedrock route-away gate, volume mapping, leak report) over one or more
scripts and exits. Never touches AWS. See `cmd/calque/main.go`'s
`analyze()`.

## `calque run [flags] <script.py>`

Source: `cmd/calque/main.go`'s `runCmd`. The full pipeline, run locally —
`--dry-run` (the default) means this command **never launches a billable
instance**; there is no way to make `run` spend money.

| Flag | Default | Meaning |
|---|---|---|
| `--n` | `100000` | Item count the cost verdict is located against. |
| `--region` | `us-west-2` | AWS region used for acquisition/pricing context (dry-run still prices as if it would launch here). |
| `--dry-run` | `true` | Drive the warm worker locally on a synthetic sample instead of launching. Always `true` today — dropping it is gated pending explicit authorization. |
| `--rates` | `config/rates.json` | Path to the dated rate table used for the cost verdict. |
| `--entrypoint` | `""` | Which `@app.local_entrypoint()` to select when the script has more than one (mimics `modal run file.py::entrypoint`, calque#90). Required if the script has 2+ entrypoints and this is left unset — see [`which-verb.md`](which-verb.md) for how entrypoint selection interacts with `--function` on `real`. |

The picked unit's body always runs via `uv run`, never the ambient shell's own
`python3`/site-packages — `uv` injects the script's own resolved `.image`
`pip_install(...)`/`uv_pip_install(...)` packages (plus `modal` itself,
unconditionally) into an ephemeral environment per invocation, so you never need to
pre-install a real script's third-party dependencies locally. Set
`CALQUE_PYTHON=/path/to/python3` to bypass `uv` entirely and use a literal
interpreter path instead (`cmd/calque/run.go`'s `uvPythonArgv`).

## `calque smoke [flags]` — billable

Source: `cmd/calque/smoke.go`'s `parseSmokeArgs`. The **first billable
action** — acquires an instance, runs `warmd` on the bare host (no
docker/GPU/model) over a trivial one-item job, confirms the result lands in
S3, then terminates. Exists specifically to de-risk acquire → bring-up →
collect → terminate before spending on real inference; see
[`getting-started.md`](getting-started.md).

| Flag | Default | Meaning |
|---|---|---|
| `--bucket` | *(required)* | S3 bucket for artifacts/results. |
| `--region` | `us-west-2` | AWS region. |
| `--run-id` | *(required)* | Unique run id, e.g. `smoke-20260101-1200`. |
| `--ttl` | `30m` | Instance TTL hard cap — spawn reaps the instance at this even mid-run. |
| `--deadline-min` | `20` | Give up ONLY the acquire/wait-for-capacity phase after N minutes. |
| `--instance` | `""` → `g7e.2xlarge` | Override the resolved instance type (capacity fallback). |
| `--ami` | `""` | Pin the AMI; empty lets spawn auto-select. |
| `--spot` | `false` | Acquire on the Spot market instead of on-demand. |
| `--spot-max-price` | `""` | Spot bid cap in $/hr; empty caps at the on-demand price. |
| `--i-understand-this-spends-money` | `false` | **Required.** Refuses to launch without it. |

## `calque real [flags]` — billable

Source: `cmd/calque/main.go`'s `parseRealArgs`. Runs real inference/compute
against acquired capacity — a single instance by default, a fleet with
`--shards N`, or an existing warm pool with `--pool`.

| Flag | Default | Meaning |
|---|---|---|
| `--bucket` | *(required)* | S3 bucket. |
| `--region` | `us-east-1` | AWS region. |
| `--run-id` | *(required)* | Unique run id. |
| `--instance` | `""` → `g6.2xlarge` | GPU instance type. Empty resolves to `g6.2xlarge`, UNLESS `--allow-card-swap` substituted a different card, in which case an instance for that card is resolved automatically (calque#178). |
| `--ami` | `""` | Pin the AMI; empty auto-selects (verified working on g6/g6e/g7/g7e, calque#75). |
| `--model` | `Qwen/Qwen2.5-1.5B-Instruct` | HF model repo id — must NOT be an exact Bedrock match, or the route-away gate stops the run before any spend. |
| `--n` | `1` | Number of prompts/items to drive through the hardcoded vLLM reference body (ignored once `--script` picks a real unit with its own real iterable — see `--script` below). |
| `--shards` | `1` | Fan `.map()` out across N single-node instances acquired in parallel (fleet mode, §15). `1` = single instance. Mutually exclusive with `--pool`. |
| `--ttl` | `40m` | Hard cap on **each shard's whole runtime** (acquire + bootstrap + work) — not just acquisition. For a fleet run, set this comfortably above your expected per-shard work time. |
| `--deadline-min` | `40` | Give up ONLY the acquire/wait-for-capacity phase after N minutes — unrelated to `--ttl`. |
| `--rates` | `config/rates.json` | Rate table path. |
| `--pool` | `false` | Submit to an existing warm pool (`calque pool create --model M`) instead of self-acquiring a dedicated instance (calque#103). |
| `--spot` | `false` | Acquire on the Spot market. |
| `--spot-max-price` | `""` | Spot bid cap in $/hr. |
| `--script` | `""` | Parse a real Modal script and drive **its own parsed body** instead of the hardcoded vLLM reference — see [`getting-started.md`](getting-started.md) for a worked example. Also unlocks `.map()`/`.starmap()` real-iterable extraction (calque#136). Empty reproduces the pre-existing synthesized-prompt behavior exactly. |
| `--entrypoint` | `""` | Which `@app.local_entrypoint()` to select when `--script` has 2+ (mimics `modal run file.py::entrypoint`, calque#90). Required if ambiguous. |
| `--function` | `""` | Drive one specific `@app.function`/`@cls` method **by name**, bypassing automatic entrypoint/`.map()`-preference selection entirely. Takes priority over `--entrypoint`. Needed when the target callable isn't reachable through any entrypoint at all (e.g. a sibling function only a *different* entrypoint invokes). See [`which-verb.md`](which-verb.md). |
| `--secret NAME=VALUE` | none, repeatable | Injects an environment variable into the runner's process before `@enter` runs — the generic counterpart to Modal's `secrets=[...]`. `realrun.go` leaks which of the script's own declared secret names weren't covered by a `--secret` you passed. |
| `--item-file PATH` | `""` | The file's raw bytes become the **single** real item driven through the picked unit's body — for a signature like `def f(input_bundle: bytes)`. Mutually exclusive with `--n`'s synthesized/literal items and with `--arg-file`/`--arg-json`. |
| `--arg-file IDX=PATH` | none, repeatable | The picked unit's real signature is a tuple of positional args; position `IDX`'s value becomes `PATH`'s raw bytes (base64-round-tripped). For a signature that mixes bytes with non-bytes args — e.g. `def f(job_id: str, config: dict, bundle: bytes)` — where `--item-file`'s single-whole-payload-is-bytes model doesn't apply. Pair with `--arg-json` for the other positions; **every** position from 0 up to the highest index given must be covered by exactly one of `--arg-file`/`--arg-json`, or the run refuses. |
| `--arg-json IDX=JSON` | none, repeatable | Position `IDX`'s value is this literal JSON value (string/number/object/etc.), unmarshaled and passed through unchanged. The non-bytes sibling of `--arg-file`. |
| `--pip PACKAGE` | none, repeatable | Third-party Python package to `uv install` on the instance before running a `--script`-picked unit's real body (calque#148) — needed when the script's own `pip_install(...)` chain wasn't statically resolvable (e.g. built via a factory function). Accepts a plain PyPI name or a full `uv`-style spec, including a git URL (`"momp @ git+https://github.com/hholb/ROMP.git@main"`). |
| `--python-version X.Y` | `""` | Python version for `uv` to install on the instance — only meaningful alongside `--pip`. Empty lets `uv` pick its own current default. |
| `--stage-file URL=PATH` | none, repeatable | Downloads `URL` to the absolute `PATH` on the instance (creating parent directories) **before** `warmd` runs — for a script body that shells out to a hardcoded absolute path its original Docker image would have placed there. |
| `--allow-card-swap` | `false` | Opt into `internal/target.CardSwapFor`'s curated substitution table (calque#178) for a `CleanSwap` `gpu=` site whose asked-for card has a VERIFIED cheaper alternative (e.g. `A100-80GB`, which AWS has no single-GPU instance for at all). `false` (the default) always carries the script's own asked-for card through unchanged. |
| `--i-understand-this-spends-money` | `false` | **Required.** |

**Flag interactions worth knowing up front:**
- `--item-file` and `--arg-file`/`--arg-json` are mutually exclusive — pick one payload model per run.
- `--pool` and `--shards N` (N>1) don't compose — a pooled run always targets one resident worker; use `--shards` for a self-acquired fleet instead.
- `--function` silently wins over `--entrypoint` when both are given; `--entrypoint` is still validated (a nonexistent name still errors), it just no longer determines which callable gets driven once `--function` names one directly.

## `calque ramp [flags]` — billable

Source: `cmd/calque/main.go`'s `rampCmd`. Acquires **one** instance
patiently (accepting a long acquire wait, since it only has to succeed
once), holds it, then drives a whole N-ramp across it over SSM — the
efficient way to test several values of N without re-paying acquisition
every time.

| Flag | Default | Meaning |
|---|---|---|
| `--bucket` | *(required)* | S3 bucket. |
| `--region` | `us-east-1` | AWS region. |
| `--run-id` | *(required)* | Unique session id. |
| `--instance` | `g7e.2xlarge` | GPU instance type to hold for the whole ramp. |
| `--ami` | `""` | Pin the AMI; empty auto-selects. |
| `--model` | `Qwen/Qwen2.5-1.5B-Instruct` | HF model repo id (must NOT be an exact Bedrock match). |
| `--rungs` | `1,100,1000` | Comma-separated N-ramp to run sequentially on the held instance. |
| `--ttl` | `3h` | Instance TTL hard cap, held across the **whole** ramp — size generously. |
| `--acquire-deadline-min` | `180` | Patient acquisition window in minutes ($0 spent until capacity actually lands). |
| `--rates` | `config/rates.json` | Rate table path. |
| `--spot` | `false` | Acquire on the Spot market. |
| `--spot-max-price` | `""` | Spot bid cap in $/hr. |
| `--fallback-regions` | `""` | Comma-separated regions to try, in order, if `--region` has no capacity (calque#95). Empty = single-region only. |
| `--prep-timeout-min` | `30` | Minutes to wait for the one-time docker image pull before giving up. |
| `--concurrency` | `1` | Items in flight per rung, for THREAD-SAFE bodies only (guarded off for vLLM-offline — use `--batch-size` there instead). |
| `--batch-size` | `1` | Items per micro-batch — one vLLM `.generate(list)` call fills the GPU; the real occupancy lever. `1` = per-item. |
| `--script` | `""` | Parse a real Modal script for its real `.map()`/`.starmap()` iterable (calque#136), same semantics as `real`'s `--script`. Note `ramp` has no `--entrypoint`/`--function`/`--secret`/`--item-file`/`--pip` equivalents today — those are `real`-only (see [`which-verb.md`](which-verb.md) for when that matters). |
| `--i-understand-this-spends-money` | `false` | **Required.** Holds a billable GPU for potentially hours. |

## `calque pool <subcommand>`

Source: `cmd/calque/pool.go`. A model-scoped SQS queue with resident
workers that keep a loaded model warm across separate claims instead of
paying `@enter`'s load cost every run. See
[`docs/pool-queue-contract.md`](../pool-queue-contract.md) for the design
rationale.

### `calque pool create [flags]` — billable

| Flag | Default | Meaning |
|---|---|---|
| `--model` | *(required)* | Pool identity — every claim on this pool's queue targets this SAME warm model. |
| `--region` | `us-east-1` | AWS region. |
| `--instance-type` | *(required)* | GPU instance type for every worker. |
| `--workers` | `1` | Number of workers to request. |
| `--min-viable` | `1` | Minimum workers that must come up for the pool to be considered ready (best-effort above this). |
| `--spot` | `false` | Launch workers on the Spot market. |
| `--spot-max-price` | `""` | Spot bid cap in $/hr. |
| `--ttl` | `12h` | Hard lifetime cap per worker instance. |
| `--idle-timeout` | `30m` | How long a worker keeps its resident runner warm with an empty queue before closing it. |
| `--manifest-bucket` | *(required)* | S3 bucket claims' manifests are staged to. |
| `--results-bucket` | *(required)* | S3 bucket workers write results+summaries to. |
| `--runner-path` | *(required)* | Path to `runner.py` in the worker image. |
| `--ami` | `""` | Pin the AMI; empty auto-detects (same as spawn pool create). |
| `--i-understand-this-spends-money` | `false` | **Required.** |

### `calque pool scale [flags]` — billable

Same shape as `create`, with `--add-workers` (default `1`) instead of
`--workers`/`--min-viable`. `--instance-type` should match the pool's
existing workers.

### `calque pool delete [flags]` — destructive

| Flag | Default | Meaning |
|---|---|---|
| `--model` | *(required)* | Pool identity to delete. |
| `--region` | `us-east-1` | AWS region. |
| `--i-understand-this-terminates-instances` | `false` | **Required.** Terminates EVERY running worker instance in this pool, deletes its queue, and removes the pool's own queue grant from the shared `calque-pool-worker` role (calque#226). Only what is tagged `spore-host:managed-by=calque` is calque's (calque#230): a worker with the pool's `calque:pool-model` tag but not calque's `managed-by` is not terminated, and a `calque-pool-<model>` queue not tagged calque's is refused (the command fails, naming it, and keeps the queue and its grant). Reading the queue's tags needs `sqs:GetQueueUrl` and `sqs:ListQueueTags`. |

### `calque pool status [flags]` / `calque pool list [flags]` — read-only

`--model` (required), `--region` (`us-east-1`). No confirm flag — these
never touch billing. `list` reports on the one named `--model` pool, not a
registry of every pool that exists — calque keeps no such registry (see
the doc comment in `pool.go` for why).

## `calque ami <subcommand>`

Source: `cmd/calque/ami.go`. Pre-bakes a custom AMI with a docker image's
layers already pulled, so `real`/`ramp`/`fleetrun`/`spawn-run`'s bootstrap
(`internal/exec/bootstrap.go`) doesn't pay a fresh multi-GB Docker Hub pull
on every single boot (calque#144). Image-only: model weights (`--model`,
a free-form Hugging Face repo id) are never baked and still download fresh
on first `@enter`, unchanged — baking a specific model's weights would
conflict with `--model`'s free-form design. Baking is entirely opt-in and
manual: `ami bake` prints an AMI id, and the operator passes it to any
run command's own `--ami` flag explicitly, exactly like pinning any other
AMI today. No run command auto-selects a baked AMI.

### `calque ami bake [flags]` — billable

Acquires an instance, pulls the target docker image, snapshots it to a new
AMI, then terminates the source instance — all before returning.

| Flag | Default | Meaning |
|---|---|---|
| `--bucket` | *(required)* | S3 bucket for the bake's done-marker/log. |
| `--run-id` | *(required)* | Unique bake id. |
| `--name` | *(required)* | Name tag for the resulting AMI. |
| `--region` | `us-west-2` | AWS region. |
| `--instance` | `g6.2xlarge` | Instance type to bake on (no GPU actually needed for a docker pull; matches vLLM's own target family for layer/arch parity). |
| `--ami` | `""` | Base AMI to bake FROM; empty auto-selects a stock GPU-capable AMI (same as every other command). |
| `--image` | `vllm/vllm-openai:latest` | Docker image to pre-pull into the baked AMI. |
| `--ttl` | `45m` | Instance TTL hard cap — must exceed the target image's pull time (spawn's TTL enforcer terminates unconditionally on expiry). |
| `--deadline-min` | `30` | Give up acquiring/waiting after N minutes — must also exceed the pull time. |
| `--spot` / `--spot-max-price` | `false` / `""` | Acquire the bake instance on the Spot market. |
| `--i-understand-this-spends-money` | `false` | **Required.** |

### `calque ami list [flags]` — read-only

`--region` (`us-west-2`). Lists only calque-baked AMIs (filtered by the
`calque:baked-image` tag), not every AMI in the account.

### `calque ami delete <ami-id> [flags]` — destructive

| Flag | Default | Meaning |
|---|---|---|
| `--region` | `us-west-2` | AWS region. |
| `--i-understand-this-deletes-the-ami` | `false` | **Required.** Permanently deregisters the AMI and cleans up its backing snapshot(s) not shared with another AMI. |

## `calque spawn-run [flags] <script.py>` — billable

Source: `cmd/calque/spawnrun.go`. Block-and-wait `.spawn()`/`.get()`
fan-out — one instance per distinct `.spawn()`-classified callable in the
script, typically plain CPU functions rather than GPU inference.

| Flag | Default | Meaning |
|---|---|---|
| `--bucket` | *(required)* | S3 bucket. |
| `--region` | `us-east-1` | AWS region. |
| `--run-id` | *(required)* | Unique run id. |
| `--instance` | `m7i.large` | Instance type for every spawned callable — a homogeneous fleet. |
| `--ami` | *(required)* | Pinned AMI — spawn's GPU auto-select workaround doesn't apply to CPU instance types, and CPU-type auto-select has its own known issues, so pin explicitly. |
| `--ttl` | `20m` | Instance TTL hard cap per spawned callable's instance. |
| `--deadline-min` | `15` | Give up acquiring/waiting after N minutes. |
| `--rates` | `config/rates.json` | Accepted for CLI symmetry with `real`/`session`; unused by `spawn-run` today. |
| `--i-understand-this-spends-money` | `false` | **Required.** Launches one billable instance PER spawned callable. |

## `calque session <subcommand>`

Source: `cmd/calque/session.go`. Checks a MIG slice or MPS client-slot
in/out on an instance **someone else already acquired** — `session` never
launches or terminates an EC2 instance itself. See
[`docs/tenancy-vs-session.md`](../tenancy-vs-session.md) for the scope
boundary and why this verb was renamed from the old N-ramp command (now
`calque ramp`).

### `calque session checkout [flags]`

| Flag | Default | Meaning |
|---|---|---|
| `--instance-id` | *(required)* | EC2 instance ID of the ALREADY-RUNNING instance to check out a slice on. |
| `--user` | *(required)* | User identity to bind the slice to. |
| `--backend` | *(required)* | `mig` (hardware-isolated) or `mps` (cooperative, no isolation). |
| `--ttl` | `2h` | Bounded interactive TTL — the slice is reclaimed automatically if never explicitly checked in. |
| `--instance-type` | `g7e.2xlarge` | Used ONLY to size the MIG layout via `internal/mig`'s live-verified profile catalog, when `--backend mig`. |
| `--slots` | `4` | Number of MPS client-slots to model on this instance, when `--backend mps` (MPS has no fixed hardware layout — this is an operator choice). |
| `--i-understand-shared-gpu-has-no-isolation` | `false` | **Required when `--backend mps`.** Not required for `--backend mig`. |
| `--spot` | `false` | The underlying instance was acquired on the Spot market — surfaces the compounding blast-radius risk to concurrent tenants at checkout time (calque#119); informational, never itself calls EC2. |

### `calque session checkin [flags]`

`--slice` (required, slice ID returned by checkout), `--session-token`
(required, token returned by checkout — checkin refuses without an exact
match, and does NOT release the slice on mismatch).

### `calque session status [flags]` / `calque session list [flags]`

`--instance-id` (required). Read-only — reports live occupancy and
per-slice holders.

## `calque footprint [flags]` — read-only

Source: `cmd/calque/footprint.go`, `pkg/calquefootprint`. Lists what calque
created in the account (calque#228, part of leave-no-trace
spore-host/spore-host#752), classifies each resource, and says whether
teardown may delete it. It deletes nothing.

| Flag | Default | Meaning |
|---|---|---|
| `--region` | `us-east-1` | Region to list. IAM is global and always listed. |
| `--all-regions` | `false` | List every region enabled in the account. Exclusive with `--region`. Without it, IAM roles and instance profiles are always classed `active`, because an instance in a region not listed could be using them. |
| `--bucket` | *(none)* | S3 bucket calque wrote into; repeatable, or comma-separated. calque keeps no record of the buckets you pass it, so it looks only in these, only under `runs/`, `fleet/`, `ami-bake/`, `sessions/` and `spawn/`, and reports only objects tagged `spore-host:managed-by=calque`. Untagged objects there are counted in a warning, not listed. |
| `-o` | `table` | `table`, or `json`: the shared `libs/footprint` report (schema 1) plus a `details` object with message and worker counts, ENIs and the instances using each role. |
| `--max-objects` | `10000` | Most S3 objects examined per bucket (one `GetObjectTagging` each). |

What it reads: the `calque-real-run-*`, `calque-pool-worker` and
`calque-fleet-worker` roles and instance profiles, and the per-queue
grants (`q-*`) on the two worker roles; the `calque-pool-*` and
`calque-fleet-*` queues; `calque-nfs-sg` in each VPC; baked AMIs and their
snapshots (`calque:baked-image`); instances tagged `calque:managed=true`;
and the S3 objects above.

What it lists of those, and each one's **ownership**, comes from the
`spore-host:managed-by` tag alone (calque#230). One tagged
`spore-host:managed-by=calque` is listed as `tagged`. A role, instance
profile, grant, queue or `calque-nfs-sg` with calque's name but another
tool's `managed-by` is listed as `foreign`, to show the name clash, which
calque refuses to use. The rest matched only by a name or a `calque:*`
tag, are not calque's, and are not listed: one warning names them (the
first 10, then a count) with the `managed-by` each has. An older calque's
untagged resource is one of these: if you have checked that it is
calque's, tag it `spore-host:managed-by=calque` by hand, or delete it.
What is not listed still counts as activity: an instance under one of
calque's profiles keeps the profile `active`, whoever's the instance is.
Only `tagged` resources are ever deleted, and only when their name matches
calque's too.

And a **class**:

- `active`: instances; a queue with workers or messages; a security group
  with network interfaces; a role or profile a live instance uses, or whose
  queue grant is active; anything created or written within the 24 h grace;
  and anything a failed listing could not rule out.
- `user-data`: baked AMIs and their snapshots (delete them with
  `calque ami delete`), and a run's `results/` and `summary.json`.
- `litter`: the rest, such as idle queues, unused roles, grants whose queue is
  gone or idle, security groups without network interfaces, and S3 staging
  older than 24 h.

`deletable` is the shared delete guard's verdict on ownership, name and
class. It is `false` for an `active` resource, with the reason `in use`
followed by why (`in use (active: 1 live worker(s))`): what is in use is
never deleted, and neither is anything it depends on.

## `calque teardown --plan <file|-> [flags]` — destructive with `--mode reap`

Source: `cmd/calque/footprint.go`. Takes a `calque footprint -o json`
report as its plan and runs it through the shared executor
(`libs/footprint.Execute`). The plan must be for the account the
credentials belong to. `--mode reap` is refused in spore.host's own infra
account (966362334030), before anything is read or written there;
`--mode report` still runs.

| Flag | Default | Meaning |
|---|---|---|
| `--plan` | *(required)* | The footprint JSON, a file or `-` for stdin. |
| `--mode` | `report` | `report` re-checks every resource and says what would be deleted, deleting nothing. `reap` deletes. |
| `--yes` | `false` | **Required** with `--mode reap`. |
| `--lease-region` | `us-east-1` | Region of the `spore-host-lifecycle` table holding calque's account-wide teardown lease. It must be the partition's control region: `us-east-1`, or `us-gov-west-1` in GovCloud. calque's creators mark the lease there, so a lease anywhere else would not fence a calque run, and any other value is refused before anything is read. In GovCloud calque's creators mark nothing today, so a teardown there is not fenced by them either. |
| `-o` | `table` | `table` or `json` (the executor's result). |

Dependents go first: a queue before its grant, a grant and an instance
profile before their role. What the plan classes `active` is `refused`
without being read again, and everything it depends on is `skipped`. A plan
is a snapshot, so something it classed `active` is refused even after it
has gone idle: run `calque footprint` again for a fresh plan. Just before
each delete every other resource is read again: one whose tags changed
(`spore-host:role=service`, another `managed-by`) or that is in use by then
is `refused`, with the reason, and is left along with everything it
depends on. A re-check that cannot read what may be using a resource (a
region where `ec2:DescribeInstances` is denied, say) leaves it too, but
the row reads `failed`, with the error, and teardown exits non-zero.
Resources kept for good (user data, or `foreign`) read `kept`. A
resource that is not calque's and is not in the report is not in the plan,
so teardown never reads or touches it. Deleting a role removes it
from its instance profiles, deletes the profiles calque owns, deletes its
inline policies, detaches its managed policies, and deletes the role.
Managed policies (spawn's `spored-*`, AWS's) are only ever detached, never
deleted. Deleting `calque-nfs-sg` first revokes every rule that references
it, including in your own EFS mount target's group. Instances, AMIs and
snapshots are never deleted.

Reap needs calque's teardown lease (`libs/lifecycle`), which a backstop
claims once calque has been idle in the account for 24 h; it stops this
teardown racing someone else's calque run in a shared account. Without
it, reap refuses. A reap that removes everything deletable finishes the
lease. One that leaves anything `refused`, `skipped`, `failed` or cut
short releases it instead, and the 24 h grace starts over.

Every calque command that creates something a teardown could delete, or
submits work to a pool, first marks the same lease item active
(`internal/lifecyclemark`, calque#252). A mark makes calque active again,
so the 24 h idle grace before a teardown may claim the lease starts over.
A command that starts while a teardown holds the lease waits up to 10
minutes for it, then stops before creating anything, with an error saying
a teardown is running. The
mark's IAM is in the
[getting-started guide](getting-started.md#what-iam-permissions-does-my-caller-identity-need).

## After a command: the last mile

Source: `cmd/calque/lastmile.go` (spore-host/libs#78, calque#271, part of
leave-no-trace spore-host/spore-host#752). After `analyze`, `smoke`,
`real`, `ramp`, `pool`, `ami` and `spawn-run`, calque runs libs'
`lastmile` check: it looks for calque's teardown lease in the
`spore-host-lifecycle` table in `us-east-1` held by a teardown whose holder
stopped heartbeating (a `calque teardown --mode reap` that was
interrupted, or a backstop that claimed calque's lease and died), and for
an empty lifecycle table there. By default it only reports what it would
do: it deletes nothing and writes nothing to the table. It never writes to
stdout and never changes the exit status. It adds at most 3 s to a
command (the account lookup it needs runs alongside the command), or at
most 30 s to the one command that finds a stale calque teardown to plan.
Each check is rate-limited to once per 6 h per account, in
`~/.spore-host/lifecycle.json`, so most invocations only read that file.
It does nothing in spore.host's own infra account.

With `SPORE_LASTMILE=reap` it finishes such a teardown instead, if it can
carry it to the end:

- It plans everything the teardown left, in every enabled region, under
  calque's one account-wide lease (spore-host/libs#119): calque's IAM
  roles, instance profiles and queue grants, its queues and
  `calque-nfs-sg`, each tagged `spore-host:managed-by=calque` and not
  `spore-host:role=service`. It does not read AMIs, snapshots or S3, and
  never deletes an instance, an AMI, a snapshot or an S3 object. It
  finishes a teardown that left IAM or `calque-nfs-sg`. If the teardown
  left a queue it reports it and claims nothing, since SQS has no dry run
  and the last mile cannot check without deleting that your credentials
  may delete the queue (spore-host/libs#121). It also claims nothing while
  a calque instance is live or anything else is in use. Finish it with
  `calque footprint --all-regions -o json | calque teardown --plan - --mode reap`.
- Before it claims the lease it re-checks every row as teardown does, and
  checks, changing nothing, that your credentials may make every delete
  (each IAM call sent for a name that cannot exist) and every lease write
  (each sent with a condition no item meets). If one is refused or cannot
  be told, or anything would be kept in use, it claims nothing and writes
  nothing.
- Under the lease it deletes as `calque teardown` does: each row read
  again right before its delete. It then finishes the lease, or releases
  or suspends it as teardown would.
- It never creates or deletes the `spore-host-lifecycle` table, and never
  closes an empty one. The table is shared by every spore.host tool and
  costs nothing empty. Other tools' last miles close empty tables
  (lagotto's does by default).
- After a run that removed something it prints one line to stderr naming
  what went, whatever `CALQUE_DEBUG` says.

It does not run after `version`, `help`, `footprint`, `teardown`, `run`
(local, never touches AWS) or `session` (runs on the GPU host, local state
only). None of calque's commands stream or run until interrupted, so none
is skipped for being long-running: `smoke`, `real`, `ramp`, `spawn-run`,
`ami bake` and `pool create` end once their resources are released, which
is when a leftover would show.

| Variable | Effect |
|---|---|
| `SPORE_LASTMILE` | `off` turns the last mile off. `report` (also unset or unknown) reports. `reap` finishes a stale calque teardown as above; it is never the default in this release. Other spore.host tools read the same variable. |
| `CALQUE_DEBUG` | Any value but empty, `0`, `false`, `no` or `off` prints the last mile's findings and its one-line summary to stderr, prefixed `debug:`. |

Without `dynamodb:GetItem` and `dynamodb:Scan` on that table it skips
quietly (a `CALQUE_DEBUG` line). Reap needs more; see
[`getting-started.md`](getting-started.md) for the permissions.

## `calque version`

Source: `cmd/calque/version.go`. No flags. Prints `Version`/`GitCommit`/
`BuildDate` — `"dev"`/`"unknown"` for a plain `go build`, real values when
built by GoReleaser (`.goreleaser.yaml`'s `-ldflags`). Never touches AWS.
Also the `test` block both the Homebrew formula and Scoop manifest run
after install (`brew install spore-host/tap/calque` /
`scoop install calque`), so this must keep working on every platform
those package the binary for.
