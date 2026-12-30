package calquetags

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/tagtest"
)

var t0 = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)

func TestFor_SporeHostSetPlusCalqueManaged(t *testing.T) {
	got := For("pool:llama", t0)
	want := map[string]string{
		tags.ManagedBy: "calque",
		tags.Scope:     "pool:llama",
		tags.Created:   "2026-11-16T10:00:00Z",
		tags.Schema:    tags.SchemaVersion,
		Managed:        "true",
	}
	if len(got) != len(want) {
		t.Errorf("For = %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("For[%q] = %q, want %q", k, got[k], v)
		}
	}
}

func TestForRun_EmptyRunIDHasNoScopeOrRunID(t *testing.T) {
	got := ForRun("", t0)
	for _, k := range []string{tags.Scope, RunID} {
		if _, ok := got[k]; ok {
			t.Errorf("ForRun(\"\")[%q] present, want absent", k)
		}
	}
	if !tags.IsManagedBy(got, tags.ToolCalque) {
		t.Errorf("ForRun(\"\") = %v, want managed-by=calque", got)
	}
	r := ForRun("r1", t0)
	if r[tags.Scope] != "run:r1" || r[RunID] != "r1" {
		t.Errorf("ForRun(r1) = %v, want scope run:r1 and calque:run-id r1", r)
	}
}

func TestValue_ReplacesIllegalCharactersAndCaps(t *testing.T) {
	if got := Value("meta-llama/Llama-3.1 8B@sha256:ab+c=d_e"); got != "meta-llama/Llama-3.1 8B@sha256:ab+c=d_e" {
		t.Errorf("legal value changed: %q", got)
	}
	if got := Value(`run#1;"x"`); got != "run_1__x_" {
		t.Errorf("Value = %q, want illegal characters replaced", got)
	}
	if got := Value(strings.Repeat("a", 300)); len(got) != 256 {
		t.Errorf("len(Value(300 chars)) = %d, want 256", len(got))
	}
}

func TestConverge_KeepsFirstCreatedAndFixesTheRest(t *testing.T) {
	want := For("pool:m", t0)
	// calque's own resource from an older calque, managed-by=calque and
	// nothing else, gets the rest of the set.
	if got := Converge(map[string]string{tags.ManagedBy: "calque"}, want); len(got) != len(want)-1 || got[tags.Scope] != "pool:m" {
		t.Errorf("Converge(managed-by=calque only) = %v, want the rest of %v", got, want)
	}
	// An already-tagged resource gets nothing, even though want's created is newer.
	have := For("pool:m", t0.Add(-48*time.Hour))
	if got := Converge(have, want); len(got) != 0 {
		t.Errorf("Converge(tagged) = %v, want nothing (created is never moved)", got)
	}
	// A stale key of calque's own is corrected.
	have[tags.Scope] = "pool:old"
	if got := Converge(have, want); len(got) != 1 || got[tags.Scope] != "pool:m" {
		t.Errorf("Converge(stale scope) = %v, want only the scope", got)
	}
}

// TestConverge_WritesNothingOnAResourceNotCalques (calque#266, calque#230):
// another tool's managed-by is never overwritten, and a resource with no
// managed-by, matched only by its name, is not given calque's tags.
func TestConverge_WritesNothingOnAResourceNotCalques(t *testing.T) {
	want := For("pool:m", t0)
	for name, have := range map[string]map[string]string{
		"untagged":       nil,
		"spawn's legacy": {"spawn:managed": "true", "spawn:created-by": "spawn"},
		"lagotto's":      {tags.ManagedBy: string(tags.ToolLagotto)},
		"spawn's":        {tags.ManagedBy: string(tags.ToolSpawn), tags.Scope: "pool:m"},
		"empty value":    {tags.ManagedBy: ""},
	} {
		if got := Converge(have, want); len(got) != 0 {
			t.Errorf("Converge(%s) = %v, want nothing", name, got)
		}
	}
}

