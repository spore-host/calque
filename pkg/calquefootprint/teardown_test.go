package calquefootprint

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/calque/internal/awstest"
)

const (
	ssmPolicy    = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
	sporedPolicy = "arn:aws:iam::" + acct + ":policy/spored-instance-policy"
	realRun      = RealRunRolePrefix + "0123456789abcdef"
	legacyRun    = RealRunRolePrefix + "fedcba9876543210"
	serviceRun   = RealRunRolePrefix + "00000000000000aa"
)

func grantDoc(queueARN string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:ReceiveMessage","sqs:DeleteMessage"],"Resource":[%q]}]}`, queueARN)
}

// seed builds an account holding a busy pool, an idle pool, an idle fleet
// queue, an unused real-run role, a legacy and a service role, two
// calque-nfs-sg groups (one in use, one referenced by an EFS group), a baked
// AMI, and S3 staging and results.
func seed() *awstest.Account {
	a := awstest.NewAccount(acct, "us-east-1", "us-west-2")
	e1 := "us-east-1"
	busy, idle, fleet := PoolQueueName("org/busy"), PoolQueueName("org/idle"), RunQueueName("run1")
	gone := a.QueueARN(e1, PoolQueueName("org/gone"))
	inline := func(grants ...string) map[string]string {
		m := map[string]string{"spored-baseline-policy": `{"Statement":[]}`, "spawn-scoped-policy": `{"Statement":[]}`}
		for _, g := range grants {
			m[QueueGrantPolicyName(g)] = grantDoc(g)
		}
		return m
	}
	a.AddRole(PoolWorkerRole, calqueTags("pool-workers"), old, inline(a.QueueARN(e1, busy), a.QueueARN(e1, idle), gone), ssmPolicy, sporedPolicy)
	a.AddRole(FleetWorkerRole, calqueTags("fleet-workers"), old, inline(a.QueueARN(e1, fleet)), ssmPolicy, sporedPolicy)
	a.AddRole(realRun, calqueTags("bucket:b"), old, inline(), ssmPolicy, sporedPolicy)
	a.AddRole(legacyRun, map[string]string{"spawn:managed": "true"}, old, inline(), ssmPolicy)
	svc := calqueTags("bucket:svc")
	svc[tags.Role] = tags.RoleService
	a.AddRole(serviceRun, svc, old, inline(), ssmPolicy)

	a.AddQueue(e1, busy, calqueTags("pool:org/busy"), old, 0, 0)
	a.AddQueue(e1, idle, calqueTags("pool:org/idle"), old, 0, 0)
	a.AddQueue(e1, fleet, calqueTags("run:run1"), old, 0, 0)
	a.AddInstance(e1, "i-0b05", "running", map[string]string{tags.ManagedBy: "calque", managedTag: "true", poolModelTag: "org/busy"}, a.ProfileARN(PoolWorkerRole))
	a.AddInstance(e1, "i-0dead", "terminated", map[string]string{managedTag: "true"}, a.ProfileARN(realRun))

	a.AddSecurityGroup(e1, "sg-0aaa", NFSSecurityGroupName, "vpc-1", calqueTags("vpc:vpc-1"))
	a.AddENI(e1, "eni-1", "sg-0aaa")
	a.AddSecurityGroup(e1, "sg-0bbb", NFSSecurityGroupName, "vpc-2", calqueTags("vpc:vpc-2"))
	a.AddSecurityGroup(e1, "sg-0ef5", "efs-mount-target", "vpc-2", map[string]string{"owner": "user"})
	a.AddRule(e1, "sg-0ef5", false, "sg-0bbb")

	a.AddImage("us-west-2", "ami-0123", withKV(calqueTags("run:bake"), BakedImageTag, "vllm"), "snap-0123")

	a.AddObject("b", "runs/r1/artifacts/warmd", calqueTags("run:r1"), old)
	a.AddObject("b", "runs/r1/results/0000000001.json", calqueTags("run:r1"), old)
	a.AddObject("b", "fleet/r2/manifest.json", calqueTags("run:r2"), now.Add(-time.Hour))
	a.AddObject("b", "runs/someone-else/notes.txt", nil, old)
	return a
}

