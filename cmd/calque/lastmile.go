// The lazy CLI last mile (spore-host/libs#78, part of leave-no-trace
// spore-host/spore-host#752): after a calque command, libs/lastmile checks
// whether a calque teardown in this account was left half-done (calque's
// account-wide teardown lease, held by a `calque teardown --mode reap`, or by
// a backstop that claimed it, whose holder stopped heartbeating), and either
// says what it would do about it (report, the default) or finishes it
// (SPORE_LASTMILE=reap, calque#271).
//
//   - Report mode deletes nothing and writes nothing: libs/lastmile runs in
//     report mode, the lifecycle client it is given refuses every DynamoDB
//     write (lastMileTable), and the Deleter refuses Delete.
//   - Reap mode resumes the stale teardown, and only that (no idle check, no
//     residue: FullVisibility false, Residue nil), and only when it can carry
//     it to the end: lastmile claims the lease only after a residue-only
//     footprint read in full (lastMilePlanner.footprint), a plan of what is
//     left, a probe of every delete in it (calquefootprint's
//     footprint.Prober) and of every lease write (lifecycle ProbeTeardown).
//     It deletes only the rows the global scope plans, calque's IAM
//     roles, instance profiles and queue grants, each tagged
//     spore-host:managed-by=calque and not spore-host:role=service
//     (lastMileReapDeleter), re-checked twice as `calque teardown` does them,
//     and then finishes, releases or suspends the lease as teardown would.
//     It never closes or creates the spore-host-lifecycle table
//     (lastMileTable).
//   - Nothing runs in spore.host's infra account (lifecyclemark.InfraAccountID).
//
// It is background hygiene, never part of the command:
//
//   - It never changes calque's exit status or writes to stdout. What it finds
//     goes to the debug log (CALQUE_DEBUG=1, on stderr), and after a reap
//     that removed something, one line on stderr says what (libs#110).
//   - It adds at most lastMileWait to a command, or lastMileResumeWait once
//     it has found a stale calque teardown to report or resume. The account
//     lookup it needs runs alongside the command; the lifecycle reads run
//     after it, and libs/lastmile rate-limits them to once per 6 h per scope
//     (lastmile.Due reads ~/.spore-host/lifecycle.json first), so most
//     invocations make no AWS call after the command at all.
//   - SPORE_LASTMILE=off turns it off.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go/logging"

	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
)

const (
	// lastMileWait is the most the last mile adds to a command, counted from
	// the moment the command returns: waiting for the account lookup if it
	// is still going, then lastmile.Run's whole budget.
	lastMileWait = 3 * time.Second
	// lastMileResumeWait replaces lastMileWait once the last mile has read a
	// stale calque teardown lease: the time to plan what is left, probe it,
	// and (reap) claim, delete and end the lease. lastmile keeps a quarter of
	// its budget, at most 5 s, for each of the claim, the deletes and the
	// lease's end, so a claim needs 15 s left: 30 s leaves 15 s to plan and
	// probe. It costs one command in 6 h, while such a lease exists.
	lastMileResumeWait = lastmile.DefaultBudget
	// lastMileMinBudget: with less than this left, the run is skipped rather
	// than started and cut off.
	lastMileMinBudget = 500 * time.Millisecond
	// lastMileLookup caps the AWS config load and sts:GetCallerIdentity that
	// start with the command.
	lastMileLookup = 10 * time.Second
	// lastMileOwner names the last mile in the lifecycle client: the owner of
	// a lease a reap takes over.
	lastMileOwner = "calque-lastmile"
)

