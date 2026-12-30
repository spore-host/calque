package calquefootprint

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/permission"
)

// Permission probes (spore-host/libs#79, calque#271). Every deleter NewDeleter
// and NewAccountDeleter return is also a footprint.Prober: CanDelete says, changing nothing,
// whether the caller's own credentials may make each call its Delete makes,
// so that a caller about to claim a teardown lease (calque's last mile) can
// refuse one it could not carry to the end. A probe is the real call, sent so
// that it cannot change anything once IAM has let it through (package
// permission):
//
//   - IAM (a role, an instance profile, a queue grant): each delete, and each
//     read Delete makes that its re-check did not, on a name that cannot
//     exist, made by permission.ProbeName with the real resource's name as
//     its prefix (a grant on calque-* covers it as it covers the real one).
//     IAM authorizes a request before it looks the name up, so NoSuchEntity
//     means allowed and its AccessDenied means refused.
//   - EC2 (calque-nfs-sg): the revokes and the delete with DryRun set, on the
//     real group and its referrers' real rules, after the same reads Delete
//     makes. DryRunOperation means allowed, UnauthorizedOperation refused.
//   - SQS (a queue) and S3 (an object) cannot be probed: neither has a dry
//     run or a conditional delete, and their not-found proves nothing (SQS
//     answers a queue its caller may not reach as one that does not exist;
//     S3's DeleteObject succeeds on a key that does not exist, and adds a
//     delete marker in a versioned bucket). CanDelete says it cannot tell
//     (footprint.ErrNoProbe), so a plan that would delete one is never
//     claimed by a caller that probes. For a queue it also vouches
//     (footprint.ErrNoProbeVouched): DeleteQueueIfExists confirms every
//     "does not exist" against ListQueues (calque#281), so a refused delete
//     fails instead of reading gone. calque's last mile, resuming its own
//     stale teardown, accepts that (libs#121) and finishes a teardown that
//     left a queue; no other caller does.
//   - Instances, AMIs and snapshots: teardown never deletes them, and
//     CanDelete says so.
//
// The reads Delete's re-check makes are not probed: a plan's report run
// (footprint.Execute in report mode, which the caller runs before it
// probes) has just made them, through Describe, and a re-check it could not
// read fails that step, which footprint.Finishable refuses.
//
// What the probes cannot see is package permission's: a grant on the exact
// names, or one conditioned on a resource tag, refuses the probe's name and
// would allow the real delete (the caller does not claim: safe); a Deny on
// the exact name or tag under a broader Allow passes the probe and refuses
// the delete (the claim is made, the delete fails, and lastmile suspends the
// lease for the next run or the backstop).

// The answers that mean IAM allowed a probe.
const (
	notFoundIAM = "NoSuchEntity"
	dryRunEC2   = "DryRunOperation"
)

// IAM's name limits, for the probes' names.
const (
	maxRoleName    = 64
	maxProfileName = 128
	maxPolicyName  = 128
)

// probeCall is one call a Delete makes, sent so that it cannot change
// anything.
type probeCall struct {
	// action names it in an error ("iam:DeleteRole").
	action string
	// allowed is the error code that means IAM allowed it (notFoundIAM,
	// dryRunEC2): that answer, and only that one (permission.Classify).
	allowed string
	// read: a read, which may also succeed when allowed.
	read bool
	do   func() error
}

