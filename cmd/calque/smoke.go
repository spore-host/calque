package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	spawnaws "github.com/spore-host/spawn/pkg/aws"

	calexec "github.com/spore-host/calque/internal/exec"
	"github.com/spore-host/calque/internal/leak"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/internal/plan"
	"github.com/spore-host/calque/internal/target"
	warm "github.com/spore-host/calque/worker/warm-runner"
)

// smokeOpts controls the acquire-only smoke test — the FIRST billable action.
type smokeOpts struct {
	bucket       string
	region       string
	runID        string
	ttl          string
	deadline     time.Duration
	instance     string // override the resolved instance (capacity fallback, e.g. g6.2xlarge)
	ami          string // pinned AMI (spawn's GPU auto-select is broken; see spawn issue)
	spot         bool   // acquire on the Spot market (different capacity pool than on-demand)
	spotMaxPrice string // $/hr bid cap; "" => spawn caps at on-demand price
}

// smoke is the acquire-only smoke test (§16.1 de-risking): acquire a g7e, run
// warmd on the HOST (no docker/GPU/model) over a trivial 1-item job, confirm the
// result + summary land in S3, then TERMINATE. It validates the riskiest new
// integration — spawn acquire + instance-role S3 + collect + terminate — before
// any spend on real inference. Every step logs; termination is deferred so a
// mid-run failure never leaks a running instance.
// hostWorkerDir is where the host-mode smoke test lands warmd + scripts. It must
// be writable by the instance's login user (spawn runs JobArrayCommand as that
// user, not root) — /opt is root-owned, which failed with "Permission denied"
// (diagnosed from the bootstrap.log of run smoke-use1-220821). /tmp always works.
const hostWorkerDir = "/tmp/calque"

// staleHeartbeatAfter bounds how long spawn:last-heartbeat (spawn#497,
// spored v0.100.0+) can go without advancing before a WaitForSummaryLiveness
// caller treats the instance as hung/gone rather than "still legitimately
// running." Longer than spored's own tag-write throttle (once/minute) with
// real margin for a missed tick or two under load, short enough to actually
// catch a hang well before any --deadline-min a real fleet/GPU run would set.
const staleHeartbeatAfter = 5 * time.Minute

