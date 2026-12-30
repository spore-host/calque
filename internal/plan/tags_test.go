package plan

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/spore-host/calque/internal/awstest"
	"github.com/spore-host/calque/internal/calquetags"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/ec2tags"
	"github.com/spore-host/libs/tags/tagtest"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
)

// ---- calque#227: the real-run role and the NFS security group are tagged ------

// spawnLegacy is spawn's legacy ownership set, as spawn's library stamped it
// on every role and profile it created before spawn v0.186.0 (spawn#1806).
var spawnLegacy = map[string]string{
	"spawn:managed": "true", "spawn:created-by": "spawn",
	"spawn:created-at": "2026-11-01T10:00:00Z", "spawn:created": "2026-11-01T10:00:00Z",
}

// noSpawnOwnership fails t if got carries any of spawn's ownership keys, or
// spore-host:role (only spore.host's live service carries it).
func noSpawnOwnership(t *testing.T, what string, got map[string]string) {
	t.Helper()
	for k := range spawnLegacy {
		if _, ok := got[k]; ok {
			t.Errorf("%s tags = %v: carries spawn's %s", what, got, k)
		}
	}
	if _, ok := got[tags.Role]; ok {
		t.Errorf("%s tags = %v: carries %s", what, got, tags.Role)
	}
}

// checkSpawnPolicies fails t unless every managed policy spawn created is
// tagged as spawn's: what awstest.SpawnCreatesPolicies lets through.
func checkSpawnPolicies(t *testing.T, f *awstest.IAM) {
	t.Helper()
	for arn, tg := range f.ManagedPolicyTags() {
		if !tags.IsManagedBy(tg, tags.ToolSpawn) || tags.IsService(tg) {
			t.Errorf("managed policy %s tags = %v, want spawn's (and not role=service)", arn, tg)
		}
	}
}

// TestRealRunInstanceProfile_TaggedThroughSpawn drives spawn v0.186.0's real
// CreateOrGetInstanceProfile: its CreateRole and CreateInstanceProfile must
// carry managed-by=calque (tagtest), scoped to the bucket, and since
// spawn#1806 none of spawn's spawn:* ownership keys (calque#264).
func TestRealRunInstanceProfile_TaggedThroughSpawn(t *testing.T) {
	f := awstest.NewIAM()
	cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(awstest.DefaultAccount)})
	d := tagtest.New(t, tags.ToolCalque, awstest.SpawnCreatesPolicies)
	d.Install(&cfg)

	profile, err := RealRunInstanceProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket")
	if err != nil {
		t.Fatal(err)
	}
	if profile != roleNameForBucket("my-bucket") {
		t.Errorf("profile = %q, want %q", profile, roleNameForBucket("my-bucket"))
	}
	var tagged []string
	for _, c := range d.Calls() {
		if c.Tagged {
			tagged = append(tagged, c.Operation)
		}
	}
	if strings.Join(tagged, ",") != "CreateRole,CreateInstanceProfile" {
		t.Errorf("tagged creates = %v, want CreateRole and CreateInstanceProfile", tagged)
	}
	for what, got := range map[string]map[string]string{"role": f.RoleTags(profile), "profile": f.ProfileTags(profile)} {
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != "bucket:my-bucket" || got[calquetags.Managed] != "true" {
			t.Errorf("%s tags = %v, want calque's set (scope bucket:my-bucket)", what, got)
		}
		noSpawnOwnership(t, what, got)
	}
	checkSpawnPolicies(t, f)
	for _, op := range f.Ops() {
		if strings.HasPrefix(op, "Untag") {
			t.Errorf("%s on a role spawn just created without spawn's tags", op)
		}
	}
}

// iamWrites returns the IAM operations in ops that change something.
func iamWrites(ops []string) []string {
	var w []string
	for _, op := range ops {
		if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") {
			w = append(w, op)
		}
	}
	return w
}