func inventory(t *testing.T, a *awstest.Account) (*Footprint, Clients) {
	t.Helper()
	c := ClientsFromConfig(a.Config())
	fp, err := Inventory(context.Background(), c, Options{
		Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true, Buckets: []string{"b"},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	return fp, c
}

func localLease(t *testing.T) *lifecycle.Lease {
	t.Helper()
	f := lifecycletest.New()
	lc, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil }, ControlRegion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := lc.Observe(ctx, Tool, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	l, err := lc.Claim(ctx, Tool, lifecycle.ScopeGlobal, 0)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func execute(t *testing.T, a *awstest.Account, fp *Footprint, c Clients, mode footprint.Mode) *footprint.Result {
	t.Helper()
	plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
	if err != nil {
		t.Fatal(err)
	}
	var lease *lifecycle.Lease
	if mode == footprint.ModeReap {
		lease = localLease(t)
	}
	d := NewDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	res, err := footprint.Execute(context.Background(), plan, mode, d, lease)
	// What is in use is refused, not failed: nothing here may fail.
	for _, act := range res.Actions {
		if act.Outcome == footprint.OutcomeFailed {
			t.Errorf("%s %s failed: %v", act.Type, act.Name, act.Err)
		}
	}
	if err != nil {
		t.Errorf("Execute: %v", err)
	}
	return res
}

func outcome(t *testing.T, res *footprint.Result, typ, name string) footprint.Action {
	t.Helper()
	for _, a := range res.Actions {
		if a.Type == typ && a.Name == name {
			return a
		}
	}
	t.Fatalf("no action for %s %s", typ, name)
	return footprint.Action{}
}

func TestInventoryFromAccount(t *testing.T) {
	fp, _ := inventory(t, seed())
	wantClass(t, find(t, fp, TypeQueue, PoolQueueName("org/busy")), footprint.ClassActive, false)
	wantClass(t, find(t, fp, TypeQueue, PoolQueueName("org/idle")), footprint.ClassLitter, true)
	wantClass(t, find(t, fp, TypeRole, PoolWorkerRole), footprint.ClassActive, false)
	wantClass(t, find(t, fp, TypeRole, FleetWorkerRole), footprint.ClassLitter, true)
	wantClass(t, find(t, fp, TypeRole, realRun), footprint.ClassLitter, true)
	wantClass(t, find(t, fp, TypeImage, "ami-0123"), footprint.ClassUserData, false)
	wantClass(t, find(t, fp, TypeObject, "runs/r1/artifacts/warmd"), footprint.ClassLitter, true)
	// A role with calque's name and only spawn's legacy tags is not
	// calque's (calque#230): not reported, but named in a warning.
	for _, r := range fp.Report.Resources {
		if r.Name == legacyRun {
			t.Errorf("legacy %s %s reported (%s, deletable %v); a name alone is not calque's", r.Type, r.Name, r.Ownership, r.Deletable)
		}
	}
	if w := strings.Join(fp.Report.Warnings, "\n"); !strings.Contains(w, TypeRole+" "+legacyRun+" (no spore-host:managed-by)") {
		t.Errorf("no warning naming the legacy role: %v", fp.Report.Warnings)
	}
	if r := find(t, fp, TypeRole, serviceRun); r.Deletable {
		t.Errorf("role=service role is deletable")
	}
	grants := 0
	for _, r := range fp.Report.Resources {
		if r.Type == TypeRolePolicy {
			grants++
		}
		if r.Type == TypeInstance && r.Name == "i-0dead" {
			t.Error("a terminated instance is in the footprint")
		}
	}
	if grants != 4 {
		t.Errorf("%d queue grants, want 4 (spawn's inline policies are not grants)", grants)
	}
	q := fp.Details[find(t, fp, TypeQueue, PoolQueueName("org/busy")).ARN].Queue
	if q == nil || len(q.Workers) != 1 {
		t.Errorf("busy queue detail %+v", q)
	}
	if d := fp.Details[find(t, fp, TypeRole, realRun).ARN]; !slices.Contains(d.ManagedPolicies, sporedPolicy) {
		t.Errorf("real-run role detail lists managed policies %v", d.ManagedPolicies)
	}
	if !strings.Contains(strings.Join(fp.Report.Warnings, "\n"), "1 object(s)") {
		t.Errorf("no warning about the untagged object: %v", fp.Report.Warnings)
	}
}

func TestReportModeDeletesNothing(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a)
	res := execute(t, a, fp, c, footprint.ModeReport)
	if ops := a.Ops(); len(ops) > 0 {
		t.Fatalf("report mode changed the account: %v", ops)
	}
	if got := outcome(t, res, TypeQueue, PoolQueueName("org/idle")).Outcome; got != footprint.OutcomeWouldDelete {
		t.Errorf("idle queue: %s", got)
	}
	if got := outcome(t, res, TypeRole, realRun).Outcome; got != footprint.OutcomeWouldDelete {
		t.Errorf("real-run role: %s", got)
	}
	// In use as planned: refused unread, with the footprint's why, and so
	// is what it depends on.
	busy := outcome(t, res, TypeQueue, PoolQueueName("org/busy"))
	if busy.Outcome != footprint.OutcomeRefused || busy.Reason != "in use (active: 1 live worker(s))" || busy.Err != nil {
		t.Errorf("busy queue: %s %q %v", busy.Outcome, busy.Reason, busy.Err)
	}
	for _, typ := range []string{TypeInstance, TypeInstanceProfile, TypeRole} {
		for _, a := range res.Actions {
			if a.Type == typ && (a.Name == "i-0b05" || a.Name == PoolWorkerRole) && a.Outcome == footprint.OutcomeWouldDelete {
				t.Errorf("%s %s, in use, would be deleted", typ, a.Name)
			}
		}
	}
}

func TestReapInDependencyOrder(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a)
	res := execute(t, a, fp, c, footprint.ModeReap)
	ops := a.Ops()
	idx := func(op string) int {
		t.Helper()
		i := slices.Index(ops, op)
		if i < 0 {
			t.Fatalf("op %q not done; ops:\n%s", op, strings.Join(ops, "\n"))
		}
		return i
	}
	before := func(x, y string) {
		t.Helper()
		if idx(x) > idx(y) {
			t.Errorf("%q came after %q", x, y)
		}
	}
	idleGrant := QueueGrantPolicyName(a.QueueARN("us-east-1", PoolQueueName("org/idle")))
	fleetGrant := QueueGrantPolicyName(a.QueueARN("us-east-1", RunQueueName("run1")))
	before("SQS:DeleteQueue "+PoolQueueName("org/idle"), "IAM:DeleteRolePolicy "+PoolWorkerRole+"/"+idleGrant)
	before("SQS:DeleteQueue "+RunQueueName("run1"), "IAM:DeleteRolePolicy "+FleetWorkerRole+"/"+fleetGrant)

	// Role teardown: out of the profile, profile deleted, inline policies
	// deleted, managed policies detached, then the role.
	for _, role := range []string{FleetWorkerRole, realRun} {
		before("IAM:RemoveRoleFromInstanceProfile "+role+" "+role, "IAM:DeleteInstanceProfile "+role)
		before("IAM:DeleteInstanceProfile "+role, "IAM:DeleteRole "+role)
		before("IAM:DeleteRolePolicy "+role+"/spored-baseline-policy", "IAM:DetachRolePolicy "+role+" "+ssmPolicy)
		before("IAM:DeleteRolePolicy "+role+"/spawn-scoped-policy", "IAM:DeleteRole "+role)
		before("IAM:DetachRolePolicy "+role+" "+sporedPolicy, "IAM:DeleteRole "+role)
		if a.HasRole(role) || a.HasProfile(role) {
			t.Errorf("%s or its profile survived", role)
		}
	}
	for _, op := range ops {
		if strings.Contains(op, "UNMODELLED") || strings.Contains(op, "DeletePolicy ") {
			t.Errorf("unexpected call %q: spawn's managed policies are only detached", op)
		}
	}

	// The busy pool and the role its worker uses are untouched; the idle
	// pool's and the gone queue's grants went.
	if !a.HasQueue("us-east-1", PoolQueueName("org/busy")) || !a.HasRole(PoolWorkerRole) || !a.HasProfile(PoolWorkerRole) {
		t.Error("the busy pool's queue, role or profile was deleted")
	}
	busyGrant := QueueGrantPolicyName(a.QueueARN("us-east-1", PoolQueueName("org/busy")))
	if got, want := a.InlinePolicies(PoolWorkerRole), []string{busyGrant, "spawn-scoped-policy", "spored-baseline-policy"}; !slices.Equal(got, want) {
		t.Errorf("calque-pool-worker keeps %v, want %v", got, want)
	}
	if got := outcome(t, res, TypeRolePolicy, busyGrant); got.Outcome != footprint.OutcomeSkipped && got.Outcome != footprint.OutcomeRefused {
		t.Errorf("busy grant: %s", got.Outcome)
	}
	for _, typ := range []string{TypeQueue, TypeRole, TypeInstanceProfile, TypeInstance} {
		for _, a := range res.Actions {
			if a.Type == typ && (a.Name == PoolQueueName("org/busy") || a.Name == PoolWorkerRole || a.Name == "i-0b05") && a.Outcome != footprint.OutcomeRefused && a.Outcome != footprint.OutcomeSkipped {
				t.Errorf("%s %s, in use or held by what is: %s, want refused or skipped", typ, a.Name, a.Outcome)
			}
		}
	}

	// The service role and its profile are kept by the guard (a role
	// behind a kept profile is skipped).
	if got := outcome(t, res, TypeInstanceProfile, serviceRun).Outcome; got != footprint.OutcomeKept || !a.HasProfile(serviceRun) {
		t.Errorf("profile %s: %s", serviceRun, got)
	}
	if got := outcome(t, res, TypeRole, serviceRun).Outcome; (got != footprint.OutcomeKept && got != footprint.OutcomeSkipped) || !a.HasRole(serviceRun) {
		t.Errorf("role %s: %s", serviceRun, got)
	}
	// The legacy role, with calque's name but not calque's tag, is not in
	// the plan at all (calque#230): no action, and nothing touched it.
	for _, act := range res.Actions {
		if act.Name == legacyRun {
			t.Errorf("an action for legacy %s %s: %s", act.Type, act.Name, act.Outcome)
		}
	}
	if !a.HasRole(legacyRun) || !a.HasProfile(legacyRun) || len(a.InlinePolicies(legacyRun)) != 2 {
		t.Errorf("legacy role: role %v profile %v inline %v; want all untouched", a.HasRole(legacyRun), a.HasProfile(legacyRun), a.InlinePolicies(legacyRun))
	}
	for _, op := range ops {
		if strings.Contains(op, legacyRun) {
			t.Errorf("a call on the legacy role: %q", op)
		}
	}

	// The unused SG: the EFS group's reference and its own rule revoked
	// first, then deleted. The EFS group itself stays.
	before("EC2:RevokeSecurityGroupIngress sg-0ef5 sg-0bbb", "EC2:DeleteSecurityGroup sg-0bbb")
	before("EC2:RevokeSecurityGroupIngress sg-0bbb sg-0bbb", "EC2:DeleteSecurityGroup sg-0bbb")
	if !a.HasGroup("us-east-1", "sg-0ef5") || !slices.Equal(a.Rules("us-east-1", "sg-0ef5"), []string{"ingress:sg-0ef5"}) || a.HasGroup("us-east-1", "sg-0bbb") {
		t.Errorf("security groups after reap: efs %v rules %v, bbb %v", a.HasGroup("us-east-1", "sg-0ef5"), a.Rules("us-east-1", "sg-0ef5"), a.HasGroup("us-east-1", "sg-0bbb"))
	}
	if !a.HasGroup("us-east-1", "sg-0aaa") {
		t.Error("the SG with an ENI was deleted")
	}

	// AMIs, results and fresh staging are kept; old staging is gone.
	if got := outcome(t, res, TypeImage, "ami-0123").Outcome; got != footprint.OutcomeKept {
		t.Errorf("AMI: %s", got)
	}
	if a.HasObject("b", "runs/r1/artifacts/warmd") || !a.HasObject("b", "runs/r1/results/0000000001.json") || !a.HasObject("b", "fleet/r2/manifest.json") {
		t.Error("wrong S3 objects deleted")
	}
	if !a.HasObject("b", "runs/someone-else/notes.txt") {
		t.Error("an untagged object under runs/ was deleted")
	}
}

func TestReapRechecksLiveState(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a)
	// After the plan: someone queues work on the idle pool, and the real-run
	// role is re-tagged as the live service's.
	a.SetQueueBacklog("us-east-1", PoolQueueName("org/idle"), 5)
	svc := calqueTags("bucket:b")
	svc[tags.Role] = tags.RoleService
	a.SetRoleTags(realRun, svc)
	res := execute(t, a, fp, c, footprint.ModeReap)

	// The re-check's refusal (ErrActive in a RefusalError) is a refusal,
	// with the deleter's reason, not a failure (libs#99).
	q := outcome(t, res, TypeQueue, PoolQueueName("org/idle"))
	if q.Outcome != footprint.OutcomeRefused || q.Reason != "at the re-check: in use: 5 message(s) queued or in flight" || q.Err != nil ||
		!a.HasQueue("us-east-1", PoolQueueName("org/idle")) {
		t.Errorf("busy-again queue: %s %q %v", q.Outcome, q.Reason, q.Err)
	}
	g := outcome(t, res, TypeRolePolicy, QueueGrantPolicyName(a.QueueARN("us-east-1", PoolQueueName("org/idle"))))
	if g.Outcome != footprint.OutcomeSkipped {
		t.Errorf("its grant: %s, want skipped", g.Outcome)
	}
	r := outcome(t, res, TypeRole, realRun)
	if r.Outcome != footprint.OutcomeRefused || !a.HasRole(realRun) {
		t.Errorf("re-tagged role=service: %s (%s)", r.Outcome, r.Reason)
	}
}