func smoke(o smokeOpts) (err error) {
	ctx := context.Background()
	rep := &leak.Report{}
	fmt.Printf("=== calque smoke test (region=%s bucket=%s run=%s) ===\n", o.region, o.bucket, o.runID)

	// 0. cross-compile warmd for linux/amd64 (pure Go) into a temp path.
	warmdBin, err := buildWarmd(ctx)
	if err != nil {
		return fmt.Errorf("build warmd: %w", err)
	}
	fmt.Printf("[1/7] built warmd (linux/amd64): %s\n", warmdBin)

	// AWS clients
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(o.region))
	if err != nil {
		return err
	}
	// calque#252: mark calque's lifecycle lease before this run's first
	// create (its S3 staging, IAM role, security group or instance). While a
	// teardown is running nothing is created: it may delete what this makes.
	if err := lifecyclemark.Mark(ctx, cfg); err != nil {
		return err
	}
	s3c, err := calexec.NewS3ClientForBucket(ctx, o.bucket, o.region)
	if err != nil {
		return fmt.Errorf("s3 client for bucket %q: %w", o.bucket, err)
	}
	layout := calexec.NewLayout(o.bucket, o.runID)

	// 1. upload artifacts + a trivial manifest (1 item, host-runnable body).
	if err := calexec.UploadArtifacts(ctx, s3c, layout, warmdBin, "worker/warm-runner/runner.py", "worker/warm-runner/occupancy.py"); err != nil {
		return fmt.Errorf("upload artifacts: %w", err)
	}
	fmt.Printf("[2/7] uploaded artifacts to s3://%s/%s/\n", layout.Bucket, layout.ArtifactPfx)

	items := []warm.Item{{Index: 0, Payload: "smoke"}}
	// Trivial host-runnable body: no GPU, no model. Proves the plumbing only.
	if err := calexec.WriteManifest(ctx, s3c, layout,
		"self.ok = True", "return {'echo': item, 'host_smoke': True}", "item", hostWorkerDir, items); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	fmt.Printf("[3/7] wrote manifest (1 item, host-mode body) to s3://%s/%s\n", layout.Bucket, layout.ManifestKey)

	// 2. build the host-mode bootstrap command (with S3 log capture for post-mortem).
	boot := calexec.BootstrapConfig{
		Bucket: o.bucket, ArtifactPrefix: layout.ArtifactPfx, ManifestKey: layout.ManifestKey,
		WorkerDir: hostWorkerDir, Region: o.region, HostMode: true, LogKey: layout.LogKey,
		RunID: layout.RunID,
	}

	inst := o.instance
	if inst == "" {
		inst = "g7e.2xlarge"
	}

	// Price ONCE via truffle up front (this is also R_a for the cost model). Passing
	// it into the launcher makes spawn skip its own per-attempt Pricing-API lookup —
	// otherwise a long capacity wait fires hundreds of redundant price calls.
	var pricePerHr float64
	if pricer, perr := plan.NewTrufflePricer(ctx); perr == nil {
		if rate, rerr := pricer.OnDemandPrice(ctx, inst, o.region); rerr == nil {
			pricePerHr = rate
			fmt.Printf("      priced %s @ %s = $%.4f/hr (truffle; passed to spawn to skip re-lookup)\n", inst, o.region, rate)
		}
	}

	// Discover the (AZ, default-subnet) pairs that offer this instance, so the
	// Acquirer can sweep them (try each on a capacity failure before backing off —
	// AZ breadth is free, mirroring lagotto's launchAcrossAZs). Passing the subnet
	// avoids InvalidInput in AZs without a default subnet. Falls back to
	// EC2-chooses on error.
	var places []plan.Placement
	if found, aerr := calexec.AZsForInstance(ctx, ec2.NewFromConfig(cfg), inst); aerr == nil && len(found) > 0 {
		azList := make([]string, 0, len(found))
		for _, f := range found {
			places = append(places, plan.Placement{AZ: f.AZ, Subnet: f.Subnet})
			azList = append(azList, f.AZ)
		}
		fmt.Printf("      AZ sweep: %v (offering %s, w/ default subnet)\n", azList, inst)
	}

	// 3. acquire via the Acquirer over spawn.Provision.
	spawnClient, err := spawnaws.NewClientWithRegion(ctx, o.region)
	if err != nil {
		return fmt.Errorf("spawn client: %w", err)
	}
	// calque#148: see realrun.go's identical fix — without this, the
	// smoke-test instance has no credentials for its own bootstrap's
	// aws s3 cp/sync calls, including its own failure log.
	iamProfile, err := plan.RealRunInstanceProfile(ctx, spawnClient, o.region, o.bucket)
	if err != nil {
		return fmt.Errorf("set up IAM instance profile: %w", err)
	}
	launchCfg := plan.SpawnLauncher{
		RunCmd: boot.Command(), TTL: o.ttl, OnComplete: "terminate",
		Username: "ubuntu", AMI: o.ami, PricePerHour: pricePerHr,
		Spot: o.spot, SpotMaxPrice: o.spotMaxPrice,
		IamInstanceProfile: iamProfile,
		RunID:              o.runID, Command: "smoke",
	}.Build()
	if o.spot {
		// Honesty (§9/§10): a spot smoke test acquires against a SPOT R_a, and the
		// box can be reclaimed mid-run. Say so loudly and leak it, so any downstream
		// number is never read as the on-demand headline number.
		bidCap := o.spotMaxPrice
		if bidCap == "" {
			bidCap = "on-demand price"
		}
		fmt.Printf("[spot] acquiring on the SPOT market (max bid %s). NOTE: interruptible mid-run.\n", bidCap)
		rep.Addf(leak.PrimAcquire, leak.KindSemanticGap, "smoke", 0,
			"spot acquisition: R_a is a spot rate and the instance is interruptible — this is a spot-rate cost measurement, not the on-demand one")
	}
	acq := &plan.Acquirer{
		LaunchConfig: launchCfg, Report: rep, Deadline: o.deadline, Placements: places,
		OnProgress: func(attempt int, code, detail string, waited time.Duration) {
			fmt.Printf("      ...swept %d attempt(s), still no capacity (%s, %s)\n", attempt, code, waited.Round(time.Second))
		},
	}
	tgt := &target.Target{Card: target.DefaultCard, Instance: inst}
	fmt.Printf("[4/7] acquiring %s in %s (block-and-wait)...\n", tgt.Instance, o.region)
	acquired, err := acq.Acquire(ctx, tgt, o.region)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	fmt.Printf("      acquired %s (%s) in %s after %s\n", acquired.InstanceID, acquired.AvailabilityZone, acquired.Region, acquired.TimeToAcquire().Round(time.Second))

	// Deferred termination — even if collection fails, we don't leak the instance.
	defer func() {
		fmt.Printf("[7/7] terminating %s ...\n", acquired.InstanceID)
		if tErr := spawnClient.Terminate(context.Background(), acquired.Region, acquired.InstanceID); tErr != nil {
			fmt.Fprintf(os.Stderr, "WARNING: terminate failed for %s: %v (spawn TTL %s will still reap it)\n", acquired.InstanceID, tErr, o.ttl)
			if err == nil {
				err = fmt.Errorf("terminate: %w", tErr)
			}
		} else {
			fmt.Printf("      terminated %s\n", acquired.InstanceID)
		}
	}()

	// 4. wait for warmd to write its summary to S3. spawn#497 (spored v0.100.0+):
	// also check spawn:last-heartbeat, so a hung/gone instance fails fast.
	fmt.Printf("[5/7] waiting for warmd summary at s3://%s/%s ...\n", layout.Bucket, layout.SummaryKey)
	summaryBytes, err := calexec.WaitForSummaryLiveness(ctx, s3c, ec2.NewFromConfig(cfg), acquired.InstanceID, layout, o.deadline, 10*time.Second, staleHeartbeatAfter,
		func(elapsed time.Duration) { fmt.Printf("      ...still waiting (%s)\n", elapsed.Round(time.Second)) })
	if err != nil {
		var stale *calexec.ErrInstanceStale
		if errors.As(err, &stale) {
			return fmt.Errorf("instance went unresponsive mid-run (%w)", stale)
		}
		return fmt.Errorf("wait for summary: %w", err)
	}
	var summary struct {
		EnterCount  int       `json:"enter_count"`
		PerItemSecs []float64 `json:"per_item_secs"`
		Failed      []int     `json:"failed"`
	}
	_ = json.Unmarshal(summaryBytes, &summary)
	fmt.Printf("      summary: @enter x%d, %d items timed, %d failed\n", summary.EnterCount, len(summary.PerItemSecs), len(summary.Failed))

	// 5. collect results ordered from S3.
	results, missing, err := calexec.Collect(ctx, s3c, layout.Bucket, layout.ResultPrefix, len(items))
	if err != nil {
		return fmt.Errorf("collect: %w", err)
	}
	fmt.Printf("[6/7] collected %d result(s) from S3, %d missing\n", len(results), len(missing))
	for _, r := range results {
		fmt.Printf("      result[%d] = %v (%.4fs)\n", r.Index, r.Result, r.Seconds)
	}

	if len(results) == len(items) && len(missing) == 0 {
		fmt.Println("\nSMOKE TEST PASSED: acquire -> host warmd -> S3 write -> ordered collect all worked on real hardware.")
	} else {
		return fmt.Errorf("smoke test incomplete: got %d/%d results", len(results), len(items))
	}
	return nil
}

// buildWarmd cross-compiles the warmd command for linux/amd64 (pure Go, CGO off).
func buildWarmd(ctx context.Context) (string, error) {
	out := "/tmp/calque-warmd-linux-amd64"
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./cmd/warmd")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v: %s", err, b)
	}
	return out, nil
}
