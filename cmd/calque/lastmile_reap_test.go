package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/pkg/calquefootprint"
)

// The reap path of calque's last mile (calque#271): what a teardown claimed
// and left is finished, and nothing else is touched.

const ssmPolicy = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"

var (
	lmRealRun = calquefootprint.RealRunRolePrefix + "0123456789abcdef"
	// lmForeign has calque's name and spawn's ownership: a name clash,
	// reported as foreign and never deleted (calque#266).
	lmForeign = calquefootprint.RealRunRolePrefix + "fedcba9876543210"
)

func lmGrantDoc(queueARN string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sqs:ReceiveMessage"],"Resource":[%q]}]}`, queueARN)
}

// lmIAMAccount is what a `calque teardown --mode reap` leaves when it stops
// after its regional deletes: calque's real-run role and the pool worker
// role, each with its instance profile, the worker's grant on a queue already
// deleted; and beside them what is not calque's: a lab role with its
// profile, and an instance profile with calque's name tagged
// spore-host:managed-by=spawn, holding the lab role.
func lmIAMAccount(regions ...string) *awstest.Account {
	if len(regions) == 0 {
		regions = []string{"us-east-1", "us-west-2"}
	}
	a := awstest.NewAccount(fpAcct, regions...)
	old := fpNow.Add(-72 * time.Hour)
	a.AddRole(lmRealRun, fpTags("bucket:b"), old, map[string]string{"spored-baseline-policy": "{}"}, ssmPolicy)
	gone := a.QueueARN("us-east-1", calquefootprint.PoolQueueName("m"))
	a.AddRole(calquefootprint.PoolWorkerRole, fpTags("pool-workers"), old,
		map[string]string{calquefootprint.QueueGrantPolicyName(gone): lmGrantDoc(gone)}, ssmPolicy)
	a.AddRole("lab-role", map[string]string{"owner": "user"}, old, nil)
	a.AddProfile(lmForeign, tags.For(tags.ToolSpawn, "lab", old, ""), old, "lab-role")
	return a
}

func newReapWorld(t *testing.T, a *awstest.Account) *lmWorld {
	t.Helper()
	t.Setenv(lastmile.EnvVar, "reap")
	return &lmWorld{acct: a, dynamo: lifecycletest.New(), dir: t.TempDir()}
}

// seedStaleTeardownBy leaves calque's lease held by owner, an hour stale.
func (w *lmWorld) seedStaleTeardownBy(t *testing.T, owner string) {
	t.Helper()
	lc, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return w.dynamo, nil },
		ControlRegion: defaultLeaseRegion, Owner: owner,
		Now: func() time.Time { return fpNow.Add(-time.Hour) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := lc.Observe(ctx, tags.ToolCalque, lifecycle.ScopeGlobal, false); err != nil {
		t.Fatal(err)
	}
	if _, err := lc.Claim(ctx, tags.ToolCalque, lifecycle.ScopeGlobal, 0); err != nil {
		t.Fatal(err)
	}
}

// leaseItem reads calque's lease item from the fake table.
func (w *lmWorld) leaseItem(t *testing.T) (lifecycle.Item, bool) {
	t.Helper()
	lc, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return w.dynamo, nil },
		ControlRegion: defaultLeaseRegion, Now: func() time.Time { return fpNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	it, ok, err := lc.Get(context.Background(), tags.ToolCalque, lifecycle.ScopeGlobal)
	if err != nil {
		t.Fatal(err)
	}
	return it, ok
}

// wantUntouched fails unless the account and the lease are as seeded: no
// AWS change, and the stale lease still held by owner.
func (w *lmWorld) wantUntouched(t *testing.T, owner string) {
	t.Helper()
	if ops := w.acct.Ops(); len(ops) > 0 {
		t.Errorf("the account changed: %v", ops)
	}
	it, ok := w.leaseItem(t)
	if !ok || it.Lease == nil || it.Lease.Owner != owner || !it.Lease.Heartbeat.Equal(fpNow.Add(-time.Hour)) {
		t.Errorf("lease item %+v (exists %v), want the stale lease of %s as seeded", it.Lease, ok, owner)
	}
	if n := w.noticeList(); len(n) > 0 {
		t.Errorf("a notice with nothing removed: %v", n)
	}
}