// TestRealRunInstanceProfile_RefusesARoleNotCalques (calque#266, calque#230):
// a real-run role and profile with calque's name whose managed-by names
// another tool, or names none (an older calque's carrying only spawn's
// spawn:* tags, no longer adopted by its name), are refused before spawn's
// CreateOrGetInstanceProfile runs: the error names the role and its owner,
// or says how to tag it, and nothing at all is written to IAM.
func TestRealRunInstanceProfile_RefusesARoleNotCalques(t *testing.T) {
	name := roleNameForBucket("my-bucket")
	for what, tc := range map[string]struct {
		seeded map[string]string
		want   []string
	}{
		"another tool's": {map[string]string{tags.ManagedBy: string(tags.ToolLagotto), "spawn:managed": "true"},
			[]string{"IAM role " + name + " is tagged spore-host:managed-by=lagotto", "lagotto's, not calque's"}},
		"spawn's legacy only": {map[string]string{"spawn:managed": "true"},
			[]string{"IAM role " + name + " has calque's name but no spore-host:managed-by tag",
				"aws iam tag-role --role-name " + name + " --tags Key=spore-host:managed-by,Value=calque", "Otherwise delete it"}},
		"untagged": {nil, []string{"IAM instance profile " + name + " has calque's name but no spore-host:managed-by tag"}},
	} {
		t.Run(what, func(t *testing.T) {
			f := awstest.NewIAM()
			f.SeedRole(name, tc.seeded)
			cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(awstest.DefaultAccount)})
			profile, err := RealRunInstanceProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket")
			if !errors.Is(err, calquetags.ErrNotCalques) || profile != "" {
				t.Fatalf("RealRunInstanceProfile = %q, %v; want a refusal (calquetags.ErrNotCalques)", profile, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if w := iamWrites(f.Ops()); len(w) != 0 {
				t.Errorf("wrote %v to IAM; spawn must not have been called", w)
			}
			if got := f.RoleTags(name); len(got) != len(tc.seeded) || got[tags.ManagedBy] != tc.seeded[tags.ManagedBy] {
				t.Errorf("role tags = %v, want them as seeded (%v)", got, tc.seeded)
			}
		})
	}
}

// TestRealRunInstanceProfile_TagsCalquesOlderRole: spawn reuses an existing
// role of calque's without tagging it; calque adds the rest of its set.
func TestRealRunInstanceProfile_TagsCalquesOlderRole(t *testing.T) {
	f := awstest.NewIAM()
	name := roleNameForBucket("my-bucket")
	f.SeedRole(name, map[string]string{tags.ManagedBy: "calque"})
	cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(awstest.DefaultAccount)})
	if _, err := RealRunInstanceProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket"); err != nil {
		t.Fatal(err)
	}
	for what, got := range map[string]map[string]string{"role": f.RoleTags(name), "profile": f.ProfileTags(name)} {
		if !tags.IsManagedBy(got, tags.ToolCalque) || got[tags.Scope] != "bucket:my-bucket" {
			t.Errorf("%s tags = %v, want calque's set (scope bucket:my-bucket) added", what, got)
		}
	}
}

// TestRealRunInstanceProfile_RemovesSpawnsLegacyTags (calque#264,
// spore-host/libs#87 step 2): a real-run role and profile made before
// spawn#1806 carry spawn's ownership keys beside managed-by=calque. Reusing
// them removes exactly those keys, keeps everything else, and the role and
// profile are still calque's.
func TestRealRunInstanceProfile_RemovesSpawnsLegacyTags(t *testing.T) {
	f := awstest.NewIAM()
	name := roleNameForBucket("my-bucket")
	seeded := RealRunRoleTags("my-bucket", t0Plan)
	seeded["cost-center"] = "ml"
	for k, v := range spawnLegacy {
		seeded[k] = v
	}
	f.SeedRole(name, seeded)
	cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(awstest.DefaultAccount)})
	if _, err := RealRunInstanceProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket"); err != nil {
		t.Fatal(err)
	}
	for what, got := range map[string]map[string]string{"role": f.RoleTags(name), "profile": f.ProfileTags(name)} {
		noSpawnOwnership(t, what, got)
		for k, v := range seeded {
			if _, legacy := spawnLegacy[k]; !legacy && got[k] != v {
				t.Errorf("%s tag %s = %q, want %q kept", what, k, got[k], v)
			}
		}
	}
}

