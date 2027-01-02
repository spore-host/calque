// Package calquefootprint inventories, classifies and tears down what calque
// created in an AWS account, on the shared leave-no-trace schema
// (github.com/spore-host/libs/footprint; spore-host/spore-host#752).
//
// It is the engine behind `calque footprint` and `calque teardown`, and the
// module spawn's reaper imports so its account-idle sweep covers calque
// (spore-host/spawn#1654). For that it depends only on the AWS SDK and
// spore-host/libs, never on spawn, lagotto, truffle or cohort: a test
// (TestDependencies) fails the build if that changes.
//
// # What it finds
//
//   - IAM roles and instance profiles calque-real-run-<hash>,
//     calque-pool-worker and calque-fleet-worker, and the per-queue inline
//     grants (q-<hash>) on the two worker roles (calque#226);
//   - SQS queues calque-pool-* and calque-fleet-*, with their message counts
//     and live workers;
//   - the calque-nfs-sg security group in each VPC, with its network
//     interfaces;
//   - AMIs and EBS snapshots tagged calque:baked-image;
//   - instances tagged calque:managed=true that are not terminated;
//   - S3 objects tagged spore-host:managed-by=calque under runs/, fleet/ and
//     ami-bake/, in the buckets the caller names. calque writes into buckets
//     its user chooses and records none of them, so it cannot find them on
//     its own: a bucket not passed in Options.Buckets is not looked at.
//
// Collect finds these by calque's names and by calque's own calque:* tags.
// Only spore-host:managed-by=calque makes one calque's (calque#230): Classify
// reports those (ownership tagged), and, as foreign, one with calque's name
// whose managed-by names another tool, a name clash calque's commands refuse.
// The rest is not calque's and is not reported: a resource with calque's name
// but no managed-by (there is no legacy-name row; a name alone is no longer
// adopted), and an instance, AMI or snapshot carrying calque:* tags without
// managed-by=calque. A report warning names them. What they use of calque's
// is still judged with them: an instance under a calque profile keeps the
// profile active, whoever's the instance is.
//
// Classify then judges each resource (see its doc), and footprint.Deletable
// gives the verdict: only a resource tagged managed-by=calque, named like
// one of Patterns, not user data and not in use (class active) is ever
// deletable. The tag and the name are both required.
//
// # Use from the reaper
//
// The reaper builds Clients for the account it sweeps, lists every enabled
// region, and classifies:
//
//	clients := calquefootprint.ClientsFromConfig(cfg)
//	regions, err := calquefootprint.EnabledRegions(ctx, ec2.NewFromConfig(cfg))
//	fp, err := calquefootprint.Inventory(ctx, clients, calquefootprint.Options{
//		Account: account, Regions: regions, AllRegions: true,
//		ConcurrentRegions: calquefootprint.DefaultConcurrentRegions,
//	}, time.Now())
//	// fp.Report is a footprint.Report: log it (report mode), or judge
//	// calque idle when no resource is active:
//	idle, why := fp.Idle()
//
// ConcurrentRegions reads IAM and each region at once, at most that many at a
// time, into the footprint one region after another would make (calque#290).
//
// Pass AllRegions only with every enabled region: an IAM role is judged
// unused only if no instance in any region uses it. The reaper has no
// buckets to pass, so S3 objects are left to `calque teardown --bucket`.
//
// To reap, once it holds the teardown lease (libs/lifecycle):
//
//	plan, err := footprint.NewPlan(calquefootprint.Tool, calquefootprint.Patterns(), fp.Report.Resources)
//	res, err := footprint.Execute(ctx, plan, footprint.ModeReap,
//		calquefootprint.NewAccountDeleter(clients, calquefootprint.DeleterOptions{Regions: regions}), lease)
//
// NewAccountDeleter is NewDeleter without S3 objects, for a caller that names
// no buckets: it never calls Clients.S3, and no S3 call is reachable from it,
// so the reaper's role needs no S3 grant for calque (spawn#1657). A plan row
// of type AWS::S3::Object fails with it, deleting nothing.
//
// Execute refuses, unread, what the plan classes active, and skips what it
// depends on. The Deleter re-checks every other resource before deleting it,
// and refuses one that is in use by then (a *footprint.RefusalError wrapping
// ErrActive): Execute records both refused, with the reason. The queue,
// profile, role and security group deleters read the same things again
// inside Delete, right before the first change they make: what started using
// a resource since its re-check (a message, a worker, an instance launched
// with the profile, a network interface in the group) is refused at the
// delete, with nothing changed (calque#229). The re-read cannot see a run
// that starts after it; the lease does: calque's creators mark
// tool#calque#global before they create (calque#252), so under the
// teardown's claim they wait and then refuse. That holds for users who can
// write the lifecycle table; a run by one who cannot is fenced only by these
// reads. A re-check that cannot read what may be using a resource fails the
// step instead. A plan is a snapshot: make a fresh one, since what it classed
// active stays refused even after it goes idle.
//
// # Before a claim: permission probes
//
// Every deleter NewDeleter and NewAccountDeleter return is a
// footprint.Prober (libs#79, calque#271): CanDelete checks, changing
// nothing, that the caller may make each call its Delete makes, so a caller
// can refuse a lease it could not carry to the end (footprint.Finishable).
// Roles, instance profiles and queue grants are probed by name, on names that
// cannot exist; calque-nfs-sg with DryRun. A queue or an S3 object cannot be
// probed (neither SQS nor S3 has a dry run, and neither's not-found proves
// anything), and teardown never deletes an instance, AMI or snapshot:
// CanDelete refuses all five. See probe.go for each.
//
// ResumeInventory is the footprint read for a resume of an interrupted
// teardown that has seconds rather than minutes (calque's CLI last mile):
// the same rows for everything teardown acts on, read with every region at
// once, without AMIs, snapshots and S3.
package calquefootprint