// The re-check refuses what it finds in use with a *footprint.RefusalError
// that wraps ErrActive, its reason starting "in use: " (libs#99).
func TestRecheckRefusalIsARefusalError(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a)
	d := NewDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	for _, r := range []footprint.Resource{
		find(t, fp, TypeQueue, PoolQueueName("org/busy")),
		find(t, fp, TypeRole, PoolWorkerRole),
		find(t, fp, TypeInstanceProfile, PoolWorkerRole),
		find(t, fp, TypeObject, "fleet/r2/manifest.json"),
	} {
		_, err := d.Describe(context.Background(), r)
		var re *footprint.RefusalError
		if !errors.As(err, &re) || !errors.Is(err, ErrActive) || !strings.HasPrefix(re.Reason, footprint.ReasonInUse+": ") {
			t.Errorf("%s %s: re-check returned %v; want a RefusalError wrapping ErrActive, reason %q...", r.Type, r.Name, err, footprint.ReasonInUse+": ")
		}
	}
}

// deniedEC2 refuses DescribeInstances, as EC2 does in a region an SCP denies.
type deniedEC2 struct{ EC2API }

func (deniedEC2) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return nil, &awstest.APIError{Code: "UnauthorizedOperation", Message: "not authorized to perform: ec2:DescribeInstances"}
}

