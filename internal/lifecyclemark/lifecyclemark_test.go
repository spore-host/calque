package lifecyclemark

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
)

var testNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// fakes is one account: a lifecycletest.Fake per region.
type fakes map[string]*lifecycletest.Fake

func (fs fakes) factory(_ aws.Config, region string) (lifecycle.API, error) {
	f, ok := fs[region]
	if !ok {
		f = lifecycletest.New()
		fs[region] = f
	}
	return f, nil
}

// install points the process's marker at f, its user-visible output at buf,
// and its debug log at the buffer it returns, with a fixed clock and no real
// sleeps.
func install(t *testing.T, f Factory, buf *bytes.Buffer) *bytes.Buffer {
	t.Helper()
	debug := &bytes.Buffer{}
	restore := Override(f, buf, func(format string, args ...any) { fmt.Fprintf(debug, format+"\n", args...) })
	std.mu.Lock()
	std.now = func() time.Time { return testNow }
	std.sleep = func(context.Context, time.Duration) error { return nil }
	std.mu.Unlock()
	t.Cleanup(restore)
	return debug
}

// setNow sets the marker's clock.
func setNow(at time.Time) {
	std.mu.Lock()
	std.now = func() time.Time { return at }
	std.mu.Unlock()
}

// setAccount makes the caller lookup answer id.
func setAccount(t *testing.T, id caller) {
	t.Helper()
	std.mu.Lock()
	std.accountOf = func(context.Context, aws.Config) (caller, error) { return id, nil }
	std.mu.Unlock()
}

func cfgFor(region, key string) aws.Config {
	return aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider(key, "secret", "")}
}

func item(t *testing.T, f *lifecycletest.Fake) map[string]types.AttributeValue {
	t.Helper()
	if f == nil {
		t.Fatal("no table was touched")
	}
	it := f.Item(lifecycle.TableName, lifecycle.ItemKey(Tool, ScopeGlobal))
	if it == nil {
		t.Fatal("no calque item")
	}
	return it
}

func attr(it map[string]types.AttributeValue, k string) string {
	switch v := it[k].(type) {
	case *types.AttributeValueMemberS:
		return v.Value
	case *types.AttributeValueMemberN:
		return v.Value
	}
	return ""
}

// A mark is MarkActive on tool#calque#global in us-east-1's table, whatever
// region the credentials create in, and on nothing else: no regional item,
// no table in the create's own region (calque#252: the item calque teardown,
// the last mile and spawn's reaper read).
func TestMarkMarksCalquesGlobalItemOnly(t *testing.T) {
	fs := fakes{}
	var buf bytes.Buffer
	install(t, fs.factory, &buf)

	if err := Mark(context.Background(), cfgFor("eu-west-1", "AKIA1")); err != nil {
		t.Fatal(err)
	}
	it := item(t, fs[ControlRegion])
	if attr(it, "state") != string(lifecycle.StateActive) || attr(it, "epoch") != "1" || attr(it, "pulseAt") == "" {
		t.Errorf("state %q epoch %q pulseAt %q, want ACTIVE at 1 with a pulse", attr(it, "state"), attr(it, "epoch"), attr(it, "pulseAt"))
	}
	if got := fs[ControlRegion].Keys(lifecycle.TableName); len(got) != 1 || got[0] != "tool#calque#global" {
		t.Errorf("items %v, want only tool#calque#global", got)
	}
	if len(fs) != 1 {
		t.Errorf("tables touched in %d regions, want only %s", len(fs), ControlRegion)
	}
	if buf.Len() != 0 {
		t.Errorf("a successful mark printed %q", buf.String())
	}
}