// runProbes sends calls at once and returns nil when IAM allowed every one;
// otherwise the error of the first, in calls' order, that it refused (wrapping
// permission.ErrDenied) or whose answer cannot be told. Every error means "do
// not claim".
func runProbes(calls []probeCall) error {
	errs := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Go(func() {
			err := c.do()
			if err == nil && c.read {
				return
			}
			if cerr := permission.Classify(err, c.allowed); cerr != nil {
				errs[i] = fmt.Errorf("%s: %w", c.action, cerr)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// probeName is a name that cannot exist, with name as its prefix, at most max
// long (permission.ProbeName). It checks what it made, so that a bug can
// never send a real resource's name.
func probeName(name string, max int) (string, error) {
	n := permission.ProbeName(name+"-", max)
	if n == name || !permission.IsProbeName(n) {
		return "", fmt.Errorf("calquefootprint: bad probe name %q", n)
	}
	return n, nil
}

// probeNames is probeName for each of names, names[i] cut to maxes[i].
func probeNames(names []string, maxes []int) ([]string, error) {
	out := make([]string, len(names))
	for i, name := range names {
		n, err := probeName(name, maxes[i])
		if err != nil {
			return nil, err
		}
		out[i] = n
	}
	return out, nil
}

// iamAccount is the partition and account of an IAM ARN
// (arn:<partition>:iam::<account>:...).
func iamAccount(arn string) (partition, account string, ok bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "iam" || parts[1] == "" || parts[4] == "" {
		return "", "", false
	}
	return parts[1], parts[4], true
}

// CanDelete checks, changing nothing, that the caller may make every call
// Delete makes on the role r: taking it out of its instance profiles and
// deleting the ones calque owns, deleting its inline policies, detaching its
// managed policies, and deleting it, with the reads Delete makes that its
// re-check does not (GetInstanceProfile, ListRolePolicies,
// ListAttachedRolePolicies), each on a role, profile and policy that cannot
// exist.
func (rd roleDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if !isCalqueRoleName(r.Name) {
		return fmt.Errorf("calquefootprint: probe a delete of role %q: not one of calque's role names", r.Name)
	}
	partition, account, ok := iamAccount(r.ARN)
	if !ok {
		return fmt.Errorf("calquefootprint: probe a delete of role %s: not an IAM ARN: %q", r.Name, r.ARN)
	}
	n, err := probeNames([]string{r.Name, r.Name, QueueGrantPrefix, r.Name}, []int{maxRoleName, maxProfileName, maxPolicyName, maxPolicyName})
	if err != nil {
		return err
	}
	role, profile, inline := aws.String(n[0]), aws.String(n[1]), aws.String(n[2])
	managed := aws.String(fmt.Sprintf("arn:%s:iam::%s:policy/%s", partition, account, n[3]))
	api := rd.d.c.IAM
	return runProbes([]probeCall{
		{action: "iam:GetInstanceProfile", allowed: notFoundIAM, read: true, do: func() error {
			_, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: profile})
			return err
		}},
		{action: "iam:RemoveRoleFromInstanceProfile", allowed: notFoundIAM, do: func() error {
			_, err := api.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: profile, RoleName: role})
			return err
		}},
		{action: "iam:DeleteInstanceProfile", allowed: notFoundIAM, do: func() error {
			_, err := api.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: profile})
			return err
		}},
		{action: "iam:ListRolePolicies", allowed: notFoundIAM, read: true, do: func() error {
			_, err := api.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: role})
			return err
		}},
		{action: "iam:DeleteRolePolicy", allowed: notFoundIAM, do: func() error {
			_, err := api.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: role, PolicyName: inline})
			return err
		}},
		{action: "iam:ListAttachedRolePolicies", allowed: notFoundIAM, read: true, do: func() error {
			_, err := api.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: role})
			return err
		}},
		{action: "iam:DetachRolePolicy", allowed: notFoundIAM, do: func() error {
			_, err := api.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: role, PolicyArn: managed})
			return err
		}},
		{action: "iam:DeleteRole", allowed: notFoundIAM, do: func() error {
			_, err := api.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: role})
			return err
		}},
	})
}

// CanDelete checks, changing nothing, that the caller may make every call
// Delete makes on the instance profile r after its re-check: taking each role
// out of it, and deleting it (on a profile and role that cannot exist).
func (p profileDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if !isCalqueRoleName(r.Name) {
		return fmt.Errorf("calquefootprint: probe a delete of instance profile %q: not one of calque's profile names", r.Name)
	}
	n, err := probeNames([]string{r.Name, r.Name}, []int{maxProfileName, maxRoleName})
	if err != nil {
		return err
	}
	profile, role := aws.String(n[0]), aws.String(n[1])
	api := p.d.c.IAM
	return runProbes([]probeCall{
		{action: "iam:RemoveRoleFromInstanceProfile", allowed: notFoundIAM, do: func() error {
			_, err := api.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{InstanceProfileName: profile, RoleName: role})
			return err
		}},
		{action: "iam:DeleteInstanceProfile", allowed: notFoundIAM, do: func() error {
			_, err := api.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: profile})
			return err
		}},
	})
}

// CanDelete checks, changing nothing, that the caller may delete the queue
// grant r from its role: DeleteRolePolicy, on a role that cannot exist.
func (g grantDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	role, policy, ok := splitInlinePolicyID(r.ARN)
	if !ok {
		return fmt.Errorf("calquefootprint: probe a delete of %q: not an inline policy id", r.ARN)
	}
	if !isCalqueRoleName(role) {
		return fmt.Errorf("calquefootprint: probe a delete of inline policy %s: role %q is not one of calque's", policy, role)
	}
	n, err := probeNames([]string{role, policy}, []int{maxRoleName, maxPolicyName})
	if err != nil {
		return err
	}
	api := g.d.c.IAM
	return runProbes([]probeCall{
		{action: "iam:DeleteRolePolicy", allowed: notFoundIAM, do: func() error {
			_, err := api.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(n[0]), PolicyName: aws.String(n[1])})
			return err
		}},
	})
}

// errSQSNoProbe is why a queue's delete cannot be probed, and the vouch for
// it (footprint.ErrNoProbeVouched, libs#121): Delete never counts a queue it
// cannot reach as deleted, because DeleteQueueIfExists confirms every SQS
// "does not exist" against ListQueues (calque#281), so a delete IAM refuses
// fails its step.
var errSQSNoProbe = fmt.Errorf("%w: SQS has no dry run and no conditional delete, and answers a queue its caller may not reach as one "+
	"that does not exist, so no call shows sqs:DeleteQueue is allowed without deleting; calque confirms each \"does not exist\" "+
	"against ListQueues (calque#281), so a refused delete fails", footprint.ErrNoProbeVouched)

// Every SQS client the queue Deleter is given lists queues, so
// DeleteQueueIfExists always confirms a "does not exist": what the vouch in
// errSQSNoProbe rests on.
var _ QueueLister = SQSAPI(nil)