// A re-check that cannot read whether an instance uses a role or profile
// fails the step (and the teardown), rather than refusing it as in use: a
// denied region must not pass for one where calque is busy (as spawn#1735).
// Nothing is deleted either way.
func TestRecheckThatCannotReadFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regions []string
		want    string
	}{
		{"denied region", []string{"us-east-1", "us-west-2"}, "could not check us-west-2 for instances using it"},
		{"no regions", nil, "no regions to check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := seed()
			fp, c := inventory(t, a)
			ec2For := c.EC2
			c.EC2 = func(region string) (EC2API, error) {
				api, err := ec2For(region)
				if region == "us-west-2" {
					return deniedEC2{api}, err
				}
				return api, err
			}
			plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
			if err != nil {
				t.Fatal(err)
			}
			d := NewDeleter(c, DeleterOptions{Regions: tc.regions, Now: func() time.Time { return now }})
			res, err := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
			if err == nil {
				t.Error("Execute reported no failure")
			}
			prof := outcome(t, res, TypeInstanceProfile, realRun)
			if prof.Outcome != footprint.OutcomeFailed || errors.Is(prof.Err, ErrActive) || prof.Err == nil || !strings.Contains(prof.Err.Error(), tc.want) {
				t.Errorf("unused profile: %s %q %v; want failed, %q, not ErrActive", prof.Outcome, prof.Reason, prof.Err, tc.want)
			}
			if got := outcome(t, res, TypeRole, realRun).Outcome; got != footprint.OutcomeSkipped {
				t.Errorf("its role: %s, want skipped", got)
			}
			if !a.HasRole(realRun) || !a.HasProfile(realRun) || !a.HasRole(FleetWorkerRole) {
				t.Error("a role or profile was deleted though its re-check could not read")
			}
			// Everything else idle still goes.
			if a.HasQueue("us-east-1", PoolQueueName("org/idle")) || a.HasGroup("us-east-1", "sg-0bbb") || a.HasObject("b", "runs/r1/artifacts/warmd") {
				t.Error("idle litter whose re-check could read was not deleted")
			}
		})
	}
}