// One success stands for an hour, per credentials: the same identity within
// the hour costs no second write; another identity does; after the hour the
// same identity writes again.
func TestMarkCachesASuccessForAnHour(t *testing.T) {
	fs := fakes{}
	install(t, fs.factory, &bytes.Buffer{})
	ctx := context.Background()

	_ = Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	f := fs[ControlRegion]
	base := f.Calls("TransactWriteItems")
	_ = Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	setNow(testNow.Add(cacheFor - time.Minute))
	_ = Mark(ctx, cfgFor("eu-west-1", "AKIA1"))
	if n := f.Calls("TransactWriteItems"); n != base {
		t.Errorf("marks within the hour made %d more writes, want 0", n-base)
	}
	_ = Mark(ctx, cfgFor("us-west-2", "AKIA2"))
	if n := f.Calls("TransactWriteItems"); n != base+1 {
		t.Errorf("another identity's mark made %d more writes, want 1", n-base)
	}
	setNow(testNow.Add(cacheFor + time.Minute))
	_ = Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	if n := f.Calls("TransactWriteItems"); n != base+2 {
		t.Errorf("a mark after the hour made %d more writes in all, want 2", n-base)
	}
}

// A refused identity is the normal case today: it prints nothing the user
// sees, logs one debug line naming what is missing, is not asked again in
// the process, and Mark returns nil every time, so the create goes on.
func TestMarkRefusedIsSilentLogsOnceAndProceeds(t *testing.T) {
	denied := lifecycletest.New()
	denied.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform dynamodb:DescribeTable"}
	}
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return denied, nil }, &buf)

	for i := 0; i < 3; i++ {
		setNow(testNow.Add(time.Duration(i) * 24 * time.Hour)) // a refusal lasts the process
		if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil {
			t.Fatalf("mark %d: %v, want nil (the create goes on)", i, err)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("a refused mark printed to the user:\n%s", buf.String())
	}
	log := debug.String()
	if n := strings.Count(log, "could not mark calque active"); n != 1 {
		t.Fatalf("%d debug lines, want exactly 1:\n%s", n, log)
	}
	for _, want := range append([]string{lifecycle.TableName, "not fenced from a teardown", TableARN, "spore-host/spawn-user-lifecycle"}, RequiredActions...) {
		if !strings.Contains(log, want) {
			t.Errorf("the debug line does not say %q:\n%s", want, log)
		}
	}
	if n := denied.Calls("DescribeTable") + denied.Calls("TransactWriteItems"); n != 1 {
		t.Errorf("the refused table was called %d times, want 1: a refusal is cached for the process", n)
	}
}

// A passing failure (throttling) is silent and logged once, Mark returns
// nil, and the next mark tries again.
func TestMarkTransientFailureIsSilentAndRetried(t *testing.T) {
	f := lifecycletest.New()
	fail := true
	f.Err = func(string, any) error {
		if fail {
			return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}
		}
		return nil
	}
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := Mark(ctx, cfgFor("us-east-1", "AKIA1")); err != nil {
			t.Fatalf("mark %d: %v, want nil", i, err)
		}
	}
	fail = false
	if err := Mark(ctx, cfgFor("us-east-1", "AKIA1")); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("a failed mark printed to the user:\n%s", buf.String())
	}
	if n := strings.Count(debug.String(), "could not mark calque active in calque's global scope (us-east-1): "); n != 1 {
		t.Errorf("%d debug lines, want 1:\n%s", n, debug.String())
	}
	if attr(item(t, f), "state") != string(lifecycle.StateActive) {
		t.Error("after the throttling cleared, the mark did not land")
	}
}

// In a test binary the default factory never reaches AWS: a test gets marks
// only by installing a Factory, so every other package's tests run their
// creators with no lease, as before calque#252.
func TestDefaultFactoryRefusesInTests(t *testing.T) {
	if _, err := defaultFactory(cfgFor("us-east-1", "AKIA1"), ControlRegion); err != errInTest {
		t.Fatalf("defaultFactory in a test binary: %v, want errInTest", err)
	}
	if _, err := defaultAccountOf(context.Background(), cfgFor("us-east-1", "AKIA1")); err != errInTest {
		t.Fatalf("defaultAccountOf in a test binary: %v, want errInTest", err)
	}
	var buf bytes.Buffer
	restore := Override(defaultFactory, &buf, func(string, ...any) {})
	defer restore()
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil || buf.Len() != 0 {
		t.Errorf("the test-binary no-op: %v, printed %q", err, buf.String())
	}
}