// TestRealRunInstanceProfile_RefusedUntagWarnsAndContinues: without
// iam:UntagRole and iam:UntagInstanceProfile the run still gets its profile;
// calque warns, naming the permissions, and the role keeps spawn's keys.
func TestRealRunInstanceProfile_RefusedUntagWarnsAndContinues(t *testing.T) {
	var warn bytes.Buffer
	prev := calquetags.Warn
	calquetags.Warn = &warn
	t.Cleanup(func() { calquetags.Warn = prev })
	f := awstest.NewIAM()
	name := roleNameForBucket("my-bucket")
	seeded := RealRunRoleTags("my-bucket", t0Plan)
	seeded["spawn:managed"], seeded["spawn:created-by"] = "true", "spawn"
	f.SeedRole(name, seeded)
	f.Refuse("UntagRole", &awstest.APIError{Code: "AccessDenied", Message: "iam:UntagRole"})
	f.Refuse("UntagInstanceProfile", &awstest.APIError{Code: "AccessDenied", Message: "iam:UntagInstanceProfile"})
	cfg := awstest.Config(awstest.Services{"IAM": f.Handle, "STS": awstest.STS(awstest.DefaultAccount)})
	profile, err := RealRunInstanceProfile(context.Background(), spawnaws.NewClientFromConfig(cfg), "us-east-1", "my-bucket")
	if err != nil || profile != name {
		t.Fatalf("RealRunInstanceProfile = %q, %v; want %q, nil", profile, err, name)
	}
	if !strings.Contains(warn.String(), "iam:UntagRole and iam:UntagInstanceProfile") {
		t.Errorf("warning = %q, want it to name iam:UntagRole and iam:UntagInstanceProfile", warn.String())
	}
	if got := f.RoleTags(name); got["spawn:managed"] != "true" || !tags.IsManagedBy(got, tags.ToolCalque) {
		t.Errorf("role tags = %v, want them as they were", got)
	}
}

func TestRealRunPolicy_GrantsPutObjectTaggingOnTheStagingBucketOnly(t *testing.T) {
	doc := RealRunPolicy("111122223333", "us-east-1", "stage", []string{"mount"})
	if !strings.Contains(doc, `"s3:GetObject","s3:PutObject","s3:PutObjectTagging"],"Resource":["arn:aws:s3:::stage/*"]`) {
		t.Errorf("staging bucket statement lacks s3:PutObjectTagging: %s", doc)
	}
	if strings.Count(doc, "s3:PutObjectTagging") != 1 {
		t.Errorf("s3:PutObjectTagging granted beyond the staging bucket: %s", doc)
	}
}

// ec2SG answers the EC2 calls EnsureNFSSecurityGroup makes. existing, when
// set, is the group DescribeSecurityGroups finds.
type ec2SG struct {
	mu       sync.Mutex
	existing *ec2types.SecurityGroup
	created  *ec2.CreateSecurityGroupInput
	tagged   []*ec2.CreateTagsInput
}

func (e *ec2SG) handle(op string, in any) (any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch v := in.(type) {
	case *ec2.DescribeSecurityGroupsInput:
		if e.existing == nil {
			return &ec2.DescribeSecurityGroupsOutput{}, nil
		}
		return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{*e.existing}}, nil
	case *ec2.CreateSecurityGroupInput:
		e.created = v
		return &ec2.CreateSecurityGroupOutput{GroupId: aws.String("sg-new")}, nil
	case *ec2.AuthorizeSecurityGroupIngressInput:
		return &ec2.AuthorizeSecurityGroupIngressOutput{}, nil
	case *ec2.CreateTagsInput:
		e.tagged = append(e.tagged, v)
		return &ec2.CreateTagsOutput{}, nil
	}
	return nil, awstest.Unhandled("EC2", op)
}

// TestEnsureNFSSecurityGroup_TaggedAtCreate: CreateSecurityGroup carries
// managed-by=calque in its TagSpecifications (tagtest), scoped to the VPC.
func TestEnsureNFSSecurityGroup_TaggedAtCreate(t *testing.T) {
	e := &ec2SG{}
	cfg := awstest.Config(awstest.Services{"EC2": e.handle})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)

	id, err := EnsureNFSSecurityGroup(context.Background(), cfg, "vpc-1")
	if err != nil {
		t.Fatal(err)
	}
	if id != "sg-new" {
		t.Errorf("id = %q, want sg-new", id)
	}
	if e.created == nil || len(e.created.TagSpecifications) != 1 || e.created.TagSpecifications[0].ResourceType != ec2types.ResourceTypeSecurityGroup {
		t.Fatalf("CreateSecurityGroup TagSpecifications = %+v, want one for the security group", e.created)
	}
	got := ec2tags.ToMap(e.created.TagSpecifications[0].Tags)
	if got[tags.Scope] != "vpc:vpc-1" || got[calquetags.Managed] != "true" {
		t.Errorf("security group tags = %v, want scope vpc:vpc-1 and calque:managed", got)
	}
	if len(e.tagged) != 0 {
		t.Errorf("CreateTags called on a group tagged at create")
	}
}