// A plan is a snapshot. What it classed active is refused as planned, unread,
// even once it has gone idle; a fresh footprint then classes it litter, and
// teardown deletes it.
func TestStalePlanKeepsWhatItClassedActive(t *testing.T) {
	a := seed()
	idle := PoolQueueName("org/idle")
	a.SetQueueBacklog("us-east-1", idle, 5)
	stale, c := inventory(t, a)
	wantClass(t, find(t, stale, TypeQueue, idle), footprint.ClassActive, false)
	a.SetQueueBacklog("us-east-1", idle, 0) // drained after the plan

	res := execute(t, a, stale, c, footprint.ModeReap)
	if q := outcome(t, res, TypeQueue, idle); q.Outcome != footprint.OutcomeRefused || !strings.HasPrefix(q.Reason, footprint.ReasonInUse) {
		t.Errorf("queue the plan classed active: %s %q; want refused, in use", q.Outcome, q.Reason)
	}
	if !a.HasQueue("us-east-1", idle) {
		t.Fatal("the stale plan deleted a queue it classed active")
	}

	fresh, _ := inventory(t, a)
	wantClass(t, find(t, fresh, TypeQueue, idle), footprint.ClassLitter, true)
	res = execute(t, a, fresh, c, footprint.ModeReap)
	if got := outcome(t, res, TypeQueue, idle).Outcome; got != footprint.OutcomeDeleted || a.HasQueue("us-east-1", idle) {
		t.Errorf("idle queue on a fresh plan: %s", got)
	}
}