// A teardown that stopped with only IAM left (its own, or a backstop's that
// claimed calque's lease) is finished: exactly calque's rows deleted, the
// lease finished, the notice printed, the empty table left, nothing else
// touched.
func TestLastMileReapFinishesTheClaimedResidue(t *testing.T) {
	for _, owner := range []string{"calque-teardown", "spawn-reaper"} {
		t.Run(owner, func(t *testing.T) {
			w := newReapWorld(t, lmIAMAccount())
			w.seedStaleTeardownBy(t, owner)
			tableWrites := func() int {
				return w.dynamo.Calls("DeleteTable") + w.dynamo.Calls("PutItem") + w.dynamo.Calls("CreateTable")
			}
			seeded := tableWrites()
			var code int
			stdout, stderr := captureStdio(t, func() {
				code = realMain([]string{"pool", "list"}, w.env(), w.command(0))
			})
			if code != 0 || stdout != "" || stderr != "" {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			log := w.logText()
			for _, gone := range []string{lmRealRun, calquefootprint.PoolWorkerRole} {
				if w.acct.HasRole(gone) || w.acct.HasProfile(gone) {
					t.Errorf("%s (role or profile) is left:\n%s", gone, log)
				}
			}
			if !w.acct.HasRole("lab-role") || !w.acct.HasProfile("lab-role") || !w.acct.HasProfile(lmForeign) {
				t.Error("what is not calque's was deleted")
			}
			for _, op := range w.acct.Ops() {
				if !strings.HasPrefix(op, "IAM:") || strings.Contains(op, lmForeign) || strings.Contains(op, "lab-role") {
					t.Errorf("unexpected change %q", op)
				}
			}
			if it, ok := w.leaseItem(t); ok {
				t.Errorf("the lease item is left: %+v", it.Lease)
			}
			if !strings.Contains(log, "lease finished") {
				t.Errorf("no lease finish in the log:\n%s", log)
			}
			// The table is empty now; the last mile leaves it.
			if n := tableWrites() - seeded; n != 0 {
				t.Errorf("%d table create/close write(s) reached DynamoDB", n)
			}
			if w.dynamo.Status(lifecycle.TableName) == "" {
				t.Error("the lifecycle table was deleted")
			}
			if !strings.Contains(log, "close table") || !strings.Contains(log, "not taken") {
				t.Errorf("the table close is not reported as not taken:\n%s", log)
			}
			// Five deletes, three names: each role and its profile share one.
			deletes := 0
			for _, op := range w.acct.Ops() {
				if strings.HasPrefix(op, "IAM:DeleteRole ") || strings.HasPrefix(op, "IAM:DeleteInstanceProfile ") ||
					strings.HasPrefix(op, "IAM:DeleteRolePolicy "+calquefootprint.PoolWorkerRole+"/q-") {
					deletes++
				}
			}
			if deletes != 5 {
				t.Errorf("%d deletes of the plan's rows, want 5: %v", deletes, w.acct.Ops())
			}
			n := w.noticeList()
			if len(n) != 1 || !strings.HasPrefix(n[0], "calque: removed 3 unused calque resources") || !strings.Contains(n[0], lmRealRun) ||
				!strings.Contains(n[0], calquefootprint.PoolWorkerRole) || !strings.Contains(n[0], "SPORE_LASTMILE=report") {
				t.Errorf("notice %q, want one naming what was removed", n)
			}
		})
	}
}

// The notice goes to stderr, never stdout.
func TestLastMileReapNoticeOnStderr(t *testing.T) {
	w := newReapWorld(t, lmIAMAccount())
	w.seedStaleTeardown(t)
	env := w.env()
	env.notice = stderrNotice
	stdout, stderr := captureStdio(t, func() { realMain([]string{"pool", "list"}, env, w.command(0)) })
	if stdout != "" || !strings.HasPrefix(stderr, "calque: removed ") || strings.Count(stderr, "\n") != 1 {
		t.Errorf("stdout %q, stderr %q: want one notice line on stderr", stdout, stderr)
	}
}

// A teardown that stopped with a queue left, beside its IAM, is finished:
// a queue's delete cannot be probed, but calque vouches for it
// (footprint.ErrNoProbeVouched: DeleteQueueIfExists confirms every "does not
// exist" against ListQueues, calque#281), and lastmile accepts that when it
// resumes calque's own stale teardown (libs#121). The log names the queue as
// accepted with no probe.
func TestLastMileReapFinishesAQueue(t *testing.T) {
	a := fpAccount()
	w := newReapWorld(t, a)
	w.seedStaleTeardown(t)
	realMain([]string{"pool", "list"}, w.env(), w.command(0))
	log := w.logText()
	if a.HasQueue("us-east-1", calquefootprint.PoolQueueName("m")) {
		t.Errorf("the queue is left:\n%s", log)
	}
	if a.HasRole(lmRealRun) || a.HasProfile(lmRealRun) {
		t.Errorf("%s (role or profile) is left:\n%s", lmRealRun, log)
	}
	if it, ok := w.leaseItem(t); ok {
		t.Errorf("the lease item is left: %+v", it.Lease)
	}
	for _, want := range []string{"accepted with no probe", calquefootprint.PoolQueueName("m"), "lease finished"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
}

// A queue's delete that fails after the claim, because IAM refuses it or
// because SQS answers "does not exist" for a queue ListQueues still lists (a
// queue the caller cannot reach, calque#281), is not counted as deleted: the
// queue is left, and the lease is suspended, not finished, so the teardown
// stays incomplete for `calque teardown` or the backstop.
func TestLastMileReapSuspendsOverAQueueItCannotDelete(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"DeleteQueue denied", &awstest.APIError{Code: "AccessDenied", Message: "not authorized to perform: sqs:DeleteQueue"}, "sqs:DeleteQueue"},
		{"DeleteQueue answers does not exist", &awstest.APIError{Code: "AWS.SimpleQueueService.NonExistentQueue", Message: "The specified queue does not exist."}, "still listed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := fpAccount()
			a.Hook = func(_, _, op string, _ any) error {
				if op == "DeleteQueue" {
					return c.err
				}
				return nil
			}
			w := newReapWorld(t, a)
			w.seedStaleTeardown(t)
			realMain([]string{"pool", "list"}, w.env(), w.command(0))
			log := w.logText()
			if !a.HasQueue("us-east-1", calquefootprint.PoolQueueName("m")) {
				t.Errorf("the queue is gone:\n%s", log)
			}
			it, ok := w.leaseItem(t)
			switch {
			case !ok:
				t.Errorf("the lease was finished over a queue left:\n%s", log)
			case !it.Incomplete || it.Lease != nil:
				t.Errorf("the lease is not suspended: state %s incomplete %v lease %+v:\n%s", it.State, it.Incomplete, it.Lease, log)
			}
			for _, want := range []string{"with no probe", c.want} {
				if !strings.Contains(log, want) {
					t.Errorf("log lacks %q:\n%s", want, log)
				}
			}
		})
	}
}

