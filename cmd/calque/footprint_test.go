package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/pkg/calquefootprint"
)

const fpAcct = "111122223333"

var fpNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

func fpTags(scope string) map[string]string {
	m := tags.For(tags.ToolCalque, scope, fpNow.Add(-72*time.Hour), "")
	m["calque:managed"] = "true"
	return m
}

// fpAccount holds an idle pool queue, an unused real-run role and an old
// staging object: all litter.
func fpAccount() *awstest.Account {
	a := awstest.NewAccount(fpAcct, "us-east-1")
	old := fpNow.Add(-72 * time.Hour)
	a.AddRole(calquefootprint.RealRunRolePrefix+"0123456789abcdef", fpTags("bucket:b"), old,
		map[string]string{"spored-baseline-policy": "{}"}, "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore")
	a.AddQueue("us-east-1", calquefootprint.PoolQueueName("m"), fpTags("pool:m"), old, 0, 0)
	a.AddObject("b", "runs/r1/manifest.json", fpTags("run:r1"), old)
	return a
}

func TestParseFootprintArgs(t *testing.T) {
	if _, err := parseFootprintArgs([]string{"--region", "us-west-2", "--all-regions"}); err == nil {
		t.Error("--region with --all-regions accepted")
	}
	if _, err := parseFootprintArgs([]string{"-o", "yaml"}); err == nil {
		t.Error("-o yaml accepted")
	}
	o, err := parseFootprintArgs([]string{"--all-regions", "--bucket", "a,b", "--bucket", "c", "-o", "json"})
	if err != nil {
		t.Fatal(err)
	}
	if !o.allRegions || strings.Join(o.buckets, " ") != "a b c" || o.output != "json" {
		t.Errorf("parsed %+v", o)
	}
}

func TestParseTeardownArgs(t *testing.T) {
	if _, err := parseTeardownArgs(nil); err == nil {
		t.Error("teardown without --plan accepted")
	}
	if _, err := parseTeardownArgs([]string{"--plan", "-", "--mode", "nuke"}); err == nil {
		t.Error("--mode nuke accepted")
	}
	o, err := parseTeardownArgs([]string{"--plan", "-"})
	if err != nil || o.mode != footprint.ModeReport {
		t.Errorf("default mode %q (%v), want report", o.mode, err)
	}
}

// calque#254: calque's creators mark its lease in the partition's control
// region only, so --lease-region accepts that region and refuses any other,
// before anything is read or claimed.
func TestTeardownLeaseRegionIsThePartitionsControlRegion(t *testing.T) {
	for region, want := range map[string]string{
		"us-east-1":     "",
		"us-gov-west-1": "",
		"us-west-2": `--lease-region "us-west-2": calque keeps its teardown lease in its partition's control region, us-east-1, where its creators mark it; ` +
			"a lease claimed in us-west-2 would not stop a calque run from creating while this teardown deletes. Use --lease-region us-east-1, or leave the flag out",
		"eu-west-1":     "Use --lease-region us-east-1, or leave the flag out",
		"us-gov-east-1": `its partition's control region, us-gov-west-1, where its creators mark it; a lease claimed in us-gov-east-1 would not stop a calque run from creating while this teardown deletes. Use --lease-region us-gov-west-1`,
		"cn-north-1":    `--lease-region "cn-north-1": calque keeps its teardown lease in its partition's control region, us-east-1 in aws or us-gov-west-1 in aws-us-gov, and "cn-north-1" is a region of neither partition`,
		"":              `--lease-region "": `,
	} {
		for _, mode := range []string{"report", "reap"} {
			o, err := parseTeardownArgs([]string{"--plan", "-", "--mode", mode, "--lease-region", region})
			switch {
			case want == "" && (err != nil || o.leaseRegion != region):
				t.Errorf("--mode %s --lease-region %q: %v (lease region %q), want it accepted", mode, region, err, o.leaseRegion)
			case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
				t.Errorf("--mode %s --lease-region %q: %v, want a refusal containing %q", mode, region, err, want)
			}
		}
	}
	// The default is us-east-1, so a GovCloud refusal does not suggest it.
	if _, err := parseTeardownArgs([]string{"--plan", "-", "--lease-region", "us-gov-east-1"}); err == nil || strings.Contains(err.Error(), "leave the flag out") {
		t.Errorf("a GovCloud refusal says to leave the flag out, whose default is us-east-1: %v", err)
	}
	if o, err := parseTeardownArgs([]string{"--plan", "-"}); err != nil || o.leaseRegion != "us-east-1" {
		t.Errorf("default --lease-region %q (%v), want us-east-1", o.leaseRegion, err)
	}
}