// NewAccountDeleter is what spawn's reaper reaps calque with (spawn#1657,
// calque#229): an inventory with no buckets, and Clients with no S3. It
// deletes what NewDeleter deletes, in the same order, and makes no S3 call.
func TestAccountDeleterReapsWithoutS3(t *testing.T) {
	a := seed()
	c := ClientsFromConfig(a.Config())
	fp, err := Inventory(context.Background(), c, Options{
		Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	c.S3 = nil // the reaper builds no S3 client
	plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
	if err != nil {
		t.Fatal(err)
	}
	d := NewAccountDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	if _, ok := d[TypeObject]; ok {
		t.Fatal("NewAccountDeleter has an S3 object deleter")
	}
	res, err := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, op := range a.Ops() {
		if strings.HasPrefix(op, "S3:") {
			t.Errorf("an S3 call: %q", op)
		}
	}
	for _, want := range []struct{ typ, name string }{
		{TypeQueue, PoolQueueName("org/idle")}, {TypeQueue, RunQueueName("run1")},
		{TypeRole, FleetWorkerRole}, {TypeRole, realRun}, {TypeInstanceProfile, realRun}, {TypeSecurityGroup, NFSSecurityGroupName},
	} {
		found := false
		for _, act := range res.Actions {
			if act.Type == want.typ && act.Name == want.name && act.Outcome == footprint.OutcomeDeleted {
				found = true
			}
		}
		if !found {
			t.Errorf("%s %s was not deleted", want.typ, want.name)
		}
	}
	if !a.HasQueue("us-east-1", PoolQueueName("org/busy")) || !a.HasRole(PoolWorkerRole) || !a.HasGroup("us-east-1", "sg-0aaa") {
		t.Error("what is in use was deleted")
	}
	if !a.HasObject("b", "runs/r1/artifacts/warmd") {
		t.Error("an S3 object was deleted")
	}
}

// A plan row NewAccountDeleter has no deleter for (an S3 object, from a
// footprint that named a bucket) fails, and nothing is deleted for it.
func TestAccountDeleterFailsAnObjectRow(t *testing.T) {
	a := seed()
	fp, c := inventory(t, a) // names bucket b
	c.S3 = nil
	plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
	if err != nil {
		t.Fatal(err)
	}
	d := NewAccountDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	res, err := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
	if err == nil {
		t.Error("Execute reported no failure for the object rows")
	}
	obj := outcome(t, res, TypeObject, "runs/r1/artifacts/warmd")
	if obj.Outcome != footprint.OutcomeFailed || obj.Err == nil || !strings.Contains(obj.Err.Error(), "no deleter for resource type") {
		t.Errorf("object row: %s %v; want failed, no deleter", obj.Outcome, obj.Err)
	}
	if !a.HasObject("b", "runs/r1/artifacts/warmd") {
		t.Error("the object was deleted")
	}
	for _, op := range a.Ops() {
		if strings.HasPrefix(op, "S3:") {
			t.Errorf("an S3 call: %q", op)
		}
	}
}

// afterDescribe runs then after each Describe of the named resource
// succeeds: what changes in the account between the re-check and the
// delete.
type afterDescribe struct {
	footprint.Deleter
	typ, name string
	then      func()
}

func (w afterDescribe) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	live, err := w.Deleter.Describe(ctx, r)
	if err == nil && r.Type == w.typ && r.Name == w.name {
		w.then()
	}
	return live, err
}

// Each deleter reads its resource again right before the first change it
// makes, as its Describe did (calque#229, spawn#1743's rule): what started
// using it since the re-check is refused at the delete, with nothing
// changed for it. Without the second read each of these is deleted.
func TestDeleteRereadsRightBeforeTheDelete(t *testing.T) {
	e1 := "us-east-1"
	for _, tc := range []struct {
		name, typ, res string
		setup          func(a *awstest.Account) // before the inventory
		change         func(a *awstest.Account)
		reason         string
		present        func(a *awstest.Account) bool
		forbidden      string // no op may start with this
	}{{
		name: "a message on the queue", typ: TypeQueue, res: PoolQueueName("org/idle"),
		change: func(a *awstest.Account) { a.SetQueueBacklog(e1, PoolQueueName("org/idle"), 3) },
		reason: "at the delete: in use: 3 message(s) queued or in flight",
		present: func(a *awstest.Account) bool {
			return a.HasQueue(e1, PoolQueueName("org/idle"))
		},
		forbidden: "SQS:DeleteQueue " + PoolQueueName("org/idle"),
	}, {
		name: "a worker on the queue", typ: TypeQueue, res: RunQueueName("run1"),
		change: func(a *awstest.Account) {
			a.AddInstance(e1, "i-0new", "pending", map[string]string{tags.ManagedBy: "calque", managedTag: "true", fleetRunTag: "run1"}, "")
		},
		reason: "at the delete: in use: 1 live worker(s): i-0new",
		present: func(a *awstest.Account) bool {
			return a.HasQueue(e1, RunQueueName("run1"))
		},
		forbidden: "SQS:DeleteQueue " + RunQueueName("run1"),
	}, {
		name: "an instance launched with the profile", typ: TypeInstanceProfile, res: realRun,
		change: func(a *awstest.Account) { a.AddInstance("us-west-2", "i-0new", "pending", nil, a.ProfileARN(realRun)) },
		reason: "at the delete: in use: used by i-0new",
		present: func(a *awstest.Account) bool {
			return a.HasProfile(realRun)
		},
		forbidden: "IAM:",
	}, {
		// Its own profile is deleted before it; a profile someone else put
		// it in is not, and an instance launched with that one keeps it.
		name: "an instance launched with another profile holding the role", typ: TypeRole, res: FleetWorkerRole,
		setup: func(a *awstest.Account) { a.AddProfile("lab-profile", nil, old, FleetWorkerRole) },
		change: func(a *awstest.Account) {
			a.AddInstance(e1, "i-0new", "running", nil, a.ProfileARN("lab-profile"))
		},
		reason: "at the delete: in use: used through instance profile lab-profile by i-0new",
		present: func(a *awstest.Account) bool {
			return a.HasRole(FleetWorkerRole) && a.HasProfile("lab-profile") &&
				slices.Equal(a.InlinePolicies(FleetWorkerRole), []string{"spawn-scoped-policy", "spored-baseline-policy"})
		},
		forbidden: "IAM:DeleteRole " + FleetWorkerRole,
	}, {
		name: "a network interface in the group", typ: TypeSecurityGroup, res: NFSSecurityGroupName,
		change: func(a *awstest.Account) { a.AddENI(e1, "eni-0new", "sg-0bbb") },
		reason: "at the delete: in use: used by network interface(s) eni-0new",
		present: func(a *awstest.Account) bool {
			return a.HasGroup(e1, "sg-0bbb") && slices.Contains(a.Rules(e1, "sg-0ef5"), "ingress:sg-0bbb")
		},
		forbidden: "EC2:",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			a := seed()
			if tc.setup != nil {
				tc.setup(a)
			}
			fp, c := inventory(t, a)
			plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
			if err != nil {
				t.Fatal(err)
			}
			d := NewAccountDeleter(c, DeleterOptions{Regions: []string{e1, "us-west-2"}, Now: func() time.Time { return now }})
			changed := false
			d[tc.typ] = afterDescribe{Deleter: d[tc.typ], typ: tc.typ, name: tc.res, then: func() {
				if !changed {
					changed = true
					tc.change(a)
				}
			}}
			res, _ := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, localLease(t))
			if !changed {
				t.Fatal("the resource was never described")
			}
			var got *footprint.Action
			for i, act := range res.Actions {
				if act.Type == tc.typ && act.Name == tc.res && (tc.typ != TypeSecurityGroup || strings.HasSuffix(act.ARN, "sg-0bbb")) {
					got = &res.Actions[i]
				}
			}
			if got == nil {
				t.Fatalf("no action for %s %s", tc.typ, tc.res)
			}
			if got.Outcome != footprint.OutcomeRefused || got.Reason != tc.reason || got.Err != nil {
				t.Errorf("%s %s: %s %q %v; want refused %q", tc.typ, tc.res, got.Outcome, got.Reason, got.Err, tc.reason)
			}
			if !tc.present(a) {
				t.Error("it was deleted, or partly taken apart")
			}
			for _, op := range a.Ops() {
				if strings.HasPrefix(op, tc.forbidden) && (tc.forbidden != "IAM:" || strings.Contains(op, realRun)) &&
					(tc.forbidden != "EC2:" || strings.Contains(op, "sg-0bbb")) {
					t.Errorf("a change after the refusal: %q", op)
				}
			}
		})
	}
}

