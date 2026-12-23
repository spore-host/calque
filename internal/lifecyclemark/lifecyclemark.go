// Package lifecyclemark is calque's creator half of the shared-account lease
// (github.com/spore-host/libs/lifecycle, calque#252, part of the
// leave-no-trace epic spore-host/spore-host#752). It follows spawn's
// pkg/lifecyclemark, the reference behaviour.
//
// Every calque path that creates something an idle teardown could later
// delete, or hands one to work, calls Mark first, with the AWS config it
// creates with: a pool or fleet queue, a per-queue grant (q-*), a calque-*
// role and instance profile, calque-nfs-sg, a claim submitted to a queue, a
// worker or run instance launched on calque's roles, and the S3 staging a run
// writes. internal/markcoverage holds every such path to it
// (TestEveryCreatorMarksTheLease).
//
// Mark is lifecycle.MarkActive on calque's lease item: it records calque
// ACTIVE, after any teardown that holds the lease has finished or given it
// up (it waits for one, up to lifecycle's 10 minutes), and takes over a
// lease whose holder has gone. MarkActive is a pulse (libs v0.57.0 stamps it
// as pulseAt): readers count the scope in use for an hour after it and idle
// from then, so no teardown claims it until a grace (24 h) after that.
//
// # Which scope: calque's global item only
//
// Mark marks one scope, lifecycle.ScopeGlobal, whose item
// (tool#calque#global) is in ControlRegion's table, us-east-1. That is the
// only calque item anything reads or claims:
//
//   - `calque teardown --mode reap` claims tool#calque#global in
//     --lease-region (us-east-1 by default) and, under that one lease,
//     deletes calque's resources in every region: its SQS queues and
//     calque-nfs-sg as well as its IAM roles. --lease-region must be its
//     partition's control region (ControlRegionFor, calque#254).
//   - spawn's reaper (spawn#1760) claims the same item in us-east-1 for
//     calque's turn.
//   - The last mile (cmd/calque lastmile.go) reads only us-east-1, and
//     relies on calque writing no per-region item.
//
// A regional item (tool#calque#<region>) would fence nothing, since no
// teardown claims it, and would leave a spore-host-lifecycle table in every
// region calque ran in that no teardown could ever close: its item is never
// finished, so CloseTableIfEmpty always finds the table in use.
//
// A lease held in any other region's table would not be fenced by these
// marks, so `calque teardown` refuses a --lease-region other than its
// partition's control region (calque#254): ControlRegion in the aws
// partition, GovCloudControlRegion in aws-us-gov. In GovCloud nothing is
// marked today (below), so a teardown there is fenced by no mark either; it
// is accepted because that is where the partition's item belongs.
//
// # A create fails because of the lease only while a teardown runs
//
// Mark fails in one case only: a teardown holds calque's lease, or is
// deleting its table, all through lifecycle's 10 minute wait. The error is
// ErrTeardownRunning (errors.Is). The caller must then not create: the
// teardown may delete what it creates. Every caller returns the error before
// any AWS create.
//
// A scope whose wait ran out on a teardown is not waited for again in the
// same process: a later Mark by the same credentials fails at once with the
// same error while a teardown still holds the lease or is deleting the
// table. Anything else marks as usual, waits included.
//
// Whatever else goes wrong (the caller may not read or write the table,
// DynamoDB is throttling or cannot be reached, the wait ran out on something
// else), Mark returns nil and prints nothing a user sees. A user whose IAM
// lacks the lease actions is the normal case, and each calque command is a
// new process, so even a once-per-process warning would be one on every
// command. Each kind of failure is written once per process to calque's
// debug log (CALQUE_DEBUG=1, on stderr), and the create goes on.
//
// A refusal (AccessDenied and the credential errors) lasts the process: the
// table is not asked again. A table that could not be reached within
// callTimeout, or at all (a dial or DNS failure), is not asked again for
// unreachableFor, then is: one passing blip does not leave a long-running
// process unfenced. A successful mark stands for cacheFor in the same
// process, for the same credentials.
//
// What a user does see is a long wait, and its end: when a teardown really
// holds the lease, a mark waits (up to lifecycle's 10 minutes), after
// waitNotice it says why on stderr, and if the teardown still holds it then,
// the command fails with ErrTeardownRunning.
//
// Nothing is marked in spore.host's own infra account (InfraAccountID): no
// idle teardown ever runs there, and a mark would only leave a lifecycle
// table beside the live service.
//
// Outside the aws partition (GovCloud, China, the ISO partitions) nothing is
// marked: the global item's table is in ControlRegion, which those
// credentials cannot reach. The partition is read from the config's region,
// else from the caller's ARN.
//
// # IAM
//
// RequiredActions on TableARN. `spawn setup-account`'s customer-managed
// policy spore-host/spawn-user-lifecycle grants them, and more, on every
// region's table. Without them the marks are refused, logged once, and
// calque runs as it did before calque#252: unfenced.
package lifecyclemark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/calque/pkg/calquefootprint"
)