// A teardown that stopped with calque-nfs-sg left in another region, beside
// its IAM, is finished: the global scope's plan holds the group too
// (AccountWideLease, libs#119), so the lease is finished only once the group
// is deleted; a calque-nfs-sg still in use, and a group not calque's, are
// left.
func TestLastMileReapFinishesARegionalSecurityGroup(t *testing.T) {
	a := lmIAMAccount("us-east-1", "us-west-2")
	a.AddSecurityGroup("us-west-2", "sg-0bbb", calquefootprint.NFSSecurityGroupName, "vpc-2", fpTags("vpc:vpc-2"))
	a.AddSecurityGroup("us-west-2", "sg-0ccc", "lab-sg", "vpc-2", map[string]string{"owner": "user"})
	w := newReapWorld(t, a)
	w.seedStaleTeardown(t)
	realMain([]string{"pool", "list"}, w.env(), w.command(0))
	log := w.logText()
	if a.HasGroup("us-west-2", "sg-0bbb") {
		t.Errorf("calque-nfs-sg is left:\n%s", log)
	}
	if !a.HasGroup("us-west-2", "sg-0ccc") {
		t.Error("a group not calque's was deleted")
	}
	for _, gone := range []string{lmRealRun, calquefootprint.PoolWorkerRole} {
		if a.HasRole(gone) || a.HasProfile(gone) {
			t.Errorf("%s (role or profile) is left:\n%s", gone, log)
		}
	}
	if it, ok := w.leaseItem(t); ok {
		t.Errorf("the lease item is left: %+v", it.Lease)
	}
	if !strings.Contains(log, "lease finished") {
		t.Errorf("no lease finish in the log:\n%s", log)
	}
	for _, op := range a.Ops() {
		if strings.HasPrefix(op, "EC2:") && !strings.Contains(op, "sg-0bbb") {
			t.Errorf("unexpected EC2 change %q", op)
		}
	}
}