// TestCheckOwned: only managed-by=calque passes; the refusal says whose it
// is, or that it has no managed-by and how to tag it.
func TestCheckOwned(t *testing.T) {
	if err := CheckOwned(KindRole, "calque-pool-worker", "", For(ScopePoolWorkers, t0)); err != nil {
		t.Errorf("CheckOwned(calque's) = %v", err)
	}
	foreign := CheckOwned(KindRole, "calque-pool-worker", "", map[string]string{tags.ManagedBy: "lagotto", Managed: "true"})
	var nc *NotCalquesError
	if !errors.As(foreign, &nc) || !errors.Is(foreign, ErrNotCalques) || nc.Owner != "lagotto" {
		t.Fatalf("CheckOwned(lagotto's) = %#v, want a NotCalquesError naming lagotto", foreign)
	}
	for _, want := range []string{"IAM role calque-pool-worker", "spore-host:managed-by=lagotto", "lagotto's, not calque's", "will not use or delete it"} {
		if !strings.Contains(foreign.Error(), want) {
			t.Errorf("foreign refusal %q lacks %q", foreign, want)
		}
	}
	// calque:managed=true and spawn:managed=true do not make it calque's.
	untagged := CheckOwned(KindRole, "calque-pool-worker", "", map[string]string{Managed: "true", "spawn:managed": "true"})
	if !errors.As(untagged, &nc) || nc.Owner != "" || !nc.SpawnLegacy {
		t.Fatalf("CheckOwned(untagged) = %#v, want a NotCalquesError with no owner", untagged)
	}
	for _, want := range []string{"IAM role calque-pool-worker", "no spore-host:managed-by tag", "only spawn's legacy",
		"aws iam tag-role --role-name calque-pool-worker --tags Key=spore-host:managed-by,Value=calque", "Otherwise delete it"} {
		if !strings.Contains(untagged.Error(), want) {
			t.Errorf("untagged refusal %q lacks %q", untagged, want)
		}
	}
	for kind, want := range map[Kind]string{
		KindInstanceProfile: "aws iam tag-instance-profile --instance-profile-name n --tags",
		KindQueue:           "aws sqs tag-queue --queue-url https://q/n --tags spore-host:managed-by=calque",
		KindSecurityGroup:   "aws ec2 create-tags --resources https://q/n --tags",
	} {
		id := "https://q/n"
		if kind == KindInstanceProfile {
			id = ""
		}
		if err := CheckOwned(kind, "n", id, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckOwned(%s) = %v, want it to say %q", kind, err, want)
		}
	}
}

func TestObjectTagging(t *testing.T) {
	q, err := url.ParseQuery(ObjectTagging("run-7"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{tags.ManagedBy: "calque", RunID: "run-7", tags.Scope: "run:run-7", Managed: "true"} {
		if q.Get(k) != v {
			t.Errorf("ObjectTagging[%q] = %q, want %q", k, q.Get(k), v)
		}
	}
	if len(q) > 10 {
		t.Errorf("ObjectTagging has %d tags; S3 allows 10 per object", len(q))
	}
	if q, _ := url.ParseQuery(ObjectTagging("")); q.Has(RunID) || q.Get(tags.ManagedBy) != "calque" {
		t.Errorf("ObjectTagging(\"\") = %v, want managed-by and no run id", q)
	}
}

// fakePut records PutObject calls; deny makes a tagged call fail AccessDenied.
type fakePut struct {
	mu     sync.Mutex
	deny   bool
	bodies []string
	tagged []bool
}

func (f *fakePut) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := io.ReadAll(in.Body)
	f.bodies = append(f.bodies, string(b))
	f.tagged = append(f.tagged, in.Tagging != nil)
	if f.deny && in.Tagging != nil {
		return nil, &awstest.APIError{Code: "AccessDenied", Message: "s3:PutObjectTagging"}
	}
	return &s3.PutObjectOutput{}, nil
}

func resetObjectTagging(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := Warn
	Warn = &buf
	objectTaggingDenied.Store(false)
	objectTaggingWarn = sync.Once{}
	t.Cleanup(func() {
		Warn = prev
		objectTaggingDenied.Store(false)
		objectTaggingWarn = sync.Once{}
	})
	return &buf
}

// TestPutObject_TagsAndPassesTagtest drives a real S3 client through
// tagtest: the object goes out with managed-by=calque in its Tagging.
func TestPutObject_TagsAndPassesTagtest(t *testing.T) {
	resetObjectTagging(t)
	var got *s3.PutObjectInput
	cfg := awstest.Config(awstest.Services{"S3": func(op string, in any) (any, error) {
		got = in.(*s3.PutObjectInput)
		return &s3.PutObjectOutput{}, nil
	}})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)
	_, err := PutObject(context.Background(), s3.NewFromConfig(cfg), &s3.PutObjectInput{
		Bucket: aws.String("b"), Key: aws.String("runs/r/x"), Body: strings.NewReader("x"),
	}, ObjectTagging("r"))
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !strings.Contains(aws.ToString(got.Tagging), "calque%3Arun-id=r") {
		t.Errorf("Tagging = %q, want it to carry calque:run-id=r", aws.ToString(got.Tagging))
	}
}