// lastMileReapEnabled is the switch that lets SPORE_LASTMILE=reap reach
// libs/lastmile (spore-host/libs#79, calque#271). It is on; the default is
// not reap. An unset SPORE_LASTMILE is report (lastmile.ModeFromEnv), so the
// last mile reaps only where someone set SPORE_LASTMILE=reap, a variable
// every spore.host tool reads. The leave-no-trace rollout is report first,
// then reap after one release of reviewed report logs: this release ships
// the reap path for that review and for the live proofs lagotto made before
// its own default changed (lagotto v0.81.0; a denied probe writes nothing, an
// exact Deny is refused and suspended inside the budget, a resume to
// completion). Making reap the default is a later change
// (lastmile.ModeFromEnvDefault(lastmile.ModeReap), as lagotto's).
//
// Off, SPORE_LASTMILE=reap runs as report, and the debug log says so.
const lastMileReapEnabled = true

// lastMileCommands says, for each calque command, whether the last mile runs
// after it, and why not. An unknown command (a usage error) never runs it.
var lastMileCommands = map[string]struct {
	run bool
	why string
}{
	"analyze":   {run: true},
	"smoke":     {run: true},
	"real":      {run: true},
	"ramp":      {run: true},
	"pool":      {run: true},
	"ami":       {run: true},
	"spawn-run": {run: true},

	"completion": {why: "shell completion must stay silent and instant"},
	"help":       {why: "help never touches AWS"},
	"version":    {why: "version never touches AWS, and package managers run it as an install test"},
	"footprint":  {why: "footprint is calque's own inventory"},
	"teardown":   {why: "teardown is calque's own cleanup and holds the lease itself"},
	"run":        {why: "run is local (it drives warmd on a synthetic sample) and never touches AWS"},
	"session":    {why: "session runs on an already-acquired GPU host, only reads and writes local state, and never touches AWS"},
}

// lastMileApplies reports whether the last mile runs after args, and why not.
func lastMileApplies(args []string) (bool, string) {
	if len(args) == 0 {
		return false, "no command"
	}
	c, ok := lastMileCommands[args[0]]
	if !ok {
		return false, fmt.Sprintf("%q is not a calque command", args[0])
	}
	return c.run, c.why
}

// lastMileEnv is what the last mile needs from outside, so tests can run it
// without AWS, a home directory or a real clock.
type lastMileEnv struct {
	// mode is lastmile.ModeFromEnv.
	mode func() lastmile.Mode
	// reap lets mode's reap through: lastMileReapEnabled. Otherwise reap
	// runs as report.
	reap bool
	// loadAWS loads the AWS config the last mile uses. Its region is
	// defaultLeaseRegion.
	loadAWS func(ctx context.Context) (aws.Config, error)
	// dynamo returns the DynamoDB client for a region.
	dynamo func(cfg aws.Config, region string) (lifecycle.API, error)
	// run is lastmile.Run.
	run func(ctx context.Context, o lastmile.Options) lastmile.Result
	// now is the clock passed to lastmile and lifecycle; nil is time.Now.
	now func() time.Time
	// statePath is lastmile's rate-limit file; "" is ~/.spore-host/lifecycle.json.
	statePath string
	// wait is lastMileWait, and resumeWait lastMileResumeWait.
	wait, resumeWait time.Duration
	// debugf is calque's debug log. It must never write to stdout.
	debugf func(format string, args ...any)
	// notice prints the line a reap that removed something prints
	// (lastmile.Result.Notice), whatever CALQUE_DEBUG says: on stderr, never
	// stdout.
	notice func(line string)
}

// debugEnabled reports whether CALQUE_DEBUG asks for the debug log.
func debugEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CALQUE_DEBUG"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// stderrDebugf is the debug log when CALQUE_DEBUG is set: one line on stderr.
func stderrDebugf(format string, args ...any) {
	msg := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	_, _ = fmt.Fprintln(os.Stderr, "debug: "+msg)
}

func discardf(string, ...any) {}

func stderrNotice(line string) { _, _ = fmt.Fprintln(os.Stderr, line) }

