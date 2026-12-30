package pool

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/calquetags"
	calexec "github.com/spore-host/calque/internal/exec"
	warm "github.com/spore-host/calque/worker/warm-runner"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/tagtest"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
)

// ---- calque#227: everything the pool package creates is tagged ---------------

// sqsService answers GetQueueUrl/CreateQueue/ListQueueTags/TagQueue for one
// queue, recording the CreateQueue input; the queue's tags are whatever create
// set, or tags when it exists before the create.
type sqsService struct {
	mu     sync.Mutex
	create *sqs.CreateQueueInput
	// exists says the queue exists before any CreateQueue, tagged tags.
	exists bool
	tags   map[string]string
	tagged []map[string]string // TagQueue calls
	// createErrs are returned by successive CreateQueue calls before one
	// succeeds.
	createErrs []error
}

func (s *sqsService) handle(op string, in any) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch v := in.(type) {
	case *sqs.GetQueueUrlInput:
		if !s.exists && s.create == nil {
			return nil, &sqstypes.QueueDoesNotExist{Message: awssdk.String("no queue " + awssdk.ToString(v.QueueName))}
		}
		return &sqs.GetQueueUrlOutput{QueueUrl: awssdk.String("https://sqs.test/" + awssdk.ToString(v.QueueName))}, nil
	case *sqs.CreateQueueInput:
		if len(s.createErrs) > 0 {
			err := s.createErrs[0]
			s.createErrs = s.createErrs[1:]
			return nil, err
		}
		s.create = v
		if !s.exists && s.tags == nil {
			s.tags = v.Tags
		}
		return &sqs.CreateQueueOutput{QueueUrl: awssdk.String("https://sqs.test/" + awssdk.ToString(v.QueueName))}, nil
	case *sqs.ListQueueTagsInput:
		return &sqs.ListQueueTagsOutput{Tags: s.tags}, nil
	case *sqs.TagQueueInput:
		s.tagged = append(s.tagged, v.Tags)
		return &sqs.TagQueueOutput{}, nil
	}
	return nil, awstest.Unhandled("SQS", op)
}

func captureTagWarn(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := calquetags.Warn
	calquetags.Warn = &buf
	t.Cleanup(func() { calquetags.Warn = prev })
	return &buf
}

// TestCreatePoolQueue_TaggedAtCreate: the pool queue's CreateQueue carries
// managed-by=calque (tagtest), scope pool:<model> and calque:pool-model, and
// states its message retention instead of relying on the SQS default.
func TestCreatePoolQueue_TaggedAtCreate(t *testing.T) {
	svc := &sqsService{}
	cfg := awstest.Config(awstest.Services{"SQS": svc.handle})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)

	if _, err := CreatePoolQueue(context.Background(), cfg, sqs.NewFromConfig(cfg), "llama", 900); err != nil {
		t.Fatal(err)
	}
	got := svc.create.Tags
	for k, v := range map[string]string{tags.Scope: "pool:llama", calquetags.PoolModel: "llama", calquetags.Managed: "true"} {
		if got[k] != v {
			t.Errorf("Tags[%q] = %q, want %q", k, got[k], v)
		}
	}
	if r := svc.create.Attributes["MessageRetentionPeriod"]; r != "345600" {
		t.Errorf("MessageRetentionPeriod = %q, want 345600 (SQS's default, which existing pool queues have)", r)
	}
	if len(svc.tagged) != 0 {
		t.Errorf("TagQueue called %v on a queue tagged at create", svc.tagged)
	}
}

// TestCreateRunQueue_TaggedAtCreate: the fleet run queue likewise.
func TestCreateRunQueue_TaggedAtCreate(t *testing.T) {
	svc := &sqsService{}
	cfg := awstest.Config(awstest.Services{"SQS": svc.handle})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)

	if _, err := CreateRunQueue(context.Background(), cfg, sqs.NewFromConfig(cfg), "run-9", 900); err != nil {
		t.Fatal(err)
	}
	got := svc.create.Tags
	for k, v := range map[string]string{tags.Scope: "run:run-9", calquetags.FleetRun: "run-9", calquetags.RunID: "run-9"} {
		if got[k] != v {
			t.Errorf("Tags[%q] = %q, want %q", k, got[k], v)
		}
	}
}