// TestPutObject_AccessDeniedFallsBackUntaggedOnce: without
// s3:PutObjectTagging the write is resent untagged with the same body, a
// warning is printed once, and later writes don't ask for tags again.
func TestPutObject_AccessDeniedFallsBackUntaggedOnce(t *testing.T) {
	warn := resetObjectTagging(t)
	f := &fakePut{deny: true}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := PutObject(ctx, f, &s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: strings.NewReader("body")}, ObjectTagging("r")); err != nil {
			t.Fatalf("PutObject %d: %v", i, err)
		}
	}
	if want := []bool{true, false, false}; len(f.tagged) != 3 || f.tagged[0] != want[0] || f.tagged[1] != want[1] || f.tagged[2] != want[2] {
		t.Errorf("tagged per call = %v, want %v (one refused tagged try, then untagged)", f.tagged, want)
	}
	for i, b := range f.bodies {
		if b != "body" {
			t.Errorf("call %d sent body %q, want the full body (rewound for the resend)", i, b)
		}
	}
	if n := strings.Count(warn.String(), "[tags] WARNING"); n != 1 {
		t.Errorf("warned %d times, want once: %q", n, warn.String())
	}
}

// TestPutObject_OtherErrorsAreReturned: a refusal that isn't AccessDenied is
// the caller's, not retried.
func TestPutObject_OtherErrorsAreReturned(t *testing.T) {
	resetObjectTagging(t)
	cfg := awstest.Config(awstest.Services{"S3": func(string, any) (any, error) {
		return nil, &awstest.APIError{Code: "NoSuchBucket"}
	}})
	if _, err := PutObject(context.Background(), s3.NewFromConfig(cfg), &s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k")}, ObjectTagging("r")); err == nil {
		t.Fatal("PutObject: want the NoSuchBucket error")
	}
}

