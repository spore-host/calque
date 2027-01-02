package calquefootprint

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/permission"

	"github.com/spore-host/calque/internal/awstest"
)

// call is one call the fake account saw.
type call struct {
	service, region, op string
	input               any
}

// recorder is an awstest.Account Hook that records every call, and fails
// the ones deny names (by operation) with deny's error.
type recorder struct {
	mu    sync.Mutex
	calls []call
	deny  map[string]error
}

func (r *recorder) hook(service, region, op string, input any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call{service, region, op, input})
	return r.deny[op]
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
}

func (r *recorder) seen() []call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]call(nil), r.calls...)
}

func denied(op string) error {
	return &awstest.APIError{Code: "AccessDenied", Message: "User is not authorized to perform: " + op}
}

// probeWorld is seed() with a recorder, its inventory (no buckets), and the
// report-mode run of its plan that a caller makes before it probes.
func probeWorld(t *testing.T) (*awstest.Account, *recorder, footprint.ByType, *footprint.Plan, *footprint.Result) {
	t.Helper()
	a := seed()
	rec := &recorder{}
	a.Hook = rec.hook
	c := ClientsFromConfig(a.Config())
	fp, err := Inventory(context.Background(), c, Options{Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := footprint.NewPlan(Tool, Patterns(), fp.Report.Resources)
	if err != nil {
		t.Fatal(err)
	}
	d := NewAccountDeleter(c, DeleterOptions{Regions: []string{"us-east-1", "us-west-2"}, Now: func() time.Time { return now }})
	report, err := footprint.Execute(context.Background(), plan, footprint.ModeReport, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec.reset()
	return a, rec, d, plan, report
}

// wouldDelete is the plan's steps of typ that the report run would delete.
func wouldDelete(plan *footprint.Plan, report *footprint.Result, typ string) []footprint.Resource {
	var out []footprint.Resource
	for i, a := range report.Actions {
		if a.Outcome == footprint.OutcomeWouldDelete && a.Type == typ {
			out = append(out, plan.Steps[i].Resource)
		}
	}
	return out
}

// probedNames are the names each IAM write and EC2 revoke or delete was sent
// for, and whether every EC2 one had DryRun set.
func probedNames(t *testing.T, calls []call) (names []string, dryRun bool) {
	t.Helper()
	dryRun = true
	for _, c := range calls {
		switch in := c.input.(type) {
		case *iam.DeleteRoleInput:
			names = append(names, aws.ToString(in.RoleName))
		case *iam.DeleteRolePolicyInput:
			names = append(names, aws.ToString(in.RoleName), aws.ToString(in.PolicyName))
		case *iam.DetachRolePolicyInput:
			arn := aws.ToString(in.PolicyArn)
			names = append(names, aws.ToString(in.RoleName), arn[strings.LastIndex(arn, "/")+1:])
		case *iam.RemoveRoleFromInstanceProfileInput:
			names = append(names, aws.ToString(in.InstanceProfileName), aws.ToString(in.RoleName))
		case *iam.DeleteInstanceProfileInput:
			names = append(names, aws.ToString(in.InstanceProfileName))
		case *iam.ListRolePoliciesInput:
			names = append(names, aws.ToString(in.RoleName))
		case *iam.ListAttachedRolePoliciesInput:
			names = append(names, aws.ToString(in.RoleName))
		case *iam.GetInstanceProfileInput:
			names = append(names, aws.ToString(in.InstanceProfileName))
		case *ec2.RevokeSecurityGroupIngressInput:
			dryRun = dryRun && aws.ToBool(in.DryRun)
		case *ec2.RevokeSecurityGroupEgressInput:
			dryRun = dryRun && aws.ToBool(in.DryRun)
		case *ec2.DeleteSecurityGroupInput:
			dryRun = dryRun && aws.ToBool(in.DryRun)
		}
	}
	return names, dryRun
}

// Every deleter the plan's would-delete steps need probes clean, by names
// that cannot exist or by DryRun, and the account is unchanged.
func TestProbesAllowedChangeNothing(t *testing.T) {
	a, rec, d, plan, report := probeWorld(t)
	before := a.Ops()
	probed := 0
	for _, typ := range []string{TypeRole, TypeInstanceProfile, TypeRolePolicy, TypeSecurityGroup} {
		rows := wouldDelete(plan, report, typ)
		if len(rows) == 0 {
			t.Fatalf("seed has no %s to delete", typ)
		}
		for _, r := range rows {
			rec.reset()
			if err := d.CanDelete(context.Background(), r); err != nil {
				t.Errorf("CanDelete(%s %s) = %v, want nil", r.Type, r.Name, err)
			}
			probed++
			calls := rec.seen()
			if len(calls) == 0 {
				t.Errorf("CanDelete(%s %s) made no call", r.Type, r.Name)
			}
			names, dry := probedNames(t, calls)
			for _, n := range names {
				if !permission.IsProbeName(n) {
					t.Errorf("CanDelete(%s %s) sent the name %q, not a probe name", r.Type, r.Name, n)
				}
				if typ != TypeRolePolicy && !strings.HasPrefix(n, "calque-") && !strings.HasPrefix(n, QueueGrantPrefix) {
					t.Errorf("probe name %q is outside calque's namespace", n)
				}
			}
			if !dry {
				t.Errorf("CanDelete(%s %s) sent an EC2 write without DryRun", r.Type, r.Name)
			}
		}
	}
	if got := a.Ops(); !reflect.DeepEqual(got, before) {
		t.Errorf("the probes changed the account: %v", got[len(before):])
	}
	if probed < 5 {
		t.Errorf("probed %d resources, want the seed's roles, profile, grants and group", probed)
	}
}

// Each call a Delete makes, refused by IAM, refuses the probe: an error
// wrapping permission.ErrDenied that names the action.
func TestProbeDeniedIsRefused(t *testing.T) {
	for _, c := range []struct {
		typ, op, action string
	}{
		{TypeRole, "GetInstanceProfile", "iam:GetInstanceProfile"},
		{TypeRole, "RemoveRoleFromInstanceProfile", "iam:RemoveRoleFromInstanceProfile"},
		{TypeRole, "DeleteInstanceProfile", "iam:DeleteInstanceProfile"},
		{TypeRole, "ListRolePolicies", "iam:ListRolePolicies"},
		{TypeRole, "DeleteRolePolicy", "iam:DeleteRolePolicy"},
		{TypeRole, "ListAttachedRolePolicies", "iam:ListAttachedRolePolicies"},
		{TypeRole, "DetachRolePolicy", "iam:DetachRolePolicy"},
		{TypeRole, "DeleteRole", "iam:DeleteRole"},
		{TypeInstanceProfile, "RemoveRoleFromInstanceProfile", "iam:RemoveRoleFromInstanceProfile"},
		{TypeInstanceProfile, "DeleteInstanceProfile", "iam:DeleteInstanceProfile"},
		{TypeRolePolicy, "DeleteRolePolicy", "iam:DeleteRolePolicy"},
		{TypeSecurityGroup, "DescribeSecurityGroups", "ec2:DescribeSecurityGroups"},
		{TypeSecurityGroup, "DescribeSecurityGroupRules", "ec2:DescribeSecurityGroupRules"},
		{TypeSecurityGroup, "RevokeSecurityGroupIngress", "ec2:RevokeSecurityGroupIngress"},
		{TypeSecurityGroup, "DeleteSecurityGroup", "ec2:DeleteSecurityGroup"},
	} {
		t.Run(c.typ+"/"+c.op, func(t *testing.T) {
			_, rec, d, plan, report := probeWorld(t)
			rec.deny = map[string]error{c.op: denied(c.action)}
			if c.op == "DescribeSecurityGroups" || c.op == "DescribeSecurityGroupRules" {
				rec.deny[c.op] = &awstest.APIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}
			}
			rows := wouldDelete(plan, report, c.typ)
			if c.typ == TypeSecurityGroup {
				// sg-0bbb: the group an EFS group's rule references, so
				// the probe sends a revoke.
				rows = slices.DeleteFunc(rows, func(r footprint.Resource) bool { return groupID(r.ARN) != "sg-0bbb" })
			}
			if len(rows) == 0 {
				t.Fatalf("no %s to probe", c.typ)
			}
			err := d.CanDelete(context.Background(), rows[0])
			if !permission.Denied(err) {
				t.Fatalf("CanDelete with %s denied = %v, want permission.ErrDenied", c.op, err)
			}
			if !strings.Contains(err.Error(), c.action) {
				t.Errorf("error %q does not name %s", err, c.action)
			}
		})
	}
}

// An answer that is neither allowed nor refused (a throttle) cannot be
// told: an error, and not a refusal.
func TestProbeCannotTell(t *testing.T) {
	_, rec, d, plan, report := probeWorld(t)
	rec.deny = map[string]error{"DeleteRole": &awstest.APIError{Code: "Throttling", Message: "Rate exceeded"}}
	err := d.CanDelete(context.Background(), wouldDelete(plan, report, TypeRole)[0])
	if err == nil || permission.Denied(err) {
		t.Fatalf("CanDelete with a throttled probe = %v, want cannot tell", err)
	}
}

// What cannot be probed, and what teardown never deletes, is never
// reported as allowed: a caller that probes never claims a plan that would
// delete one.
func TestCanDeleteRefusesWhatItCannotProbe(t *testing.T) {
	_, rec, d, plan, _ := probeWorld(t)
	byType := map[string]footprint.Resource{}
	for _, s := range plan.Steps {
		byType[s.Resource.Type] = s.Resource
	}
	byType[TypeSnapshot] = footprint.Resource{Type: TypeSnapshot, Name: "snap-0123", Region: "us-west-2"}
	nd := NewDeleter(ClientsFromConfig(seed().Config()), DeleterOptions{Regions: []string{"us-east-1"}})
	for typ, want := range map[string]error{
		TypeQueue: footprint.ErrNoProbeVouched, TypeInstance: errNotTeardown, TypeImage: errNotTeardown, TypeSnapshot: errNotTeardown,
	} {
		r, ok := byType[typ]
		if !ok {
			t.Fatalf("no %s step in the plan", typ)
		}
		if err := d.CanDelete(context.Background(), r); !errors.Is(err, want) {
			t.Errorf("CanDelete(%s) = %v, want %v", typ, err, want)
		}
	}
	obj := footprint.Resource{Type: TypeObject, ARN: "arn:aws:s3:::b/runs/r1/artifacts/warmd", Name: "runs/r1/artifacts/warmd"}
	if err := nd.CanDelete(context.Background(), obj); !errors.Is(err, footprint.ErrNoProbe) || errors.Is(err, footprint.ErrNoProbeVouched) {
		// S3's DeleteObject succeeds on a key that does not exist: nothing
		// to vouch for (libs#121).
		t.Errorf("CanDelete(S3 object) = %v, want footprint.ErrNoProbe, not vouched", err)
	}
	if err := d.CanDelete(context.Background(), obj); err == nil {
		t.Error("NewAccountDeleter's CanDelete passed an S3 object")
	}
	for _, c := range rec.seen() {
		if c.service == "SQS" || c.service == "S3" {
			t.Errorf("CanDelete called %s %s", c.service, c.op)
		}
	}
}

// A row whose name is not calque's is refused before any call: a probe name
// is built from the real name, and only calque's namespace is probed.
func TestProbeRefusesNamesNotCalques(t *testing.T) {
	_, rec, d, _, _ := probeWorld(t)
	for _, r := range []footprint.Resource{
		{Type: TypeRole, Name: "lab-role", ARN: "arn:aws:iam::" + acct + ":role/lab-role", Region: RegionGlobal},
		{Type: TypeInstanceProfile, Name: "lab-role", ARN: "arn:aws:iam::" + acct + ":instance-profile/lab-role", Region: RegionGlobal},
		{Type: TypeRolePolicy, Name: "q-1", ARN: InlinePolicyID("lab-role", "q-1"), Region: RegionGlobal},
		{Type: TypeRole, Name: realRun, ARN: "not-an-arn", Region: RegionGlobal},
	} {
		if err := d.CanDelete(context.Background(), r); err == nil {
			t.Errorf("CanDelete(%s %s) passed", r.Type, r.ARN)
		}
	}
	if calls := rec.seen(); len(calls) > 0 {
		t.Errorf("refused names still made %d call(s): %v", len(calls), calls[0].op)
	}
}

// ResumeInventory reports what Inventory does for everything teardown acts
// on, and nothing for AMIs, snapshots or S3; what is not calque's is a Note,
// not a warning.
func TestResumeInventoryMatchesInventory(t *testing.T) {
	a := seed()
	c := ClientsFromConfig(a.Config())
	o := Options{Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true}
	full, err := Inventory(context.Background(), c, o, now)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ResumeInventory(context.Background(), c, o, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]footprint.Resource{}
	for _, r := range res.Report.Resources {
		got[r.ARN] = r
		if r.Type == TypeImage || r.Type == TypeSnapshot || r.Type == TypeObject {
			t.Errorf("ResumeInventory reports %s %s", r.Type, r.Name)
		}
	}
	n := 0
	for _, want := range full.Report.Resources {
		if want.Type == TypeImage || want.Type == TypeSnapshot || want.Type == TypeObject {
			continue
		}
		n++
		r, ok := got[want.ARN]
		if !ok {
			t.Errorf("ResumeInventory misses %s %s", want.Type, want.Name)
			continue
		}
		if r.Class != want.Class || r.Deletable != want.Deletable || r.Ownership != want.Ownership || !slices.Equal(r.DependsOn, want.DependsOn) {
			t.Errorf("%s %s: resume %s/%v/%s %v, inventory %s/%v/%s %v", want.Type, want.Name,
				r.Class, r.Deletable, r.Ownership, r.DependsOn, want.Class, want.Deletable, want.Ownership, want.DependsOn)
		}
	}
	if n != len(res.Report.Resources) {
		t.Errorf("ResumeInventory reports %d rows, Inventory %d of the same types", len(res.Report.Resources), n)
	}
	if len(res.Report.Warnings) != 0 {
		t.Errorf("warnings %v, want none", res.Report.Warnings)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), legacyRun) {
		t.Errorf("notes %v do not name the legacy role", res.Notes)
	}
	if !strings.Contains(strings.Join(full.Report.Warnings, "\n"), legacyRun) {
		t.Error("Inventory no longer warns about the legacy role")
	}
	if _, err := ResumeInventory(context.Background(), c, Options{Account: acct, Buckets: []string{"b"}}, now); err == nil {
		t.Error("ResumeInventory accepted buckets")
	}
}

// A listing that fails is a warning, as in Collect: a caller that claims
// nothing over a footprint with warnings claims nothing.
func TestResumeInventoryFailedListingWarns(t *testing.T) {
	a := seed()
	rec := &recorder{deny: map[string]error{"DescribeNetworkInterfaces": &awstest.APIError{Code: "UnauthorizedOperation", Message: "no"}}}
	a.Hook = rec.hook
	fp, err := ResumeInventory(context.Background(), ClientsFromConfig(a.Config()),
		Options{Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fp.Incomplete, "eni:us-east-1") || len(fp.Report.Warnings) == 0 {
		t.Errorf("incomplete %v, warnings %v; want eni:us-east-1 and a warning", fp.Incomplete, fp.Report.Warnings)
	}
}

// barrier is a Hook that holds op in each of n regions until every one of
// them has called it, or wait has passed: concurrent callers pass it at
// once, and one caller after the other each wait out the timeout.
type barrier struct {
	op      string
	n       int
	wait    time.Duration
	mu      sync.Mutex
	arrived map[string]bool
	all     chan struct{}
}

func newBarrier(op string, n int, wait time.Duration) *barrier {
	return &barrier{op: op, n: n, wait: wait, arrived: map[string]bool{}, all: make(chan struct{})}
}

func (b *barrier) hook(_, region, op string, _ any) error {
	if op != b.op {
		return nil
	}
	b.mu.Lock()
	if !b.arrived[region] {
		b.arrived[region] = true
		if len(b.arrived) == b.n {
			close(b.all)
		}
	}
	b.mu.Unlock()
	select {
	case <-b.all:
		return nil
	case <-time.After(b.wait):
		return &awstest.APIError{Code: "RequestLimitExceeded", Message: "barrier: not every region called " + op + " at once"}
	}
}

var fourRegions = []string{"us-east-1", "us-east-2", "us-west-2", "eu-west-1"}

// ResumeInventory reads every region at once.
func TestResumeInventoryReadsRegionsAtOnce(t *testing.T) {
	a := awstest.NewAccount(acct, fourRegions...)
	b := newBarrier("DescribeInstances", len(fourRegions), 5*time.Second)
	a.Hook = b.hook
	fp, err := ResumeInventory(context.Background(), ClientsFromConfig(a.Config()), Options{Account: acct, Regions: fourRegions, AllRegions: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(fp.Incomplete) > 0 {
		t.Errorf("incomplete %v: the regions were not read at once", fp.Incomplete)
	}
}

// With ConcurrentRegions, the re-check of a role reads the regions'
// instances at once, at most that many at a time, and finds the same
// instance using it.
func TestConcurrentRegionsRecheck(t *testing.T) {
	for _, tc := range []struct {
		n      int
		atOnce bool
	}{{4, true}, {8, true}, {0, false}, {1, false}, {3, false}} {
		a := awstest.NewAccount(acct, fourRegions...)
		a.AddRole(realRun, calqueTags("bucket:b"), old, nil)
		a.AddInstance("eu-west-1", "i-0far", "running", nil, a.ProfileARN(realRun))
		wait := 5 * time.Second
		if !tc.atOnce {
			wait = 50 * time.Millisecond
		}
		a.Hook = newBarrier("DescribeInstances", len(fourRegions), wait).hook
		d := NewDeleter(ClientsFromConfig(a.Config()), DeleterOptions{Regions: fourRegions, Now: func() time.Time { return now }, ConcurrentRegions: tc.n})
		_, err := d.Describe(context.Background(), footprint.Resource{Type: TypeRole, Name: realRun, ARN: "arn:aws:iam::" + acct + ":role/" + realRun, Region: RegionGlobal})
		switch {
		case tc.atOnce && !errors.Is(err, ErrActive):
			t.Errorf("ConcurrentRegions=%d: re-check = %v, want in use by i-0far", tc.n, err)
		case tc.atOnce && !strings.Contains(err.Error(), "i-0far"):
			t.Errorf("ConcurrentRegions=%d: re-check %v does not name i-0far", tc.n, err)
		case !tc.atOnce && (err == nil || errors.Is(err, ErrActive)):
			// Fewer than four at a time: the barrier is not met in time,
			// so a region's read fails, and the re-check cannot tell.
			t.Errorf("ConcurrentRegions=%d: re-check = %v, want the barrier's failure", tc.n, err)
		}
	}
}