func defaultLastMileEnv() lastMileEnv {
	debugf := discardf
	if debugEnabled() {
		debugf = stderrDebugf
	}
	return lastMileEnv{
		mode: lastmile.ModeFromEnv,
		reap: lastMileReapEnabled,
		loadAWS: func(ctx context.Context) (aws.Config, error) {
			// No SDK logger: the last mile must stay silent. No retries: a
			// call that fails skips the check (it is due again next
			// time), where the SDK's three attempts with backoff would
			// cost a fast command seconds when AWS is unreachable.
			return config.LoadDefaultConfig(ctx, config.WithRegion(defaultLeaseRegion),
				config.WithLogger(logging.Nop{}), config.WithRetryMaxAttempts(1))
		},
		dynamo: func(cfg aws.Config, region string) (lifecycle.API, error) {
			c := cfg.Copy()
			c.Region = region
			return dynamodb.NewFromConfig(c), nil
		},
		run:        lastmile.Run,
		wait:       lastMileWait,
		resumeWait: lastMileResumeWait,
		debugf:     debugf,
		notice:     stderrNotice,
	}
}

// startLastMile starts the account lookup for the last mile alongside the
// command, and returns the function that, once the command has returned,
// runs lastmile.Run and waits for it, for at most env.wait (env.resumeWait
// over a stale calque teardown). Neither ever panics, prints to stdout, or
// fails.
func startLastMile(args []string, env lastMileEnv) (finish func()) {
	finish = func() {}
	defer func() {
		if p := recover(); p != nil {
			safeDebugf(env.debugf, "lastmile: internal error (recovered): %v", p)
			finish = func() {}
		}
	}()
	if ok, why := lastMileApplies(args); !ok {
		safeDebugf(env.debugf, "lastmile: skipped: %s", why)
		return finish
	}
	mode := env.mode()
	if mode == lastmile.ModeOff {
		safeDebugf(env.debugf, "lastmile: skipped: %s=off", lastmile.EnvVar)
		return finish
	}
	if mode == lastmile.ModeReap && !env.reap {
		safeDebugf(env.debugf, "lastmile: %s=reap runs as report: reap is switched off in this calque (lastMileReapEnabled)", lastmile.EnvVar)
		mode = lastmile.ModeReport
	}

	type lookup struct {
		cfg     aws.Config
		account string
		err     error
	}
	looked := make(chan lookup, 1)
	lctx, cancelLookup := context.WithTimeout(context.Background(), lastMileLookup)
	go func() {
		var l lookup
		defer func() {
			if p := recover(); p != nil {
				l = lookup{err: fmt.Errorf("account lookup: internal error (recovered): %v", p)}
			}
			looked <- l
		}()
		if l.cfg, l.err = env.loadAWS(lctx); l.err != nil {
			l.err = fmt.Errorf("load AWS config: %w", l.err)
			return
		}
		l.account, l.err = callerAccount(lctx, l.cfg)
	}()

	return func() {
		defer cancelLookup()
		defer func() {
			if p := recover(); p != nil {
				safeDebugf(env.debugf, "lastmile: internal error (recovered): %v", p)
			}
		}()
		returned := time.Now()
		var l lookup
		select {
		case l = <-looked:
		case <-time.After(env.wait):
			safeDebugf(env.debugf, "lastmile: skipped: the account lookup took longer than %s", env.wait)
			return
		}
		if l.err != nil {
			safeDebugf(env.debugf, "lastmile: skipped: %v", l.err)
			return
		}
		if l.account == lifecyclemark.InfraAccountID {
			safeDebugf(env.debugf, "lastmile: skipped: %s is spore.host's infra account, where no calque teardown runs", l.account)
			return
		}
		if left := time.Until(returned.Add(env.wait)); left < lastMileMinBudget {
			safeDebugf(env.debugf, "lastmile: skipped: only %s of its %s left after the account lookup", left.Round(time.Millisecond), env.wait)
			return
		}
		runLastMile(l.cfg, l.account, mode, returned, env)
	}
}