// TestEnsureRoleTags_ConvergesCalquesRole: a role and profile of calque's
// from an older calque carry managed-by=calque but not the rest of the set.
// EnsureRoleTags adds the rest to both, keeps the first spore-host:created,
// and a second call writes nothing.
func TestEnsureRoleTags_ConvergesCalquesRole(t *testing.T) {
	f := awstest.NewIAM()
	f.SeedRole("calque-pool-worker", map[string]string{tags.ManagedBy: "calque", tags.Created: "2026-11-01T10:00:00Z"})
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
	if err := EnsureRoleTags(context.Background(), c, "calque-pool-worker", For(ScopePoolWorkers, t0)); err != nil {
		t.Fatal(err)
	}
	for _, got := range []map[string]string{f.RoleTags("calque-pool-worker"), f.ProfileTags("calque-pool-worker")} {
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != ScopePoolWorkers || got[Managed] != "true" ||
			got[tags.Created] != "2026-11-01T10:00:00Z" {
			t.Errorf("tags = %v, want calque's set, the first created kept", got)
		}
	}
	before := len(f.Ops())
	if err := EnsureRoleTags(context.Background(), c, "calque-pool-worker", For(ScopePoolWorkers, t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	for _, op := range f.Ops()[before:] {
		if !strings.HasPrefix(op, "Get") {
			t.Errorf("second EnsureRoleTags called %s; want reads only", op)
		}
	}
}

// writesTo returns the IAM operations in ops that change something.
func writesTo(ops []string) []string {
	var w []string
	for _, op := range ops {
		if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") {
			w = append(w, op)
		}
	}
	return w
}

// TestEnsureRoleTags_RefusesARoleNotCalques (calque#266, calque#230): a role
// with calque's name whose managed-by names another tool, or names none (an
// older calque's, carrying only spawn's legacy tags, or one with no tags at
// all), is refused: a NotCalquesError for the role and for its profile, and
// nothing written to either. Before calque#230 the unmanaged one was tagged
// managed-by=calque (adopted by its name), and before calque#266 another
// tool's was retagged.
func TestEnsureRoleTags_RefusesARoleNotCalques(t *testing.T) {
	for name, tc := range map[string]struct {
		seeded map[string]string
		owner  string
	}{
		"other tool":     {with(legacy(), map[string]string{tags.ManagedBy: string(tags.ToolLagotto)}), "lagotto"},
		"shared":         {with(legacy(), map[string]string{tags.ManagedBy: string(tags.ToolShared)}), "spore-host"},
		"spawn's":        {map[string]string{tags.ManagedBy: string(tags.ToolSpawn)}, "spawn"},
		"spawn's legacy": {legacy(), ""},
		"untagged":       {nil, ""},
		"calque:managed": {map[string]string{Managed: "true"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := awstest.NewIAM()
			f.SeedRole("calque-pool-worker", tc.seeded)
			c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
			err := EnsureRoleTags(context.Background(), c, "calque-pool-worker", For(ScopePoolWorkers, t0))
			if !errors.Is(err, ErrNotCalques) {
				t.Fatalf("EnsureRoleTags = %v, want a refusal (ErrNotCalques)", err)
			}
			for _, want := range []string{"IAM role calque-pool-worker", "IAM instance profile calque-pool-worker"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name the %s", err, want)
				}
			}
			if tc.owner != "" && !strings.Contains(err.Error(), "managed-by="+tc.owner) {
				t.Errorf("refusal %q does not name the owner %s", err, tc.owner)
			}
			if w := writesTo(f.Ops()); len(w) != 0 {
				t.Errorf("wrote %v to a role that is not calque's", w)
			}
			for what, got := range map[string]map[string]string{"role": f.RoleTags("calque-pool-worker"), "profile": f.ProfileTags("calque-pool-worker")} {
				if len(got) != len(tc.seeded) {
					t.Errorf("%s tags = %v, want them as seeded, %v", what, got, tc.seeded)
				}
				for k, v := range tc.seeded {
					if got[k] != v {
						t.Errorf("%s tag %s = %q, want %q kept", what, k, got[k], v)
					}
				}
			}
		})
	}
}

// TestEnsureRoleTags_RefusesBothWhenOnlyTheProfileIsNotCalques: a role of
// calque's in a profile another tool's managed-by names: neither is written.
func TestEnsureRoleTags_RefusesBothWhenOnlyTheProfileIsNotCalques(t *testing.T) {
	f := awstest.NewIAM()
	f.SeedRole("calque-fleet-worker", with(map[string]string{tags.ManagedBy: "calque"}, legacy()))
	f.SeedProfileTags("calque-fleet-worker", map[string]string{tags.ManagedBy: "lagotto"})
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
	err := EnsureRoleTags(context.Background(), c, "calque-fleet-worker", For(ScopeFleetWorkers, t0))
	if !errors.Is(err, ErrNotCalques) || !strings.Contains(err.Error(), "IAM instance profile calque-fleet-worker is tagged spore-host:managed-by=lagotto") ||
		strings.Contains(err.Error(), "IAM role calque-fleet-worker") {
		t.Fatalf("EnsureRoleTags = %v, want the profile refused, naming lagotto", err)
	}
	if w := writesTo(f.Ops()); len(w) != 0 {
		t.Errorf("wrote %v", w)
	}
}