// A calque-nfs-sg in use (an ENI holds it) in another region keeps the
// whole lease: nothing is claimed, and nothing changes.
func TestLastMileReapKeepsTheLeaseOverAGroupInUse(t *testing.T) {
	a := lmIAMAccount("us-east-1", "us-west-2")
	a.AddSecurityGroup("us-west-2", "sg-0aaa", calquefootprint.NFSSecurityGroupName, "vpc-1", fpTags("vpc:vpc-1"))
	a.AddENI("us-west-2", "eni-1", "sg-0aaa")
	w := newReapWorld(t, a)
	w.seedStaleTeardown(t)
	realMain([]string{"pool", "list"}, w.env(), w.command(0))
	w.wantUntouched(t, "calque-teardown")
	if log := w.logText(); !strings.Contains(log, "not claimed") || !strings.Contains(log, "sg-0aaa") {
		t.Errorf("the group in use is not why nothing was claimed:\n%s", log)
	}
}

// An IAM delete the caller may not make, a re-check that finds a row in
// use, or a lease write the caller may not make: lastmile claims nothing, and
// nothing in the account or the table changes.
func TestLastMileReapRefusesWhatItCannotFinish(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(w *lmWorld)
		want  string
	}{
		{"DeleteRole denied", func(w *lmWorld) {
			w.acct.Hook = func(_, _, op string, _ any) error {
				if op == "DeleteRole" {
					return &awstest.APIError{Code: "AccessDenied", Message: "not authorized to perform: iam:DeleteRole"}
				}
				return nil
			}
		}, "iam:DeleteRole"},
		{"RemoveRoleFromInstanceProfile denied", func(w *lmWorld) {
			w.acct.Hook = func(_, _, op string, _ any) error {
				if op == "RemoveRoleFromInstanceProfile" {
					return &awstest.APIError{Code: "AccessDenied", Message: "not authorized to perform: iam:RemoveRoleFromInstanceProfile"}
				}
				return nil
			}
		}, "iam:RemoveRoleFromInstanceProfile"},
		{"probe throttled", func(w *lmWorld) {
			w.acct.Hook = func(_, _, op string, _ any) error {
				if op == "DeleteInstanceProfile" {
					return &awstest.APIError{Code: "Throttling", Message: "Rate exceeded"}
				}
				return nil
			}
		}, "cannot tell"},
		{"role in use by an instance the footprint does not see", func(w *lmWorld) {
			w.acct.AddInstance("us-west-2", "i-0lab", "running", nil, w.acct.ProfileARN(lmRealRun))
		}, "i-0lab"},
		// A role with calque's name and another tool's tag is kept, so the
		// teardown would skip what depends on it and release, not finish:
		// lastmile claims nothing either.
		{"a name clash teardown keeps", func(w *lmWorld) {
			w.acct.AddRole(calquefootprint.RealRunRolePrefix+"00000000000000bb", tags.For(tags.ToolSpawn, "lab", fpNow.Add(-72*time.Hour), ""), fpNow.Add(-72*time.Hour), nil)
		}, "the teardown would not finish"},
		{"lease write denied", func(w *lmWorld) {
			w.dynamo.Err = func(op string, _ any) error {
				if op == "UpdateItem" {
					return &awstest.APIError{Code: "AccessDeniedException", Message: "not authorized to perform: dynamodb:UpdateItem"}
				}
				return nil
			}
		}, "may not write the lease"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newReapWorld(t, lmIAMAccount())
			w.seedStaleTeardown(t)
			c.setup(w)
			realMain([]string{"pool", "list"}, w.env(), w.command(0))
			w.dynamo.Err = nil
			w.wantUntouched(t, "calque-teardown")
			if log := w.logText(); !strings.Contains(log, "not claimed") || !strings.Contains(log, c.want) {
				t.Errorf("log lacks %q and a refused claim:\n%s", c.want, log)
			}
		})
	}
}