// runLastMile runs lastmile.Run, and returns when it does or once its budget
// is spent, whichever comes first. The budget runs to env.wait after the
// command returned, or to env.resumeWait after it when calque's lease is held
// by a teardown that went stale (staleTeardown): the one case with a plan to
// make, and in reap mode a teardown to finish.
func runLastMile(cfg aws.Config, account string, mode lastmile.Mode, returned time.Time, env lastMileEnv) {
	lc, err := lastMileLifecycle(cfg, mode, env)
	if err != nil {
		safeDebugf(env.debugf, "lastmile: skipped: %v", err)
		return
	}
	// Due reads the rate-limit state file only: between checks, no AWS call.
	if due, why := lastmile.Due(lastmile.Options{Tool: calquefootprint.Tool, Account: account, Mode: mode, Now: env.now, StatePath: env.statePath}); !due {
		safeDebugf(env.debugf, "lastmile: skipped: %s", why)
		return
	}
	deadline := returned.Add(env.wait)
	if staleTeardown(lc, deadline, env) {
		deadline = returned.Add(env.resumeWait)
	}
	budget := time.Until(deadline)
	if budget < lastMileMinBudget {
		safeDebugf(env.debugf, "lastmile: skipped: only %s of its budget left", budget.Round(time.Millisecond))
		return
	}
	o := lastMileOptions(cfg, account, mode, budget, lc, env)
	// lastmile.Run enforces budget itself (and records a scope it cuts off
	// as "budget exceeded"); this deadline and the select below are the
	// backstop for the case it does not return.
	hardStop := budget + 250*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), hardStop)
	defer cancel()
	done := make(chan lastmile.Result, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- lastmile.Result{Mode: mode, Tool: calquefootprint.Tool, Account: account,
					SkippedReason: fmt.Sprintf("internal error (recovered): %v", p)}
			}
		}()
		done <- env.run(ctx, o)
	}()
	select {
	case res := <-done:
		safeDebugf(env.debugf, "%s", res.Summary())
		// libs#110: a reap that removed something says so, whatever the
		// debug setting. Report mode's Notice is always "".
		if n := res.Notice(); n != "" && env.notice != nil {
			safeNotice(env.notice, n)
		}
	case <-time.After(hardStop):
		safeDebugf(env.debugf, "lastmile: abandoned after its %s budget", budget.Round(time.Millisecond))
	}
}

// staleTeardown reads calque's lease item, until deadline, and reports
// whether a teardown holds it and has stopped heartbeating: the item lastmile
// resumes. A read that fails or runs out of time is no: lastmile reads it
// again within the routine budget, and says why it could not.
func staleTeardown(lc *lifecycle.Client, deadline time.Time, env lastMileEnv) bool {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	type got struct {
		it lifecycle.Item
		ok bool
	}
	ch := make(chan got, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				ch <- got{}
			}
		}()
		it, ok, err := lc.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal)
		ch <- got{it, ok && err == nil}
	}()
	var g got
	select {
	case g = <-ch:
	case <-ctx.Done():
		return false
	}
	if !g.ok || g.it.Lease == nil || g.it.Lease.Kind != "" || !lc.LeaseStale(g.it) {
		return false
	}
	safeDebugf(env.debugf, "lastmile: %s: a teardown's lease went stale (held by %s, last heartbeat %s): up to %s to plan what it left",
		lifecycle.ItemKey(calquefootprint.Tool, lifecycle.ScopeGlobal), g.it.Lease.Owner, g.it.Lease.Heartbeat.Format(time.RFC3339), env.resumeWait)
	return true
}

// safeDebugf logs through debugf, which must not take the command down.
func safeDebugf(debugf func(string, ...any), format string, args ...any) {
	if debugf == nil {
		return
	}
	defer func() { _ = recover() }()
	debugf(format, args...)
}

func safeNotice(notice func(string), line string) {
	defer func() { _ = recover() }()
	notice(line)
}