// CanDelete says it cannot tell, and vouches for the delete: no SQS call
// shows that DeleteQueue is allowed without deleting, but Delete never reads
// a refusal as gone (see errSQSNoProbe). Only a resume of calque's own stale
// teardown accepts that (lastmile, libs#121); every other caller refuses it
// as footprint.ErrNoProbe.
func (queueDeleter) CanDelete(context.Context, footprint.Resource) error { return errSQSNoProbe }

// errS3NoProbe is why an object's delete cannot be probed.
var errS3NoProbe = fmt.Errorf("%w: S3's DeleteObject has no dry run, succeeds on a key that does not exist, "+
	"and adds a delete marker in a versioned bucket", footprint.ErrNoProbe)

// CanDelete says it cannot tell (see errS3NoProbe).
func (objectDeleter) CanDelete(context.Context, footprint.Resource) error { return errS3NoProbe }

// CanDelete says no: teardown never deletes an instance.
func (instanceDeleter) CanDelete(context.Context, footprint.Resource) error {
	return fmt.Errorf("%w: instances end with their run, `calque pool delete`, or the fleet drain", errNotTeardown)
}

// CanDelete says no: teardown never deletes a baked AMI or its snapshots.
func (userDataDeleter) CanDelete(context.Context, footprint.Resource) error {
	return fmt.Errorf("%w: baked AMIs and their snapshots are deleted only by `calque ami delete`", errNotTeardown)
}

// CanDelete checks, changing nothing, that the caller may make every write
// Delete makes on calque-nfs-sg r: it makes Delete's own reads (the groups
// whose rules name r, and those rules), then sends each revoke Delete would
// send, on the same group and rule IDs, and the group's delete, all with
// DryRun set.
func (s sgDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	api, err := s.d.c.EC2(r.Region)
	if err != nil {
		return fmt.Errorf("calquefootprint: probe a delete of %s: %w", r.ARN, err)
	}
	id := groupID(r.ARN)
	if !strings.HasPrefix(id, "sg-") {
		return fmt.Errorf("calquefootprint: probe a delete of %q: not a security group ARN", r.ARN)
	}
	referrers := map[string]bool{}
	for _, filter := range []string{"ip-permission.group-id", "egress.ip-permission.group-id"} {
		out, err := api.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{Filters: []ec2types.Filter{{Name: aws.String(filter), Values: []string{id}}}})
		if err != nil {
			return fmt.Errorf("ec2:DescribeSecurityGroups: %w", permission.Classify(err))
		}
		for _, g := range out.SecurityGroups {
			referrers[aws.ToString(g.GroupId)] = true
		}
	}
	var calls []probeCall
	for _, g := range sortedKeys(referrers) {
		ingress, egress, err := referencingRules(ctx, api, g, id)
		if err != nil {
			return fmt.Errorf("ec2:DescribeSecurityGroupRules: %w", permission.Classify(err))
		}
		if len(ingress) > 0 {
			calls = append(calls, probeCall{action: "ec2:RevokeSecurityGroupIngress", allowed: dryRunEC2, do: func() error {
				_, err := api.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{GroupId: aws.String(g), SecurityGroupRuleIds: ingress, DryRun: aws.Bool(true)})
				return err
			}})
		}
		if len(egress) > 0 {
			calls = append(calls, probeCall{action: "ec2:RevokeSecurityGroupEgress", allowed: dryRunEC2, do: func() error {
				_, err := api.RevokeSecurityGroupEgress(ctx, &ec2.RevokeSecurityGroupEgressInput{GroupId: aws.String(g), SecurityGroupRuleIds: egress, DryRun: aws.Bool(true)})
				return err
			}})
		}
	}
	calls = append(calls, probeCall{action: "ec2:DeleteSecurityGroup", allowed: dryRunEC2, do: func() error {
		_, err := api.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: aws.String(id), DryRun: aws.Bool(true)})
		return err
	}})
	return runProbes(calls)
}

// referencingRules are the IDs of group's ingress and egress rules that name
// target, as revokeReferences finds them.
func referencingRules(ctx context.Context, api EC2API, group, target string) (ingress, egress []string, err error) {
	var token *string
	for {
		out, err := api.DescribeSecurityGroupRules(ctx, &ec2.DescribeSecurityGroupRulesInput{
			Filters:   []ec2types.Filter{{Name: aws.String("group-id"), Values: []string{group}}},
			NextToken: token,
		})
		if err != nil {
			return nil, nil, err
		}
		for _, rule := range out.SecurityGroupRules {
			if rule.ReferencedGroupInfo == nil || aws.ToString(rule.ReferencedGroupInfo.GroupId) != target {
				continue
			}
			if aws.ToBool(rule.IsEgress) {
				egress = append(egress, aws.ToString(rule.SecurityGroupRuleId))
			} else {
				ingress = append(ingress, aws.ToString(rule.SecurityGroupRuleId))
			}
		}
		if out.NextToken == nil {
			return ingress, egress, nil
		}
		token = out.NextToken
	}
}