func TestNoLeaseFlagIsHidden(t *testing.T) {
	var buf bytes.Buffer
	fsArgs := []string{"-h"}
	// -h prints usage to stderr; capture it by swapping os.Stderr.
	r, w, _ := os.Pipe()
	orig := os.Stderr
	os.Stderr = w
	_, _ = parseTeardownArgs(fsArgs)
	_ = w.Close()
	os.Stderr = orig
	_, _ = buf.ReadFrom(r)
	if strings.Contains(buf.String(), noLeaseFlag) || !strings.Contains(buf.String(), "-yes") {
		t.Errorf("usage:\n%s", buf.String())
	}
}

func footprintJSON(t *testing.T, a *awstest.Account) []byte {
	t.Helper()
	var out bytes.Buffer
	o := footprintOpts{region: "us-east-1", allRegions: true, buckets: []string{"b"}, output: "json"}
	if err := runFootprint(context.Background(), a.Config(), o, &out, fpNow); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestFootprintJSONIsAReport(t *testing.T) {
	b := footprintJSON(t, fpAccount())
	rep, err := footprint.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("footprint -o json is not a footprint.Report: %v\n%s", err, b)
	}
	if rep.Account != fpAcct || rep.Tool != tags.ToolCalque || len(rep.Resources) != 4 {
		t.Errorf("report: account %s tool %s, %d resources", rep.Account, rep.Tool, len(rep.Resources))
	}
	var withDetails map[string]json.RawMessage
	if err := json.Unmarshal(b, &withDetails); err != nil || withDetails["details"] == nil {
		t.Errorf("no details object: %v", err)
	}
}

func TestFootprintTable(t *testing.T) {
	var out bytes.Buffer
	o := footprintOpts{region: "us-east-1", output: "table"}
	if err := runFootprint(context.Background(), fpAccount().Config(), o, &out, fpNow); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SQS::Queue", "messages 0 visible", "workers 0", "--all-regions"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, out.String())
		}
	}
	// In one region, the roles are in use, and their detail already says
	// why: the guard's "in use" is not repeated as a reason to keep them.
	if strings.Contains(out.String(), "kept: in use") {
		t.Errorf("table repeats the in-use reason:\n%s", out.String())
	}
}

type teardownRun struct {
	acct   *awstest.Account
	dynamo *lifecycletest.Fake
	out    bytes.Buffer
	errOut bytes.Buffer
}

func (tr *teardownRun) run(t *testing.T, plan []byte, args ...string) error {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(path, plan, 0o600); err != nil {
		t.Fatal(err)
	}
	o, err := parseTeardownArgs(append([]string{"--plan", path}, args...))
	if err != nil {
		t.Fatal(err)
	}
	return runTeardown(context.Background(), o, teardownEnv{
		cfg:    tr.acct.Config(),
		dynamo: func(string) (lifecycle.API, error) { return tr.dynamo, nil },
		now:    func() time.Time { return fpNow },
		out:    &tr.out, errOut: &tr.errOut,
	})
}

func newTeardownRun() *teardownRun {
	return &teardownRun{acct: fpAccount(), dynamo: lifecycletest.New()}
}

func TestTeardownReportMakesNoDeletes(t *testing.T) {
	tr := newTeardownRun()
	if err := tr.run(t, footprintJSON(t, tr.acct)); err != nil {
		t.Fatal(err)
	}
	if ops := tr.acct.Ops(); len(ops) > 0 {
		t.Errorf("report mode changed the account: %v", ops)
	}
	if !strings.Contains(tr.out.String(), "would-delete 4") {
		t.Errorf("output:\n%s", tr.out.String())
	}
	if tr.dynamo.Calls("UpdateItem")+tr.dynamo.Calls("CreateTable") > 0 {
		t.Error("report mode touched the lease table")
	}
}

func TestTeardownReapNeedsYes(t *testing.T) {
	tr := newTeardownRun()
	err := tr.run(t, footprintJSON(t, tr.acct), "--mode", "reap")
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("reap without --yes: %v", err)
	}
	if len(tr.acct.Ops()) > 0 {
		t.Error("deleted without --yes")
	}
}