// TestCheckRole: the check before spawn's CreateOrGetInstanceProfile. A role
// and profile that do not exist pass (spawn creates them tagged as calque's),
// as do calque's; one that is not calque's is refused, naming it; a read that
// fails is an error, not a refusal. It writes nothing.
func TestCheckRole(t *testing.T) {
	ctx := context.Background()
	f := awstest.NewIAM()
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
	if err := CheckRole(ctx, c, "calque-real-run-0123456789abcdef"); err != nil {
		t.Errorf("CheckRole(missing) = %v, want nil: spawn creates it", err)
	}
	f.SeedRole("calque-pool-worker", For(ScopePoolWorkers, t0))
	if err := CheckRole(ctx, c, "calque-pool-worker"); err != nil {
		t.Errorf("CheckRole(calque's) = %v", err)
	}
	f.SeedRole("calque-fleet-worker", map[string]string{tags.ManagedBy: "lagotto"})
	err := CheckRole(ctx, c, "calque-fleet-worker")
	var nc *NotCalquesError
	if !errors.As(err, &nc) || nc.Owner != "lagotto" || !strings.Contains(err.Error(), "IAM role calque-fleet-worker is tagged spore-host:managed-by=lagotto") {
		t.Errorf("CheckRole(lagotto's) = %v, want a refusal naming the role and lagotto", err)
	}
	f.SeedRole("calque-real-run-fedcba9876543210", legacy())
	if err := CheckRole(ctx, c, "calque-real-run-fedcba9876543210"); !errors.Is(err, ErrNotCalques) ||
		!strings.Contains(err.Error(), "aws iam tag-role --role-name calque-real-run-fedcba9876543210") {
		t.Errorf("CheckRole(spawn's legacy only) = %v, want a refusal saying how to tag it", err)
	}
	if w := writesTo(f.Ops()); len(w) != 0 {
		t.Errorf("CheckRole wrote %v", w)
	}
	f.Refuse("GetRole", &awstest.APIError{Code: "AccessDenied", Message: "iam:GetRole"})
	if err := CheckRole(ctx, c, "calque-pool-worker"); err == nil || errors.Is(err, ErrNotCalques) || !IsAccessDenied(err) {
		t.Errorf("CheckRole with GetRole denied = %v, want the AccessDenied, not a refusal", err)
	}
}

func TestEnsureRoleTags_ReportsFailure(t *testing.T) {
	cfg := awstest.Config(awstest.Services{"IAM": func(op string, _ any) (any, error) {
		return nil, &awstest.APIError{Code: "AccessDenied", Message: op}
	}})
	if err := EnsureRoleTags(context.Background(), iam.NewFromConfig(cfg), "r", For("", t0)); err == nil || !IsAccessDenied(err) {
		t.Errorf("EnsureRoleTags = %v, want the AccessDenied", err)
	}
}

// legacy is spawn's legacy ownership set (spawnLegacyKeys), as spawn's
// library stamped it on every role and profile it created before spawn
// v0.186.0.
func legacy() map[string]string {
	return map[string]string{
		"spawn:managed": "true", "spawn:created-by": "spawn",
		"spawn:created-at": "2026-11-01T10:00:00Z", "spawn:created": "2026-11-01T10:00:00Z",
	}
}

func with(m map[string]string, more ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, x := range append([]map[string]string{m}, more...) {
		for k, v := range x {
			out[k] = v
		}
	}
	return out
}

// untagCalls returns the UntagRole/UntagInstanceProfile inputs h saw.
type untagCalls struct {
	mu      sync.Mutex
	role    [][]string
	profile [][]string
}

func (u *untagCalls) wrap(h awstest.Handler) awstest.Handler {
	return func(op string, in any) (any, error) {
		u.mu.Lock()
		switch v := in.(type) {
		case *iam.UntagRoleInput:
			u.role = append(u.role, v.TagKeys)
		case *iam.UntagInstanceProfileInput:
			u.profile = append(u.profile, v.TagKeys)
		}
		u.mu.Unlock()
		return h(op, in)
	}
}