// TestCreatePoolQueue_ConvergesCalquesExistingQueue: CreateQueue returns an
// existing queue as is, so a pool queue of calque's that an older calque
// tagged only managed-by=calque keeps lacking the rest unless calque reads
// its tags back and adds the missing ones.
func TestCreatePoolQueue_ConvergesCalquesExistingQueue(t *testing.T) {
	f := newFakeSQS()
	f.seedQueue(PoolQueueName("llama"), 0, 0) // managed-by=calque only
	if _, err := CreatePoolQueue(context.Background(), awssdk.Config{}, f, "llama", 900); err != nil {
		t.Fatal(err)
	}
	got := f.tagsOf(PoolQueueName("llama"))
	if !tags.IsManagedBy(got, tags.ToolCalque) || got[calquetags.PoolModel] != "llama" || got[tags.Scope] != "pool:llama" {
		t.Errorf("existing queue's tags = %v, want calque's set added by TagQueue", got)
	}
}

// TestQueueCreators_RefuseAQueueNotCalques (calque#230, calque#266): an
// existing queue with calque's name that has no managed-by (an older
// calque's, no longer adopted by its name) or another tool's is refused
// before CreateQueue, naming the queue, and nothing is written to it. Before
// calque#230 the untagged one was tagged as calque's.
func TestQueueCreators_RefuseAQueueNotCalques(t *testing.T) {
	for name, create := range queueCreators {
		for what, tc := range map[string]struct {
			tags map[string]string
			want string
		}{
			"untagged":       {map[string]string{}, "has calque's name but no spore-host:managed-by tag"},
			"calque:managed": {map[string]string{calquetags.Managed: "true"}, "aws sqs tag-queue --queue-url"},
			"another tool's": {map[string]string{tags.ManagedBy: "spawn"}, "is tagged spore-host:managed-by=spawn"},
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				svc := &sqsService{exists: true, tags: tc.tags}
				cfg := awstest.Config(awstest.Services{"SQS": svc.handle})
				_, err := create(context.Background(), cfg, sqs.NewFromConfig(cfg))
				if !errors.Is(err, calquetags.ErrNotCalques) || !strings.Contains(err.Error(), "SQS queue calque-") || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%s = %v; want a refusal naming the queue, with %q", name, err, tc.want)
				}
				if svc.create != nil || len(svc.tagged) != 0 {
					t.Errorf("CreateQueue %+v / TagQueue %v on a queue that is not calque's", svc.create, svc.tagged)
				}
			})
		}
	}
}

// TestQueueCreators_RefuseAQueueWhoseTagsCannotBeRead: an existing queue
// whose owner cannot be read is not used either.
func TestQueueCreators_RefuseAQueueWhoseTagsCannotBeRead(t *testing.T) {
	svc := &sqsService{exists: true, tags: map[string]string{tags.ManagedBy: "calque"}}
	cfg := awstest.Config(awstest.Services{"SQS": func(op string, in any) (any, error) {
		if op == "ListQueueTags" {
			return nil, &awstest.APIError{Code: "AccessDenied", Message: "sqs:ListQueueTags"}
		}
		return svc.handle(op, in)
	}})
	_, err := CreatePoolQueue(context.Background(), cfg, sqs.NewFromConfig(cfg), "llama", 900)
	if err == nil || !strings.Contains(err.Error(), "needs sqs:ListQueueTags") || svc.create != nil {
		t.Errorf("CreatePoolQueue = %v (CreateQueue %+v); want it stopped, naming sqs:ListQueueTags", err, svc.create)
	}
}