// A zero config (no credentials) marks nothing and is not an error.
func TestMarkWithoutCredentialsIsANoOp(t *testing.T) {
	fs := fakes{}
	install(t, fs.factory, &bytes.Buffer{})
	if err := Mark(context.Background(), aws.Config{Region: "us-east-1"}); err != nil || len(fs) != 0 {
		t.Errorf("err %v, tables %d; want nil and none", err, len(fs))
	}
}

// Nothing is marked in spore.host's infra account: no idle teardown runs
// there, so a mark would only leave a lifecycle table beside the service.
func TestMarkSkipsTheInfraAccount(t *testing.T) {
	fs := fakes{}
	var buf bytes.Buffer
	install(t, fs.factory, &buf)
	setAccount(t, caller{account: InfraAccountID, partition: "aws"})
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil {
		t.Fatal(err)
	}
	if len(fs) != 0 || buf.Len() != 0 {
		t.Errorf("marked in the infra account: tables in %d regions, output %q", len(fs), buf.String())
	}
	setAccount(t, caller{account: "111122223333", partition: "aws"})
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA2")); err != nil || fs[ControlRegion] == nil {
		t.Errorf("another account: %v, table %v; want it marked", err, fs[ControlRegion])
	}
}

// Outside the aws partition nothing is marked: the global item's table is in
// us-east-1, which GovCloud or China credentials cannot reach. The region
// decides, else the caller's ARN.
func TestMarkOnlyInTheAWSPartition(t *testing.T) {
	for _, tc := range []struct {
		name, region, partition string
		marks                   bool
	}{
		{"GovCloud region", "us-gov-west-1", "", false},
		{"China region", "cn-north-1", "", false},
		{"commercial region", "ap-southeast-2", "", true},
		{"no region, a GovCloud ARN", "", "aws-us-gov", false},
		{"no region, a commercial ARN", "", "aws", true},
		{"no region, no ARN", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fakes{}
			debug := install(t, fs.factory, &bytes.Buffer{})
			setAccount(t, caller{account: "111122223333", partition: tc.partition})
			if err := Mark(context.Background(), cfgFor(tc.region, "AKIA1")); err != nil {
				t.Fatal(err)
			}
			if got := fs[ControlRegion] != nil; got != tc.marks {
				t.Errorf("marked %v, want %v", got, tc.marks)
			}
			if !tc.marks && !strings.Contains(debug.String(), "outside these credentials' partition") {
				t.Errorf("the skip was not logged: %q", debug.String())
			}
		})
	}
}

// calque#254: the control region of each partition calque keeps its lease
// in, and none for the others.
func TestControlRegionFor(t *testing.T) {
	for region, want := range map[string]string{
		"us-east-1": ControlRegion, "us-west-2": ControlRegion, "eu-west-1": ControlRegion, "ap-southeast-2": ControlRegion,
		"us-gov-west-1": GovCloudControlRegion, "us-gov-east-1": GovCloudControlRegion,
		"cn-north-1": "", "us-iso-east-1": "", "us-isob-east-1": "", "eusc-de-east-1": "", "": "", "US-EAST-1": "", "us-east": "",
	} {
		got, ok := ControlRegionFor(region)
		if got != want || ok != (want != "") {
			t.Errorf("ControlRegionFor(%q) = %q, %v; want %q", region, got, ok, want)
		}
	}
	if ControlRegion != "us-east-1" || GovCloudControlRegion != "us-gov-west-1" {
		t.Errorf("control regions %s and %s, want us-east-1 and us-gov-west-1", ControlRegion, GovCloudControlRegion)
	}
}

func TestArnPartition(t *testing.T) {
	for in, want := range map[string]string{
		"arn:aws:sts::111122223333:assumed-role/r/s":        "aws",
		"arn:aws-us-gov:sts::111122223333:assumed-role/r/s": "aws-us-gov",
		"arn:aws-cn:iam::111122223333:user/u":               "aws-cn",
		"not an arn":                                        "",
	} {
		if got := arnPartition(in); got != want {
			t.Errorf("arnPartition(%q) = %q, want %q", in, got, want)
		}
	}
}