// Nothing runs in spore.host's infra account: no lifecycle read, no plan.
func TestLastMileSkipsTheInfraAccount(t *testing.T) {
	a := awstest.NewAccount(lifecyclemark.InfraAccountID, "us-east-1")
	a.AddRole(lmRealRun, fpTags("bucket:b"), fpNow.Add(-72*time.Hour), nil)
	w := newReapWorld(t, a)
	w.seedStaleTeardown(t)
	reads := w.dynamo.Calls("GetItem") + w.dynamo.Calls("Scan")
	realMain([]string{"pool", "list"}, w.env(), w.command(0))
	if ev := w.eventList(); slices.Contains(ev, "lastmile") {
		t.Errorf("events %v: lastmile ran in the infra account", ev)
	}
	if again := w.dynamo.Calls("GetItem") + w.dynamo.Calls("Scan"); again != reads {
		t.Errorf("read the lifecycle table in the infra account (%d -> %d)", reads, again)
	}
	if ops := a.Ops(); len(ops) > 0 || !a.HasRole(lmRealRun) {
		t.Errorf("changed the infra account: %v", ops)
	}
	if !strings.Contains(w.logText(), "infra account") {
		t.Errorf("no infra-account skip in the log:\n%s", w.logText())
	}
}

// lastMileGuard refuses, whatever the plan says, what calque's rules forbid.
func TestLastMileGuard(t *testing.T) {
	role := func(mut func(r *footprint.Resource)) footprint.Resource {
		r := footprint.Resource{
			Type: calquefootprint.TypeRole, Name: lmRealRun, ARN: "arn:aws:iam::" + fpAcct + ":role/" + lmRealRun,
			Region: calquefootprint.RegionGlobal, Ownership: footprint.OwnershipTagged, Class: footprint.ClassLitter,
			Tags: fpTags("bucket:b"),
		}
		if mut != nil {
			mut(&r)
		}
		return r
	}
	if err := lastMileGuard(fpAcct, role(nil)); err != nil {
		t.Fatalf("calque's idle role refused: %v", err)
	}
	// The regional rows of calque's account-wide lease (libs#119) pass it.
	for name, r := range map[string]footprint.Resource{
		"queue": role(func(r *footprint.Resource) {
			r.Type, r.Region, r.Name = calquefootprint.TypeQueue, "us-east-1", calquefootprint.PoolQueueName("m")
			r.ARN = "arn:aws:sqs:us-east-1:" + fpAcct + ":" + r.Name
		}),
		"calque-nfs-sg": role(func(r *footprint.Resource) {
			r.Type, r.Region, r.Name = calquefootprint.TypeSecurityGroup, "us-west-2", calquefootprint.NFSSecurityGroupName
			r.ARN = "arn:aws:ec2:us-west-2:" + fpAcct + ":security-group/sg-0bbb"
		}),
	} {
		if err := lastMileGuard(fpAcct, r); err != nil {
			t.Errorf("calque's idle %s refused: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		account string
		r       footprint.Resource
	}{
		"infra account":                   {lifecyclemark.InfraAccountID, role(nil)},
		"a queue not named like calque's": {fpAcct, role(func(r *footprint.Resource) { r.Type, r.Region = calquefootprint.TypeQueue, "us-east-1" })},
		"a group not named like calque's": {fpAcct, role(func(r *footprint.Resource) {
			r.Type, r.Region = calquefootprint.TypeSecurityGroup, "us-east-1"
		})},
		"instance": {fpAcct, role(func(r *footprint.Resource) { r.Type, r.Region = calquefootprint.TypeInstance, "us-east-1" })},
		"AMI":      {fpAcct, role(func(r *footprint.Resource) { r.Type, r.Region = calquefootprint.TypeImage, "us-east-1" })},
		"snapshot": {fpAcct, role(func(r *footprint.Resource) { r.Type, r.Region = calquefootprint.TypeSnapshot, "us-east-1" })},
		"S3 object": {fpAcct, role(func(r *footprint.Resource) {
			r.Type, r.Region, r.Name = calquefootprint.TypeObject, "us-east-1", "runs/r1/manifest.json"
		})},
		"another tool's": {fpAcct, role(func(r *footprint.Resource) { r.Tags = tags.For(tags.ToolSpawn, "lab", fpNow, "") })},
		"untagged":       {fpAcct, role(func(r *footprint.Resource) { r.Tags, r.Ownership = map[string]string{}, footprint.OwnershipLegacyName })},
		"role=service": {fpAcct, role(func(r *footprint.Resource) {
			r.Tags = fpTags("bucket:svc")
			r.Tags[tags.Role] = tags.RoleService
		})},
		"permanent": {fpAcct, role(func(r *footprint.Resource) {
			r.Tags = fpTags("bucket:b")
			r.Tags[tags.Permanent] = tags.PermanentTrue
		})},
		"user data":            {fpAcct, role(func(r *footprint.Resource) { r.Class = footprint.ClassUserData })},
		"in use":               {fpAcct, role(func(r *footprint.Resource) { r.Class = footprint.ClassActive })},
		"not a calque name":    {fpAcct, role(func(r *footprint.Resource) { r.Name = "lab-role" })},
		"no tool in the table": {fpAcct, role(func(r *footprint.Resource) { r.Type = "" })},
	} {
		if err := lastMileGuard(c.account, c.r); !isRefusal(err) {
			t.Errorf("%s: guard = %v, want a refusal", name, err)
		}
	}

	// The reap Deleter applies it before any AWS call, to the probe and the
	// delete alike.
	a := lmIAMAccount()
	var calls int
	var mu sync.Mutex
	a.Hook = func(string, string, string, any) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}
	d := lastMileReapDeleter{&lastMilePlanner{cfg: a.Config(), account: lifecyclemark.InfraAccountID}}
	if err := d.Delete(context.Background(), role(nil)); !isRefusal(err) {
		t.Errorf("Delete in the infra account: %v", err)
	}
	if err := d.CanDelete(context.Background(), role(nil)); !isRefusal(err) {
		t.Errorf("CanDelete in the infra account: %v", err)
	}
	if calls != 0 || len(a.Ops()) != 0 || !a.HasRole(lmRealRun) {
		t.Errorf("%d AWS call(s), ops %v: the guard did not come first", calls, a.Ops())
	}
}

// lastMileTable: report mode refuses every write; reap mode lets through the
// writes on calque's item and refuses the table's own and the sentinel's,
// with errors that are not denials (so a probe of them reads "cannot tell").
func TestLastMileTableRefusals(t *testing.T) {
	f := lifecycletest.New()
	ctx := context.Background()
	key := func(pk string) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}}
	}
	item := lifecycle.ItemKey(tags.ToolCalque, lifecycle.ScopeGlobal)
	writes := func(tb lastMileTable) map[string]error {
		_, put := tb.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(lifecycle.TableName), Item: key(item)})
		_, upd := tb.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: aws.String(lifecycle.TableName), Key: key(item)})
		_, updS := tb.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: aws.String(lifecycle.TableName), Key: key(lifecycle.SentinelKey)})
		_, del := tb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: key(item)})
		_, delS := tb.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName), Key: key(lifecycle.SentinelKey)})
		_, tx := tb.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
			{ConditionCheck: &types.ConditionCheck{TableName: aws.String(lifecycle.TableName), Key: key(lifecycle.SentinelKey)}},
			{Update: &types.Update{TableName: aws.String(lifecycle.TableName), Key: key(item)}},
		}})
		_, txPut := tb.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
			{Put: &types.Put{TableName: aws.String(lifecycle.TableName), Item: key(lifecycle.SentinelKey)}},
		}})
		_, create := tb.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(lifecycle.TableName)})
		_, drop := tb.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(lifecycle.TableName)})
		return map[string]error{"PutItem": put, "UpdateItem": upd, "UpdateItem sentinel": updS, "DeleteItem": del,
			"DeleteItem sentinel": delS, "TransactWriteItems": tx, "TransactWriteItems Put": txPut, "CreateTable": create, "DeleteTable": drop}
	}
	for op, err := range writes(lastMileTable{API: f}) {
		if !errors.Is(err, errLastMileReportOnly) {
			t.Errorf("report mode %s: %v, want refused", op, err)
		}
	}
	for op, err := range writes(lastMileTable{API: f, reap: true}) {
		passed := op == "UpdateItem" || op == "DeleteItem" || op == "TransactWriteItems"
		switch {
		case passed && errors.Is(err, errLastMileNoTable):
			t.Errorf("reap mode %s refused: %v", op, err)
		case !passed && !errors.Is(err, errLastMileNoTable):
			t.Errorf("reap mode %s: %v, want refused", op, err)
		}
		if errors.Is(err, errLastMileNoTable) && (permission.Denied(permission.Classify(err, "ConditionalCheckFailedException")) || permission.Classify(err) == nil) {
			t.Errorf("reap mode %s refusal %v reads as a denial or an answer", op, err)
		}
	}
	for _, op := range []string{"PutItem", "CreateTable", "DeleteTable"} {
		if f.Calls(op) != 0 {
			t.Errorf("%s reached DynamoDB", op)
		}
	}
}

