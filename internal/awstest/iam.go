package awstest

import (
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/spore-host/libs/tags/tagtest"
)

// STS answers GetCallerIdentity with account.
func STS(account string) Handler {
	return func(op string, _ any) (any, error) {
		if op != "GetCallerIdentity" {
			return nil, Unhandled("STS", op)
		}
		return &sts.GetCallerIdentityOutput{
			Account: aws.String(account),
			Arn:     aws.String("arn:aws:iam::" + account + ":user/calque-test"),
			UserId:  aws.String("AIDATEST"),
		}, nil
	}
}

// DefaultAccount is the account an IAM from NewIAM makes managed policy ARNs
// in. Pair it with STS(DefaultAccount): spawn builds the ARNs it reads from
// the caller's account.
const DefaultAccount = "111122223333"

// SpawnCreatesPolicies allow-lists IAM CreatePolicy for a tagtest Detector
// expecting calque. spawn's CreateOrGetInstanceProfile creates the account's
// spawn-instance-boundary and spored baseline policy the first time it runs
// in an account, tagged as spawn's (spore-host:managed-by=spawn), since they
// are spawn's, shared by every role spawn's library makes. A test that allows
// it should check ManagedPolicyTags names spawn.
var SpawnCreatesPolicies = tagtest.Allow{Service: "IAM", Operation: "CreatePolicy",
	Reason: "spawn's account-wide permissions boundary and spored baseline, which spawn's library creates tagged managed-by=spawn"}

// IAM is an in-memory IAM covering the calls spawn v0.186.0's
// CreateOrGetInstanceProfile and calque's own role tagging and per-queue
// grants make: roles and their permissions boundary, instance profiles and
// the role in each, their tags, inline policies, and customer-managed
// policies and their attachments (spawn's spawn-instance-boundary and spored
// baseline, which spawn creates once per account).
type IAM struct {
	// Account is the account CreatePolicy makes ARNs in (DefaultAccount).
	Account string

	mu       sync.Mutex
	roles    map[string]*iamtypes.Role
	profiles map[string]*iamtypes.InstanceProfile
	policies map[string]map[string]string // role -> policy name -> document
	managed  map[string]*managedPolicy    // ARN -> customer-managed policy
	attached map[string][]string          // role -> attached managed policy ARNs
	refuse   map[string]error             // operation -> the error it answers
	ops      []string
}

type managedPolicy struct {
	name, doc string
	tags      []iamtypes.Tag
}

// NewIAM returns an empty IAM in DefaultAccount.
func NewIAM() *IAM {
	return &IAM{
		Account:  DefaultAccount,
		roles:    map[string]*iamtypes.Role{},
		profiles: map[string]*iamtypes.InstanceProfile{},
		policies: map[string]map[string]string{},
		managed:  map[string]*managedPolicy{},
		attached: map[string][]string{},
		refuse:   map[string]error{},
	}
}

// SeedRole adds an existing role and its same-named instance profile, holding
// the role, with the given tags, as an older calque (or spawn) would have
// left them.
func (f *IAM) SeedRole(name string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[name] = &iamtypes.Role{RoleName: aws.String(name), Tags: toIAMTags(tags)}
	f.profiles[name] = &iamtypes.InstanceProfile{InstanceProfileName: aws.String(name), Tags: toIAMTags(tags),
		Roles: []iamtypes.Role{{RoleName: aws.String(name)}}}
}

// SeedProfileTags replaces the tags of the instance profile name, which
// SeedRole must have added: for a profile whose tags differ from its role's.
func (f *IAM) SeedProfileTags(name string, tags map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.profiles[name].Tags = toIAMTags(tags)
}

// Refuse makes every later call of operation (for example "UntagRole")
// answer err, changing nothing. The call is still recorded in Ops.
func (f *IAM) Refuse(operation string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[operation] = err
}

// RoleTags returns the role's tags (nil if there is no such role).
func (f *IAM) RoleTags(name string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.roles[name]; ok {
		return fromIAMTags(r.Tags)
	}
	return nil
}

// ProfileTags returns the instance profile's tags (nil if there is none).
func (f *IAM) ProfileTags(name string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.profiles[name]; ok {
		return fromIAMTags(p.Tags)
	}
	return nil
}

// ManagedPolicyTags returns each customer-managed policy's tags, by ARN.
func (f *IAM) ManagedPolicyTags() map[string]map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]map[string]string, len(f.managed))
	for arn, p := range f.managed {
		out[arn] = fromIAMTags(p.tags)
	}
	return out
}

// Ops returns the operations seen so far, in order.
func (f *IAM) Ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func noSuchEntity(what string) error {
	return &iamtypes.NoSuchEntityException{Message: aws.String(what + " not found")}
}