// calque#273: no reap in spore.host's infra account, even with --yes and a
// plan for it; report mode still lists the plan there.
func TestTeardownReapRefusesTheInfraAccount(t *testing.T) {
	tr := newTeardownRun()
	tr.acct.ID = lifecyclemark.InfraAccountID
	plan := footprintJSON(t, tr.acct)
	for _, args := range [][]string{{"--mode", "reap", "--yes"}, {"--mode", "reap", "--yes", "--" + noLeaseFlag}} {
		err := tr.run(t, plan, args...)
		if err == nil || !strings.Contains(err.Error(), "infra account") {
			t.Errorf("%v in the infra account: %v", args, err)
		}
	}
	if ops := tr.acct.Ops(); len(ops) > 0 {
		t.Errorf("reaped in the infra account: %v", ops)
	}
	if n := tr.dynamo.Calls("UpdateItem") + tr.dynamo.Calls("CreateTable") + tr.dynamo.Calls("TransactWriteItems"); n > 0 {
		t.Errorf("touched the lease table %d time(s)", n)
	}
	if err := tr.run(t, plan); err != nil {
		t.Errorf("report mode in the infra account: %v", err)
	}
}

func TestTeardownReapRefusesWithoutLease(t *testing.T) {
	tr := newTeardownRun()
	err := tr.run(t, footprintJSON(t, tr.acct), "--mode", "reap", "--yes")
	if err == nil || !strings.Contains(err.Error(), "lease") {
		t.Errorf("reap without a lease: %v", err)
	}
	if len(tr.acct.Ops()) > 0 {
		t.Error("deleted without a lease")
	}
	if tr.dynamo.Calls("CreateTable") > 0 {
		t.Error("looking for the lease created the lifecycle table")
	}
}

func TestTeardownReapWithoutLeaseWhenTold(t *testing.T) {
	tr := newTeardownRun()
	if err := tr.run(t, footprintJSON(t, tr.acct), "--mode", "reap", "--yes", "--"+noLeaseFlag); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tr.errOut.String(), "WITHOUT the teardown lease") {
		t.Errorf("no warning: %q", tr.errOut.String())
	}
	if tr.acct.HasQueue("us-east-1", calquefootprint.PoolQueueName("m")) || tr.acct.HasRole(calquefootprint.RealRunRolePrefix+"0123456789abcdef") || tr.acct.HasObject("b", "runs/r1/manifest.json") {
		t.Errorf("litter survived: %v", tr.acct.Ops())
	}
}

func TestTeardownReapWithLease(t *testing.T) {
	tr := newTeardownRun()
	lc := tr.idleFor25h(t)
	if err := tr.run(t, footprintJSON(t, tr.acct), "--mode", "reap", "--yes"); err != nil {
		t.Fatal(err)
	}
	if len(tr.acct.Ops()) == 0 || strings.Contains(tr.errOut.String(), "WITHOUT") {
		t.Errorf("ops %v, stderr %q", tr.acct.Ops(), tr.errOut.String())
	}
	if _, exists, _ := lc.Get(context.Background(), tags.ToolCalque, lifecycle.ScopeGlobal); exists {
		t.Error("the lease item is still there: a complete teardown finishes it")
	}
}

func TestTeardownRefusesOtherAccountsPlan(t *testing.T) {
	tr := newTeardownRun()
	plan := bytes.Replace(footprintJSON(t, tr.acct), []byte(`"account": "`+fpAcct+`"`), []byte(`"account": "999988887777"`), 1)
	err := tr.run(t, plan)
	if err == nil || !strings.Contains(err.Error(), "999988887777") {
		t.Errorf("another account's plan: %v", err)
	}
}

