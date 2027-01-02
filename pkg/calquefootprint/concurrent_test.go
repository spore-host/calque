package calquefootprint

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/tags"

	"github.com/spore-host/calque/internal/awstest"
)

// concurrentSeed is an account with calque's resources in each of
// fourRegions and two buckets, in which two listings fail: us-east-2's
// queues and eu-west-1's AMIs.
func concurrentSeed() *awstest.Account {
	a := awstest.NewAccount(acct, fourRegions...)
	grants := map[string]string{}
	for i, r := range fourRegions {
		q := PoolQueueName(fmt.Sprintf("org/m%d", i))
		grants[QueueGrantPolicyName(a.QueueARN(r, q))] = grantDoc(a.QueueARN(r, q))
		a.AddQueue(r, q, calqueTags("pool:org/m"), old, i, 0)
		a.AddInstance(r, fmt.Sprintf("i-0%d", i), "running",
			map[string]string{tags.ManagedBy: string(Tool), managedTag: "true"}, a.ProfileARN(PoolWorkerRole))
		a.AddSecurityGroup(r, fmt.Sprintf("sg-0%d", i), NFSSecurityGroupName, "vpc-1", calqueTags("vpc:vpc-1"))
		a.AddImage(r, fmt.Sprintf("ami-0%d", i), withKV(calqueTags("run:bake"), BakedImageTag, "vllm"), fmt.Sprintf("snap-0%d", i))
	}
	a.AddRole(PoolWorkerRole, calqueTags("pool-workers"), old, grants, ssmPolicy)
	a.AddRole(realRun, calqueTags("bucket:b"), old, nil, ssmPolicy)
	a.AddObject("b", "runs/r1/results/0000000001.json", calqueTags("run:r1"), old)
	a.AddObject("c", "fleet/r2/manifest.json", calqueTags("run:r2"), old)
	a.Hook = func(service, region, op string, _ any) error {
		switch {
		case service == "SQS" && region == "us-east-2" && op == "ListQueues",
			service == "EC2" && region == "eu-west-1" && op == "DescribeImages":
			return &awstest.APIError{Code: "AccessDenied", Message: "denied in " + region}
		}
		return nil
	}
	return a
}

// Collect makes the same Snapshot however many of its reads it makes at once
// (calque#290): the same rows, warnings and Incomplete keys, in the same
// order, so Classify makes the same footprint.
func TestCollectConcurrentIsCollect(t *testing.T) {
	o := Options{Account: acct, Partition: "aws", Regions: fourRegions, AllRegions: true, Buckets: []string{"b", "c"}}
	want, err := Collect(context.Background(), ClientsFromConfig(concurrentSeed().Config()), o)
	if err != nil {
		t.Fatal(err)
	}
	// The comparison proves little unless every listing found something.
	v := reflect.ValueOf(want).Elem()
	for i := range v.NumField() {
		if f := v.Field(i); (f.Kind() == reflect.Slice || f.Kind() == reflect.Map) && f.Len() == 0 {
			t.Fatalf("the seed leaves Snapshot.%s empty", v.Type().Field(i).Name)
		}
	}
	if !want.Incomplete["sqs:us-east-2"] || !want.Incomplete["ami:eu-west-1"] || len(want.Warnings) != 2 {
		t.Fatalf("seed's failures: incomplete %v, warnings %q", want.Incomplete, want.Warnings)
	}
	// In the order one read after another makes: region by region, as
	// Options lists them, whatever order the reads finished in.
	if w := want.Warnings; !strings.HasPrefix(w[0], "sqs:us-east-2:") || !strings.HasPrefix(w[1], "ami:eu-west-1:") {
		t.Errorf("warnings %q, want us-east-2's queues then eu-west-1's AMIs", w)
	}
	var order []string
	for _, in := range want.Instances {
		order = append(order, in.Region)
	}
	if !reflect.DeepEqual(order, fourRegions) {
		t.Errorf("instances by region %v, want %v", order, fourRegions)
	}
	for _, n := range []int{1, 2, 3, 8} {
		o.ConcurrentRegions = n
		got, err := Collect(context.Background(), ClientsFromConfig(concurrentSeed().Config()), o)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ConcurrentRegions=%d: Collect = %+v\nwant %+v", n, got, want)
		}
		if g, w := Classify(got, now, Grace), Classify(want, now, Grace); !reflect.DeepEqual(g, w) {
			t.Errorf("ConcurrentRegions=%d: footprint = %+v\nwant %+v", n, g, w)
		}
	}
}