// Handle is the IAM Handler.
func (f *IAM) Handle(op string, input any) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
	if err, ok := f.refuse[op]; ok {
		return nil, err
	}
	switch in := input.(type) {
	case *iam.GetRoleInput:
		r, ok := f.roles[aws.ToString(in.RoleName)]
		if !ok {
			return nil, noSuchEntity("role " + aws.ToString(in.RoleName))
		}
		cp := *r
		return &iam.GetRoleOutput{Role: &cp}, nil
	case *iam.CreateRoleInput:
		name := aws.ToString(in.RoleName)
		if _, ok := f.roles[name]; ok {
			return nil, &iamtypes.EntityAlreadyExistsException{Message: aws.String("role " + name)}
		}
		f.roles[name] = &iamtypes.Role{RoleName: in.RoleName, Tags: append([]iamtypes.Tag(nil), in.Tags...),
			PermissionsBoundary: boundary(in.PermissionsBoundary)}
		return &iam.CreateRoleOutput{Role: f.roles[name]}, nil
	case *iam.PutRolePermissionsBoundaryInput:
		r, ok := f.roles[aws.ToString(in.RoleName)]
		if !ok {
			return nil, noSuchEntity("role " + aws.ToString(in.RoleName))
		}
		r.PermissionsBoundary = boundary(in.PermissionsBoundary)
		return &iam.PutRolePermissionsBoundaryOutput{}, nil
	case *iam.TagRoleInput:
		r, ok := f.roles[aws.ToString(in.RoleName)]
		if !ok {
			return nil, noSuchEntity("role " + aws.ToString(in.RoleName))
		}
		r.Tags = mergeIAMTags(r.Tags, in.Tags)
		return &iam.TagRoleOutput{}, nil
	case *iam.UntagRoleInput:
		r, ok := f.roles[aws.ToString(in.RoleName)]
		if !ok {
			return nil, noSuchEntity("role " + aws.ToString(in.RoleName))
		}
		r.Tags = dropIAMTags(r.Tags, in.TagKeys)
		return &iam.UntagRoleOutput{}, nil
	case *iam.GetInstanceProfileInput:
		p, ok := f.profiles[aws.ToString(in.InstanceProfileName)]
		if !ok {
			return nil, noSuchEntity("instance profile " + aws.ToString(in.InstanceProfileName))
		}
		cp := *p
		return &iam.GetInstanceProfileOutput{InstanceProfile: &cp}, nil
	case *iam.CreateInstanceProfileInput:
		name := aws.ToString(in.InstanceProfileName)
		if _, ok := f.profiles[name]; ok {
			return nil, &iamtypes.EntityAlreadyExistsException{Message: aws.String("instance profile " + name)}
		}
		f.profiles[name] = &iamtypes.InstanceProfile{InstanceProfileName: in.InstanceProfileName, Tags: append([]iamtypes.Tag(nil), in.Tags...)}
		return &iam.CreateInstanceProfileOutput{InstanceProfile: f.profiles[name]}, nil
	case *iam.TagInstanceProfileInput:
		p, ok := f.profiles[aws.ToString(in.InstanceProfileName)]
		if !ok {
			return nil, noSuchEntity("instance profile " + aws.ToString(in.InstanceProfileName))
		}
		p.Tags = mergeIAMTags(p.Tags, in.Tags)
		return &iam.TagInstanceProfileOutput{}, nil
	case *iam.UntagInstanceProfileInput:
		p, ok := f.profiles[aws.ToString(in.InstanceProfileName)]
		if !ok {
			return nil, noSuchEntity("instance profile " + aws.ToString(in.InstanceProfileName))
		}
		p.Tags = dropIAMTags(p.Tags, in.TagKeys)
		return &iam.UntagInstanceProfileOutput{}, nil
	case *iam.AddRoleToInstanceProfileInput:
		p, ok := f.profiles[aws.ToString(in.InstanceProfileName)]
		if !ok {
			return nil, noSuchEntity("instance profile " + aws.ToString(in.InstanceProfileName))
		}
		if len(p.Roles) == 0 {
			p.Roles = []iamtypes.Role{{RoleName: in.RoleName}}
		}
		return &iam.AddRoleToInstanceProfileOutput{}, nil
	case *iam.GetPolicyInput:
		arn := aws.ToString(in.PolicyArn)
		p, ok := f.managed[arn]
		if !ok {
			return nil, noSuchEntity("policy " + arn)
		}
		return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: in.PolicyArn, PolicyName: aws.String(p.name),
			DefaultVersionId: aws.String("v1"), Tags: append([]iamtypes.Tag(nil), p.tags...)}}, nil
	case *iam.CreatePolicyInput:
		arn := "arn:aws:iam::" + f.Account + ":policy" + aws.ToString(in.Path) + aws.ToString(in.PolicyName)
		if _, ok := f.managed[arn]; ok {
			return nil, &iamtypes.EntityAlreadyExistsException{Message: aws.String("policy " + arn)}
		}
		f.managed[arn] = &managedPolicy{name: aws.ToString(in.PolicyName), doc: aws.ToString(in.PolicyDocument),
			tags: append([]iamtypes.Tag(nil), in.Tags...)}
		return &iam.CreatePolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(arn), PolicyName: in.PolicyName, DefaultVersionId: aws.String("v1")}}, nil
	case *iam.GetPolicyVersionInput:
		p, ok := f.managed[aws.ToString(in.PolicyArn)]
		if !ok || aws.ToString(in.VersionId) != "v1" {
			return nil, noSuchEntity("policy version " + aws.ToString(in.PolicyArn) + " " + aws.ToString(in.VersionId))
		}
		// IAM returns a stored document URL-encoded.
		return &iam.GetPolicyVersionOutput{PolicyVersion: &iamtypes.PolicyVersion{
			Document: aws.String(url.QueryEscape(p.doc)), VersionId: in.VersionId, IsDefaultVersion: true}}, nil
	case *iam.TagPolicyInput:
		p, ok := f.managed[aws.ToString(in.PolicyArn)]
		if !ok {
			return nil, noSuchEntity("policy " + aws.ToString(in.PolicyArn))
		}
		p.tags = mergeIAMTags(p.tags, in.Tags)
		return &iam.TagPolicyOutput{}, nil
	case *iam.AttachRolePolicyInput:
		role, arn := aws.ToString(in.RoleName), aws.ToString(in.PolicyArn)
		if !slices.Contains(f.attached[role], arn) {
			f.attached[role] = append(f.attached[role], arn)
		}
		return &iam.AttachRolePolicyOutput{}, nil
	case *iam.DetachRolePolicyInput:
		role, arn := aws.ToString(in.RoleName), aws.ToString(in.PolicyArn)
		f.attached[role] = slices.DeleteFunc(f.attached[role], func(a string) bool { return a == arn })
		return &iam.DetachRolePolicyOutput{}, nil
	case *iam.ListAttachedRolePoliciesInput:
		var out []iamtypes.AttachedPolicy
		for _, arn := range f.attached[aws.ToString(in.RoleName)] {
			out = append(out, iamtypes.AttachedPolicy{PolicyArn: aws.String(arn), PolicyName: aws.String(arn[strings.LastIndex(arn, "/")+1:])})
		}
		return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: out}, nil
	case *iam.PutRolePolicyInput:
		role := aws.ToString(in.RoleName)
		if f.policies[role] == nil {
			f.policies[role] = map[string]string{}
		}
		f.policies[role][aws.ToString(in.PolicyName)] = aws.ToString(in.PolicyDocument)
		return &iam.PutRolePolicyOutput{}, nil
	case *iam.GetRolePolicyInput:
		doc, ok := f.policies[aws.ToString(in.RoleName)][aws.ToString(in.PolicyName)]
		if !ok {
			return nil, noSuchEntity("policy " + aws.ToString(in.PolicyName))
		}
		return &iam.GetRolePolicyOutput{RoleName: in.RoleName, PolicyName: in.PolicyName, PolicyDocument: aws.String(doc)}, nil
	case *iam.DeleteRolePolicyInput:
		delete(f.policies[aws.ToString(in.RoleName)], aws.ToString(in.PolicyName))
		return &iam.DeleteRolePolicyOutput{}, nil
	case *iam.ListRolePoliciesInput:
		var names []string
		for n := range f.policies[aws.ToString(in.RoleName)] {
			names = append(names, n)
		}
		return &iam.ListRolePoliciesOutput{PolicyNames: names}, nil
	}
	return nil, Unhandled("IAM", op)
}

// boundary is the role's permissions boundary set to the policy arn, or nil
// for none.
func boundary(arn *string) *iamtypes.AttachedPermissionsBoundary {
	if aws.ToString(arn) == "" {
		return nil
	}
	return &iamtypes.AttachedPermissionsBoundary{PermissionsBoundaryArn: arn,
		PermissionsBoundaryType: iamtypes.PermissionsBoundaryAttachmentTypePolicy}
}

func toIAMTags(m map[string]string) []iamtypes.Tag {
	out := make([]iamtypes.Tag, 0, len(m))
	for k, v := range m {
		out = append(out, iamtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func fromIAMTags(ts []iamtypes.Tag) map[string]string {
	m := make(map[string]string, len(ts))
	for _, t := range ts {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func mergeIAMTags(have, add []iamtypes.Tag) []iamtypes.Tag {
	m := fromIAMTags(have)
	for k, v := range fromIAMTags(add) {
		m[k] = v
	}
	return toIAMTags(m)
}

func dropIAMTags(have []iamtypes.Tag, keys []string) []iamtypes.Tag {
	m := fromIAMTags(have)
	for _, k := range keys {
		delete(m, k)
	}
	return toIAMTags(m)
}