// idleFor25h records calque idle in the account since 25 h before fpNow, as
// its backstop's idle Observe does, so teardown can claim the lease.
func (tr *teardownRun) idleFor25h(t *testing.T) *lifecycle.Client {
	t.Helper()
	lc, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(string) (lifecycle.API, error) { return tr.dynamo, nil }, ControlRegion: "us-east-1",
		Now: func() time.Time { return fpNow.Add(-25 * time.Hour) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := lc.Observe(context.Background(), tags.ToolCalque, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	return lc
}

// wantReleased checks that the teardown gave its lease back without
// finishing it: the item is still there, ACTIVE, with no lease and no
// idleSince, so the grace starts over.
func wantReleased(t *testing.T, lc *lifecycle.Client) {
	t.Helper()
	it, exists, err := lc.Get(context.Background(), tags.ToolCalque, lifecycle.ScopeGlobal)
	switch {
	case err != nil:
		t.Fatal(err)
	case !exists:
		t.Fatal("the lease item is gone: teardown finished its lease while something was in use")
	case it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero():
		t.Errorf("lease item state %s, lease %+v, idleSince %v; want released (ACTIVE, no lease, no idleSince)", it.State, it.Lease, it.IdleSince)
	}
}

// What is in use is refused, not deleted and not failed. Teardown still
// deletes every idle resource, exits 0, and releases its lease rather than
// finishing it (libs#99: in use is refused, which complete does not count).
func TestTeardownReleasesTheLeaseWhileSomethingIsInUse(t *testing.T) {
	tr := newTeardownRun()
	busy := calquefootprint.PoolQueueName("busy")
	tr.acct.AddQueue("us-east-1", busy, fpTags("pool:busy"), fpNow.Add(-72*time.Hour), 3, 0)
	lc := tr.idleFor25h(t)
	if err := tr.run(t, footprintJSON(t, tr.acct), "--mode", "reap", "--yes"); err != nil {
		t.Fatalf("teardown with a queue in use: %v", err)
	}
	if !tr.acct.HasQueue("us-east-1", busy) {
		t.Error("the queue with messages was deleted")
	}
	if tr.acct.HasQueue("us-east-1", calquefootprint.PoolQueueName("m")) || tr.acct.HasRole(calquefootprint.RealRunRolePrefix+"0123456789abcdef") || tr.acct.HasObject("b", "runs/r1/manifest.json") {
		t.Errorf("idle litter survived: %v", tr.acct.Ops())
	}
	out := tr.out.String()
	if !strings.Contains(out, "refused") || !strings.Contains(out, "in use (active: 3 message(s) queued or in flight)") || strings.Contains(out, "failed") {
		t.Errorf("output:\n%s", out)
	}
	wantReleased(t, lc)
}

// The same when the plan saw the queue idle and the re-check finds it in use.
func TestTeardownReleasesTheLeaseWhenTheRecheckRefuses(t *testing.T) {
	tr := newTeardownRun()
	plan := footprintJSON(t, tr.acct)
	tr.acct.SetQueueBacklog("us-east-1", calquefootprint.PoolQueueName("m"), 2)
	lc := tr.idleFor25h(t)
	if err := tr.run(t, plan, "--mode", "reap", "--yes", "-o", "json"); err != nil {
		t.Fatalf("teardown with a queue busy again: %v", err)
	}
	if !tr.acct.HasQueue("us-east-1", calquefootprint.PoolQueueName("m")) {
		t.Error("the queue busy again was deleted")
	}
	var res footprint.Result
	if err := json.Unmarshal(tr.out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range res.Actions {
		if a.Type == calquefootprint.TypeQueue {
			found = true
			if a.Outcome != footprint.OutcomeRefused || a.Reason != "at the re-check: in use: 2 message(s) queued or in flight" {
				t.Errorf("queue: %s %q; want refused, with the re-check's reason in the JSON", a.Outcome, a.Reason)
			}
		}
	}
	if !found {
		t.Error("no queue in the result")
	}
	wantReleased(t, lc)
}

func TestCompleteCountsOnlyGoneAndKept(t *testing.T) {
	for o, want := range map[footprint.Outcome]bool{
		footprint.OutcomeDeleted: true, footprint.OutcomeGone: true, footprint.OutcomeKept: true, footprint.OutcomeWouldDelete: true,
		footprint.OutcomeRefused: false, footprint.OutcomeSkipped: false, footprint.OutcomeFailed: false,
		footprint.OutcomeStopped: false, footprint.OutcomeNotRun: false,
	} {
		res := &footprint.Result{Actions: []footprint.Action{{Outcome: footprint.OutcomeDeleted}, {Outcome: o}}}
		if got := complete(res); got != want {
			t.Errorf("complete with a step %s = %v, want %v", o, got, want)
		}
	}
}