// holdLease has a teardown (spawn's reaper) claim calque's lease on f at
// testNow, as its calque turn does, and returns the lease.
func holdLease(t *testing.T, f *lifecycletest.Fake) *lifecycle.Lease {
	t.Helper()
	ctx := context.Background()
	// The reaper's clock starts a mark bound before testNow, so the scope's
	// MarkActive has aged out when it claims at testNow.
	reaperNow := testNow.Add(-lifecycle.DefaultMarkBound)
	reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: ControlRegion, Owner: "spawn-ttl-reaper", Now: func() time.Time { return reaperNow },
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := reaper.MarkActive(ctx, Tool, ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	reaperNow = testNow
	it, _, err := reaper.Observe(ctx, Tool, ScopeGlobal, false)
	if err != nil {
		t.Fatal(err)
	}
	l, err := reaper.ClaimIfUnchanged(ctx, Tool, ScopeGlobal, 0, lifecycle.ExpectOf(it, true))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A teardown that holds calque's lease all through the wait fails the mark
// with ErrTeardownRunning, after up to 10 minutes and a notice on stderr at
// 30 s. A later mark in the same process does not wait again: it fails at
// once while the teardown holds the lease, and marks as usual once it has
// finished.
func TestMarkRefusesWhileATeardownHoldsTheLease(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	lease := holdLease(t, f)
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	var slept time.Duration
	std.mu.Lock()
	std.sleep = func(_ context.Context, d time.Duration) error { slept += d; return nil }
	std.mu.Unlock()

	err := Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	if !errors.Is(err, ErrTeardownRunning) {
		t.Fatalf("a mark a teardown held all through its wait: %v, want ErrTeardownRunning", err)
	}
	var we *lifecycle.WaitError
	if !errors.As(err, &we) || we.Blocker != "lease" {
		t.Errorf("the error does not carry lifecycle's WaitError: %v", err)
	}
	for _, want := range []string{
		"a teardown of calque's resources is running in calque's global scope (us-east-1): it holds calque's lifecycle lease " +
			"(spawn-ttl-reaper, heartbeat 2026-12-19T12:00:00Z), and calque waited 10m0s for it.",
		"calque will not create queues, IAM roles, security groups or instances, or submit work, while the teardown runs",
		"try again once it has finished",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if slept < lifecycle.DefaultWaitTimeout {
		t.Errorf("the mark waited %s, want lifecycle's whole wait (%s)", slept, lifecycle.DefaultWaitTimeout)
	}
	if n := strings.Count(buf.String(), "waiting for calque's teardown lease in calque's global scope (us-east-1)"); n != 1 {
		t.Errorf("the long wait told the user %d times, want once: %q", n, buf.String())
	}
	if strings.Contains(buf.String(), "lifecyclemark:") {
		t.Errorf("the user saw a debug line: %q", buf.String())
	}

	first := slept
	again := Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	if again == nil || again.Error() != err.Error() || !errors.Is(again, ErrTeardownRunning) {
		t.Errorf("the second mark: %v, want the first's error", again)
	}
	if slept != first {
		t.Errorf("the second mark waited again (%s more): a process waits once", slept-first)
	}
	if n := strings.Count(debug.String(), "a teardown is running"); n != 1 {
		t.Errorf("%d teardown lines for two marks, want 1:\n%s", n, debug.String())
	}

	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Mark(ctx, cfgFor("us-west-2", "AKIA1")); err != nil {
		t.Fatalf("a mark once the teardown has finished: %v", err)
	}
	if got := attr(item(t, f), "state"); got != string(lifecycle.StateActive) {
		t.Errorf("state %q after the teardown finished, want ACTIVE", got)
	}
}

// A teardown deleting the table (CloseTableIfEmpty's sentinel) all through
// the wait refuses the mark the same way.
func TestMarkRefusesWhileTheTableCloses(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: ControlRegion, Now: func() time.Time { return testNow }, Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.MarkActive(ctx, Tool, ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if err := f.PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: lifecycle.SentinelKey}, "token": &types.AttributeValueMemberS{Value: "closer"},
		"since": &types.AttributeValueMemberS{Value: testNow.Format("2006-01-02T15:04:05.000Z")},
	}); err != nil {
		t.Fatal(err)
	}
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &bytes.Buffer{})
	err = Mark(ctx, cfgFor("us-east-1", "AKIA1"))
	if !errors.Is(err, ErrTeardownRunning) || !strings.Contains(err.Error(), "it is deleting calque's lifecycle table there") {
		t.Errorf("a mark the table's deletion held all through its wait: %v, want ErrTeardownRunning saying so", err)
	}
	if !strings.Contains(debug.String(), "a teardown is deleting the lifecycle table for calque's global scope (us-east-1) right now") {
		t.Errorf("no debug line for the table being deleted:\n%s", debug.String())
	}
}