// lastMileLifecycle is the last mile's lifecycle client, in the control
// region, over lastMileTable: every write refused in report mode, and the
// table's own creation and closing refused in reap mode.
func lastMileLifecycle(cfg aws.Config, mode lastmile.Mode, env lastMileEnv) (*lifecycle.Client, error) {
	reap := mode == lastmile.ModeReap
	return lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			api, err := env.dynamo(cfg, region)
			if err != nil {
				return nil, err
			}
			if api == nil {
				return nil, fmt.Errorf("no DynamoDB client for %s", region)
			}
			return lastMileTable{API: api, reap: reap}, nil
		},
		ControlRegion: defaultLeaseRegion,
		Owner:         lastMileOwner,
		Now:           env.now,
	})
}

// lastMileOptions is calque's lastmile.Options.
//
// Regions is defaultLeaseRegion alone, not every enabled region. calque keeps
// exactly one lifecycle item, the account-wide teardown lease (scope global,
// in --lease-region, defaultLeaseRegion by default), and writes no per-region
// item; it has no residue either. So the global scope, which ControlRegion
// gives, is the only one with anything to find, and the region scope only
// adds the empty-table check for that same table. Every enabled region would
// cost a DescribeRegions on every invocation plus a GetItem and a Scan in
// each of ~17 regions every 6 h, all to read items calque never writes.
// `calque teardown` accepts no other --lease-region but GovCloud's control
// region (calque#254), whose table, outside the aws partition, the last mile
// does not read.
//
// lastmile plans a scope's own rows: the global scope's are IAM (roles,
// instance profiles, queue grants). A teardown that left a queue or
// calque-nfs-sg behind is therefore reported and never resumed here
// (lastMilePlanner.footprint), since the lease would be finished over what the
// plan left out; `calque teardown` finishes it.
//
// FullVisibility is false. calque's idleness belongs to its backstop, the
// spawn reaper's calque module (spawn#1654), and calque's footprint does not
// see every calque activity signal: an acquisition still waiting for
// capacity has no instance yet, a run's S3 objects are visible only in the
// buckets named with --bucket, and a session's slice holds are local state on
// the GPU host. So the last mile never starts a teardown, it only resumes
// one.
func lastMileOptions(cfg aws.Config, account string, mode lastmile.Mode, budget time.Duration, lc *lifecycle.Client, env lastMileEnv) lastmile.Options {
	start := time.Now()
	p := &lastMilePlanner{cfg: cfg, account: account, now: env.now, logf: env.debugf,
		readBy: start.Add(budget / 4), planBy: start.Add(budget / 2)}
	var d footprint.Deleter = lastMileDeleter{p}
	if mode == lastmile.ModeReap {
		d = lastMileReapDeleter{p}
	}
	return lastmile.Options{
		Tool:           calquefootprint.Tool,
		Account:        account,
		Regions:        []string{defaultLeaseRegion},
		Lifecycle:      lc,
		Footprint:      p.footprint,
		Deleter:        d,
		Patterns:       calquefootprint.Patterns(),
		Residue:        nil,
		FullVisibility: false,
		Mode:           mode,
		Now:            env.now,
		StatePath:      env.statePath,
		Budget:         budget,
		Logf:           env.debugf,
	}
}

// errLastMilePlanTime is what the footprint and the report-mode re-check
// return once the part of the budget set aside for them is spent.
var errLastMilePlanTime = errors.New("past the last mile's time limit; `calque footprint --all-regions` lists everything")

// lastMilePlanner gives lastmile calque's footprint and Deleter, needed only
// to plan what a stale teardown would still delete.
//
// The footprint is calquefootprint.ResumeInventory: every enabled region at
// once, IAM alongside, and no AMIs, snapshots or S3, so it takes the time of
// the slowest region (about six reads there) and of IAM's reads of calque's
// own roles, not Inventory's sum over ~17 regions. It must be done by readBy
// (a quarter of the budget): in reap mode lastmile then still has a quarter
// to re-check and probe the plan before the half it keeps for the claim, the
// deletes and the lease's end. In report mode the re-check stops at planBy
// (half the budget), so the scope still finishes inside the budget. Past
// either, both fail fast: lastmile reports the stale teardown with a
// warning instead of a plan, and claims nothing.
type lastMilePlanner struct {
	cfg     aws.Config
	account string
	now     func() time.Time
	logf    func(format string, args ...any)
	readBy  time.Time
	planBy  time.Time

	once       sync.Once
	clients    calquefootprint.Clients
	regions    []string
	regionsErr error
	deleter    footprint.ByType
}