// The resume budget is only for a stale teardown: the routine run keeps
// lastMileWait.
func TestLastMileResumeBudgetOnlyOnStaleTeardown(t *testing.T) {
	for _, stale := range []bool{false, true} {
		w := newReapWorld(t, lmIAMAccount())
		if stale {
			w.seedStaleTeardown(t)
		}
		env := w.env()
		var got time.Duration
		env.run = func(_ context.Context, o lastmile.Options) lastmile.Result {
			got = o.Budget
			return lastmile.Result{}
		}
		realMain([]string{"pool", "list"}, env, w.command(0))
		switch {
		case !stale && (got <= 0 || got > env.wait):
			t.Errorf("no stale teardown: budget %s, want at most %s", got, env.wait)
		case stale && (got <= env.wait || got > env.resumeWait):
			t.Errorf("stale teardown: budget %s, want in (%s, %s]", got, env.wait, env.resumeWait)
		}
	}
}

// latency is an awstest Hook and a lifecycletest Hook that make every call
// take d, and remember when the first real delete (not a probe) was sent.
type latency struct {
	d     time.Duration
	mu    sync.Mutex
	calls int
	first time.Time
	slept time.Duration // how long the sleeps took, all told
}

// sleep sleeps l.d and counts the call, and how long the sleep took: on a
// loaded machine (or under -race) a sleep runs long, and unit says by how much.
func (l *latency) sleep() {
	t0 := time.Now()
	time.Sleep(l.d)
	took := time.Since(t0)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	l.slept += took
}