// A wait that ran out on something other than a teardown (a table stuck
// CREATING) is not a teardown: the create goes on.
func TestMarkAWaitOnAnythingElseProceeds(t *testing.T) {
	f := lifecycletest.New()
	f.CreateDelay = 1 << 20 // never ACTIVE
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &bytes.Buffer{})
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil {
		t.Fatalf("a wait on a table being created: %v, want nil", err)
	}
	if !strings.Contains(debug.String(), "gave up marking calque active") {
		t.Errorf("the give-up was not logged:\n%s", debug.String())
	}
}

// noRouteAPI is the global table seen from a host with no route to
// us-east-1. With dial set, a call fails at once as a refused dial does;
// without it, it waits until its context ends, as a blackholed address does.
type noRouteAPI struct {
	lifecycle.API
	calls *atomic.Int32
	dial  bool
}

func (a noRouteAPI) TransactWriteItems(ctx context.Context, _ *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	a.calls.Add(1)
	if a.dial {
		return nil, &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}}
	}
	<-ctx.Done()
	return nil, &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems", Err: ctx.Err()}
}

func withCallTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := callTimeout
	callTimeout = d
	t.Cleanup(func() { callTimeout = prev })
}

func noRoute(t *testing.T, dial bool) (*atomic.Int32, *bytes.Buffer) {
	t.Helper()
	calls := &atomic.Int32{}
	var user bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) {
		return noRouteAPI{API: lifecycletest.New(), calls: calls, dial: dial}, nil
	}, &user)
	t.Cleanup(func() {
		if user.Len() != 0 {
			t.Errorf("an unreachable table printed to the user:\n%s", user.String())
		}
	})
	return calls, debug
}