func (p *lastMilePlanner) setup(ctx context.Context) error {
	p.once.Do(func() {
		p.clients = calquefootprint.ClientsFromConfig(p.cfg)
		p.regions, p.regionsErr = calquefootprint.EnabledRegions(ctx, ec2.NewFromConfig(p.cfg))
		// NewAccountDeleter: no S3 call is reachable from it, and the
		// footprint has no S3 rows. ConcurrentRegions: a role's re-check
		// reads every region's instances at once.
		p.deleter = calquefootprint.NewAccountDeleter(p.clients, calquefootprint.DeleterOptions{
			Regions: p.regions, Now: p.now, ConcurrentRegions: true,
		})
	})
	return p.regionsErr
}

func (p *lastMilePlanner) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// footprint is the residue-only read (calquefootprint.ResumeInventory), with
// a warning added when a row the global scope does not plan would still be
// acted on by calque's teardown (regionalResidue): lastmile claims no lease
// over a footprint with warnings, so such a teardown is reported, not
// resumed.
func (p *lastMilePlanner) footprint(ctx context.Context) (*footprint.Report, error) {
	ctx, cancel := context.WithDeadline(ctx, p.readBy)
	defer cancel()
	if err := p.setup(ctx); err != nil {
		return nil, timeLimited(ctx, err)
	}
	fp, err := calquefootprint.ResumeInventory(ctx, p.clients, calquefootprint.Options{
		Account: p.account, Regions: p.regions, AllRegions: true,
	}, p.clock())
	if err != nil {
		return nil, timeLimited(ctx, err)
	}
	if ctx.Err() != nil {
		return nil, errLastMilePlanTime
	}
	for _, n := range fp.Notes {
		safeDebugf(p.logf, "lastmile: footprint: %s", n)
	}
	rep := fp.Report
	if w := regionalResidue(rep.Resources); w != "" {
		rep.Warnings = append(rep.Warnings, w)
	}
	return rep, nil
}

// regionalResidueNames is the most rows regionalResidue names.
const regionalResidueNames = 5

// regionalResidue is the warning naming the rows outside the global scope
// that calque's teardown would delete, or refuse as in use, or "" if there
// are none. lastmile plans only a scope's own rows, and calque's lease is
// the global scope's, so a resume would finish the lease without them; the
// teardown that left them must finish instead. AMIs, snapshots and S3 are
// not in the footprint: teardown keeps the first two, and no S3 object is
// ever the last mile's.
func regionalResidue(rows []footprint.Resource) string {
	var names []string
	n := 0
	for _, r := range rows {
		if r.Region == calquefootprint.RegionGlobal {
			continue
		}
		ok, why := footprint.Deletable(r, calquefootprint.Tool, calquefootprint.Patterns())
		if !ok && why != footprint.ReasonInUse {
			continue
		}
		n++
		if len(names) < regionalResidueNames {
			names = append(names, fmt.Sprintf("%s %s in %s", r.Type, r.Name, r.Region))
		}
	}
	if n == 0 {
		return ""
	}
	more := ""
	if n > len(names) {
		more = fmt.Sprintf(" and %d more", n-len(names))
	}
	return fmt.Sprintf("%d regional row(s) a calque teardown would still delete or refuse as in use: %s%s. "+
		"The last mile resumes calque's account-wide lease only over the global scope's rows (IAM), so it would finish "+
		"the lease without these: it claims nothing; `calque footprint --all-regions -o json | calque teardown --plan - --mode reap` finishes it",
		n, strings.Join(names, ", "), more)
}