// TestCreateQueue_AccessDeniedCreatesUntagged: without sqs:TagQueue a tagged
// CreateQueue is refused. The queue is then created untagged with a
// warning, rather than failing the pool (spawn's taskpool does the same).
func TestCreateQueue_AccessDeniedCreatesUntagged(t *testing.T) {
	warn := captureTagWarn(t)
	svc := &sqsService{createErrs: []error{&awstest.APIError{Code: "AccessDenied", Message: "sqs:TagQueue"}}}
	cfg := awstest.Config(awstest.Services{"SQS": svc.handle})
	tagtest.New(t, tags.ToolCalque, tagtest.Allow{
		Service: "SQS", Operation: "CreateQueue",
		Reason: "this test's second CreateQueue is the deliberate untagged fallback for a caller without sqs:TagQueue",
	}).Install(&cfg)

	if _, err := CreatePoolQueue(context.Background(), cfg, sqs.NewFromConfig(cfg), "llama", 900); err != nil {
		t.Fatal(err)
	}
	if svc.create == nil || svc.create.Tags != nil {
		t.Errorf("fallback CreateQueue tags = %v, want none", svc.create)
	}
	if !strings.Contains(warn.String(), "sqs:TagQueue") {
		t.Errorf("warning = %q, want it to name sqs:TagQueue", warn.String())
	}
}

// TestCreateQueue_AlreadyExistsRetriesUntagged: if SQS ever counted tags
// toward CreateQueue's must-match rule, an existing queue's tagged create
// would fail QueueAlreadyExists; the untagged retry then gets the queue and
// TagQueue tags it.
func TestCreateQueue_AlreadyExistsRetriesUntagged(t *testing.T) {
	svc := &sqsService{createErrs: []error{&sqstypes.QueueNameExists{Message: awssdk.String("tags differ")}},
		exists: true, tags: map[string]string{tags.ManagedBy: "calque"}}
	cfg := awstest.Config(awstest.Services{"SQS": svc.handle})
	if _, err := CreatePoolQueue(context.Background(), cfg, sqs.NewFromConfig(cfg), "llama", 900); err != nil {
		t.Fatal(err)
	}
	if len(svc.tagged) != 1 || svc.tagged[0][tags.Scope] != "pool:llama" {
		t.Errorf("TagQueue calls = %v, want one adding the rest of calque's set", svc.tagged)
	}
}

var t0Pool = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)

// iamConfig is an awstest IAM plus STS, with tagtest installed, for driving
// spawn's CreateOrGetInstanceProfile through real SDK clients.
func iamConfig(t *testing.T, f *awstest.IAM) (awssdk.Config, *tagtest.Detector) {
	t.Helper()
	cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(testAccount)})
	d := tagtest.New(t, tags.ToolCalque, awstest.SpawnCreatesPolicies)
	d.Install(&cfg)
	t.Cleanup(func() {
		for arn, tg := range f.ManagedPolicyTags() {
			if !tags.IsManagedBy(tg, tags.ToolSpawn) || tags.IsService(tg) {
				t.Errorf("managed policy %s tags = %v, want spawn's (and not role=service)", arn, tg)
			}
		}
	})
	return cfg, d
}

// spawnLegacyKeys are spawn's legacy ownership keys, which spawn's library
// stamped on every role and profile it created before spawn v0.186.0
// (spawn#1806).
var spawnLegacyKeys = []string{"spawn:managed", "spawn:created-by", "spawn:created-at", "spawn:created"}

// TestEnsureWorkerProfile_SpawnCreatesTheRoleTagged drives the real spawn
// v0.186.0 CreateOrGetInstanceProfile: its CreateRole and
// CreateInstanceProfile must carry managed-by=calque (tagtest fails the test
// otherwise), and since spawn#1806 the role and profile carry none of
// spawn's spawn:* ownership keys (calque#264).
func TestEnsureWorkerProfile_SpawnCreatesTheRoleTagged(t *testing.T) {
	f := awstest.NewIAM()
	cfg, d := iamConfig(t, f)
	g := poolWorkerGrant(testAccount, poolCfg("llama"))
	if _, err := ensureWorkerProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), iam.NewFromConfig(cfg), g); err != nil {
		t.Fatal(err)
	}
	var created []string
	for _, c := range d.Calls() {
		if c.Tagged {
			created = append(created, c.Operation)
		}
	}
	if strings.Join(created, ",") != "CreateRole,CreateInstanceProfile" {
		t.Errorf("tagged creates = %v, want CreateRole and CreateInstanceProfile", created)
	}
	for _, got := range []map[string]string{f.RoleTags(PoolWorkerRoleName), f.ProfileTags(PoolWorkerRoleName)} {
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != calquetags.ScopePoolWorkers {
			t.Errorf("tags = %v, want calque's set (scope %s)", got, calquetags.ScopePoolWorkers)
		}
		for _, k := range append([]string{tags.Role}, spawnLegacyKeys...) {
			if _, ok := got[k]; ok {
				t.Errorf("tags = %v: carries %s", got, k)
			}
		}
	}
}