// Tool is the tool calque marks.
const Tool = calquefootprint.Tool

// ScopeGlobal is the one scope calque marks: see the package documentation.
const ScopeGlobal = lifecycle.ScopeGlobal

// ControlRegion is the region whose lifecycle table holds ScopeGlobal's
// item: `calque teardown`'s --lease-region default, the last mile's region,
// and where spawn's reaper reads calque's lease.
const ControlRegion = "us-east-1"

// GovCloudControlRegion is the aws-us-gov partition's control region: the
// one --lease-region `calque teardown` accepts there (ControlRegionFor).
const GovCloudControlRegion = "us-gov-west-1"

// govCloudRegion is the aws-us-gov partition's region pattern, as the SDK's
// endpoint rules give it.
var govCloudRegion = regexp.MustCompile(`^us-gov-\w+-\d+$`)

// ControlRegionFor is the control region of region's partition, the region
// whose lifecycle table holds ScopeGlobal's item there: ControlRegion for a
// region of the aws partition, GovCloudControlRegion for one of aws-us-gov.
// It reports false for any other partition (China, the ISO partitions, the
// European Sovereign Cloud) and for a name no partition's pattern matches.
func ControlRegionFor(region string) (string, bool) {
	switch {
	case govCloudRegion.MatchString(region):
		return GovCloudControlRegion, true
	case awsPartitionRegion.MatchString(region):
		return ControlRegion, true
	}
	return "", false
}

// InfraAccountID is spore.host's own infra account, where nothing is marked
// (spawn's footprintspawn.InfraAccountID).
const InfraAccountID = "966362334030"

// Owner is how calque's marks identify themselves in the table's tags.
const Owner = "calque-cli"

// RequiredActions are what an identity needs on TableARN for Mark to work.
// MarkActive is one transaction of a ConditionCheck and an Update, and
// creates the table, tagged, the first time; DynamoDB authorizes a
// transaction per item action. DeleteItem removes a closing sentinel a
// crashed CloseTableIfEmpty abandoned, which would otherwise block every
// mark. PutItem is not called by MarkActive today; it is listed because
// spawn's list (pkg/lifecyclemark.RequiredActions, what spawn's
// spore-host/spawn-user-lifecycle grants) has it, and one grant serves
// both tools. TestRequiredActionsAreWhatMarkCalls holds the list to the
// calls a mark makes.
var RequiredActions = []string{
	"dynamodb:ConditionCheckItem", "dynamodb:UpdateItem", "dynamodb:PutItem", "dynamodb:DeleteItem",
	"dynamodb:DescribeTable", "dynamodb:CreateTable", "dynamodb:TagResource",
}

// TableARN is the resource RequiredActions are needed on: the lifecycle table
// in ControlRegion, in the caller's own account.
const TableARN = "arn:aws:dynamodb:" + ControlRegion + ":*:table/" + lifecycle.TableName

// cacheFor is how long a successful mark stands in for the next one in the
// same process, for the same credentials. Well inside the 24 h grace, and
// equal to the readers' mark bound, so a long-running command marks again
// before a later create once its last pulse has aged out.
const cacheFor = time.Hour

// callTimeout bounds each call a mark makes (one TransactWriteItems,
// CreateTable or DescribeTable, with the SDK's retries inside it; and the
// caller lookup): a mark that cannot reach the table gives up on it in this
// long. A reachable table answers in well under a second. A variable for
// tests.
var callTimeout = 5 * time.Second