// timeLimited is err, or errLastMilePlanTime if ctx's deadline caused it.
func timeLimited(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w (%v)", errLastMilePlanTime, err)
	}
	return err
}

// lastMileDeleter is report mode's Deleter: it re-checks resources with
// calque's Deleter, until planBy, and never deletes.
type lastMileDeleter struct{ p *lastMilePlanner }

func (d lastMileDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	ctx, cancel := context.WithDeadline(ctx, d.p.planBy)
	defer cancel()
	if ctx.Err() != nil {
		return r, errLastMilePlanTime
	}
	if err := d.p.setup(ctx); err != nil {
		return r, timeLimited(ctx, err)
	}
	out, err := d.p.deleter.Describe(ctx, r)
	if err != nil {
		return out, timeLimited(ctx, err)
	}
	return out, nil
}

// errLastMileReportOnly is report mode's answer to a delete or a lifecycle
// write. It names no denial: it is not AWS's answer, and lastmile reads it
// as "cannot tell", never as allowed.
var errLastMileReportOnly = errors.New("the last mile is in report mode: it deletes nothing and writes nothing")

func (lastMileDeleter) Delete(context.Context, footprint.Resource) error {
	return errLastMileReportOnly
}

// lastMileReapTypes are what the last mile deletes: the global scope's rows
// of calque's teardown. Queues and calque-nfs-sg are regional, and so never
// in its plan; instances, AMIs, snapshots and S3 objects are never deleted
// by teardown at all.
var lastMileReapTypes = map[string]bool{
	calquefootprint.TypeRole:            true,
	calquefootprint.TypeInstanceProfile: true,
	calquefootprint.TypeRolePolicy:      true,
}

// lastMileReapDeleter is reap mode's Deleter: calque's own (NewAccountDeleter:
// the same re-checks, before the delete and again inside it, and the same
// deletes as `calque teardown`), and its permission probes (CanDelete), behind
// lastMileGuard. Its re-check has no time limit of its own: lastmile's
// reserves bound the work before the claim and under the lease.
type lastMileReapDeleter struct{ p *lastMilePlanner }

func (d lastMileReapDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if err := d.p.setup(ctx); err != nil {
		return r, err
	}
	return d.p.deleter.Describe(ctx, r)
}

// CanDelete is calquefootprint's probe of r's delete, once lastMileGuard
// passes it: lastmile claims a lease only when every row it would delete
// passes both.
func (d lastMileReapDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if err := d.guard(r); err != nil {
		return err
	}
	if err := d.p.setup(ctx); err != nil {
		return err
	}
	return d.p.deleter.CanDelete(ctx, r)
}

func (d lastMileReapDeleter) Delete(ctx context.Context, r footprint.Resource) error {
	if err := d.guard(r); err != nil {
		return err
	}
	if err := d.p.setup(ctx); err != nil {
		return err
	}
	return d.p.deleter.Delete(ctx, r)
}

// guard is lastMileGuard on the planner's account.
func (d lastMileReapDeleter) guard(r footprint.Resource) error {
	return lastMileGuard(d.p.account, r)
}

// lastMileGuard refuses (a footprint.RefusalError) a delete by the last mile
// that calque's rules forbid, whatever the plan says: anything in
// spore.host's infra account; any type but the global scope's IAM rows
// (lastMileReapTypes), so never an instance, AMI, snapshot or S3 object; and
// any row footprint.Deletable refuses: one not tagged
// spore-host:managed-by=calque, claimed by another tool, tagged
// spore-host:role=service or permanent, user data, in use, or not named like
// calque's. footprint.Execute applies the last of these to the planned and
// the live resource already; this applies them again to the row it is given,
// for the probe and for the delete.
func lastMileGuard(account string, r footprint.Resource) error {
	switch {
	case account == lifecyclemark.InfraAccountID:
		return footprint.Refuse(fmt.Sprintf("the last mile deletes nothing in spore.host's infra account %s", account))
	case !lastMileReapTypes[r.Type]:
		return footprint.Refuse(fmt.Sprintf("the last mile deletes only calque's IAM roles, instance profiles and queue grants, not %s", r.Type))
	}
	if ok, why := footprint.Deletable(r, calquefootprint.Tool, calquefootprint.Patterns()); !ok {
		return footprint.Refuse(why)
	}
	return nil
}