// TestEnsureWorkerProfile_RefusesARoleNotCalques (calque#266, calque#230),
// through the real spawn v0.186.0 CreateOrGetInstanceProfile: a shared worker
// role and profile whose managed-by names another tool, or that carry only
// spawn's legacy tags (an older calque's, no longer adopted by its name), are
// refused before spawn runs. Nothing is written to IAM: no tag, no boundary,
// no policy, and no queue grant.
func TestEnsureWorkerProfile_RefusesARoleNotCalques(t *testing.T) {
	for what, seeded := range map[string]map[string]string{
		"another tool's":      {tags.ManagedBy: string(tags.ToolLagotto)},
		"spawn's legacy only": {"spawn:managed": "true"},
	} {
		t.Run(what, func(t *testing.T) {
			f := awstest.NewIAM()
			f.SeedRole(FleetWorkerRoleName, seeded)
			cfg, _ := iamConfig(t, f)
			g := fleetWorkerGrant(testAccount, FleetCreateConfig{RunID: "r1", Region: "us-east-1", ManifestBucket: "m", ResultsBucket: "r"})
			_, err := ensureWorkerProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), iam.NewFromConfig(cfg), g)
			if !errors.Is(err, calquetags.ErrNotCalques) || !strings.Contains(err.Error(), "IAM role "+FleetWorkerRoleName) {
				t.Fatalf("ensureWorkerProfile = %v, want a refusal naming %s", err, FleetWorkerRoleName)
			}
			for _, op := range f.Ops() {
				if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") {
					t.Errorf("IAM %s on a role that is not calque's", op)
				}
			}
			if got := f.RoleTags(FleetWorkerRoleName); len(got) != len(seeded) {
				t.Errorf("role tags = %v, want them as seeded (%v)", got, seeded)
			}
		})
	}
}

// TestEnsureWorkerProfile_TagsCalquesOlderRole: a calque-fleet-worker role
// of calque's that an older calque tagged only managed-by=calque is reused by
// spawn without tagging, so calque adds the rest of its set.
func TestEnsureWorkerProfile_TagsCalquesOlderRole(t *testing.T) {
	f := awstest.NewIAM()
	f.SeedRole(FleetWorkerRoleName, map[string]string{tags.ManagedBy: "calque"})
	cfg, _ := iamConfig(t, f)
	g := fleetWorkerGrant(testAccount, FleetCreateConfig{RunID: "r1", Region: "us-east-1", ManifestBucket: "m", ResultsBucket: "r"})
	if _, err := ensureWorkerProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), iam.NewFromConfig(cfg), g); err != nil {
		t.Fatal(err)
	}
	for _, got := range []map[string]string{f.RoleTags(FleetWorkerRoleName), f.ProfileTags(FleetWorkerRoleName)} {
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != calquetags.ScopeFleetWorkers {
			t.Errorf("tags = %v, want calque's set (scope %s)", got, calquetags.ScopeFleetWorkers)
		}
	}
}