// Each table call is bounded at callTimeout; a table that could not be
// reached costs one bounded try, the create goes on (Mark returns nil), and
// the table is not tried again within unreachableFor.
func TestAnUnreachableTableCostsOneBoundedTryPerWindow(t *testing.T) {
	for _, dial := range []bool{false, true} {
		name := "a blackholed address"
		if dial {
			name = "a dial the host refuses"
		}
		t.Run(name, func(t *testing.T) {
			withCallTimeout(t, 50*time.Millisecond)
			calls, debug := noRoute(t, dial)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for i := 0; i < 3; i++ {
				start := time.Now()
				if err := Mark(ctx, cfgFor("us-west-2", "AKIA1")); err != nil {
					t.Fatalf("mark %d: %v, want nil (the create goes on)", i, err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Fatalf("mark %d took %s: an unreachable table may cost at most callTimeout (%s)", i, d, callTimeout)
				}
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("the unreachable table was called %d times within its window, want 1", n)
			}
			if n := strings.Count(debug.String(), "could not reach the lease for calque's global scope (us-east-1)"); n != 1 {
				t.Errorf("%d debug lines about the unreachable table, want 1:\n%s", n, debug.String())
			}
		})
	}
}

// Unlike a refusal, an unreachable table may be reachable later: it is
// skipped within unreachableFor and tried again once the window is over.
func TestAnUnreachableTableIsTriedAgainAfterItsWindow(t *testing.T) {
	withCallTimeout(t, 20*time.Millisecond)
	calls, debug := noRoute(t, true)
	for _, step := range []struct {
		at    time.Duration
		calls int32
	}{
		{0, 1},
		{unreachableFor - time.Second, 1}, // still inside the window: skipped
		{unreachableFor, 2},               // over: tried again, and a new window
		{2*unreachableFor - time.Second, 2},
		{2 * unreachableFor, 3},
	} {
		setNow(testNow.Add(step.at))
		if err := Mark(context.Background(), cfgFor("us-west-2", "AKIA1")); err != nil {
			t.Fatalf("at +%s: %v, want nil", step.at, err)
		}
		if n := calls.Load(); n != step.calls {
			t.Errorf("at +%s: the table was called %d times, want %d", step.at, n, step.calls)
		}
	}
	if n := strings.Count(debug.String(), "could not reach the lease"); n != 1 {
		t.Errorf("%d debug lines, want 1:\n%s", n, debug.String())
	}
}

// A mark whose own context ends (the command interrupted) has not found the
// table unreachable: the next mark tries it again.
func TestAMarkInterruptedIsNotTakenForAnUnreachableTable(t *testing.T) {
	withCallTimeout(t, 200*time.Millisecond)
	calls, _ := noRoute(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_ = Mark(ctx, cfgFor("us-west-2", "AKIA1"))
	again, cancelAgain := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelAgain()
	if err := Mark(again, cfgFor("us-west-2", "AKIA1")); err != nil {
		t.Fatalf("second mark: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("the table was called %d times, want 2: an interrupted mark proves nothing about it", n)
	}
}

// RequiredActions are the DynamoDB actions a mark makes, as DynamoDB
// authorizes them: every call of a first mark (the table created, a closing
// sentinel a crashed closer abandoned removed, the item marked) is in the
// list, and the list asks for nothing more than that and PutItem, which it
// keeps so one grant serves calque and spawn (spawn's RequiredActions).
func TestRequiredActionsAreWhatMarkCalls(t *testing.T) {
	f := lifecycletest.New()
	saw := map[string]bool{}
	f.Hook = func(_ context.Context, op string) { saw[op] = true }
	install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &bytes.Buffer{})
	// A table whose closer died long ago: the mark removes its sentinel.
	if _, err := f.CreateTable(context.Background(), &dynamodb.CreateTableInput{
		TableName:            aws.String(lifecycle.TableName),
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: lifecycle.SentinelKey}, "token": &types.AttributeValueMemberS{Value: "dead"},
		"since": &types.AttributeValueMemberS{Value: testNow.Add(-24 * time.Hour).Format("2006-01-02T15:04:05.000Z")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil {
		t.Fatal(err)
	}
	// And a first mark in an account with no table yet.
	g := lifecycletest.New()
	g.Hook = f.Hook
	install(t, func(aws.Config, string) (lifecycle.API, error) { return g, nil }, &bytes.Buffer{})
	if err := Mark(context.Background(), cfgFor("us-east-1", "AKIA1")); err != nil {
		t.Fatal(err)
	}
	if g.Calls("CreateTable") == 0 || len(g.CreateTableInputs()) == 0 || len(g.CreateTableInputs()[0].Tags) == 0 {
		t.Fatal("the first mark did not create the table, tagged: the test wants it to")
	}

	// What DynamoDB authorizes each call as: a transaction per item
	// (MarkActive's is a ConditionCheck and an Update), a tagged CreateTable
	// also as TagResource.
	authorizedAs := map[string][]string{
		"TransactWriteItems": {"dynamodb:ConditionCheckItem", "dynamodb:UpdateItem"},
		"CreateTable":        {"dynamodb:CreateTable", "dynamodb:TagResource"},
	}
	need := map[string]bool{}
	for op := range saw {
		as, ok := authorizedAs[op]
		if !ok {
			as = []string{"dynamodb:" + op}
		}
		for _, a := range as {
			need[a] = true
		}
	}
	have := map[string]bool{}
	for _, a := range RequiredActions {
		have[a] = true
	}
	var missing, extra []string
	for a := range need {
		if !have[a] {
			missing = append(missing, a)
		}
	}
	for a := range have {
		if !need[a] && a != "dynamodb:PutItem" {
			extra = append(extra, a)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("a mark calls %v; RequiredActions lacks %v and asks for %v besides PutItem", need, missing, extra)
	}
}