// TestEnsureNFSSecurityGroup_TagsCalquesOlderGroup: a calque-nfs-sg of
// calque's that lacks part of the set is found, reused, and tagged with
// CreateTags; one already tagged needs nothing.
func TestEnsureNFSSecurityGroup_TagsCalquesOlderGroup(t *testing.T) {
	e := &ec2SG{existing: &ec2types.SecurityGroup{GroupId: aws.String("sg-old"), GroupName: aws.String(nfsSecurityGroupName),
		Tags: ec2tags.FromMap(map[string]string{tags.ManagedBy: "calque"})}}
	cfg := awstest.Config(awstest.Services{"EC2": e.handle})
	tagtest.New(t, tags.ToolCalque).Install(&cfg)

	id, err := EnsureNFSSecurityGroup(context.Background(), cfg, "vpc-1")
	if err != nil {
		t.Fatal(err)
	}
	if id != "sg-old" || e.created != nil {
		t.Fatalf("id = %q, created = %v; want the existing group reused", id, e.created)
	}
	if len(e.tagged) != 1 || e.tagged[0].Resources[0] != "sg-old" || ec2tags.ToMap(e.tagged[0].Tags)[tags.Scope] != "vpc:vpc-1" {
		t.Errorf("CreateTags = %+v, want one adding scope vpc:vpc-1 to sg-old", e.tagged)
	}

	// Already tagged: nothing more to write.
	e.existing.Tags = ec2tags.FromMap(NFSSecurityGroupTags("vpc-1", t0Plan))
	e.tagged = nil
	if _, err := EnsureNFSSecurityGroup(context.Background(), cfg, "vpc-1"); err != nil {
		t.Fatal(err)
	}
	if len(e.tagged) != 0 {
		t.Errorf("CreateTags on an already-tagged group: %+v", e.tagged)
	}
}

// TestEnsureNFSSecurityGroup_RefusesAGroupNotCalques (calque#230,
// calque#266): a calque-nfs-sg found with no managed-by (an older calque's,
// no longer adopted by its name) or with another tool's is refused, naming
// it, with no CreateTags and no CreateSecurityGroup; before calque#230 the
// untagged one was tagged as calque's.
func TestEnsureNFSSecurityGroup_RefusesAGroupNotCalques(t *testing.T) {
	for what, tc := range map[string]struct {
		tags map[string]string
		want string
	}{
		"untagged":       {nil, "aws ec2 create-tags --resources sg-old --tags Key=spore-host:managed-by,Value=calque"},
		"calque:managed": {map[string]string{calquetags.Managed: "true"}, "no spore-host:managed-by tag"},
		"another tool's": {map[string]string{tags.ManagedBy: "spawn"}, "is tagged spore-host:managed-by=spawn"},
	} {
		t.Run(what, func(t *testing.T) {
			e := &ec2SG{existing: &ec2types.SecurityGroup{GroupId: aws.String("sg-old"), GroupName: aws.String(nfsSecurityGroupName),
				Tags: ec2tags.FromMap(tc.tags)}}
			cfg := awstest.Config(awstest.Services{"EC2": e.handle})
			id, err := EnsureNFSSecurityGroup(context.Background(), cfg, "vpc-1")
			if !errors.Is(err, calquetags.ErrNotCalques) || id != "" {
				t.Fatalf("EnsureNFSSecurityGroup = %q, %v; want a refusal", id, err)
			}
			if !strings.Contains(err.Error(), "security group calque-nfs-sg (sg-old)") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not name the group or lacks %q", err, tc.want)
			}
			if len(e.tagged) != 0 || e.created != nil {
				t.Errorf("CreateTags %+v / CreateSecurityGroup %+v on a group that is not calque's", e.tagged, e.created)
			}
		})
	}
}

// TestEnsureNFSSecurityGroup_TagFailureIsAWarning: the group still works.
func TestEnsureNFSSecurityGroup_TagFailureIsAWarning(t *testing.T) {
	var warn bytes.Buffer
	prev := calquetags.Warn
	calquetags.Warn = &warn
	t.Cleanup(func() { calquetags.Warn = prev })
	e := &ec2SG{existing: &ec2types.SecurityGroup{GroupId: aws.String("sg-old"), Tags: ec2tags.FromMap(map[string]string{tags.ManagedBy: "calque"})}}
	cfg := awstest.Config(awstest.Services{"EC2": func(op string, in any) (any, error) {
		if op == "CreateTags" {
			return nil, &awstest.APIError{Code: "UnauthorizedOperation"}
		}
		return e.handle(op, in)
	}})
	if id, err := EnsureNFSSecurityGroup(context.Background(), cfg, "vpc-1"); err != nil || id != "sg-old" {
		t.Fatalf("EnsureNFSSecurityGroup = %q, %v; want sg-old, nil", id, err)
	}
	if !strings.Contains(warn.String(), "ec2:CreateTags") {
		t.Errorf("warning = %q, want it to name ec2:CreateTags", warn.String())
	}
}

var t0Plan = time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
