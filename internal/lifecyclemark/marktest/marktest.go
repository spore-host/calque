// Package marktest points internal/lifecyclemark at an in-memory lifecycle
// table, for the tests of calque's creators (calque#252). It never reaches
// AWS.
//
// Test-only by intent: nothing outside _test.go files imports it.
package marktest

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/calque/internal/lifecyclemark"
)

// Lease is calque's lease table for one test, and what the marks did.
type Lease struct {
	// Table is the lifecycle table in lifecyclemark.ControlRegion.
	Table *lifecycletest.Fake
	// User is what the marks showed the user (stderr): only the long-wait
	// notice ever goes there.
	User *bytes.Buffer
	// Debug is calque's debug log, where every failed mark goes.
	Debug *bytes.Buffer

	mu     sync.Mutex
	events *[]string
}

// Install makes every mark in this test binary use a fresh in-memory table,
// with no real waits, until the test ends. events, when not nil, gets
// "lease:<op>" for each call the marks make on the table, so a test can
// order them against the creates its fakes record in the same slice.
func Install(t testing.TB, events *[]string) *Lease {
	t.Helper()
	l := &Lease{Table: lifecycletest.New(), User: &bytes.Buffer{}, Debug: &bytes.Buffer{}, events: events}
	if events != nil {
		l.Table.Hook = func(_ context.Context, op string) { l.Record("lease:" + op) }
	}
	restore := lifecyclemark.Override(func(aws.Config, string) (lifecycle.API, error) { return l.Table, nil }, l.User,
		func(format string, args ...any) { _, _ = fmt.Fprintf(l.Debug, format+"\n", args...) })
	restoreSleep := lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil })
	t.Cleanup(func() { restoreSleep(); restore() })
	return l
}

// Record appends event to the events slice Install was given.
func (l *Lease) Record(event string) {
	if l.events == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.events = append(*l.events, event)
}

// Events is a copy of the events recorded so far.
func (l *Lease) Events() []string {
	if l.events == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), *l.events...)
}

// Hold has a teardown claim calque's lease, as spawn's reaper and `calque
// teardown --mode reap` do, and keeps it live: every mark then waits out
// lifecycle's whole wait and fails with lifecyclemark.ErrTeardownRunning.
// The claim is made now, by the real clock, which the marks also use.
func (l *Lease) Hold(t testing.TB) *lifecycle.Lease {
	t.Helper()
	ctx := context.Background()
	at := time.Now().Add(-lifecycle.DefaultMarkBound - time.Minute)
	reaper, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return l.Table, nil },
		ControlRegion: lifecyclemark.ControlRegion, Owner: "spawn-ttl-reaper",
		Now:   func() time.Time { return at },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	hook := l.Table.Hook
	l.Table.Hook = nil // the teardown's own calls are not the marks'
	defer func() { l.Table.Hook = hook }()
	// A creator marked the scope once, longer ago than the mark bound, so
	// the teardown may claim it now.
	if err := reaper.MarkActive(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	at = time.Now()
	it, _, err := reaper.Observe(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal, false)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := reaper.ClaimIfUnchanged(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal, 0, lifecycle.ExpectOf(it, true))
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

// Deny makes every call on the table fail with code (AccessDeniedException,
// ThrottlingException, ...).
func (l *Lease) Deny(code string) {
	l.Table.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: code, Message: "marktest: " + code}
	}
}

// Item is calque's lease item as the table has it, and whether there is one.
func (l *Lease) Item(t testing.TB) (lifecycle.Item, bool) {
	t.Helper()
	c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return l.Table, nil },
		ControlRegion: lifecyclemark.ControlRegion})
	if err != nil {
		t.Fatal(err)
	}
	hook, fail := l.Table.Hook, l.Table.Err
	l.Table.Hook, l.Table.Err = nil, nil // reading it is not a mark's call
	defer func() { l.Table.Hook, l.Table.Err = hook, fail }()
	it, ok, err := c.Get(context.Background(), lifecyclemark.Tool, lifecyclemark.ScopeGlobal)
	if err != nil {
		t.Fatal(err)
	}
	return it, ok
}

// Marked reports whether a mark succeeded in this test: calque's item holds
// a pulse from the last few minutes and no teardown's lease.
func (l *Lease) Marked(t testing.TB) bool {
	t.Helper()
	it, ok := l.Item(t)
	return ok && it.Lease == nil && it.State == lifecycle.StateActive && time.Since(it.PulseAt) < 5*time.Minute
}

// Config is an aws.Config with static credentials (access key key) in
// region, for a mark to key its cache on; the creates under test use their
// own clients or Handlers.
func Config(region, key string) aws.Config {
	return aws.Config{Region: region, Credentials: credentials.NewStaticCredentialsProvider(key, "secret", "")}
}