// TestEnsureWorkerProfile_RemovesSpawnsLegacyTags (calque#264,
// spore-host/libs#87 step 2): the shared pool worker role and profile, made
// before spawn#1806, carry spawn's ownership keys beside managed-by=calque.
// Provisioning removes exactly those keys and keeps the rest.
func TestEnsureWorkerProfile_RemovesSpawnsLegacyTags(t *testing.T) {
	f := awstest.NewIAM()
	seeded := WorkerRoleTags(PoolWorkerRoleName, t0Pool)
	seeded["spawn:managed"], seeded["spawn:created-by"] = "true", "spawn"
	seeded["spawn:created-at"], seeded["spawn:created"] = "2026-11-01T10:00:00Z", "2026-11-01T10:00:00Z"
	f.SeedRole(PoolWorkerRoleName, seeded)
	cfg, _ := iamConfig(t, f)
	g := poolWorkerGrant(testAccount, poolCfg("llama"))
	if _, err := ensureWorkerProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), iam.NewFromConfig(cfg), g); err != nil {
		t.Fatal(err)
	}
	for _, got := range []map[string]string{f.RoleTags(PoolWorkerRoleName), f.ProfileTags(PoolWorkerRoleName)} {
		for _, k := range spawnLegacyKeys {
			if _, ok := got[k]; ok {
				t.Errorf("tags = %v: still carries %s", got, k)
			}
		}
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != calquetags.ScopePoolWorkers || got[tags.Created] != seeded[tags.Created] {
			t.Errorf("tags = %v, want calque's set kept as it was", got)
		}
	}
}

// TestWorkerPolicies_GrantPutObjectTagging: S3 refuses a tagged PutObject
// without s3:PutObjectTagging, so the workers' results grant includes it.
func TestWorkerPolicies_GrantPutObjectTagging(t *testing.T) {
	for name, doc := range map[string]string{
		"pool":  WorkerPolicy(testAccount, "us-east-1", "m", "mb", "rb"),
		"fleet": FleetWorkerPolicy(testAccount, "us-east-1", "r1", "mb", "rb"),
	} {
		if !strings.Contains(doc, `"s3:GetObject","s3:PutObject","s3:PutObjectTagging"],"Resource":["arn:aws:s3:::rb/*"]`) {
			t.Errorf("%s policy lacks s3:PutObjectTagging on the results bucket: %s", name, doc)
		}
	}
}

// TestWorkerInstanceTags: pool and fleet worker instances are calque's
// (managed-by=calque), with their pool or run as scope, and keep the calque:*
// keys pool status and fleet drain look them up by.
func TestWorkerInstanceTags(t *testing.T) {
	p := poolWorkerTags("llama", t0Pool)
	if !tags.IsManagedBy(p, tags.ToolCalque) || p[tags.Scope] != "pool:llama" || p[poolModelTag] != "llama" || p[calquetags.Managed] != "true" {
		t.Errorf("pool worker tags = %v", p)
	}
	f := fleetWorkerTags("run#1", t0Pool)
	if !tags.IsManagedBy(f, tags.ToolCalque) || f[fleetWorkerTag] != "run#1" || f[calquetags.RunID] != "run#1" {
		t.Errorf("fleet worker tags = %v, want the run id verbatim under %s and %s", f, fleetWorkerTag, calquetags.RunID)
	}
	for k := range p {
		if strings.HasPrefix(k, "spawn:") {
			t.Errorf("pool worker tags carry spawn-reserved key %q", k)
		}
	}
}

// TestS3Results_TagsWhatAWorkerWrites: a pool or fleet worker's results and
// summary are tagged with the manifest's run id.
func TestS3Results_TagsWhatAWorkerWrites(t *testing.T) {
	var mu sync.Mutex
	var taggings []string
	cfg := awstest.Config(awstest.Services{"S3": func(op string, in any) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		taggings = append(taggings, awssdk.ToString(in.(*s3.PutObjectInput).Tagging))
		return &s3.PutObjectOutput{}, nil
	}})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)
	r := &S3Results{Client: s3.NewFromConfig(cfg)}
	man := calexec.Manifest{RunID: "run-3", Bucket: "b", ResultPrefix: "runs/run-3/results", SummaryKey: "runs/run-3/summary.json"}
	ctx := context.Background()
	if err := r.Sink(man).Put(ctx, warm.Result{Index: 0}); err != nil {
		t.Fatal(err)
	}
	if err := r.WriteSummary(ctx, man, nil, true, 0, calexec.OccupancyRaw{}); err != nil {
		t.Fatal(err)
	}
	if len(taggings) != 2 {
		t.Fatalf("PutObject calls = %d, want 2", len(taggings))
	}
	for _, tg := range taggings {
		if !strings.Contains(tg, "calque%3Arun-id=run-3") {
			t.Errorf("Tagging = %q, want calque:run-id=run-3", tg)
		}
	}
}