// TestEnsureRoleTags_RemovesSpawnsLegacyTagsFromCalqueRoles (calque#264,
// spore-host/libs#87 step 2): a role and profile tagged managed-by=calque
// that still carry spawn's legacy ownership keys lose exactly the keys each
// carries, in one call each, and keep every other tag. A second call writes
// nothing.
func TestEnsureRoleTags_RemovesSpawnsLegacyTagsFromCalqueRoles(t *testing.T) {
	f := awstest.NewIAM()
	const name = "calque-real-run-0123456789abcdef"
	calque := with(For(BucketScope("b"), t0), map[string]string{"cost-center": "ml", "spawn:last-launch": "kept"})
	f.SeedRole(name, with(calque, legacy()))
	// The profile carries only spawn's pair.
	f.SeedProfileTags(name, with(calque, map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}))
	var u untagCalls
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": u.wrap(f.Handle)}))
	if err := EnsureRoleTags(context.Background(), c, name, For(BucketScope("b"), t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(u.role), "[[spawn:managed spawn:created-by spawn:created-at spawn:created]]"; got != want {
		t.Errorf("UntagRole keys = %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(u.profile), "[[spawn:managed spawn:created-by]]"; got != want {
		t.Errorf("UntagInstanceProfile keys = %s, want %s", got, want)
	}
	for what, got := range map[string]map[string]string{"role": f.RoleTags(name), "profile": f.ProfileTags(name)} {
		if !reflect.DeepEqual(got, calque) {
			t.Errorf("%s tags = %v, want exactly %v", what, got, calque)
		}
	}
	before := len(f.Ops())
	if err := EnsureRoleTags(context.Background(), c, name, For(BucketScope("b"), t0.Add(2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	for _, op := range f.Ops()[before:] {
		if strings.HasPrefix(op, "Tag") || strings.HasPrefix(op, "Untag") {
			t.Errorf("second EnsureRoleTags called %s; want reads only", op)
		}
	}
}

// TestWarnRoleTags_RefusedUntagWarnsAndContinues: a refused UntagRole or
// UntagInstanceProfile is a warning naming both permissions, apart from the
// tagging one, and the tagging still happens.
func TestWarnRoleTags_RefusedUntagWarnsAndContinues(t *testing.T) {
	warn := resetObjectTagging(t)
	f := awstest.NewIAM()
	f.SeedRole("calque-fleet-worker", with(For(ScopeFleetWorkers, t0), legacy()))
	f.SeedProfileTags("calque-fleet-worker", with(map[string]string{tags.ManagedBy: "calque"}, legacy()))
	f.Refuse("UntagRole", &awstest.APIError{Code: "AccessDenied", Message: "iam:UntagRole"})
	f.Refuse("UntagInstanceProfile", &awstest.APIError{Code: "AccessDenied", Message: "iam:UntagInstanceProfile"})
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
	if err := WarnRoleTags(context.Background(), c, "calque-fleet-worker", For(ScopeFleetWorkers, t0)); err != nil {
		t.Fatalf("WarnRoleTags = %v, want nil: a refused untag is a warning", err)
	}
	out := warn.String()
	if strings.Count(out, "[tags] WARNING") != 1 || !strings.Contains(out, "needs iam:UntagRole and iam:UntagInstanceProfile") ||
		!strings.Contains(out, "remove spawn:managed, spawn:created-by, spawn:created-at, spawn:created from role calque-fleet-worker") ||
		!strings.Contains(out, "from instance profile calque-fleet-worker") {
		t.Errorf("warning = %q, want one naming the untag permissions, the keys, the role and the profile", out)
	}
	if got := f.ProfileTags("calque-fleet-worker"); got[tags.Scope] != ScopeFleetWorkers || got["spawn:managed"] != "true" {
		t.Errorf("profile tags = %v, want calque's set added and spawn's keys left", got)
	}
	if err := EnsureRoleTags(context.Background(), c, "calque-fleet-worker", For(ScopeFleetWorkers, t0)); err == nil || !IsAccessDenied(err) {
		t.Errorf("EnsureRoleTags = %v, want the AccessDenied", err)
	}
}

// TestWarnRoleTags_ReturnsTheRefusal: a role that is not calque's is the one
// outcome WarnRoleTags returns rather than warns about, so the caller stops.
func TestWarnRoleTags_ReturnsTheRefusal(t *testing.T) {
	warn := resetObjectTagging(t)
	f := awstest.NewIAM()
	f.SeedRole("calque-pool-worker", map[string]string{tags.ManagedBy: "lagotto"})
	c := iam.NewFromConfig(awstest.Config(awstest.Services{"IAM": f.Handle}))
	if err := WarnRoleTags(context.Background(), c, "calque-pool-worker", For(ScopePoolWorkers, t0)); !errors.Is(err, ErrNotCalques) {
		t.Errorf("WarnRoleTags = %v, want the refusal", err)
	}
	if warn.Len() != 0 {
		t.Errorf("warned %q; the refusal is returned, not warned about", warn.String())
	}
}