// Collect reads the regions at once only when ConcurrentRegions asks it to,
// and never more than it says: a barrier met only by every region listing
// its instances at once is met only with room for all four.
func TestCollectReadsRegionsAtOnceUpToTheBound(t *testing.T) {
	for _, tc := range []struct {
		n      int
		atOnce bool
	}{{0, false}, {1, false}, {3, false}, {4, true}, {8, true}} {
		a := awstest.NewAccount(acct, fourRegions...)
		wait := 5 * time.Second
		if !tc.atOnce {
			wait = 100 * time.Millisecond
		}
		a.Hook = newBarrier("DescribeInstances", len(fourRegions), wait).hook
		s, err := Collect(context.Background(), ClientsFromConfig(a.Config()),
			Options{Account: acct, Regions: fourRegions, AllRegions: true, ConcurrentRegions: tc.n})
		if err != nil {
			t.Fatal(err)
		}
		if incomplete := len(s.Incomplete) > 0; incomplete == tc.atOnce {
			t.Errorf("ConcurrentRegions=%d: incomplete %v, want the regions read at once: %v", tc.n, s.Incomplete, tc.atOnce)
		}
	}
}

// ResumeInventory reads at most ConcurrentRegions at once, and
// DefaultConcurrentRegions when that is 0
// (TestResumeInventoryReadsRegionsAtOnce).
func TestResumeInventoryKeepsToTheBound(t *testing.T) {
	a := awstest.NewAccount(acct, fourRegions...)
	a.Hook = newBarrier("DescribeInstances", len(fourRegions), 100*time.Millisecond).hook
	fp, err := ResumeInventory(context.Background(), ClientsFromConfig(a.Config()),
		Options{Account: acct, Regions: fourRegions, AllRegions: true, ConcurrentRegions: 3}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(fp.Incomplete) == 0 {
		t.Error("four regions were read at once with ConcurrentRegions=3")
	}
}

// merge carries every field of Snapshot but those collectParts sets from
// Options. A field added to Snapshot fails here until merge carries it.
func TestMergeCarriesEverySnapshotField(t *testing.T) {
	fromOptions := map[string]bool{"Account": true, "Partition": true, "Regions": true, "AllRegions": true}
	p := &Snapshot{}
	pv := reflect.ValueOf(p).Elem()
	for i := range pv.NumField() {
		f, fv := pv.Type().Field(i), pv.Field(i)
		if fromOptions[f.Name] {
			continue
		}
		switch f.Type.Kind() {
		case reflect.Slice:
			fv.Set(reflect.MakeSlice(f.Type, 1, 1))
		case reflect.Map:
			m := reflect.MakeMapWithSize(f.Type, 1)
			val := reflect.New(f.Type.Elem()).Elem()
			if val.Kind() == reflect.Bool {
				val.SetBool(true)
			}
			m.SetMapIndex(reflect.New(f.Type.Key()).Elem(), val)
			fv.Set(m)
		default:
			t.Fatalf("Snapshot.%s (%s): neither merged nor set from Options", f.Name, f.Type)
		}
	}
	s := &Snapshot{Incomplete: map[string]bool{}}
	s.merge(p)
	sv := reflect.ValueOf(s).Elem()
	for i := range sv.NumField() {
		if name := sv.Type().Field(i).Name; !fromOptions[name] && sv.Field(i).Len() == 0 {
			t.Errorf("merge drops Snapshot.%s", name)
		}
	}
}