// unreachableFor is how long a table a mark could not reach is not tried
// again. A one-shot command is over well inside it, so it pays callTimeout
// once; a long one pays it at most once per window.
const unreachableFor = 10 * time.Minute

// waitNotice is how long a mark waits on a teardown before it tells the user
// on stderr. Creating the table on the first mark takes a few seconds and is
// not worth a line; a teardown holding the lease is.
const waitNotice = 30 * time.Second

// scopes are what Mark marks.
var scopes = []string{ScopeGlobal}

// awsPartitionRegion is the aws partition's region pattern, as the SDK's
// endpoint rules give it. GovCloud (us-gov-*), China (cn-*), the ISO
// partitions and the European Sovereign Cloud do not match.
var awsPartitionRegion = regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`)

// globalReachable reports whether credentials used in cfgRegion, or with an
// ARN in arnPartition, can reach ControlRegion's table: whether they are in
// the aws partition. The region decides when it is set, else the ARN; with
// neither the table is tried, and a refusal refuses only that table.
func globalReachable(cfgRegion, arnPartition string) bool {
	if cfgRegion != "" {
		return awsPartitionRegion.MatchString(cfgRegion)
	}
	if arnPartition != "" {
		return arnPartition == "aws"
	}
	return true
}

// tableRegion is the region whose lifecycle table holds scope's item.
func tableRegion(scope string) string {
	if scope == ScopeGlobal {
		return ControlRegion
	}
	return scope
}

// Factory returns the DynamoDB client for one region of cfg's account.
type Factory func(cfg aws.Config, region string) (lifecycle.API, error)

// marker is the process's marking state.
type marker struct {
	mu      sync.Mutex
	factory Factory
	// out is user-visible (stderr): only the long-wait notice goes there.
	out io.Writer
	// debugf is calque's debug log; every failure goes there, and only
	// there.
	debugf func(format string, args ...any)
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	// refused: the tables (by region) an identity was refused; none is asked
	// again this process. refusedAll: no table is (a test binary, or a
	// refusal that names no table).
	refused    map[string]bool
	refusedAll bool
	// unreachable: the tables (by region) a mark could not reach, each with
	// when it may be tried again.
	unreachable map[string]time.Time
	// logged: the failures logged, by kind and table region.
	logged map[string]bool
	// loggedPartition: the skip of a scope outside the aws partition was
	// logged.
	loggedPartition bool
	// marked: when each scope was last marked, by credentials and scope.
	marked map[string]time.Time
	// held: the scopes (by credentials and scope) a teardown held all
	// through a mark's wait this process, and the error that mark returned.
	held map[string]error
	// accountOf resolves cfg's caller (sts:GetCallerIdentity, which needs
	// no permission); accounts caches it by access key.
	accountOf func(ctx context.Context, cfg aws.Config) (caller, error)
	accounts  map[string]caller
}

// caller is who a mark's credentials belong to: the account, and the
// partition of their ARN (aws, aws-us-gov, aws-cn, ...).
type caller struct {
	account   string
	partition string
}

func newMarker() *marker {
	return &marker{
		factory:     defaultFactory,
		out:         os.Stderr,
		debugf:      defaultDebugf(),
		now:         time.Now,
		refused:     map[string]bool{},
		unreachable: map[string]time.Time{},
		logged:      map[string]bool{},
		marked:      map[string]time.Time{},
		held:        map[string]error{},
		accountOf:   defaultAccountOf,
		accounts:    map[string]caller{},
	}
}

var std = newMarker()

// errInTest is the default factory's (and caller lookup's) answer in a test
// binary: a test reaches AWS only through a client it built, never through a
// mark it did not ask for. A test that wants marks installs a Factory with
// Override.
var errInTest = errors.New("lifecyclemark: no lease client in a test binary")

func defaultFactory(cfg aws.Config, region string) (lifecycle.API, error) {
	if testing.Testing() {
		return nil, errInTest
	}
	c := cfg.Copy()
	c.Region = region
	return dynamodb.NewFromConfig(c), nil
}

func defaultAccountOf(ctx context.Context, cfg aws.Config) (caller, error) {
	if testing.Testing() {
		return caller{}, errInTest
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return caller{}, err
	}
	return caller{account: aws.ToString(out.Account), partition: arnPartition(aws.ToString(out.Arn))}, nil
}

// arnPartition is the partition of an ARN ("aws-us-gov" in
// arn:aws-us-gov:sts::...), or "" when it is not one.
func arnPartition(s string) string {
	a, err := arn.Parse(s)
	if err != nil {
		return ""
	}
	return a.Partition
}

// defaultDebugf is calque's debug log, the same switch as cmd/calque's:
// CALQUE_DEBUG set to anything but "", 0, false, no or off writes one
// "debug: " line on stderr; otherwise nothing.
func defaultDebugf() func(format string, args ...any) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CALQUE_DEBUG"))) {
	case "", "0", "false", "no", "off":
		return func(string, ...any) {}
	}
	return func(format string, args ...any) {
		msg := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
		_, _ = fmt.Fprintln(os.Stderr, "debug: "+msg)
	}
}

// Override replaces the client factory, the user-visible writer and the
// debug log (nil keeps the current one), and clears the process's state,
// for a test. It returns the function that restores them.
func Override(f Factory, out io.Writer, debugf func(format string, args ...any)) (restore func()) {
	std.mu.Lock()
	defer std.mu.Unlock()
	saved := struct {
		factory   Factory
		out       io.Writer
		debugf    func(format string, args ...any)
		now       func() time.Time
		sleep     func(ctx context.Context, d time.Duration) error
		accountOf func(ctx context.Context, cfg aws.Config) (caller, error)
	}{std.factory, std.out, std.debugf, std.now, std.sleep, std.accountOf}
	if f != nil {
		std.factory = f
	}
	if out != nil {
		std.out = out
	}
	if debugf != nil {
		std.debugf = debugf
	}
	std.resetLocked()
	return func() {
		std.mu.Lock()
		defer std.mu.Unlock()
		std.factory, std.out, std.debugf, std.now, std.sleep, std.accountOf =
			saved.factory, saved.out, saved.debugf, saved.now, saved.sleep, saved.accountOf
		std.resetLocked()
	}
}

// OverrideSleep replaces a mark's waits (lifecycle's polls of a held lease or
// a table being created) with sleep, for a test that must not wait
// lifecycle's 10 minutes in real time. A nil sleep waits for real. It
// returns the function that restores the previous one.
func OverrideSleep(sleep func(ctx context.Context, d time.Duration) error) (restore func()) {
	std.mu.Lock()
	defer std.mu.Unlock()
	saved := std.sleep
	std.sleep = sleep
	return func() {
		std.mu.Lock()
		defer std.mu.Unlock()
		std.sleep = saved
	}
}

// resetLocked clears what the process has learnt, with m.mu held.
func (m *marker) resetLocked() {
	m.refused, m.refusedAll, m.logged, m.loggedPartition = map[string]bool{}, false, map[string]bool{}, false
	m.marked, m.accounts, m.held = map[string]time.Time{}, map[string]caller{}, map[string]error{}
	m.unreachable = map[string]time.Time{}
}

// Mark records that calque is about to create resources in cfg's account.
// Call it before creating, then create, unless it returns an error.
//
// It returns an error only while a teardown is running (ErrTeardownRunning):
// the caller must not create, and returns the error. Any other failure is
// logged and is nil: see the package documentation.
func Mark(ctx context.Context, cfg aws.Config) error {
	return std.mark(ctx, cfg, scopes...)
}

// ErrTeardownRunning is in Mark's error (errors.Is) when a teardown is
// running: it holds calque's lease, or is deleting its table, all through
// lifecycle's 10 minute wait, or did earlier in this process and still does.
// The teardown may delete what the caller would create, so the caller must
// not create.
var ErrTeardownRunning = errors.New("a teardown is running")

// teardownError is a mark that a running teardown made give up: in scope,
// as lifecycle's wait says.
type teardownError struct {
	scope string
	wait  *lifecycle.WaitError
}

func (e *teardownError) Error() string {
	held := fmt.Sprintf("it holds calque's lifecycle lease (%s, heartbeat %s)", e.wait.Owner, e.wait.Heartbeat.UTC().Format(time.RFC3339))
	if e.wait.Blocker == "sentinel" {
		held = "it is deleting calque's lifecycle table there"
	}
	return fmt.Sprintf("a teardown of calque's resources is running in %s: %s, and calque waited %s for it. calque will not "+
		"create queues, IAM roles, security groups or instances, or submit work, while the teardown runs, as it may delete "+
		"what calque creates: try again once it has finished",
		where(e.scope), held, e.wait.Waited.Round(time.Second))
}

func (e *teardownError) Is(target error) bool { return target == ErrTeardownRunning }

func (e *teardownError) Unwrap() error { return e.wait }

// errNoWait is a mark's Sleep, for a scope a teardown held earlier this
// process, when a teardown is in the way again: it ends the mark at that
// wait, which is not made twice. Only a teardown's wait ends so; the table
// being created, or a write conflict, is waited for as usual.
var errNoWait = errors.New("lifecyclemark: not waiting again for a teardown that held the lease earlier in this process")

// watchAPI is a lease table's client that records, in blocker, what each
// activation MarkActive attempts was blocked by (teardownBlocker). Sleep
// reads it to tell a teardown's wait from any other. Each call is bounded
// by callTimeout.
type watchAPI struct {
	api     lifecycle.API
	blocker *string
}

func (w watchAPI) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := w.api.TransactWriteItems(ctx, in, opts...)
	*w.blocker = teardownBlocker(err)
	return out, err
}

func (w watchAPI) DescribeTable(ctx context.Context, in *dynamodb.DescribeTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DescribeTable(ctx, in, opts...)
}

func (w watchAPI) CreateTable(ctx context.Context, in *dynamodb.CreateTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.CreateTable(ctx, in, opts...)
}

func (w watchAPI) DeleteTable(ctx context.Context, in *dynamodb.DeleteTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DeleteTable(ctx, in, opts...)
}

func (w watchAPI) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.GetItem(ctx, in, opts...)
}

func (w watchAPI) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.PutItem(ctx, in, opts...)
}

func (w watchAPI) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.UpdateItem(ctx, in, opts...)
}

func (w watchAPI) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DeleteItem(ctx, in, opts...)
}

func (w watchAPI) Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.Scan(ctx, in, opts...)
}

// unreachableError is a mark's failure to reach a table: its call ran past
// callTimeout while the mark's own context was live, or the connection
// could not be made at all.
type unreachableError struct{ err error }

func (e *unreachableError) Error() string { return e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

// unreachable is err as an *unreachableError when it is a table that could
// not be reached (a call past callTimeout, a failed dial or DNS lookup) and
// the mark's context ctx is still live, else err.
func unreachable(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial" {
		return &unreachableError{err: err}
	}
	return err
}

// teardownBlocker is what a teardown is doing to block an activation, by the
// error of its transaction, as lifecycle reads it (the condition on the
// closing sentinel is the transaction's first item, the one on the tool
// item's lease its second): "sentinel" while one is deleting the table,
// "lease" while one holds the lease. "" for anything else: no error, a write
// conflict or throttle, no table.
func teardownBlocker(err error) string {
	var tc *ddbtypes.TransactionCanceledException
	if !errors.As(err, &tc) {
		return ""
	}
	ccf := func(i int) bool {
		return i < len(tc.CancellationReasons) && aws.ToString(tc.CancellationReasons[i].Code) == "ConditionalCheckFailed"
	}
	switch {
	case ccf(0):
		return "sentinel"
	case ccf(1):
		return "lease"
	}
	return ""
}

// teardownWait reports whether err is a wait that ran out on a teardown: its
// lease, or the closing sentinel.
func teardownWait(err error) bool {
	var we *lifecycle.WaitError
	return errors.As(err, &we) && (we.Blocker == "lease" || we.Blocker == "sentinel")
}

func (m *marker) mark(ctx context.Context, cfg aws.Config, scopes ...string) error {
	if len(scopes) == 0 || cfg.Credentials == nil {
		// No credentials, nothing to mark with (a zero Config in a seam).
		return nil
	}
	who := identity(ctx, cfg)
	m.mu.Lock()
	if m.refusedAll {
		m.mu.Unlock()
		return nil
	}
	now := m.now()
	var todo []string
	for _, s := range scopes {
		if s == "" || m.skippedLocked(tableRegion(s), now) {
			continue
		}
		if t, ok := m.marked[who+"|"+s]; ok && who != "" && now.Sub(t) < cacheFor {
			continue
		}
		todo = append(todo, s)
	}
	factory := m.factory
	m.mu.Unlock()
	if len(todo) == 0 {
		return nil
	}
	id, known := m.caller(ctx, cfg, who)
	if known && id.account == InfraAccountID {
		return nil
	}
	if todo = m.reachable(todo, cfg.Region, id.partition); len(todo) == 0 {
		return nil
	}

	// scope is the scope being marked, and blocker what its last activation
	// was blocked by (teardownBlocker, set by watchAPI). noWait: a teardown
	// held the scope earlier this process, so a teardown's wait is not made
	// again. MarkActive runs in this goroutine, one scope at a time, and
	// calls the client and Sleep from it, so these need no lock.
	var scope, blocker string
	noWait := false
	waits := &markWaits{teardown: map[string]time.Duration{}, logged: map[string]bool{}}
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			a, err := factory(cfg, region)
			if err != nil {
				return nil, err
			}
			return watchAPI{api: a, blocker: &blocker}, nil
		},
		ControlRegion: ControlRegion,
		Owner:         Owner,
		Now:           m.now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			if blocker != "" && noWait {
				return errNoWait
			}
			return m.wait(ctx, d, scope, blocker, waits)
		},
	})
	if err != nil {
		_ = m.fail("", err)
		return nil
	}
	for _, s := range todo {
		if m.isSkipped(tableRegion(s)) {
			continue // refused or unreachable earlier in this mark
		}
		key := who + "|" + s
		held := m.heldError(who, key)
		scope, blocker, noWait = s, "", held != nil
		err := c.MarkActive(ctx, Tool, s)
		if err == nil {
			if who != "" {
				m.mu.Lock()
				m.marked[key] = m.now()
				delete(m.held, key)
				m.mu.Unlock()
			}
			continue
		}
		if held != nil && (errors.Is(err, errNoWait) || teardownWait(err)) {
			// A teardown is still in the way: the earlier error stands.
			return held
		}
		// Not a teardown now (gone, or the error is another): this mark's
		// failure is judged afresh, as any other.
		if held != nil {
			m.mu.Lock()
			delete(m.held, key)
			m.mu.Unlock()
		}
		if terr := m.fail(s, unreachable(ctx, err)); terr != nil {
			if who != "" {
				m.mu.Lock()
				m.held[key] = terr
				m.mu.Unlock()
			}
			return terr
		}
	}
	return nil
}

// heldError is the error of the mark a teardown made give up earlier this
// process in the scope key names, or nil. Credentials that cannot be read
// (who "") are never cached.
func (m *marker) heldError(who, key string) error {
	if who == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held[key]
}

// reachable drops from todo every scope whose table these credentials cannot
// reach (globalReachable), logging the first time why.
func (m *marker) reachable(todo []string, cfgRegion, partition string) []string {
	out := todo[:0:0]
	for _, s := range todo {
		r := tableRegion(s)
		if r == ControlRegion && !globalReachable(cfgRegion, partition) {
			continue
		}
		out = append(out, s)
	}
	if len(out) != len(todo) {
		m.mu.Lock()
		if !m.loggedPartition {
			m.loggedPartition = true
			m.debugf("lifecyclemark: not marking calque's lease: its table is in %s, outside these credentials' partition "+
				"(region %q, partition %q); calque's creates here are not fenced from a teardown", ControlRegion, cfgRegion, partition)
		}
		m.mu.Unlock()
	}
	return out
}

// markWaits is what one Mark has waited: for a teardown, by scope, and the
// waits logged, by scope and kind.
type markWaits struct {
	teardown map[string]time.Duration
	logged   map[string]bool
}

// wait is one of lifecycle's polls while a Mark marks scope: blocker is
// "lease" or "sentinel" while a teardown is in the way (teardownBlocker), ""
// while the table is being created (seconds, on the first mark) or a write
// conflicted. Each kind of wait goes to the debug log at once, once per
// scope. Only a teardown's waits count toward waitNotice: past it the user
// is told a teardown holds the lease.
func (m *marker) wait(ctx context.Context, d time.Duration, scope, blocker string, w *markWaits) error {
	m.mu.Lock()
	if k := scope + "|" + blocker; !w.logged[k] {
		w.logged[k] = true
		switch blocker {
		case "":
			m.debugf("lifecyclemark: waiting on the %s table in %s (being created, or a write conflicted)", lifecycle.TableName, where(scope))
		case "sentinel":
			m.debugf("lifecyclemark: waiting on a teardown in %s (it is deleting the %s table)", where(scope), lifecycle.TableName)
		default:
			m.debugf("lifecyclemark: waiting on a teardown in %s (it holds calque's lease)", where(scope))
		}
	}
	if blocker != "" {
		before := w.teardown[scope]
		w.teardown[scope] = before + d
		if before < waitNotice && before+d >= waitNotice {
			_, _ = fmt.Fprintf(m.out, "waiting for calque's teardown lease in %s (a teardown holds it; up to %s)...\n",
				where(scope), lifecycle.DefaultWaitTimeout)
		}
	}
	sleep := m.sleep
	m.mu.Unlock()
	if sleep != nil {
		return sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// caller resolves who cfg's credentials belong to, cached by access key, in
// at most callTimeout. ok is false when it cannot be resolved; the mark then
// goes on as in any account, with the partition unknown.
func (m *marker) caller(ctx context.Context, cfg aws.Config, who string) (caller, bool) {
	m.mu.Lock()
	id, ok := m.accounts[who]
	lookup := m.accountOf
	m.mu.Unlock()
	if ok && who != "" {
		return id, true
	}
	lctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	id, err := lookup(lctx, cfg)
	if err != nil {
		return caller{}, false
	}
	if who != "" {
		m.mu.Lock()
		m.accounts[who] = id
		m.mu.Unlock()
	}
	return id, true
}

// isSkipped reports whether region's table is not to be asked now: it was
// refused this process, or could not be reached within the last
// unreachableFor.
func (m *marker) isSkipped(region string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.skippedLocked(region, m.now())
}

// skippedLocked is isSkipped at now, with m.mu held.
func (m *marker) skippedLocked(region string, now time.Time) bool {
	return m.refusedAll || m.refused[region] || now.Before(m.unreachable[region])
}

// fail records a failed mark of scope ("" when the failure names no scope or
// table): nothing the user sees, one debug log line per kind of failure and
// table region per process (failureLine), no more marks of that table after
// a refusal, and none for unreachableFor after it could not be reached. A
// teardown that made the mark give up is the error it returns, for the
// caller to refuse its create with; any other kind is nil, and the create
// goes on.
func (m *marker) fail(scope string, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if errors.Is(err, errInTest) {
		m.refusedAll = true
		return nil
	}
	region := ""
	if scope != "" {
		region = tableRegion(scope)
	}
	kind := failureKind(err)
	switch {
	case kind == failRefusal && region == "":
		m.refusedAll = true
	case kind == failRefusal:
		m.refused[region] = true
	case kind == failUnreachable && region != "":
		// Passing, unlike a refusal: tried again after the window.
		m.unreachable[region] = m.now().Add(unreachableFor)
	}
	var terr error
	var we *lifecycle.WaitError
	if (kind == failTeardown || kind == failClosing) && errors.As(err, &we) {
		terr = &teardownError{scope: scope, wait: we}
	}
	key := kind + " " + region
	if !m.logged[key] {
		m.logged[key] = true
		m.debugf("%s", failureLine(kind, scope, err))
	}
	return terr
}

// The kinds of failed mark, each logged once per table region.
const (
	failRefusal  = "refusal"  // this identity may not use the table (isRefusal)
	failTeardown = "teardown" // a teardown held the lease all through the wait
	failClosing  = "closing"  // the table was being deleted all through the wait
	failWait     = "wait"     // the wait ran out on anything else (a table transition, contention)
	// failUnreachable: the table could not be reached in callTimeout, or at
	// all (unreachableError); not asked again for unreachableFor.
	failUnreachable = "unreachable"
	failOther       = "other" // throttling, a 5xx, ...
)

// failureKind classifies a failed MarkActive.
func failureKind(err error) string {
	var we *lifecycle.WaitError
	var ue *unreachableError
	switch {
	case isRefusal(err):
		return failRefusal
	case errors.As(err, &ue):
		return failUnreachable
	case errors.As(err, &we) && we.Blocker == "lease":
		return failTeardown
	case errors.As(err, &we) && we.Blocker == "sentinel":
		return failClosing
	case errors.As(err, &we):
		return failWait
	}
	return failOther
}

// where is scope as a reader knows it.
func where(scope string) string {
	switch scope {
	case "":
		return "this account"
	case ScopeGlobal:
		return "calque's global scope (" + ControlRegion + ")"
	}
	return scope
}

// failureLine is the one debug log line for a failed mark of scope, by kind.
// Each says what becomes of the create: refused while a teardown runs, and
// otherwise going on, unfenced.
func failureLine(kind, scope string, err error) string {
	table := "DynamoDB table " + lifecycle.TableName
	if scope != "" {
		table += " in " + tableRegion(scope)
	}
	var we *lifecycle.WaitError
	errors.As(err, &we)
	switch kind {
	case failRefusal:
		return fmt.Sprintf("lifecyclemark: could not mark calque active in %s in the shared-account lifecycle lease (%s): %v. "+
			"This identity may not use the lease, so its creates are not recorded there: the create goes on, not fenced from a "+
			"teardown. It needs %s on %s; spawn setup-account's policy spore-host/spawn-user-lifecycle grants them.",
			where(scope), table, err, strings.Join(RequiredActions, ", "), TableARN)
	case failTeardown:
		return fmt.Sprintf("lifecyclemark: a teardown is running in %s right now: it holds calque's lifecycle lease (%s, heartbeat %s), "+
			"and this mark gave up after waiting %s. The create is refused, as that teardown may delete what calque creates; "+
			"a later mark in this process does not wait for a teardown again. (%s)",
			where(scope), we.Owner, we.Heartbeat.UTC().Format(time.RFC3339), we.Waited.Round(time.Second), table)
	case failClosing:
		return fmt.Sprintf("lifecyclemark: a teardown is deleting the lifecycle table for %s right now, and this mark gave up after "+
			"waiting %s. The create is refused, as that teardown may delete what calque creates; a later mark in this process "+
			"does not wait for a teardown again. (%s)", where(scope), we.Waited.Round(time.Second), table)
	case failWait:
		return fmt.Sprintf("lifecyclemark: gave up marking calque active in %s: %v. The create goes on unmarked and not fenced "+
			"from a teardown; the next create tries again. (%s)", where(scope), err, table)
	case failUnreachable:
		return fmt.Sprintf("lifecyclemark: could not reach the lease for %s within %s: %v. The create goes on unmarked and not "+
			"fenced from a teardown, and this process does not try that table again for %s. (%s)",
			where(scope), callTimeout, err, unreachableFor, table)
	}
	return fmt.Sprintf("lifecyclemark: could not mark calque active in %s: %v. The create goes on unmarked and not fenced from "+
		"a teardown; the next create tries again. (%s)", where(scope), err, table)
}

// isRefusal reports whether err means this identity may not use the table at
// all (rather than a passing failure), so it is not asked again.
func isRefusal(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		code := ae.ErrorCode()
		return strings.Contains(code, "AccessDenied") || strings.Contains(code, "UnrecognizedClient") ||
			strings.Contains(code, "InvalidClientTokenId") || strings.Contains(code, "ExpiredToken")
	}
	s := err.Error()
	return strings.Contains(s, "AccessDenied") || strings.Contains(s, "not authorized")
}

// identity keys the cache: the credentials' access key ID, or "" (no cache)
// when they cannot be read.
func identity(ctx context.Context, cfg aws.Config) string {
	if cfg.Credentials == nil {
		return ""
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return ""
	}
	return creds.AccessKeyID
}