// TestTeardownToleratesSpawnsLegacyTagsOnCalqueRoles (calque#264): a
// real-run role and profile made before spawn#1806 still carry spawn's
// legacy ownership tags beside managed-by=calque, until calque next reuses
// them and removes those tags (calquetags.EnsureRoleTags). One calque never
// reuses again keeps them, and is still calque's: the footprint classes it
// tagged and deletable, and reap deletes it without writing a tag, in report
// mode or reap mode. The rule is libs' footprint.Deletable (v0.62.0), which
// keys on managed-by alone; a libs release whose Deletable also refuses what
// another tool claims (spore-host/libs#87, step 4) turns this test red.
func TestTeardownToleratesSpawnsLegacyTagsOnCalqueRoles(t *testing.T) {
	a := seed()
	dual := RealRunRolePrefix + "00000000000000bb"
	tg := calqueTags("bucket:old")
	tg["spawn:managed"], tg["spawn:created-by"] = "true", "spawn"
	tg["spawn:created-at"], tg["spawn:created"] = "2026-11-01T10:00:00Z", "2026-11-01T10:00:00Z"
	a.AddRole(dual, tg, old, nil, ssmPolicy, sporedPolicy)

	fp, c := inventory(t, a)
	for _, typ := range []string{TypeRole, TypeInstanceProfile} {
		if r := find(t, fp, typ, dual); r.Ownership != footprint.OwnershipTagged || !r.Deletable || r.Class != footprint.ClassLitter {
			t.Errorf("%s %s: ownership %s class %s deletable %v (%s); want tagged litter, deletable", typ, dual, r.Ownership, r.Class, r.Deletable, r.Reason)
		}
	}
	res := execute(t, a, fp, c, footprint.ModeReap)
	for _, typ := range []string{TypeRole, TypeInstanceProfile} {
		if got := outcome(t, res, typ, dual).Outcome; got != footprint.OutcomeDeleted {
			t.Errorf("%s %s: %s, want deleted", typ, dual, got)
		}
	}
	if a.HasRole(dual) || a.HasProfile(dual) {
		t.Errorf("%s or its profile survived", dual)
	}
	for _, op := range a.Ops() {
		if strings.Contains(op, "Tag") {
			t.Errorf("teardown wrote a tag: %q", op)
		}
	}
}