// errLastMileNoTable is lastMileTable's answer, in reap mode, to a write
// that creates or closes the spore-host-lifecycle table. Like
// errLastMileReportOnly it names no denial, so lifecycle's ProbeClose reads
// it as "cannot tell" and lastmile leaves the table: "not taken".
var errLastMileNoTable = errors.New("calque's last mile never creates or closes the " + lifecycle.TableName +
	" table, nor writes its closing sentinel (calque#271)")

// lastMileTable is the last mile's DynamoDB client. In report mode it refuses
// every write, so the last mile changes nothing even if lastmile tried. In
// reap mode it lets through the writes on calque's own item a resume makes
// (the claim, its heartbeats, Finish, Release, Suspend, and ProbeTeardown's
// impossible-condition probes of them), and refuses the rest: PutItem (only
// the closing sentinel and the probe of it use it), any write to the closing
// sentinel, CreateTable and DeleteTable.
//
// That keeps calque's last mile off the shared table itself. An empty
// spore-host-lifecycle table is not calque's to close: its creator may be
// any tool (calque's marks create it too), it is tagged as shared, it costs
// nothing empty, and closing it would only make the next creator recreate
// it. lifecycle.CloseTableIfEmpty would be safe for any caller (its sentinel
// holds creators off, and it scans for every tool's items before it deletes),
// but calque's IAM grants no dynamodb:DeleteTable, and a last mile that
// closes is another tool's: lagotto's (which reaps by default since lagotto
// v0.81.0) closes every empty lifecycle table, and spawn's teardown closes
// the tables its run created.
type lastMileTable struct {
	lifecycle.API
	reap bool
}

// sentinel reports whether key is the closing sentinel's.
func sentinel(key map[string]types.AttributeValue) bool {
	for _, v := range key {
		if s, ok := v.(*types.AttributeValueMemberS); ok && s.Value == lifecycle.SentinelKey {
			return true
		}
	}
	return false
}

func (t lastMileTable) refuse(sentinelWrite bool) error {
	switch {
	case !t.reap:
		return errLastMileReportOnly
	case sentinelWrite:
		return errLastMileNoTable
	}
	return nil
}

func (t lastMileTable) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, t.refuse(true)
}

func (t lastMileTable) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := t.refuse(in == nil || sentinel(in.Key)); err != nil {
		return nil, err
	}
	return t.API.UpdateItem(ctx, in, opts...)
}

func (t lastMileTable) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if err := t.refuse(in == nil || sentinel(in.Key)); err != nil {
		return nil, err
	}
	return t.API.DeleteItem(ctx, in, opts...)
}

// TransactWriteItems lets through, in reap mode, a transaction that writes
// no item but calque's (a ConditionCheck may read the sentinel: the idle
// record's probe checks it).
func (t lastMileTable) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	bad := in == nil
	if in != nil {
		for _, it := range in.TransactItems {
			switch {
			case it.Put != nil:
				bad = true
			case it.Update != nil && sentinel(it.Update.Key), it.Delete != nil && sentinel(it.Delete.Key):
				bad = true
			}
		}
	}
	if err := t.refuse(bad); err != nil {
		return nil, err
	}
	return t.API.TransactWriteItems(ctx, in, opts...)
}

func (t lastMileTable) CreateTable(context.Context, *dynamodb.CreateTableInput, ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	return nil, t.refuse(true)
}

func (t lastMileTable) DeleteTable(context.Context, *dynamodb.DeleteTableInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteTableOutput, error) {
	return nil, t.refuse(true)
}