// unit is how long a call's latency took on average, l.d on an idle machine.
func (l *latency) unit() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.calls == 0 || l.slept < l.d {
		return l.d
	}
	return l.slept / time.Duration(l.calls)
}

func (l *latency) aws(_, _, _ string, in any) error {
	l.sleep()
	l.mu.Lock()
	defer l.mu.Unlock()
	// The plan's first step is an instance profile: its delete starts
	// with RemoveRoleFromInstanceProfile on the real name.
	if r, ok := in.(*iam.RemoveRoleFromInstanceProfileInput); ok && l.first.IsZero() && !permission.IsProbeName(aws.ToString(r.InstanceProfileName)) {
		l.first = time.Now()
	}
	return nil
}

func (l *latency) dynamo(context.Context, string) { l.sleep() }

func seventeenRegions() []string {
	return []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "ca-central-1", "eu-west-1", "eu-west-2", "eu-west-3",
		"eu-central-1", "eu-north-1", "ap-south-1", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-southeast-1",
		"ap-southeast-2", "sa-east-1"}
}

// The budget, measured: with every AWS and DynamoDB call taking lat, in an
// account with 17 enabled regions, the resume reaches its first delete and
// ends in a number of call latencies that, at a slow 150 ms a call, still
// claims with the 15 s lastmile needs left and ends inside the 30 s. The full
// Inventory that the last mile used before (every region one after the other,
// AMIs and snapshots too) does not fit.
//
// What is scaled is the latencies alone (calque#286). Each run is measured
// again with no latency, on the same machine just before, and that overhead
// (the fakes, the scheduler, -race) is taken off; and a latency is counted as
// long as its sleeps took on average, not lat, since on a loaded machine they
// run long. So the depth, in calls one after the other, is what is scaled.
func TestLastMileReapFitsItsBudget(t *testing.T) {
	const lat = 10 * time.Millisecond
	const slow = 150 * time.Millisecond
	const scale = slow / lat
	basePre, baseTotal, _, _ := resumeTimed(t, 0)
	pre, total, calls, unit := resumeTimed(t, lat)
	// In lat units: depth*lat, scaled by slow/lat as before.
	pre, total = max(pre-basePre, 0)*lat/unit, max(total-baseTotal, 0)*lat/unit
	t.Logf("%d calls, a latency taking %s; first delete after %s (%d latencies deep), done after %s (%d deep), without the %s and %s of overhead; at %s a call: %s and %s",
		calls, unit.Round(time.Microsecond), pre.Round(time.Millisecond), pre/lat, total.Round(time.Millisecond), total/lat,
		basePre.Round(time.Millisecond), baseTotal.Round(time.Millisecond), slow, pre*scale, total*scale)
	if pre*scale >= lastMileResumeWait-15*time.Second {
		t.Errorf("at %s a call the claim would come after %s, past the %s lastmile leaves for it", slow, pre*scale, lastMileResumeWait-15*time.Second)
	}
	if total*scale >= lastMileResumeWait-5*time.Second {
		t.Errorf("at %s a call the resume would take %s, past the %s before the lease's reserve", slow, total*scale, lastMileResumeWait-5*time.Second)
	}

	// The full, sequential Inventory over the same account, for comparison.
	depth := func(resume bool) time.Duration {
		base, _ := inventoryTimed(t, 0, resume)
		took, unit := inventoryTimed(t, lat, resume)
		return max(took-base, 0) * lat / unit
	}
	full, resume := depth(false), depth(true)
	t.Logf("Inventory %s (%d deep, %s at %s a call); ResumeInventory %s (%d deep, %s)",
		full.Round(time.Millisecond), full/lat, full*scale, slow, resume.Round(time.Millisecond), resume/lat, resume*scale)
	if full*scale < lastMileResumeWait/4 {
		t.Errorf("Inventory at %s a call takes %s: it would fit the footprint's share after all", slow, full*scale)
	}
	if resume*scale >= lastMileResumeWait/4 {
		t.Errorf("ResumeInventory at %s a call takes %s, past the footprint's %s", slow, resume*scale, lastMileResumeWait/4)
	}
}

