# Changelog

All notable changes to **calque** are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
— read `0.x` as "the supported contract can still shift release to release,"
per [semver.org](https://semver.org/#spec-item-4).

## [Unreleased]

## [0.14.0] - 2027-01-02

### Changed

- **The last mile also finishes a teardown that left a queue** (libs#121,
  libs v0.68.0). SQS has no dry run, so a queue's delete still cannot be
  probed. But calque now vouches for it (`footprint.ErrNoProbeVouched`):
  `DeleteQueueIfExists` confirms every SQS "does not exist" against
  `ListQueues` (#281), so a delete that IAM refuses, or a queue the caller
  cannot reach, fails its step instead of counting as deleted. lastmile
  accepts the vouch only when it resumes calque's own stale teardown, and
  only for a queue that passes the guard as planned and as read live. The
  log names each such queue (`accepted with no probe`). A queue whose
  delete then fails is left, and the lease is suspended, not finished, for
  `calque teardown` or the backstop. Every other caller of `CanDelete`
  still reads a queue as one it cannot probe. `SPORE_LASTMILE` still
  defaults to `report` (#271).
- **`calquefootprint` reads regions at once, up to a bound** (#290).
  `Options.ConcurrentRegions` is how many of `Collect`'s reads (IAM, each
  region, the buckets) `Collect` and `Inventory` make at once. 0 or 1 keeps
  them one after another. The footprint is the same either way, row for row
  and warning for warning, because each read fills its own part and the parts
  are merged in region order. `ResumeInventory` was unbounded and now reads
  at most `ConcurrentRegions` at once, or `DefaultConcurrentRegions` (8)
  when that is 0. **Breaking:** `DeleterOptions.ConcurrentRegions` is now an
  `int` bound instead of a `bool`. calque's last mile sets it, and its
  footprint's bound, to `DefaultConcurrentRegions`. The spawn reaper can now
  call `Inventory` instead of reassembling `Collect` itself
  (spore-host/spawn#1839).

## [0.13.0] - 2026-12-30

### Changed

- **The last mile also finishes a teardown that left `calque-nfs-sg`**
  (libs#119). calque's lease is account-wide, and the last mile now plans
  everything a stale teardown left, in every region, under it: IAM and the
  regional queues and `calque-nfs-sg` alike. Before, it planned only the
  IAM and so left any teardown with a regional row to `calque teardown`. A
  teardown that left a queue is still reported and not claimed: SQS has no
  dry run, so whether your credentials may delete the queue cannot be
  checked without deleting it (libs#121). Built on libs v0.66.0.

- **What the instance writes to S3 is tagged too** (#234). The bootstrap
  log, `ramp`'s prep log, done marker, test logs and occupancy files, and
  `ami bake`'s log and done marker now carry the tags calque's Go writes
  do: `spore-host:managed-by=calque` and `calque:run-id`, built from the
  same helper. A lifecycle rule keyed on those tags now finds them. The
  instance writes them with `aws s3api put-object --tagging` instead of
  `aws s3 cp`, which can't tag; the instance role already grants
  `s3:PutObjectTagging` (#227). As from Go, a missing tagging permission
  never fails a run: the object is written untagged, with a `[tags]
  WARNING` in the instance's log. `Volume` commits stay untagged: they are
  your data, meant to outlive the run.

### Fixed

- **The scripts calque runs on an instance quote every value they
  interpolate** (#279). The bootstrap, `ramp`'s session prep and test
  runs, `ami bake`, the pool and fleet workers' user data, and the
  CloudBucketMount, NetworkFileSystem, Volume, MIG and MPS lines now pass
  each value as one shell word, wherever it came from: bucket names, keys
  and URIs, worker dirs, regions, images and registry hosts, build tags,
  models, Python versions and packages, staged files, and the mount paths,
  buckets and prefixes your script names. A value with spaces, quotes,
  `$`, backticks, `;` or a newline reaches its command as written, and
  nothing in it runs. Several of these used Go's `%q`, whose double quotes
  still let the shell expand `$( )` and backticks. `$PATH` and `$HOME`
  stay outside the quotes, to be expanded on the instance. The Dockerfile's
  `pip_install`, `apt_install` and `--pip` packages are quoted the same
  way, so a spec like `torch>=2.4` is no longer read as a redirect; a chain
  with such a spec renders a different Dockerfile, and digest, once. Plain
  values are unchanged, so most scripts read as before.

- **A queue calque cannot reach is no longer counted as deleted** (#281).
  SQS answers a queue its caller may not reach as one that does not exist.
  `calque teardown`'s re-check, `calque pool delete` and fleet cleanup took
  that answer at its word, so they could report the queue gone and finish
  with it still there. A "does not exist" is now checked against
  `ListQueues`: a queue still listed under that name fails the step and is
  kept, and so does a listing that fails.

- **`calque footprint` and `teardown` now see `ramp` sessions and spawn
  runs** (#278). They listed only `runs/`, `fleet/` and `ami-bake/` in a
  caller's bucket, so the objects `ramp` writes under `sessions/<run-id>/`
  and `calque spawn` under `spawn/<run-id>/` were never reported or
  removed. calque's name pattern for its objects is now built from the same
  list, so teardown deletes what the footprint lists under the new prefixes
  instead of refusing it as not named like calque's. A test now reads the
  commands' source and fails if a command writes under a prefix the
  footprint does not list.

- **`calque teardown --mode reap` refuses spore.host's infra account**
  (#273). With credentials for 966362334030 it now stops before it reads the
  lease or deletes anything, even with `--yes` and `--i-understand-no-lease`. `--mode
  report` still lists the plan there. The last mile already refused that
  account (#272). The live service there is tagged
  `spore-host:role=service`, which teardown already kept, so this is a
  second guard.

## [0.12.0] - 2026-12-30

### Added

- **The last mile can finish an interrupted teardown** (#271). With
  `SPORE_LASTMILE=reap`, the check after a command now resumes a calque
  teardown whose lease went stale (an interrupted `calque teardown --mode
  reap`, or a backstop that claimed calque's lease and stopped), when what
  it left is calque's IAM only: real-run and worker roles, their instance
  profiles, and queue grants, each tagged `spore-host:managed-by=calque` and
  not `spore-host:role=service`. It re-checks every row as teardown does,
  checks without changing anything that the caller may make every delete
  and lease write, and claims nothing if one is refused, cannot be told, or
  anything is in use. A teardown that left a queue, `calque-nfs-sg` or a
  live calque instance is reported and left to `calque teardown`. It never
  deletes an instance, AMI, snapshot or S3 object, never closes or creates
  the `spore-host-lifecycle` table, and does nothing in spore.host's infra
  account. After a run that removed something it prints one line to stderr.
  The default stays `report`: an unset `SPORE_LASTMILE` deletes nothing.
  No new IAM action: the deletes are `calque teardown`'s, and the lease
  writes the mark's.
- **Permission probes on calque's Deleter** (#271). Every deleter
  `calquefootprint.NewDeleter` and `NewAccountDeleter` return is a
  `footprint.Prober`: roles, instance profiles and queue grants are probed
  by name on names that cannot exist, `calque-nfs-sg` with `DryRun`; queues
  and S3 objects cannot be probed and say so, and instances, AMIs and
  snapshots are refused.
- **`calquefootprint.ResumeInventory`** (#271): the rows a resumed teardown
  acts on, read with every region at once and without AMIs, snapshots or
  S3. `DeleterOptions.ConcurrentRegions` makes a role's or profile's
  re-check read every region at once too.

### Changed

- **The last mile's budget** (#271). It still adds at most 3 s to a
  command, except the one command in 6 h that finds a stale calque
  teardown, which it may hold up to 30 s to plan it (and, with
  `SPORE_LASTMILE=reap`, finish it). Between checks it makes no AWS call
  after the command.

- **`github.com/spore-host/libs` v0.64.0 → v0.65.0** (spore-host/libs#116).
  The last mile now judges the us-east-1 lifecycle table in the global scope,
  after the residue, so its debug log names that table's check
  `Scope: global`. calque's last mile closes no table either way.

- **`github.com/spore-host/libs` v0.62.0 → v0.64.0** (spore-host/libs#87,
  step 4). `footprint.Deletable` now refuses a resource another tool also
  claims, and names that tool ("also claimed by <tool> (<key>)").
  `spore-host:managed-by` is the claim; another tool's legacy tag counts only
  on a resource with no `managed-by`. Nothing calque deleted before is kept
  now: a real-run role or profile tagged `managed-by=calque` that still
  carries spawn's legacy `spawn:managed`/`spawn:created-by` stays calque's to
  delete. Only the reason a `teardown` re-check gives for a row whose tags
  changed after the plan is new.

## [0.11.0] - 2026-12-29

### Changed

- **`github.com/spore-host/spawn` v0.161.0 → v0.186.0** (#264), with
  **`github.com/spore-host/libs` v0.61.0 → v0.62.0**, the version spawn
  v0.186.0 requires. calque's code needed no change for spawn's API. What
  changes in calque's runs comes from spawn's `CreateOrGetInstanceProfile`,
  which sets up the per-bucket real-run role, `calque-pool-worker` and
  `calque-fleet-worker`:
  - Each of those roles is capped with spawn's permissions boundary,
    `spore-host/spawn-instance-boundary` (spawn v0.164.0): a new role at
    create, an existing one before anything is written to it. calque's
    instance roles need nothing the boundary leaves out (IAM writes,
    assuming a role through STS, `organizations:*`, `account:*`). The
    boundary must exist in the account: `spawn setup-account` creates it, or
    the first run whose credentials may `iam:CreatePolicy`. Without it, a
    run that creates or reuses one of these roles stops before writing to
    it, with spawn's error naming `spawn setup-account`. The role setup also
    calls `iam:GetPolicy` and `iam:PutRolePermissionsBoundary`.
  - spawn attaches its spored grants as the shared managed policy
    `spore-host/spored-baseline-policy-v<N>` (spawn v0.163.1), and writes
    them inline only when that is refused. `calque teardown` already
    detaches a role's managed policies and never deletes one.
  - A role or instance profile spawn creates for calque no longer carries
    `spawn:managed`, `spawn:created-by`, `spawn:created-at` or
    `spawn:created` (spawn#1806). Its owner is `spore-host:managed-by=calque`
    alone, and `spawn cleanup` and `spawn orphans` leave it alone.
  - `docs/guide/getting-started.md` lists the boundary and the new IAM
    calls.
- **A resource with calque's name but not calque's tag is no longer
  calque's** (#230, #266). calque decided some ownership from a name alone,
  and wrote `spore-host:managed-by=calque` onto an existing role or profile
  that had no `managed-by` (#266), so a role someone else made under one of
  calque's names became calque's, for its commands and for teardown. Now
  only `spore-host:managed-by=calque` makes a resource calque's, and calque
  never writes `managed-by` on a resource that exists. **This changes
  behaviour**: a command that would use a role or instance profile
  (`calque-real-run-<hash>`, `calque-pool-worker`, `calque-fleet-worker`),
  queue (`calque-pool-<model>`, `calque-fleet-<run-id>`) or `calque-nfs-sg`
  that exists without that tag now stops before writing anything to it,
  with an error naming the resource and its owner:
  - tagged for another tool (`spore-host:managed-by=spawn`, say): refused
    and left exactly as it is. calque's names are fixed, so the command
    cannot run in that account until the clash is resolved.
  - no `spore-host:managed-by` (made by a calque from before calque#227, by
    hand, or tagged only with spawn's `spawn:*` keys): refused too, because
    calque cannot tell it is calque's. To resolve it, check that it is
    calque's and tag it by hand, for example
    `aws iam tag-role --role-name calque-pool-worker --tags Key=spore-host:managed-by,Value=calque`
    and `aws iam tag-instance-profile` for its profile (the error prints the
    command for the resource), or delete it and let calque create it again.
  - A role spawn's `CreateOrGetInstanceProfile` creates for calque in the
    same command is created with calque's tags, and works as before. spawn
    does not say whether it created or found a role, so calque reads the
    role and its profile first (`iam:GetRole`, `iam:GetInstanceProfile`,
    which the setup already needed).
  - `calque footprint` no longer reports `legacy-name` rows. A resource
    matched by its name or a `calque:*` tag but not tagged calque's is left
    out, and one warning names them with the `managed-by` each has. A
    `foreign` row is still reported for a name clash (role, profile, grant,
    queue, `calque-nfs-sg`). What is not reported still counts as activity:
    an instance under a calque profile keeps it in use. Teardown deleted
    only `tagged` rows before, and still does, so it deletes nothing new.
    A plan file with `legacy-name` rows still loads, and those rows are
    kept.
  - `calque pool delete` and the fleet drain terminate only workers tagged
    `spore-host:managed-by=calque`, and `pool delete` deletes the pool's
    queue only when it is tagged so; otherwise it fails naming the queue,
    and keeps it and its grant. `pool status` counts only those workers.
  - Reusing an existing queue, and `pool delete`, now read the queue's tags
    first: **new SQS calls** `sqs:GetQueueUrl` and `sqs:ListQueueTags` (the
    second was already needed for tagging). Without `sqs:TagQueue` a queue
    is still created untagged, with a `[tags] WARNING`, but it is not
    calque's: a later `pool create` or `pool delete` refuses it, and it must
    be deleted by hand.
  - The spawn-key removal from #264 is unchanged: it runs only on a role or
    profile tagged `spore-host:managed-by=calque`.

### Fixed

- **A calque role or instance profile made before spawn v0.186.0 is no
  longer claimed by spawn as well as calque** (#264, step 2 of
  spore-host/libs#87). spawn's library tagged every role and profile it
  created `spawn:managed=true` and `spawn:created-by` (with
  `spawn:created-at` and `spawn:created`), calque's included. The next
  command that sets up one of calque's roles (`real`, `smoke`, `ramp`,
  `spawn-run`, `ami bake`, `fleetrun`, `pool create`, `pool scale`) removes
  exactly those spawn keys from the role and from its profile, each when it
  is tagged `spore-host:managed-by=calque`, with one `iam:UntagRole` or
  `iam:UntagInstanceProfile`. A role or profile that names another tool, or
  no tool, is not calque's: calque now refuses it and writes nothing to it,
  spawn's keys included (#266, under Changed).
  - **New IAM:** `iam:UntagRole` on `arn:aws:iam::ACCOUNT:role/calque-*` and
    `iam:UntagInstanceProfile` on
    `arn:aws:iam::ACCOUNT:instance-profile/calque-*`. Without them the run
    goes on, with a `[tags] WARNING` naming them; the role works, and
    calque's cleanup still recognises it.
  - `calque footprint` and `calque teardown` are unchanged. They judge a
    role by `spore-host:managed-by=calque`, so a role still carrying
    spawn's keys (one no command has set up since) is still deleted, and
    teardown writes no tags.

## [0.10.0] - 2026-12-23

### Changed

- **`calque teardown --lease-region` accepts only the partition's control
  region** (#254): `us-east-1`, or `us-gov-west-1` in GovCloud. calque's
  creators mark its lease in the control region only, so a teardown that
  claimed the lease in any other region's table was fenced from no calque
  run. Any other value is now refused before anything is read or claimed,
  with an error that names the region to use. The default is unchanged
  (`us-east-1`). calque's creators still mark nothing outside the `aws`
  partition, so a GovCloud teardown is not fenced by them either. New in
  `internal/lifecyclemark`: `ControlRegionFor` and `GovCloudControlRegion`.

### Fixed

- **calque's footprint no longer fails its IAM listing for a role or
  instance profile deleted since the listing** (#254). `calquefootprint`
  listed calque's roles and profiles, then read each by name; a
  `NoSuchEntity` from that read (one a running `calque teardown` deleted in
  between) failed the whole IAM listing, so the footprint came back
  incomplete and classed what it could not see active. spawn's reaper read
  that as calque activity, and its observation took the running teardown's
  lease. Such a role or profile is now left out as gone. Any other error
  (throttling, access denied) still fails the listing.

## [0.9.1] - 2026-12-20

### Changed

- **`SPORE_LASTMILE=reap` still only reports in calque** (spore-host/libs#79).
  From spore-host/libs#106 on, libs' last mile really reaps under
  `SPORE_LASTMILE=reap`, and every spore.host tool reads that variable.
  calque's last mile is not ready to reap:
  - its deleter cannot check its permissions first, so it would claim no
    calque teardown;
  - its footprint does not fit its few seconds;
  - it would still close an empty `spore-host-lifecycle` table, a write
    calque says its last mile never makes.

  So calque runs `reap` as `report`, behind a switch that is off
  (`lastMileReapEnabled`), and says so under `CALQUE_DEBUG`.
- Requires spore-host/libs at the pseudo-version of spore-host/libs#106
  (`v0.60.1-0.20261220070634-fba1868c1d41`), until that PR is released.

## [0.9.0] - 2026-12-19

### Added

- **calque marks its lifecycle lease before it creates anything** (#252,
  part of leave-no-trace spore-host/spore-host#752). calque marks itself
  active before a command does any of these:
  - creates a queue, an IAM role, instance profile or queue grant, the NFS
    security group, S3 staging or an instance;
  - submits work to a pool.

  The mark goes to calque's one lease item, `tool#calque#global`, in the
  `spore-host-lifecycle` table in `us-east-1`. `calque teardown` and the
  last mile read that item, and a spore.host reaper claims it. So a
  teardown can no longer judge calque idle and delete what a run is still
  setting up.

  The marks are in `smoke`, `real` (with `--shards` and `--pool` too),
  `ramp`, `pool create`, `pool scale`, `ami bake`, `spawn-run` and
  `gpuprobe`. The creators under them mark too (`internal/pool`,
  `internal/plan`). `warmd` does not mark: it only writes results and
  summaries, which no teardown deletes.

  While a teardown holds the lease, a command waits up to 10 minutes for
  it, and says so after 30 s. It then stops before its first create, with
  an error saying a teardown is running and to try again once it has
  finished.

  Every other failure to mark is silent: no permission, throttling, or an
  unreachable table. It is logged once under `CALQUE_DEBUG=1`, and the
  command goes on as before. Caching works like this:
  - a success lasts an hour per process;
  - a refused table is not asked again in that process;
  - an unreachable table is not asked again for 10 minutes. Each call to
    the table is bounded at 5 s.

  There is no mark in GovCloud, China, or the spore.host infrastructure
  account. The behaviour lives in `internal/lifecyclemark`, a port of
  spawn's `pkg/lifecyclemark`.

- **The mark needs new IAM:** `dynamodb:ConditionCheckItem`,
  `dynamodb:UpdateItem`, `dynamodb:PutItem`, `dynamodb:DeleteItem`,
  `dynamodb:DescribeTable`, `dynamodb:CreateTable` and
  `dynamodb:TagResource` on
  `arn:aws:dynamodb:us-east-1:ACCOUNT:table/spore-host-lifecycle`. spawn's
  `spore-host/spawn-user-lifecycle` policy, which `spawn setup-account`
  creates, grants all of them. Without them calque works as before, but
  unfenced. See the IAM section of the getting-started guide.

- **A coverage gate, `internal/markcoverage`.** It loads every calque
  command with go/packages, then builds SSA and a call graph (RTA, then
  VTA). It fails when a path from a `main` reaches one of these calls with
  no `lifecyclemark.Mark` call dominating it:
  - SQS `CreateQueue` or `SendMessage`;
  - IAM `CreateRole`, `CreateInstanceProfile`, `AddRoleToInstanceProfile`
    or `PutRolePolicy`;
  - EC2 `CreateSecurityGroup` or `RunInstances`;
  - S3 `PutObject`.

  Creates inside spawn's and lagotto's launch paths count. The gate also
  fails on a Mark whose error is dropped, and on a footprint resource type
  with no create mapped. It adds `golang.org/x/tools` as a test-only
  dependency.

- **`calquefootprint.NewAccountDeleter`**, for spawn's reaper (calque#229,
  spore-host/spawn#1657). It is `NewDeleter` without S3 objects: it
  re-checks and deletes calque's queues, queue grants, instance profiles,
  roles and `calque-nfs-sg` groups exactly as `NewDeleter` does, never calls
  `Clients.S3`, and fails a plan row for an S3 object instead of deleting it.
  The reaper inventories calque without buckets, so no S3 call is reachable
  from its calque teardown and its role needs no S3 grant for it. S3 objects
  stay with `calque teardown --bucket`. `NewDeleter` is unchanged.

### Changed

- `calque teardown`'s `--lease-region` default is now the mark's region,
  `lifecyclemark.ControlRegion`, which is still `us-east-1`. A teardown
  with any other `--lease-region` is not fenced from calque's creators.
- **The deleters read a resource again right before deleting it**
  (calque#229). The queue, instance profile, role and `calque-nfs-sg`
  deleters now repeat their re-check inside `Delete`, before the first
  change they make: the queue's queued, in-flight and delayed messages and
  its live workers; the instances in every region using the profile, or the
  role through any of its profiles, and the queues the role's grants name;
  the group's network interfaces. What started using a resource since the
  re-check is refused at the delete (`at the delete: in use: …`) with
  nothing changed, as spawn's teardown does (spore-host/spawn#1743). This
  applies to `calque teardown` and to spawn's reaper alike. The re-read
  cannot see a launch that starts after it; the lease fences that one
  (#252, above), for users who can write the lifecycle table.

## [0.8.0] - 2026-12-17

### Security

- **Go 1.26.12 and `golang.org/x/net` v0.64.0** (#247), which fix
  GO-2026-7049, GO-2026-7051 and GO-2026-7052 in `net/http`,
  `net/http/httputil` and `x/net`. govulncheck found them reachable from
  `cmd/warmd`'s spot-interruption poll. CI and the release workflow pinned
  Go 1.26.11. The x/net bump moves `golang.org/x/crypto` to v0.60.0, which
  splits out `openpgp`, so `go mod tidy` adds
  `golang.org/x/crypto/openpgp v0.1.0-deprecated` for spawn's plugin
  signature checks (`spawn/pkg/plugin`). lagotto carries the same module.

### Changed

- **`github.com/spore-host/libs` v0.55.0 → v0.60.0** (libs#99, libs#100,
  libs#103; for calque#229). The shared delete guard now refuses whatever is in use,
  and the shared executor reports it `refused` rather than `failed`.
  Nothing in use is deleted, as before, and an idle teardown still removes
  everything else (spore-host/spore-host#752). The lifecycle lease changes
  in v0.56.0 to v0.58.0 (timed creator marks, `MarkBound`, idle `Observe`
  stamps, `Suspend`, lock leases) need nothing from calque: its teardown
  only claims, heartbeats, releases and finishes its one account-wide
  lease, never marks, and calls `Observe` only on its in-memory no-lease
  table. Its DynamoDB permissions are unchanged. The CloudFormation rule
  (libs#100) changes nothing either, since calque deploys no stacks: a
  calque resource tagged `aws:cloudformation:*` would be kept.

- **`calque footprint`: what is in use is no longer `deletable`.** A
  resource classed `active` reads `deletable: false`, with the reason
  `in use` followed by why: `in use (active: 1 live worker(s))`. Before, it
  read `deletable: true`, and only the teardown re-check kept it. The table
  shows the why once, in its detail.

- **`calque teardown`: what is in use reads `refused`, not `in-use` or
  `failed`.** What the plan classes `active` is refused without being read
  again, with the footprint's reason. What the re-check finds in use is
  refused with the re-check's reason (`at the re-check: in use: 2
  message(s) queued or in flight`). Either way, everything it depends on is
  skipped. `-o json` now carries that reason; before, the row was `failed`
  and the JSON left out why. Teardown still exits 0, and still releases its
  lease rather than finishing it while anything is in use, so the 24 h
  grace starts over. Tests now pin both.

- **`calque teardown --plan <old file>` no longer deletes what that plan
  classed `active`**, even once it has gone idle. Before, the re-check
  would have deleted it. A plan is a snapshot: run `calque footprint`
  again, and teardown removes what the fresh plan finds idle.

- **`calque teardown`: a re-check that cannot read whether an instance uses
  a role or instance profile now fails the step.** That covers an
  `ec2:DescribeInstances` that is denied or throttled in any enabled
  region. The resource is still kept, along with everything it depends on.
  But the row reads `failed` with the error, and **teardown exits
  non-zero**, where it used to read `in-use` and exit 0. So a denied
  region no longer passes for one where calque is busy in the report logs
  read before the reap flip (calque#229). This matches spawn#1735. Every
  other read the re-check makes already failed this way.

- **`pkg/calquefootprint`**: the Deleter's `Describe` refuses what it finds
  in use with a `*footprint.RefusalError` (reason `in use: ...`) wrapping
  `ErrActive`. So `errors.Is(err, ErrActive)` still holds, and
  `footprint.Execute` records the step `refused`, not `failed`. With no
  `DeleterOptions.Regions`, the re-check of every role and profile fails
  rather than refusing it as in use. The package doc's reaper example
  called a nonexistent `calquefootprint.Idle(fp.Report)`; it is
  `fp.Idle()`.

## [0.7.0] - 2026-11-20

### Added

- **The last mile, in report mode** (spore-host/libs#78, part of
  leave-no-trace spore-host/spore-host#752). After `analyze`, `smoke`,
  `real`, `ramp`, `pool`, `ami` and `spawn-run`, calque runs libs'
  `lastmile` check: it reports a calque teardown whose lease went stale
  (with what that teardown would still delete) and an empty
  `spore-host-lifecycle` table in `us-east-1`. It deletes nothing, writes
  nothing to the lifecycle table, never prints to stdout and never changes
  the exit status. It adds at most 3 s to a command and checks at most once
  per 6 h. Its findings go to the new debug log, `CALQUE_DEBUG=1` (stderr).
  `SPORE_LASTMILE=off` turns it off. It does not run after `version`,
  `help`, `footprint`, `teardown`, `run` or `session`. It needs
  `dynamodb:GetItem` and `dynamodb:Scan` on `spore-host-lifecycle` in
  `us-east-1`; without them it skips quietly.

- **`calque footprint` and `calque teardown`: calque can now find and remove
  what it created** (calque#228, part of leave-no-trace
  spore-host/spore-host#752). Before, nothing deleted calque's roles, its
  `calque-nfs-sg` group or its S3 staging. `calque footprint [--region R |
  --all-regions] [--bucket B ...] [-o table|json]` lists the
  `calque-real-run-*`, `calque-pool-worker` and `calque-fleet-worker` roles
  and profiles with their per-queue grants (`q-*`), the `calque-pool-*` and
  `calque-fleet-*` queues with message and worker counts, `calque-nfs-sg` in
  each VPC with its network interfaces, baked AMIs and their snapshots,
  instances tagged `calque:managed=true`, and, in the buckets you name, the
  objects tagged `spore-host:managed-by=calque` under `runs/`, `fleet/` and
  `ami-bake/`. calque keeps no record of the buckets it wrote to, so it
  looks only in the ones passed with `--bucket`. Each resource is classed
  `active`, `user-data` or `litter`, and attributed `tagged`, or
  `legacy-name` when only its name matched (made before calque#227);
  `-o json` is the shared `libs/footprint` report. `calque teardown --plan
  <file|-> [--mode report|reap]` runs that report through the shared
  executor: report mode, the default, deletes nothing; `--mode reap` needs
  `--yes` and calque's teardown lease, re-checks each resource just before
  deleting it, and deletes dependents first. Only `tagged` resources are
  deleted, and never baked AMIs, run results, instances, or a managed
  policy: a role's managed policies, spawn's `spored-*` among them, are
  detached, not deleted. Deleting `calque-nfs-sg` revokes the rules that
  reference it first, including in your EFS mount target's group.

- **`pkg/calquefootprint`**, the inventory, classification and deleter
  behind those commands, as a package spawn's reaper can import
  (spore-host/spawn#1654) so its account-idle sweep covers calque. It
  depends only on the AWS SDK and `spore-host/libs`, which a test enforces.
  `calque pool delete` and the fleet cleanup now delete queues through it,
  and the queue, role, grant and security-group names come from it.

- **New IAM actions for footprint and teardown**, listed in
  `docs/guide/getting-started.md`. Reading: `iam:ListRoles`,
  `iam:ListAttachedRolePolicies`, `iam:ListInstanceProfiles`,
  `iam:ListInstanceProfilesForRole`, `sqs:ListQueues`,
  `ec2:DescribeNetworkInterfaces`, `ec2:DescribeSecurityGroupRules`,
  `ec2:DescribeSnapshots`, `ec2:DescribeRegions` and `s3:GetObjectTagging`.
  Reaping: `iam:DeleteRole`, `iam:DeleteInstanceProfile`,
  `iam:RemoveRoleFromInstanceProfile`, `iam:DetachRolePolicy`,
  `ec2:DeleteSecurityGroup`, `ec2:RevokeSecurityGroupIngress`,
  `ec2:RevokeSecurityGroupEgress` and `s3:DeleteObject`, plus
  `dynamodb:GetItem`, `dynamodb:UpdateItem` and `dynamodb:DeleteItem` on
  `spore-host-lifecycle` for the lease.

- **Everything calque creates is tagged `spore-host:managed-by=calque`**
  (calque#227, part of the leave-no-trace epic spore-host/spore-host#752).
  Each resource gets the shared spore.host set from `libs/tags`
  (`spore-host:managed-by`, `spore-host:scope`, `spore-host:created`,
  `spore-host:schema`) plus `calque:managed=true`, so calque#228's cleanup can
  find exactly what calque made. Before, the SQS queues, the `calque-nfs-sg`
  security group and the IAM roles carried no calque tag at all (the roles
  only spawn's). Now tagged: the `calque-pool-<model>` and
  `calque-fleet-<run-id>` queues (plus `calque:pool-model` /
  `calque:fleet-run`); `calque-nfs-sg`; the `calque-real-run-<hash>`,
  `calque-pool-worker` and `calque-fleet-worker` roles and their instance
  profiles; baked AMIs and their snapshots; every instance calque launches,
  including `gpuprobe`'s and a scaled-up pool worker's, which had none or
  only some; and the S3 objects calque writes from Go (artifacts, manifest,
  Dockerfile, results, summaries), with `calque:run-id`. On an instance spawn
  launches for calque, `managed-by` is `calque`: calque owns its lifecycle,
  and spawn's TTL backstop keys on its own `spawn:*` tags. A role, security
  group or queue an older calque created untagged is tagged the next time
  calque uses it, keeping any `spore-host:created` it already has. The
  manifest now carries the run id (`run_id`) so warmd can tag what it writes.
  Objects the instance writes with `aws s3 cp` (logs, markers) are not tagged
  yet.

- **New IAM actions for tagging:** `iam:TagRole`, `iam:TagInstanceProfile`,
  `s3:PutObjectTagging`, `sqs:TagQueue` and `sqs:ListQueueTags`
  (`ec2:CreateTags` was already needed). The instance roles calque manages
  now grant `s3:PutObjectTagging` on the staging bucket. A missing tagging
  permission never fails a run: the resource is created or written untagged
  with a `[tags] WARNING`. `docs/guide/getting-started.md` lists them.

### Changed

- **Pool queues state their message retention**: `MessageRetentionPeriod`
  is now set to 345600 s (4 days), SQS's default, which pool queues already
  had implicitly. It has to stay the default, since `CreateQueue` on an
  existing pool queue fails when an attribute differs. Retention expires
  messages, not the queue: an idle pool queue still lives until
  `calque pool delete`, and calque#228 adds the backstop.

- **`github.com/spore-host/libs` v0.53.0** is now a direct dependency (for
  `libs/tags`, and since calque#228 `libs/footprint` and `libs/lifecycle`);
  spawn stays at v0.131.0. For the last mile it moves to the commit that
  adds `libs/lastmile` (libs#84): libs v0.54.0 was tagged without it.

- **Go dependencies:** truffle v0.49.0 → v0.60.0, spawn v0.100.0 → v0.106.0,
  lagotto v0.53.0 → v0.63.0, and the AWS SDK modules and smithy-go to the
  versions those require. This is calque#208's minor-and-patch group, with
  truffle taken to the release that fixes #245.

- Dependabot now manages **Go modules**, not just GitHub Actions. calque is a Go
  module, but `.github/dependabot.yml` only declared `github-actions`, so nothing
  ever bumped its Go dependencies — which is why it sat on a known-vulnerable grpc
  long after every sibling repo had moved. Pinning actions without managing modules
  just relocates the staleness somewhere quieter.

### Fixed

- **The fleet cleanup warning no longer claims "12h retention will reap"** a
  run queue it failed to delete. `MessageRetentionPeriod` expires messages,
  never the queue; the warning now names the queue that stays. The same
  wrong claim is corrected in `internal/pool/queue.go`'s comments.

- **Concurrent pools and fleet runs no longer revoke each other's queue
  access** (calque#226). Every pool's workers run under the shared
  `calque-pool-worker` role and every fleet run's under `calque-fleet-worker`.
  Each provisioning call wrote its one-queue grant through spawn's
  `CreateOrGetInstanceProfile`, which stores it as the role's single
  `spawn-scoped-policy` and replaces the previous document. So creating
  pool B removed pool A's queue grant, and pool A's workers lost access to
  their queue. Each queue now gets its own inline policy, `q-<12 hex of
  sha256(queue ARN)>`, added when the pool or fleet run is provisioned and
  removed by `calque pool delete` or the fleet run's cleanup. Other inline
  policies on the role are never touched. If a grant would push the role past
  IAM's 10,240-byte inline-policy limit, provisioning fails with an error
  that says so. It does not fall back to a broader grant. A leftover
  `spawn-scoped-policy` from an older calque is logged and left in place,
  then removed once the queue it grants is torn down. `calque pool` and
  `calque fleetrun` now need `iam:DeleteRolePolicy`, and use
  `iam:GetRolePolicy` and `iam:ListRolePolicies` where allowed
  (`docs/guide/getting-started.md`).

- **`gpu="A100-80GB"` gets 80 GB GPUs** (truffle#245). Resolving a card with a
  memory size returned p4d.24xlarge (8× A100 **40 GB**) as well as
  p4de.24xlarge (80 GB), so an 80 GB job could be placed on GPUs too small for
  it. truffle v0.60.0 applies the size as per-GPU memory, and calque now
  resolves `A100-80GB` to p4de.24xlarge only. calque's own suffix-stripping
  fallback (calque#134) is removed. Against current truffle it would have
  answered a size no variant has (`A100-160GB`) by dropping the size, putting the
  job on smaller GPUs with only a leak note. That is now an error.

- HostMode real runs (`real`/`fleetrun`/`spawn-run`) now always install
  `modal` itself into the provisioned `uv` venv (calque#200) — before
  this, only dry-run's `uvPythonArgv` had this guarantee; HostMode's own
  `uv pip install` step was entirely gated behind `len(PipPackages) > 0`,
  so a run with no `--pip` flags (the common case; `spawn-run` has no
  `--pip` flag at all) installed ZERO packages, not even `modal`. Found
  live via a real `calque spawn-run` run against AI-Almanac's
  `forecasts_app.py`, right after calque#198's sibling-function fix
  correctly shipped an extra that bare-references `modal` — failed with
  `@enter failed: No module named 'modal'`. `internal/exec/bootstrap.go`'s
  HostMode branch now always merges `modal` into the installed package
  set (deduped/sorted, mirroring `uvPythonArgv`'s exact discipline) —
  the git-availability check (for a `--pip` git-URL spec) now only runs
  when a REAL `--pip` package was supplied, since `modal` alone needs no
  git.
- `calque spawn-run` now resolves and ships sibling functions/constants/
  imports/classes a spawned callable's body bare-references (calque#198)
  — before this, a spawned callable's `MethodBody` was shipped 100%
  verbatim with NO sibling-function resolution at all, unlike `real`/
  `fleetrun` (which already resolve this via `collectLocalExtras`).
  Found live via a real `calque spawn-run` run against AI-Almanac's
  `forecasts_app.py`: `run_season_forecast_bundle`'s real body just
  delegates to a private module-level `_season_bundle_impl` helper — an
  entirely ordinary Python pattern (thin `@app.function` wrapper, real
  logic in a plain helper) — and failed with `name '_season_bundle_impl'
  is not defined`. New `warmUnitForSpawnCallable` (`cmd/calque/
  spawnrun.go`) resolves a `SpawnCallable` back to its own `ir.Function`/
  `ir.Class`, feeding the same `collectLocalExtras` transitive-closure
  walk `real`/`fleetrun` already use. Verified with a real subprocess
  execution test (`TestSpawnSiblingHelperEndToEnd`) mirroring
  `forecasts_app.py`'s exact delegation shape, confirmed to fail without
  the fix and pass with it.
- `calque real --script`'s Dockerfile-build path (calque#177) now honors
  `--pip` (calque#196) — before this, `--pip` was consumed ONLY by
  `bootstrap.go`'s HostMode branch; a picked unit whose resolved image
  needed an on-instance build (e.g. AI-Almanac's `blending_app.py`'s
  git-cloned `requirements.txt`, which calque correctly can't statically
  resolve into a `.pip_install(...)` layer) silently dropped `--pip`
  entirely — found live via a real `calque real --script blending_app.py
  --pip xarray` run that built successfully, then failed immediately with
  `No module named 'xarray'`. New `image.Spec.PipPackages` renders an
  extra `RUN pip3 install` layer after the resolved chain's own steps.
  The separate bare-pull path (calque#176, no Dockerfile at all) now
  leaks loudly instead of silently dropping `--pip` when it's supplied
  there too, since there's genuinely no layer to add it to.
- `calque spawn-run` now binds EVERY real positional arg of a spawned
  callable, not just the first (calque#191) — `SpawnCallable.MethodArg`
  only ever carried the FIRST non-self/cls parameter name, so a callable
  like AI-Almanac's `forecasts_app.py`'s `run_forecast_inference(job_id,
  model_id, config)` would build a real shard (once calque#189's target-
  resolution fix landed) but silently leave `model_id`/`config` undefined
  inside the worker — the same class of arity gap calque#187 fixed for
  `run`/`real`/`fleetrun`, but `spawn-run`'s own separate driver had no
  equivalent. New `SpawnCallable.MethodArgs` carries the full non-self/cls
  arg list; `spawnManifestBody` (`cmd/calque/spawnrun.go`) now routes a
  2+-arg callable through the SAME `Starmap`/`MethodArgs` splat mechanism
  `.starmap()` already uses in `runner.py` — `spawnArgsPayload`
  (`internal/exec/spawnshard.go`) was already building the right list
  payload, nothing downstream consumed it as a splat until now. A
  single-arg callable (the common case) is byte-for-byte unchanged.
  Verified via a real subprocess execution test asserting both args'
  actual bound values (`TestSpawnDictDispatchMultiArgBindingEndToEnd`),
  not just manifest-field inspection.
- calque#189's fix was necessary but not sufficient: `SpawnCallSites`'
  candidate expansion made a dict-subscript `.spawn()` call SITE visible,
  but the candidate callable's own `ir.Function.Invoke` was still never
  set to `InvokeSpawn` (it stayed the empty string) — `invocationKinds`'
  `consider()` call for the "spawn" case was still keyed on the empty
  `ic.Target`, not the candidates. `ResolveSpawnCallables`
  (`internal/exec/spawnshard.go`) only ever finds a callable whose OWN
  `Invoke` is `InvokeSpawn`, so a real end-to-end
  `Parse -> ResolveSpawnCallables -> BuildSpawnManifests` run still
  produced ZERO shards for a script using this idiom, silently — the exact
  failure #189 was filed to prevent, one layer deeper. Found by writing a
  synthesized end-to-end test that actually wires the pipeline together
  (`cmd/calque/spawn_dict_dispatch_e2e_test.go`) instead of only testing
  `SpawnCallSites` in isolation — the defect lived in the gap BETWEEN two
  already-individually-tested layers, invisible to either one's own unit
  tests. `invocationKinds` now classifies every candidate as `InvokeSpawn`
  when the call site's `Target` is empty but `Candidates` is populated.
  Also surfaced (filed separately, not fixed here — a distinct, pre-
  existing limitation): calque#191, `spawn-run` only ever binds a spawned
  callable's FIRST positional arg regardless of how many it real has.
- A `.spawn()` call whose receiver is a Subscript on a module-level
  dict-of-functions selected by a runtime key (e.g. AI-Almanac's
  `forecasts_app.py`'s `SEASON_BUNDLE_FNS[_model_env(model_id)].spawn(...)`)
  no longer resolves to an invisible empty target (calque#189) —
  `_attr_chain` never saw through the Subscript, so `calque spawn-run`'s
  driver had no callable key to route the call to at all. pyast now tracks
  every function ever assigned into such a dict via `NAME[<key>] =
  some_function` (the actual runtime-selected key still isn't resolvable —
  that's an honest limit, not fixed here), and a `.spawn()` on that dict's
  Subscript now lists every candidate instead of going silently empty.
  `SpawnCallSites`/`SpawnCallSitesReport` expand one call site per
  candidate (same args, since the real selection can't be known), with a
  leak noting the expansion. Found while investigating whether `calque
  spawn-run` could drive `forecasts_app.py`'s real `.spawn()` fan-out for
  real.
- A picked warm unit with 2+ non-self/cls positional args that ISN'T
  `.starmap()`'d (e.g. a `.spawn()`-invoked function like AI-Almanac's
  `forecasts_app.py`'s `run_forecast_inference(job_id, model_id, config)`)
  now refuses loudly instead of silently `NameError`-ing on every synthetic
  item (calque#187) — the warm runner only ever bound the FIRST positional
  arg outside the `.starmap()` splat path, leaving the rest undefined.
  Found while re-verifying calque#79's closing claim that AI-Almanac's
  three real scripts run end-to-end: `forecasts_app.py`'s and
  `blending_app.py`'s picked units both hit this unannounced. Does NOT
  affect `calque real --arg-file`/`--arg-json` (a real, caller-supplied
  positional tuple, e.g. `app.py`'s `run_benchmark_local` — calque#178's
  real-hardware verification) — that path explicitly bypasses the new
  arity guard, since it already supplies real per-position data.

### Security

- Build and test with Go 1.26.11 / 1.27.4: GO-2026-6859 (net/http: an HTTP/1 server crash from a `MaxBytesReader` header race), published 2026-11-11.

- **`golang.org/x/net` v0.60.0 → v0.62.0** for CVE-2026-78661 (HIGH,
  GO-2026-6860 / GO-2026-6866) in `golang.org/x/net/html`: quadratic-time text
  node coalescing and missing ancestor-namespace checks when rendering raw text.
  Indirect here; `govulncheck` reports it as required-but-not-called, so this
  closes the Trivy finding rather than a reachable path. `x/sys`, `x/text` and
  the other `golang.org/x` modules move to the versions x/net v0.62.0 requires.

- **Built with Go 1.26.10** for GO-2026-6809 (disclosed 2026-10-21), which
  makes `crypto/x509` distrust compromised intermediate certificates. The CI
  Go pin moves 1.26.9 → 1.26.10.

- **Rebuilt against Go 1.26.9 and `golang.org/x/net` v0.60.0** for the Go
  vulnerabilities disclosed 2026-10-09: GO-2026-6605, 6607, 6608, 6610, 6611,
  6612, 6613 and 6617, across `net/http`, `crypto/tls`, `mime/multipart`,
  `net/http/httputil`, `net/textproto` and x/net's HTTP/2 implementation. The CI
  Go pin moves 1.26.8 → 1.26.9 in all workflows.

- **`go.opentelemetry.io/otel/sdk` 1.44.0 → 1.45.0** for GO-2026-6505, found in
  the same sweep and unrelated to the Go batch: OTLP exporter config logging can
  leak endpoint URLs into info logs. Reachable here via `pool.init` → `aws.init`.

- Bumped `google.golang.org/grpc` v1.82.1 → v1.83.2 (indirect), closing
  **GO-2026-6348**. The stale pin also had an outsized side effect: because
  `govulncheck` is a required check, this one dependency made **every** pull
  request in the repo fail its security gate — including unrelated one-line
  GitHub Actions bumps — so the vulnerability was simultaneously a correctness
  risk and a repo-wide merge block.

## [0.6.0] - 2026-08-15

22 commits since v0.5.0 (folding in the changes originally staged under an
untagged `[0.5.1]` section below, which never got its own git tag — see that
section's own note). Minor bump: three real construct-mapping features
(on-instance Dockerfile build for a layered `--script` image, curated
GPU card-swap substitution, and closing calque#91's `modal.CloudBucketMount`
Workstream A / `modal.NetworkFileSystem` Workstream B into real S3/EFS
mounts), a new `calque ami bake/list/delete` opt-in AMI-prebake path, and a
quota-headroom-polling correctness fix are more than housekeeping.

Also fixes a real doc-drift gap caught by this release's own pre-tag
checklist (`CONTRIBUTING.md` "Before tagging a release"): `docs/guide/
getting-started.md`'s IAM policy JSON snippet said `RealRunPolicy` "grants
exactly" two S3 statements — stale since calque#176 (ECR pull permissions,
shipped before v0.5.0's own tag but never reflected here) and calque#91
Workstream A (per-script `CloudBucketMount` bucket grants, this release).
Fixed to describe the real, current statement set.

### Added

- Real `modal.NetworkFileSystem` → EFS mount support (calque#91 Workstream
  B), the second real-mapping workstream calque#91 was tracking (Workstream
  A, `modal.CloudBucketMount` → S3, this same release — see below). A real
  `NetworkFileSystem.from_name(name)` used as a
  `network_file_systems={mount: nfs}` value (a SEPARATE decorator kwarg
  from `volumes=`, never nested inside it) now resolves to a real EFS-over-
  NFS mount — bring-your-own only: calque never auto-creates an EFS
  filesystem (`create_if_missing=True` is a distinct leak, not a blocker),
  discovering the pre-provisioned filesystem via a `calque:nfs-name=<name>`
  tag convention. A `calque real`/`fleetrun` narrows its AZ sweep to only
  AZs with a live EFS mount target for every required mount (a hard error,
  not a leak, if that narrows to zero) and attaches a self-referential
  NFS/2049-ingress security group to the launched instance. IAM
  (`elasticfilesystem:ClientMount`/`ClientWrite`) is explicitly out of
  scope for this pass. `modal.Dict`/`Queue`/`App.include` remain
  deliberately leak-only, out of scope.
- Real `modal.CloudBucketMount` → S3 mount support (calque#91 Workstream
  A): a real `CloudBucketMount(bucket_name, key_prefix=, read_only=)` used
  INLINE as a `volumes=` value (the real Modal idiom — constructed
  directly in the dict, not assigned to a variable first) resolves to a
  real `mountpoint-s3` mount against the SCRIPT'S OWN S3 bucket, spliced
  into the bootstrap script before `@enter` runs. The instance role gains
  read/write/list access to that bucket specifically, separate from
  calque's own `--bucket` staging area. `secret=`/`bucket_endpoint_url=`/
  `requester_pays=`/`force_path_style=` are each leaked distinctly as
  unhonored — mounting is against AWS S3 with default settings only,
  authenticated via the instance's own IAM role.
- New `calque ami bake`/`ami list`/`ami delete` subcommands (calque#144)
  pre-bake a custom AMI with a docker image's layers already pulled, so
  `real`/`ramp`/`fleetrun`/`spawn-run`'s bootstrap no longer pays a fresh
  multi-GB Docker Hub pull on every single boot — the existing
  unconditional `docker pull` line becomes a fast manifest check against
  the AMI's own cache. Image-only: model weights stay fully free-form via
  `--model` and are never baked. Purely additive/opt-in — bake an AMI,
  then pass its id to any run command's existing `--ami` flag explicitly;
  no run command auto-selects a baked AMI.
- A `--script` real run whose picked unit's `.image` chain has steps
  LAYERED on a pullable `from_registry`/`from_aws_ecr` base, or no
  pullable base at all, now gets its Dockerfile built ON THE ACQUIRED
  INSTANCE (calque#177) instead of falling back to a hand-typed
  `--pip`/`--stage-file` substitute — no ECR round-trip, no ambient
  Docker requirement on the caller's machine, no second/throwaway
  instance. A bare, unlayered `from_registry`/`from_aws_ecr` reference
  (calque#176) still just `docker pull`s the exact ref, authenticating via
  `aws ecr get-login-password` for ECR hostnames.
- `calque real`'s new `--allow-card-swap` flag (calque#178) opts into a
  curated, real-hardware-verified table of GPU substitutions (e.g. for a
  card AWS has no matching single-GPU instance for at all) — off by
  default; the asked-for card is always what gets used unless explicitly
  opted in AND a verified table entry exists. First entry:
  `A100-80GB` → `RTX PRO 6000`, verified on a real g7e.2xlarge spot
  instance running earth2studio's AIFS model end-to-end (real weight
  load, real live GFS data, real inference rollout) for AI-Almanac's
  `forecasts_app.py`.
- A specific `image=<var>` shape now resolves correctly (calque#179): a
  parameterized factory function called from a dict comprehension, then
  consumed by a module-level `for k, v in D.items(): @app.function(...)
  def f(...): ...` loop — the idiom AI-Almanac's `forecasts_app.py` uses
  for its per-environment earth2studio images. Expands into one real
  function per (key, value) pair with the factory's own f-string
  substitution folded correctly per iteration, instead of every function
  silently falling back to the app-wide default image.
- `calque run --dry-run` now ALWAYS executes the picked unit's body via
  `uv run`, never the ambient shell's own `python3`/site-packages state —
  the script's own resolved `.image` `pip_install(...)` packages (plus
  `modal` itself, unconditionally) are injected into an ephemeral `uv`
  environment per invocation, so a real script's dry-run no longer
  depends on pre-installing its dependencies locally.
  `CALQUE_PYTHON=/path/to/python3` bypasses `uv` entirely, same escape
  hatch as before. `calque real`'s host-mode bootstrap similarly always
  provisions a `uv`-managed venv now, even with no `--pip` packages —
  the AMI's own `apt-get`/`dnf install python3` fallback is gone.
- `@modal.batched(...)` now gets a distinguishable `modal.batched` leak
  (calque#91) instead of falling through unnoticed — the function still
  runs, just without Modal's request-coalescing behavior. Real batching
  execution remains out of scope (rare, ~2/212 files in modal-examples).
- A zero-arg, undecorated, control-flow-free factory function returning a
  single `modal.Image` chain (calque#175) now resolves that chain instead
  of silently falling back to the app-wide default — closes the base
  case AI-Almanac's `blending_app.py` hit (`def _image(): return
  modal.Image.debian_slim()...`). A branching or argument-taking factory
  still correctly leaks, not silently resolves.

### Fixed

- A fleet run's D4 re-drive (calque#141) no longer blindly sleeps a fixed
  3 minutes before re-driving a quota-exceeded shard (calque#142) — it now
  polls the account's real quota headroom (`plan.QuotaCeiling`) and
  proceeds as soon as headroom actually exists, instead of assuming other
  shards terminated by the time a fixed sleep ends. Found live
  re-verifying calque#141's own fix: wave-1 shards still mid-flight (slow
  bootstrap, long-running work) when the fixed sleep ended caused the
  re-drive to re-collide with the same `MaxSpotInstanceCountExceeded`
  wall. Falls back to one fixed-duration sleep if the quota poll itself
  fails, matching #141's own "don't block on a failed quota check"
  principle.
- `--pip` with a git-URL package spec no longer fails with `Git
  executable not found` on Amazon Linux 2023 (calque's non-GPU
  auto-selected AMI) — the bootstrap script now ensures `git` is present
  (apt-get first, dnf fallback) before any `uv pip install` step whenever
  `--pip` is used.
- An `add_local_file(...)` call whose source arg isn't a string literal
  (calque#180) no longer drops that argument from the positional args list
  entirely — it previously turned a 2-arg (source, dest) call into a
  1-arg list, which `internal/image.localCopyArgs` misread as "dest
  only," rendering a mangled double-path `COPY` line. Now preserved as an
  explicit `<<unresolved>>` placeholder for `add_local_*`/`copy_local_*`
  calls specifically, so a real build fails loudly on an obviously-broken
  path instead of silently copying the wrong file to the wrong place.
- `docs/guide/getting-started.md`'s IAM policy JSON snippet was stale
  (see the entry summary above) — fixed to describe the real, current
  ECR + per-script-bucket statement set `RealRunPolicy` grants.

### Documentation

- Audited `docs/guide/{getting-started,which-verb,cli-reference,
  troubleshooting}.md`, root `README.md`'s CLI section, `docs/README.md`,
  and `docs/modal-compatibility-matrix.md` against current CLI/parser
  source (calque#149): fixed `cli-reference.md`'s missing
  `--allow-card-swap` row and stale `--instance` default claim, and the
  compatibility matrix's stale `modal.Cron`/`modal.Period` object-form
  rows (already recognized structurally, just not reflected in the
  table).
- `docs/behind-the-seam-register.md`'s spawn#353 container-primitive
  thread updated: spawn shipped the primitive as of v0.100.0 (calque's
  current dependency) — the real remaining blocker is one seam deeper, in
  lagotto's `snipe.Options` shape, not spawn's own readiness.

## [0.5.1] - 2026-08-14

Note: this section was written (commit `884634f`) before the git tag was
ever created — no `v0.5.1` tag exists. These changes are covered by the
`v0.6.0` tag above instead; kept here as an accurate historical record of
what was staged at the time.

### Documentation
- Add `CITATION.cff` — calque's Zenodo GitHub integration is now enabled, and
  this release mints its first DOI.
- Brand graphics (hero, logo, open-graph, sticker).
- Fix a stale README claim about the recommender always returning a constant.
- Move install instructions to the top of the README; soften the "spike"
  status line now that packaged installs exist.

## [0.5.0] - 2026-08-14

5 commits since v0.4.0: a real per-function/class image-resolution bug is
fixed (calque#174 — worse than the App-level default gap #168 already
closed, since it could silently override an EXPLICIT per-function choice),
two stale claims in the porting guide are corrected, and calque gets its
first packaged install path — GoReleaser-built Homebrew/Scoop
distributions, alongside a new `calque version` verb. Minor bump: a real
correctness fix plus a new user-facing capability (packaged installs) are
more than housekeeping.

### Added

- **GoReleaser config + release workflow for Homebrew/Scoop installs**
  (a2a20ab, 75ed3d3): calque previously had no packaged install path at
  all — source clone + `go build` was the only way in, unlike sibling
  spore-host CLIs (`spawn`/`truffle`/`lagotto`). New `.goreleaser.yaml`
  builds `calque` for linux/darwin/windows × amd64/arm64; every
  archive/package bundles `tools/pyast/{pyast.py,pyproject.toml,uv.lock}`
  alongside the binary (calque is not self-contained at runtime —
  `analyze`/`run`/`real`/etc. shell out to `pyast.py` via `uv run
  --project tools/pyast`), and both package-manager formulas point
  `CALQUE_PYAST_DIR` at wherever they placed those files — the same
  escape hatch README already documented for "a copied/`go install`'ed
  binary out of tree," now actually exercised by the packaging path.
  `brew install spore-host/tap/calque` / `scoop install calque` both
  declare `uv` as a runtime dependency. New `.github/workflows/
  release.yaml` (tag-triggered) re-runs the full local verification gate,
  runs GoReleaser, attests SLSA build provenance; also gained a
  `workflow_dispatch` dry-run mode (`--snapshot --skip=sign,publish` —
  builds/archives/checksums only, never touches the public
  homebrew-tap/scoop-bucket repos or creates a GitHub Release),
  live-verified in real CI before the first real tag.
- **New `calque version` verb** (a2a20ab): required by both package
  managers' install `test` block (`system "#{bin}/calque", "version"`),
  which calque had no verb to satisfy before this. `-ldflags`-injected
  `Version`/`GitCommit`/`BuildDate`, with `"dev"`/`"unknown"` defaults for
  a plain `go build` outside the release pipeline.

### Fixed

- **Real per-function/class image resolution** (calque#174; 96c8335):
  split out from calque#168 (which fixed App-level `secrets=`/`volumes=`
  inheritance but deferred `image=` as a separate, deeper problem).
  `resolveImage` previously picked exactly ONE image variable for the
  WHOLE script (preferring one literally named `image`, else the
  lexicographically first) and assigned it to `ir.App.Image`, regardless
  of which function's decorator actually referenced it — confirmed via
  live repro: a function with its OWN explicit `image=special_image`
  could silently get a DIFFERENT function's image instead, despite
  declaring its own choice. This is worse than #168's gap: not "the
  default doesn't inherit" but "an explicit per-function choice can be
  silently overridden by an unrelated function's image." `ir.Function`
  and `ir.Class` now both carry their own `Image` field; each callable
  resolves its own `image=` against the script's known image chains,
  falling back to the App-level default only when it declares none of its
  own — the same App→class→method fallback chain calque#168 used for
  `secrets=`/`volumes=`. The now-inaccurate "multiple image definitions …
  ambiguity" leak is removed — per-callable resolution means different
  functions legitimately using different images is the normal, correct
  case, not ambiguity to flag.
- **Two stale claims in `docs/porting-modal-to-aws.md` that survived
  v0.4.0** (calque#173; bceda8e): the App-level defaults row still said
  `secrets=`/`volumes=` were "recorded as a leak, never applied" — false
  since calque#168 shipped real inheritance;
  `docs/modal-compatibility-matrix.md` already had the corrected wording
  but this doc's row was never updated in the same pass. Cross-app
  `Function.from_name(...).remote(...)` was still called a "permanent,
  decided non-goal" — the "not currently supported" wording (a real design
  gap, not a promise never to build it) was applied to
  `docs/behind-the-seam-register.md` in v0.3.1 but missed this doc. Both
  survived link-checking and the doc's own "Verified through: v0.4.0"
  banner, since neither tool checks prose against a specific shipped fix
  — `CONTRIBUTING.md`'s release checklist now names the concrete method
  this gap motivated: for every CHANGELOG Fixed/Changed entry, grep
  authoritative docs for the OLD claim it just made false, not just
  confirm links resolve.

## [0.4.0] - 2026-08-13

7 commits since v0.3.1: every calque-launched EC2 instance is now tagged
with run-id/ownership metadata (closing a real "which instance was this"
gap), a real IAM cross-run race is fixed, and a real silent-data-loss
parser bug (App-level `volumes=`/`secrets=` defaults vanishing with zero
leak at all) is fixed — plus a CI hardening pass (Action SHA pinning,
Markdown link-validation) and a docs staleness sweep. Minor bump: one new
capability (EC2 tagging) and a correctness fix that previously produced
silently-wrong output are more than housekeeping.

### Added

- **Every calque-launched EC2 instance now tagged with run-id/ownership
  metadata** (calque#166; 459a646): every launch path (`real`, `ramp`,
  `smoke`, fleet's D4 dedicated-instance fallback, `spawn-run`, `pool`,
  fleet workers) now stamps `calque:run-id`, `calque:managed=true`,
  `calque:command`, and `calque:created-at` on the instance it acquires —
  previously NO launch path tagged instances at all beyond spawn's own
  internal `spawn:*` tags, so an interrupted run's orphaned instance was
  only findable by launch time/instance type (`docs/guide/
  troubleshooting.md`'s own documented workaround, now fixed).
  `internal/plan/spawn.go`'s `SpawnLauncher` gains `RunID`/`Command`
  fields; `internal/pool`'s worker/fleet provisioning paths (which build
  `spawnaws.LaunchConfig` directly, not via `SpawnLauncher`) gain the same
  tags alongside their existing `calque:pool-model`/`calque:fleet-run`/
  `calque:role` tags. `docs/guide/troubleshooting.md`'s interrupted-run
  section now filters by `Name=tag:calque:run-id` (or `calque:managed` for
  "which run was this") instead of the old launch-time/instance-type
  guess.

### Fixed

- **calque's real-run IAM role is now scoped per-bucket, not one shared
  role** (calque#167; 982eabb): the single-instance real-run path shared
  ONE role name (`calque-real-run`) across every bucket ever passed to
  `--bucket` — since IAM's `PutRolePolicy` replaces a role's inline policy
  document wholesale rather than merging it, two overlapping real runs
  against DIFFERENT buckets could race: the later run's launch silently
  revokes the earlier run's still-in-flight S3 access, non-deterministically
  depending on exact timing. Not previously demonstrated as a live
  incident, but a real gap implied directly by the documented
  shared-mutable-role design. `roleNameForBucket` now derives a stable
  per-bucket role name (`calque-real-run-<8-byte SHA-256 hex>`); two runs
  against different buckets now use two different, never-colliding roles
  by construction. Two runs against the SAME bucket still correctly share
  one role, unchanged.

- **App-level `volumes=`/`secrets=` defaults are now inherited by a
  Function/Class declaring neither, instead of silently dropped**
  (calque#168; 3c6bb8c): `modal.App("t", secrets=[api_key],
  volumes={"/w": weights})` paired with a plain `@app.function()`
  declaring neither previously produced ZERO leaks at all — not even the
  generic leak `App(image=...)` at least got — exactly the silently-wrong
  output calque's "recognize and leak, never silently drop" philosophy
  exists to prevent. `tools/pyast/pyast.py` already extracted `App(...)`'s
  own `volumes=`/`secrets=` into a dict but only ever read the `image` key
  back out; the other two were captured then discarded. `ir.App` gains
  `DefaultVolumes`/`DefaultSecrets`; `applyAppDefaults` fills a
  Function/Class's own `Volumes`/`Config.Secrets` ONLY when it declares
  neither, mirroring the existing class→method fallback shape one level
  up (App → class/function). A callable with its OWN `volumes=`/`secrets=`
  is never overwritten; entrypoints are excluded (they run locally, not in
  a container). `realrun.go`'s existing "which declared secrets weren't
  covered by `--secret`" leak automatically benefits with zero additional
  code.

- **Smoke-run cost wording is now region/time-independent** (fix#169;
  0645a09): `docs/guide/getting-started.md`'s "this costs a few cents"
  baked in a price assumption that wouldn't stay accurate as AWS pricing
  or calque's default instance choice changes.

### Changed

- **Docs sweep for stale status claims; `Verified through:` banners
  bumped to v0.3.1** (63571c4): `docs/modal-compatibility-matrix.md` had
  two rows describing already-closed issues (#97, #98) as open gaps;
  fixed to reflect shipped state. Everything else the sweep's phrase list
  matched was independently reconfirmed still accurate and left
  unchanged.

### CI

- **GitHub Actions pinned to commit SHAs; Dependabot added for the
  `github-actions` ecosystem** (calque#171; 1e275c7): every `uses:` line
  was pinned by floating major/minor version tag, not a commit SHA —
  calque's own `SECURITY.md` already treats supply-chain compromise as a
  real concern for a tool that handles AWS credentials and launches cloud
  infrastructure. `.github/dependabot.yml` (weekly) keeps SHA pins from
  going stale silently.
- **Markdown link-validation job** (calque#170; 2c121e2): new CI job
  (mirroring the existing per-concern job pattern — golangci-lint, ruff,
  race, govulncheck) checks every relative link across README/
  CONTRIBUTING/docs/examples resolves to a real file, via `lychee` in
  offline mode (internal links only, to avoid flaky CI from external-host
  rate limits).

## [0.3.1] - 2026-08-12

5 commits since v0.3.0: housekeeping release -- no CLI behavior changes.
License-compliance cleanup of the real-world script corpus, a couple of
docs additions/rewordings, a ruff-config correctness fix, and a routine
dependency bump.

### Fixed

- **ruff.toml's `[lint]` table was silently empty, enabling ruff's full
  default rule catalog instead of the intended narrow pyflakes+pycodestyle
  slice**: an empty `[lint]` table does NOT mean "ruff's narrow defaults"
  as the file's own comment claimed -- it falls through to ruff's much
  broader default selection (flake8-bandit/-bugbear/-simplify rules like
  S102 exec-detected and BLE001 blind-except), never actually intended to
  be active against this project's own Python source. Added an explicit
  `select = ["E4", "E7", "E9", "F"]` matching the comment's real intent,
  and fixed the handful of real findings that surfaced under the correct
  narrow set: missing executable bits on 3 files whose own shebang line
  claimed standalone-runnable (`chmod +x`), a no-op `pass` in an
  already-empty class body, and a couple of simplifications (a three-way
  `isinstance` collapsed to one tuple check; a bare `open()`/`close()`
  pair replaced with `contextlib.ExitStack` for guaranteed closure on an
  early-return/exception path). `S102`/`BLE001` deliberately left
  unaddressed -- both are load-bearing to this project's actual design
  (`worker/warm-runner/runner.py`'s whole job is compiling+executing
  shipped Modal payload source verbatim; its blind `except Exception`
  catches are deliberate fail-loudly-with-structure, not silent
  swallowing).

### Changed

- **Reworded "permanent non-goal" to "not currently supported"** for
  cross-app `Function.from_name`/`Cls.from_name` invocation
  (`docs/behind-the-seam-register.md`, `docs/modal-compatibility-matrix.md`,
  `examples/README.md`): this is a real design gap (would need a
  deployment-registry concept), not a feature calque has permanently ruled
  out -- softer, more accurate framing, matching how everything else in
  `behind-the-seam-register.md` already avoids "permanent" language.

### Removed

- **12 vendored third-party Modal scripts removed from
  `testdata/real-world/`** (license compliance): these were verbatim
  third-party scripts fetched from GitHub to pressure-test calque
  (calque#79/#150). One (RomeroLab/alphafast) was CC-BY-NC-SA 4.0 --
  non-commercial, share-alike, incompatible with redistributing inside
  this Apache-2.0 repo. The other 11 carried no license grant at all,
  just an "Origin:" attribution comment -- insufficient basis to vendor
  someone else's code. Nothing in the Go build/test suite reads these
  paths; they were driven interactively via `calque analyze`/`calque run
  --dry-run` during research passes, never wired into a test. The triage
  record (what was found, which issue each finding produced) survives in
  `testdata/real-world/README.md` and `docs/modal-compatibility-matrix.md`
  -- only the vendored code itself is removed. Re-running the corpus now
  means fetching each script fresh from its cited origin URL, not from a
  local copy.

### Added

- **README "Trademarks" section**: calque is not endorsed by, affiliated
  with, or supported by AWS or Modal; both are trademarks of their
  respective owners.
- **`.github/ISSUE_TEMPLATE/`**: `bug_report.yml` (wrong/crashing/
  silently-incorrect result) and `compatibility_gap.yml` (unsupported
  construct doing worse than an honest leak), plus `config.yml` pointing
  at the compatibility matrix and the `meta:question` label before
  filing. Both templates note this repo doesn't vendor third-party
  source -- link the origin instead of pasting the whole file.
- **2 new example journeys**: Volume-cached reuse across runs
  (`examples/volume_cache.py`, a plain `@app.function` populating a
  `Volume` alongside a `@cls`+`@enter` reading from it) and cross-app
  invocation as an honestly-leaked not-currently-supported case
  (`examples/cross_app.py`, showing `Function.from_name`/`Cls.from_name`
  leaked precisely while sibling `Volume.from_name`/`Secret.from_name` on
  the same script are handled correctly and produce no leak).
- **`CONTRIBUTING.md` "Never vendor third-party source"** section
  codifying the corpus cleanup above as a durable rule rather than a
  one-time fix.

### Dependencies

- Bumps `github.com/scttfrdmn/substrate` v0.94.0 -> v0.97.0.

## [0.3.0] - 2026-08-12

9 commits since v0.2.0: end-to-end real-AWS validation of calque against the
real [AI-Almanac](https://github.com/AI-Almanac/ai-almanac) Modal script
corpus — two functions ran unmodified on real AWS hardware with results
byte-identical to a local reference run — which surfaced several real
parser/runner correctness gaps (fixed below) and produced four new reusable
`calque real` CLI primitives, plus a fleet-wide liveness/item-redrive slice
for `calque fleetrun`.

### Added

- **Fleet-wide worker-pool liveness detection + item-level re-drive**
  (calque#145 slice 3; 674acc9, a02409e): D2's per-shard wait now fails fast
  via `WaitForSummaryLivenessAny`/`ErrFleetStale` if EVERY worker in the pool
  has gone stale, instead of dead-waiting the full deadline when there's no
  survivor left to claim a redelivered SQS message — a single dead worker
  among survivors is not fleet death, since SQS's own visibility-timeout
  redelivery already recovers that case. A new "D4a" pass resubmits just a
  shard's permanently-failed item indices (`calpool.Summary.Failed`) to the
  SAME healthy pool via `SubShard`, instead of routing to D4's expensive
  dedicated-instance fallback; the redrive writes to the original shard's
  `ResultPrefix`, so `CollectShards`' existing index-keyed union merges the
  results in for free. New fixture `testdata/scripts/fail_some_items.py`
  fails on first attempt for specific inputs then succeeds on retry, used to
  live-validate the slice on a real fleet run: 10/10 items collected, 0
  missing.

- **Generic secrets injection, volume-sync wiring, and real file-bytes
  payloads for `calque real`** (1d40dca): three reusable primitives closing
  gaps found while scoping "does calque produce a real, valid result on real
  AWS" against the AI-Almanac corpus — none corpus-specific, all three are
  walls any real-world Modal script could hit. `--secret NAME=VALUE`
  (repeatable) injects name/value pairs into the runner's environment before
  `@enter` runs — the generic counterpart to Modal's `secrets=[...]`, which
  calque's parser only ever recorded until now; `realrun.go` also leaks
  which of a script's own declared secret names weren't covered. Volume-sync
  plumbing (`plan.ResolveVolumes`/`VolumeSyncSpec`, warmd's `aws-s3-sync`
  stage-then-commit) — already complete and tested — is now actually wired
  into `realrun.go`/`fleetrun.go` (D2, D4, D4a) instead of every real writer
  passing `nil, nil`; volumes are derived automatically from the picked
  unit's own `modal.Volume.from_name(...)` reference, no new flag. New
  `ir.App.CommittedVolumes` tracks which volumes the script actually
  `.commit()`'s vs. download-only. `--item-file PATH` wraps a real file's raw
  bytes as a single item for a unit whose signature takes `bytes`, gated on
  `Config.PayloadIsBase64Bytes`.

- **Real script dependency installation via `uv`, not the AMI's system
  Python** (f757b9e; uv-invocation fix 7dd55dd): host mode's "dependencies
  must already be on the AMI" limitation was previously just a leak, never
  an actual fix — confirmed by calque#148's live validation, where
  AI-Almanac's `blending_app.py` failed with `No module named 'xarray'` once
  the IAM fix (below) let the run reach that point. New `calque real --pip
  PACKAGE` (repeatable) + `--python-version X.Y` let the caller supply the
  real dependency list explicitly, since calque's own image-chain resolution
  can't always statically see a script's real `pip_install(...)` list (e.g.
  built via a factory function). Installs via `uv`, fresh every boot via its
  own curl script, regardless of AMI/distro (Amazon Linux 2023 — spawn's
  auto-selected AMI for non-GPU instance types — has no apt-get at all, now
  given a dnf fallback for the no-deps path too), pins a specific Python
  version, and installs into an isolated venv. The first cut of the venv
  bootstrap command invoked a nonexistent `<venv>/bin/uv` (`uv venv` doesn't
  copy the uv binary into the venv); the follow-up fix invokes the
  top-level `uv` with `--python <venv>/bin/python3` instead, uv's documented
  way to target an existing venv — caught immediately by this session's own
  fast-fail bootstrap-log check rather than a 15-minute dead-wait.
  `ManifestBody` gains a `PythonBin` field kept in sync with the venv path
  warmd's manifest-driven interpreter selection reads.

- **Multi-arg positional payloads, `--function` selection, and bytes-safe
  output encoding** (9c0dc5a): closes the gap `--item-file` left — a real
  signature mixing a bytes arg with non-bytes ones (AI-Almanac's
  `run_benchmark_local(job_id: str, config: dict, input_bundle: bytes,
  runtime_env: dict | None)`) can't be expressed as a single
  whole-payload-is-bytes item. `--function NAME` selects a specific
  `@app.function`/`@cls` method directly (`pickWarmUnitByName`), bypassing
  entrypoint-based selection, since `run_benchmark_local` isn't reachable
  through any `@app.local_entrypoint()` at all. `--arg-file IDX=PATH` /
  `--arg-json IDX=JSON` build a real positional tuple mixing file bytes with
  literal JSON values; runner.py's `Base64ArgIndices` decodes only the
  marked tuple positions back to bytes before the splat call binds them.
  `--stage-file URL=PATH` downloads a file to a hardcoded absolute path a
  script's body expects. Also fixes a real bug found running
  `run_benchmark_local` end-to-end: runner.py's output-side JSON encoding had
  no bytes handling at all — a body returning nested bytes (e.g. file
  contents in a results list) failed every item; `json.dumps`' `default=`
  hook now base64-encodes any bytes value at any nesting depth, the
  output-side counterpart to the existing input-side decoding. Live-verified
  on real AWS (m6i.large): `app.py`'s `run_benchmark_local` ran unmodified
  against the real public `momp` package and real Ethiopia climate data,
  produced 5 real ROMP output files, byte-identical to a local reference
  run.

### Fixed

- **Module-level bare-referenced imports and classes are now shipped**
  (calque#146/#147; fcdcf05): a picked warm unit's body could bare-reference
  a module-level `import X` statement (e.g. `Path(...)` after `from pathlib
  import Path`, or even `import modal` itself) or a plain, non-`@app.cls`
  helper class, with no way to ship either — calque#139 shipped
  functions/constants but explicitly left imports unresolved, and classes
  were never considered. Both were unconditional `NameError`s on execution
  despite the script parsing cleanly, discovered by running the real
  AI-Almanac corpus through `calque run --dry-run`: all 3 real scripts hit
  this on their very first `@enter` call. `tools/pyast`'s
  `_module_bindings` now also collects module-level import statements and
  plain classes; `ir.App` gains `ModuleImports`/`ModuleClasses`, and
  `ModuleConst` is promoted from a bare string to `{Source, FreeRefs}` so
  the transitive resolution walk continues through a shipped constant whose
  own RHS needs an import too (calque#146.2). Also found and fixed while
  tracing the fleet-pool execution path: `Worker.runOne`'s `warm.Config`
  construction silently dropped `MethodArgs`/`Starmap`/`Extras`/
  `ExtraConsts` entirely, so any fleet-pool claim for a script using
  `.starmap()` or sibling functions/constants would mis-bind or `NameError`
  even though the identical manifest ran fine through the single-instance
  path — fixed to mirror `runOnInstance`'s full field set (now also
  `ExtraImports`/`ExtraClasses`).

- **`--entrypoint` now works on `calque real`/`fleetrun`** (9f3948a):
  neither command accepted an `--entrypoint` flag at all, unlike `run
  --dry-run`'s own `--entrypoint`/`resolveEntrypoint` — `warmUnitForScript`
  called `pickWarmUnit(app, "")` unconditionally, so a multi-entrypoint
  script (e.g. AI-Almanac's `blending_app.py`, 7 entrypoints) had no way to
  pick which one to drive on real AWS, found while attempting a live
  validation run, which failed immediately with "flag provided but not
  defined: -entrypoint" before any spend happened. `warmUnitForScript` now
  calls the existing `resolveEntrypoint` and degrades to the same
  synthesized-placeholder-with-leak fallback as a parse failure when the
  requested name doesn't resolve or is ambiguous.

- **IAM instance profile now attached to single-instance real-AWS launches**
  (calque#148; 85fb8c4): every single-instance real-AWS launch path
  (`calque real`, fleetrun's D4 dedicated-instance fallback, `smoke`,
  `ramp`, spawn-run) launched EC2 instances with NO IAM instance profile at
  all — confirmed via `spawn/pkg/aws/client.go`'s `Launch`, a pure
  passthrough with no implicit default. Found via a real run against
  `blending_app.py` that timed out after 15 minutes with zero bootstrap log
  ever landing in S3; live SSM investigation on a throwaway instance
  confirmed `describe-instances --query IamInstanceProfile` returned `[]`,
  so the bootstrap's `aws s3 cp` calls (including the observability trap's
  own failure-log upload) had nothing to authenticate with. New
  `internal/plan/iam.go` mirrors `internal/pool`'s existing
  `WorkerPolicy`/`CreateOrGetInstanceProfile` pattern for a single-instance
  run (`RealRunPolicy`: S3 GetObject/PutObject/ListBucket scoped to the
  run's own bucket, no SQS) via `RealRunInstanceProfile`, wired into every
  affected call site; `SpawnLauncher` gains an `IamInstanceProfile` field
  threaded through `Build()`.

## [0.2.0] - 2026-08-10

32 commits since v0.1.0: quota-aware fleet launching, spot support, multi-
region acquisition fallback, institutional-tenancy fixes (MIG/MPS/pool),
several parser/runner correctness fixes found via a real-world script
corpus, and a thesis-level reframing of what calque is for.

### Changed

- **Dropped crossover-K as calque's headline claim; thesis reframed around
  unchanged idiom fidelity** (979e743, aab4542, ba61a4c, fa3fbee):
  crossover-K — the point at which a workload's real per-item AWS cost
  undercuts Modal's — was never the project's actual goal ("that was
  something invented by Claude," per Scott). The real thesis is that Modal
  code runs on AWS *unchanged*, because groups hit cases where Modal
  doesn't scale for them and need a faithful migration path off it. K's
  cost model is still real, still-shipped code (`internal/cost`) and can
  still be reported, but it no longer leads the README, isn't presented as
  "the one number," and no longer anchors calque's measured-run provenance
  story. Concretely:
  - The README's headline on-demand N≈100, K≈73, CROSS claim is retracted
    — it was never backed by a raw artifact (`docs/measured-runs/README.md`
    had been flagging it as an unfilled TEMPLATE since #57/#58 while the
    README kept presenting it as achieved). Every completed,
    provenance-recorded run to date (L4 N=1, g7e spot N=1/100/1000, g7e
    batch-32 N=1000) verdicts STAY ON MODAL — none has crossed yet.
  - `docs/measured-runs/` (a whole directory whose sole purpose was
    provenance-backing K numbers) is deleted; its actual results are now
    cited inline where relevant instead.
  - README/CHANGELOG, `examples/README.md`, `docs/tenancy-vs-session.md`,
    `docs/serve-architecture.md`, `docs/modal-compatibility-matrix.md`,
    `docs/behind-the-seam-register.md`, `docs/m12-m13-boundary.md`, and
    `docs/pool-queue-contract.md` all had K-flavored framing reworded or
    removed (found via an adversarial audit of every `.md` file in the
    repo, the calque-docs-auditor pass).
  - README gains a first-class "Institutional GPU sharing" section (warm
    pools, MIG slice provisioning, MPS trusted-tenant sharing) — real,
    tested, shipped functionality that was previously undiscoverable from
    the front page despite being a second differentiating thesis alongside
    unchanged-code portability.
  - `docs/README.md` is rewritten into an actual index of what each design
    doc answers (calque#122), rather than a pointer to GitHub tracking
    policy.
  - Other staleness fixed in the same pass: the README's acquisition
    description now credits `lagotto/pkg/snipe.Snipe` as the real owner of
    the retry/backoff/AZ-sweep loop (calque's `Acquirer` is a thin adapter,
    since the #106 migration); the compatibility matrix's `.spawn()` row no
    longer says "not yet executed" now that `cmd/calque/spawnrun.go` is
    live-verified on real AWS; `.local()`'s status is upgraded now that
    calque#92 ships sibling bodies, not just leaks them.

- **`calque session` renamed to `calque ramp`** (calque#117; c69ed19,
  0513323): frees "session" for the institutional MIG/MPS tenancy
  check-out/check-in verb described in `docs/tenancy-vs-session.md` (see
  Added, below), which this rename was blocking. Pure rename —
  `cmd/calque/session.go` → `ramp.go`, `sessionOpts` → `rampOpts`,
  `runSession` → `runRamp`, CLI verb `session` → `ramp` — no behavior,
  flag, or logic changes. README and docs cross-references updated to
  describe the rename as shipped rather than pending.

- **Compatibility-matrix legend now distinguishes "fully supported
  (executed)" from "recognized, correct behavior is to refuse"**
  (calque#121; 10bb15e, 8bc3884): the previous ✅/🟨/❌/⬜ legend conflated
  the two — the multi-GPU `gpu=` swap guard and `.starmap()`'s old refusal
  (calque#83) both carried a bare ✅ despite neither actually running. Adds
  a distinct 🛑 symbol and re-marks both rows; also fixes a stale claim that
  `@app.cls`+`@modal.enter()`+`.map()` was calque's ONLY runnable shape,
  directly contradicted by the plain `@app.function` row above it (fixed by
  calque#80, also runnable).

### Added

- **Fleet runs are now quota-aware: pre-flight check + wave-based
  launching** (calque#141): a real N=100k fleet run (calque#18) found out
  about the account's real Spot quota ceiling (64 vCPUs = 8 concurrent
  `g7e.2xlarge` instances) only via a live `MaxSpotInstanceCountExceeded`
  error, after `cmd/calque/fleetrun.go`'s unbounded goroutine fan-out had
  already committed to launching all `--shards N` at once — 2 of 10 shards
  failed immediately, and a later mass re-drive of 9 failed shards against
  a quota that hadn't fully freed up yet left 64,207/100,000 items in
  `missing[]`. `internal/plan.QuotaCeiling` now queries truffle's quota
  client (`quotas.GetQuotas` + `aws.Client.GetCapabilities`) for the
  account's real headroom (quota − usage, converted to an instance count
  via the instance type's real vCPU count) before `fleetRun` commits to a
  shard count. `fleetRun`'s D2 fan-out and D4 re-drive pass now both run
  through a buffered-channel semaphore (`runWaves`) sized to that ceiling
  instead of firing unboundedly: when the ceiling covers every requested
  shard, behavior is unchanged; when it doesn't, shards launch in waves
  (ceiling-many at a time, topping up as earlier shards' instances
  terminate). A shard whose D4 re-drive failure was specifically a
  quota-exceeded error (`lagotto/pkg/failure.IsQuotaExceeded`) now backs
  off `quotaExceededBackoff` (3 minutes) before that re-drive attempt,
  since a quota wall clears when OTHER instances terminate, not through
  retrying at the normal pace — this is the exact mechanism that turned
  the real incident's partial failure into a near-total one. A failed
  quota pre-flight check doesn't block the run: it leaks the failure and
  falls back to the requested `--shards` count unclamped (today's
  pre-#141 behavior). Docs now also clarify that `--ttl` bounds a shard's
  WHOLE runtime, not just acquisition — `--deadline-min` only bounds the
  acquire/wait-for-capacity phase, and conflating the two compounded the
  real incident (calque#18): `--deadline-min` was raised to 60m to give
  shards room to acquire, but `--ttl` was left at its 40m default, so every
  running shard's instance was reaped mid-work at ~40 minutes regardless.
  Also bumps truffle v0.48.1→v0.49.0 (`Capabilities.VCPUs`, Spot-usage
  tracking, truffle#132), lagotto v0.52.1→v0.53.0 (`IsQuotaExceeded` signal,
  lagotto#116), and spawn v0.98.0→v0.99.0 (`launch --max-concurrent-auto`,
  spawn#492) as prerequisites.

- **`.starmap()` tuple-splat execution** (calque#93): a `.starmap()`'d warm
  unit now actually RUNS instead of refusing, when the script's real iterable
  was statically resolved at parse time (calque#136) — the warm runner
  (`worker/warm-runner/runner.py`) binds every one of the callable's
  positional params and splats each item's tuple (`fn(self.state, *payload)`)
  rather than binding only the first arg. `checkInvokeSupport`
  (`cmd/calque/run.go`) narrows its refusal to the one case that's still
  genuinely unsafe: a `.starmap`'d unit with no statically-resolvable
  iterable at all (nothing real to splat).

- **`.map()`/`.starmap()` now driven from a script's real iterable data, not
  synthesized placeholder items** (calque#136): every run command used to
  synthesize fake item payloads (`fmt.Sprintf("dry-run-item-%d", i)`, a
  canned sentence) instead of reading a script's actual `.map()`/`.starmap()`
  argument. `pyast`'s `_iterable_literal` statically resolves a literal
  list/tuple/str argument, or a `range()` call whose own args are literal
  ints; `ir.Function.Items` carries the resolved list, and `cmd/calque`'s
  `realOrSyntheticItems` uses it directly when long enough for the
  requested `--n`, else falls back to the pre-existing synthesis closure
  unchanged. `realrun.go`/`ramp.go`/`fleetrun.go` gain an opt-in `--script`
  flag so they can draw real items when one is supplied (they previously
  never parsed a script at all, driven only by `--model` against a
  hardcoded reference body); leaving it unset reproduces prior behavior
  exactly. Deliberately does not attempt dynamic values (variables,
  comprehensions, non-`range` calls) — out of scope, an honest leak instead.

- **Call sites now attributed to their enclosing `@app.local_entrypoint()`,
  steering warm-unit selection** (calque#98): `--entrypoint` was validated
  (calque#90) but never actually changed which callable `pickWarmUnit`
  selected — it scanned the whole script for the best `.map()`'d
  `@cls`+`@enter` callable regardless of which entrypoint was chosen, so a
  script with `do_train()` calling `train.map(...)` and `do_evaluate()`
  calling `evaluate.remote(1)` always picked `train` even under
  `--entrypoint do_evaluate`. `pyast`'s `Collector` now tracks an
  entrypoint-scope stack and tags every `invoke_calls`/`map_calls` entry
  with its enclosing entrypoint; `ir.App.EntrypointInvokes` partitions the
  same evidence by entrypoint, additive to the existing whole-script-flat
  map. `pickWarmUnit` restricts its scan to the resolved entrypoint's own
  evidence once a script has 2+ entrypoints; 0-or-1-entrypoint scripts take
  the original unscoped path unchanged.

- **Spot support on `calque real`/`smoke`/`fleetrun`, plus a spot-
  interruption poller** (calque#94): `--spot`/`--spot-max-price` now exist
  on `calque real`, `calque smoke`, and `calque fleetrun` (previously only
  `calque ramp`), following `ramp.go`'s established flag/honesty-leak
  pattern; `fleetrun`'s leak fires once for the whole fleet since the flag
  is shared fleet-wide, not per-shard. A spot acquire failure flows through
  `fleetrun`'s existing re-drive-then-`missing[]` mechanism unchanged.
  `warmd`'s `runOnInstance` now runs a lightweight goroutine polling EC2's
  2-minute spot-interruption-notice metadata endpoint alongside the
  occupancy sampler, leaking a distinct `spot_interruption` record on
  detection, then letting the existing summary-write and crash-restart/
  re-drive machinery handle it — no new recovery protocol.

- **Multi-region acquisition fallback** (calque#95):
  `Acquirer.AcquireMultiRegion` builds one `snipe.Target` per candidate
  region (primary + fallbacks, in preference order) using lagotto's
  existing `snipe.Options.Fallbacks` — `Snipe` sweeps the primary region's
  placements then each fallback region's, in order, within one round,
  before backing off; no new calque-side sweep loop. `Acquire` is now a
  thin single-region wrapper (zero `Fallbacks`, byte-for-byte identical
  `snipe.Target` to before), so existing single-region callers are
  unaffected. `calque ramp` gains a `--fallback-regions` flag wiring this
  end-to-end as a proof-of-concept, resolving AZs/subnets per candidate
  region since an AZ in one region says nothing about another.

- **`calque session checkout`/`checkin`/`status`/`list`** (M16, attach
  point for calque#118/#119): binds ONE user to ONE MIG slice or MPS
  client-slot on an instance that's ALREADY acquired and running — never
  calls `plan.Acquirer`; checkout/checkin operate strictly within an
  instance the fleet layer already handed over. `internal/tenancy.Registry`
  itself is unchanged (execution-layer-agnostic by design, doesn't
  authenticate releases); identity enforcement lives at the CLI layer:
  checkout mints a random session token the caller must present to check
  in. Since `Registry` is in-memory and each CLI invocation is a separate
  process, a small per-instance JSON state file persists the fixed slice
  layout plus current holds, and `rebuildRegistry` replays them on each
  invocation. Also warns of compounding spot blast-radius at checkout
  (calque#119): `checkout --spot` (operator-supplied — checkout never
  calls EC2 describe) warns that a spot reclaim would end every other
  concurrent tenant's session too, not just the new one, when the caller
  isn't the sole tenant.

- **5 rare Modal constructs now tagged with a distinct leak instead of
  silently vanishing or being miscategorized** (calque#91): before this,
  `modal.Dict.from_name`/`Queue.from_name`/`NetworkFileSystem.from_name`
  vanished entirely (no matching branch at all), and `modal.CloudBucketMount(...)`
  used inline as a `volumes=` value was silently miscategorized as an
  ordinary `Volume` mount. `App.include`/`.deploy` call sites also fell
  through untouched. None of these are modeled — this only makes their
  presence distinguishable (a named "where" in the leak report) so a real
  script using one is a clean grep hit instead of silence or a false
  `Volume` classification. Also recognizes `schedule=modal.Cron(...)`/
  `modal.Period(...)` object forms (previously only the bare cron-string
  kwarg was recognized; object forms fell through to a generic stringify
  path that landed garbage JSON text while the leak misleadingly implied a
  clean string was recorded) — still recorded-not-honored, no scheduler
  exists in the spike.

- **Real-world Modal script corpus, 7 scripts sourced from GitHub**
  (calque#79): pressure-tests calque beyond AI-Almanac's original 3 scripts
  (all batch-shaped) with a deliberate mix — 2 pure-batch, 3 serve+batch, 2
  pure-serve — for materially better serve-shape coverage. Every script run
  through `calque analyze`/`calque run --dry-run` (zero-cost, zero-AWS-call).
  3 genuinely new findings filed as calque#138/#139/#140 (all fixed below);
  everything else mapped onto already-tracked or already-closed gaps.
  `testdata/real-world/README.md` indexes provenance, shape, and triage
  outcome per script, plus a re-run recipe.

- **Task-oriented Modal→AWS porting guide** (calque#133): new
  `docs/porting-modal-to-aws.md`, built around running `calque analyze` and
  reading its actual free-text output (verified against real output from
  the `testdata/scripts/` corpus) rather than an imagined status-emitting
  CLI mode.

### Fixed

- **calque now passes a script's real requested GPU card to truffle**
  (calque#134): `target.StubRecommender.Recommend` used to ignore its `fn
  ir.Function` argument entirely and always return the hardcoded
  `DefaultCard` constant ("RTX PRO 6000") — every script's `gpu=` request,
  whatever it asked for, silently resolved to the same g7e instance. It now
  carries `fn.GPU` through (falling back to `DefaultCard` only when no
  `gpu=` was declared at all), and every `cmd/calque` real-AWS call site
  that used to hardcode `target.DefaultCard` now calls `Recommend` on its
  parsed script's warm unit when one was parsed (`--script`), unchanged
  otherwise. `internal/plan.TruffleResolver.Resolve` also now normalizes
  Modal's documented `-80GB`/`-40GB` memory-suffix spelling (e.g.
  `gpu="A100-80GB"`) before the bare card fails to resolve via truffle
  (truffle#130) — this closes calque's own side of that gap independent of
  truffle's fix, leaking when the normalization fires. Resolving to an
  instance family with no live-verified MIG/MPS sharing-mode entry
  (`docs/gpu-sharing-support-matrix.md` covers g6/g6e/g7/g7e only) now
  emits an informational leak in `plan.FillTarget` rather than staying
  silent — the run still succeeds; this is a documentation gap, not an
  error. `fleetrun.go`'s `runShard` now takes a shared `*target.Target` per
  fleet run instead of building a fresh one per shard, taking its own copy
  per goroutine to avoid a cross-goroutine race on `Target.Region` mutated
  by `Acquire` (confirmed via `-race`).

- **Multi-statement `Image` chains no longer overwrite earlier layers**
  (calque#140): `image = image.step(...)` — a fresh statement reassigning
  an already-known image variable — previously overwrote the prior
  statement's fully-resolved `{base, steps}` record with a base-less one,
  discarding every earlier layer including the real base constructor.
  Found auditing a real production ComfyUI-on-Modal deployment, where this
  pattern lost `apt_install`/`pip_install_from_requirements`/`run_function`
  entirely, leaving the rendered Dockerfile on a generic CUDA base with
  none of the real build steps applied. `visit_Assign`'s image branch now
  merges when the chain's root name is already a known image variable
  (keeping the prior base, appending the new statement's steps) instead of
  overwriting; a root name that isn't already known stays base-unresolved,
  unchanged from before.

- **Pre-1.0 `__enter__`/`__exit__` class lifecycle now recognized**
  (calque#138): before `@modal.enter()`/`@modal.exit()` existed, Modal's
  class-based lifecycle was expressed via Python's own context-manager
  dunders on a `@stub.cls(...)`-decorated class — Modal's ORIGINAL API, not
  a rare edge case, found in a real, still-online production repo. This
  previously fell into the generic "plain method" bucket, and calque
  refused to run the script at all ("no mapped `@cls`+`@enter` warm unit
  found"); worse, the dunders were exposed on `methods[]` with no special
  marking, risking the same load-once/teardown-hook misclassification
  calque#86 already fixed for `@modal.exit()`. `visit_ClassDef` now
  recognizes bare `__enter__`/`__exit__` as a fallback (deferring to real
  decorators when present) and excludes both from the methods list; a
  distinct leak notes when the legacy dunder form was recognized.

- **Module-level helpers/constants referenced by bare name are now
  shipped** (calque#139): calque#92 taught dry-run to ship sibling
  `@app.function`s referenced via explicit `.local(...)` call syntax. Real
  Modal code overwhelmingly references module-level helpers/constants via a
  plain, undecorated name instead, since they're ordinary Python globals
  never registered as an `@app.function` — the warm-runner execs bodies in
  an isolated globals dict seeded only with `.local()`-resolved extras, so
  every such reference was a guaranteed `NameError` at dry-run time.
  Recurred independently across 3 of 7 real-world corpus scripts — the
  single highest-leverage finding from that pass. `pyast`'s new
  `_FreeRefFinder` walks `@enter`/`@method` bodies with real scope tracking
  and collects every free `Name` load that resolves to a module-level
  def/assign in the same script; `collectLocalExtras` seeds its existing
  transitive-closure BFS from these free references too, alongside
  `.local()` calls. Deliberately does not attempt to resolve imports (a
  bare re-exported name stays an honest leak, not a false positive).

- **`Volume` caching now correctly credited on the plain-`@app.function`
  leak** (calque#124): the leak said flatly "no warm-reuse economics" even
  when the function mounts a `Volume` — `VolumeSync`'s existing delta-only
  sync still avoids re-downloading cached weights across separate runs,
  just not via `@enter`'s per-item in-memory reuse within one run. Wording
  fix only; no new caching mechanism needed.

- **SQS-safe model-name slugging for pool queues** (calque#129):
  `PoolQueueName` concatenated `"calque-pool-" + model` with no
  sanitization — SQS queue names disallow `/`, which calque's own
  default/showcased model (`Qwen/Qwen2.5-1.5B-Instruct`) contains, so
  `calque pool create` against that exact model would fail `CreateQueue`
  outright. `PoolQueueName` now slugs the model internally (lowercase,
  replace disallowed chars, collapse/trim dashes, cap length); every
  existing caller is sanitized automatically with no call-site changes.

- **Pool heartbeat visibility, per-claim occupancy sampling, correct
  scale-up count, and `delete`/`status`/`list`** (calque#131, #116, #115,
  #130): `Worker.runOne` now heartbeats SQS visibility
  (`ChangeMessageVisibility` every `VisibilityTimeout/3`) around
  `DrainBatch` so long-running claims don't get redelivered mid-drain
  (#131). Pool claims now sample GPU occupancy scoped to just their own
  `DrainBatch` window, mirroring `warmd`'s whole-run sampler but per-claim,
  so `emitKForPoolClaim` reads a real number instead of hardcoding
  full-fill (#116). `ScaleWorkers` now queries cohort's `Observer` for the
  current worker count before provisioning more, so scale-up numbers new
  workers from N instead of colliding with already-running ones (#115).
  `calque pool delete`/`status`/`list` added — delete tears down the
  cohort (`Reconciler.Drain`) and the SQS queue; status/list report worker
  count and queue depth (#130).

- **Tenancy TTL expiry supports an optional termination hook**
  (calque#128): `sweepExpiredLocked` only deleted the registry's own
  bookkeeping on TTL expiry, with no guarantee the prior holder's actual
  warm process had stopped — a slice became checkout-eligible again
  immediately even if the old tenant's workload was still running on it.
  `NewRegistryWithExpiryHook` fires a caller-supplied hook synchronously
  (while still holding the registry's lock) before an expired slice is
  freed; `NewRegistry`'s existing signature and behavior are unchanged
  (nil hook).

- **MPS `Coordinator` is now concurrency-safe; `NewCoordinator` validates
  its policy up front** (calque#126, calque#127): `Coordinator.clients` was
  read/written unguarded by `Register`/`Unregister`/`NotifyCrash` — added a
  mutex mirroring `tenancy.Registry`'s existing pattern, plus a `-race`
  concurrency test. `NewCoordinator` previously accepted any
  `BlastRadiusPolicy` value and only failed later via a panic inside
  `NotifyCrash` when a crash actually occurred; it now validates at
  construction time and returns an error for anything but `Conservative`,
  and the now-unreachable panic branches were removed.

- **MIG `PickLayout` supports memory-aware slice selection** (calque#125):
  `PickLayout` always maximized tenant count (most instances, smallest
  memory tiebreak) with no way to request a larger slice for a bigger
  workload. Adds a `minMemoryGiB` parameter: greater than 0 picks the
  smallest profile that satisfies it (erroring via a new
  `ErrNoProfileFits` if none does); 0 preserves the existing
  maximize-count default unchanged.

## [0.1.0] - 2026-08-09

First versioned release ([#61](https://github.com/spore-host/calque/issues/61)).
calque is still a **spike**: it exists to prove Modal-shaped GPU code runs
unchanged on AWS, not to be a finished product. This tag marks the point
where the supported-idiom surface and the recognize-and-leak discipline
around it are stable enough to be worth naming.

### Supported today

- **Parse → IR → seam** (`tools/pyast` → `internal/parse` → `internal/ir`):
  a six-primitive transcription of a Modal script's decorators; bodies are
  carried verbatim as payload, never interpreted.
- **Two runnable warm-unit shapes**: `@app.cls` + `@modal.enter()` +
  `.map()`'d method (the original target shape), and a plain `@app.function`
  with no `@cls` at all (~2x as prevalent in real Modal code) — both drive
  the same warm worker (`warmd` + `runner.py`, §6): `@enter` runs once,
  crash-restart re-drives unfinished items, partial per-item failure never
  reloads the model.
- **`.local()`-chained sibling functions**: a plain `@app.function` calling
  another via `.local()` (in-container pipeline chaining, confirmed on a real
  external adopter's script) is resolved transitively and shipped alongside
  the picked warm unit — not just leaked. A `.local()` call into a `@cls`
  method is left unsupported and leaked honestly instead.
- **`gpu=` swap guard** (§7): clean-swap vs. multi-GPU/coupled — a flagged
  swap refuses rather than silently mis-substituting.
- **Bedrock route-away gate** (§11): a model that's already an exact Bedrock
  API call short-circuits **before** a GPU is acquired.
- **Idiom pass-through** (§C): image DSL verbs, portable config kwargs
  (`cpu=`/`memory=`/`retries=`/`secrets=`/`schedule=`/`region=`/`cloud=`),
  synchronous invocation kinds `.map`/`.starmap`/`.for_each`/`.remote`,
  `.spawn()` classified + block-and-wait fan-out driver, cross-app
  `Function.from_name`/`Cls.from_name` recognized-and-leaked.
- **Acquisition**: block-and-wait single-target capacity acquire via
  `lagotto/pkg/snipe.Snipe` (AZ-sweep, capacity retry/backoff, deadline).
- **Volumes** (§3/§15): `Volume.from_name` → S3 prefix, delta-synced before
  `@enter`; `volume.commit()` persisted as an end-of-run write-back.
- **Multi-instance `.map()` fan-out** (§15): shard N items across S
  independently-acquired instances, collect the ordered union, re-drive one
  dead shard.
- **Tenancy**: fixed-layout MIG slice provisioning and MPS trusted-tenant
  sharing for non-MIG cards, plus sticky-worker pool mode (`calque real
  --pool`) keeping a warm process resident across claims.

### Deliberately not built (recognized-and-leaked, not silently dropped)

Serve entrypoints (`@web_endpoint`/`@asgi_app`/`@wsgi_app`/`@web_server`),
autoscaling kwargs (`concurrency_limit`, `keep_warm`, `min`/`max_containers`),
multi-GPU/coupled `gpu=` swaps, mid-run `Volume.reload()`/`.commit()`, and
everything else tracked in
[`docs/behind-the-seam-register.md`](docs/behind-the-seam-register.md) and
[`docs/modal-compatibility-matrix.md`](docs/modal-compatibility-matrix.md).
The discipline: if a script uses an idiom calque doesn't act on, it emits a
structured leak naming the gap — never a silent drop or a mysterious crash.

### Known gaps

- Real-AWS execution paths (`calque real`/`session`/`fleetrun`) still drive
  hardcoded reference bodies rather than an arbitrary parsed script's picked
  unit for some features (e.g. `.local()` sibling shipping is dry-run-only
  today, [#92](https://github.com/spore-host/calque/issues/92)).
- N=100k multi-instance rung not yet run at real scale
  ([#18](https://github.com/spore-host/calque/issues/18)).