// resumeTimed runs the last mile's resume of a stale teardown in an account
// with 17 enabled regions, every AWS and DynamoDB call taking lat, and
// returns how long it took to reach its first delete and to end, how many
// calls it made, and how long a latency took on average (latency.unit).
func resumeTimed(t *testing.T, lat time.Duration) (pre, total time.Duration, calls int, unit time.Duration) {
	t.Helper()
	l := &latency{d: lat}
	a := lmIAMAccount(seventeenRegions()...)
	w := newReapWorld(t, a)
	w.seedStaleTeardown(t)
	a.Hook, w.dynamo.Hook = l.aws, l.dynamo
	env := w.env()
	start := time.Now()
	realMain([]string{"pool", "list"}, env, w.command(0))
	total = time.Since(start)
	if a.HasRole(lmRealRun) || a.HasRole(calquefootprint.PoolWorkerRole) {
		t.Fatalf("the resume did not finish:\n%s", w.logText())
	}
	unit = l.unit()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.first.Sub(start), total, l.calls, unit
}

// inventoryTimed is how long calquefootprint.Inventory (or, with resume,
// ResumeInventory) takes over that account, every AWS call taking lat, and
// how long a latency took on average (latency.unit).
func inventoryTimed(t *testing.T, lat time.Duration, resume bool) (took, unit time.Duration) {
	t.Helper()
	b := lmIAMAccount(seventeenRegions()...)
	l := &latency{d: lat}
	b.Hook = l.aws
	read := calquefootprint.Inventory
	if resume {
		read = calquefootprint.ResumeInventory
	}
	start := time.Now()
	if _, err := read(context.Background(), calquefootprint.ClientsFromConfig(b.Config()),
		calquefootprint.Options{Account: fpAcct, Regions: seventeenRegions(), AllRegions: true}, fpNow); err != nil {
		t.Fatal(err)
	}
	return time.Since(start), l.unit()
}
