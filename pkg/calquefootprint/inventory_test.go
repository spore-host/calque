package calquefootprint

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
)

// racingIAM is an account's IAM in which a read of a role or instance
// profile by name, after the listing that found it, fails with err: what a
// `calque teardown` deleting it in between makes IAM answer.
type racingIAM struct {
	IAMAPI
	op   string // the read that fails: GetRole, ListRolePolicies, ListAttachedRolePolicies or GetInstanceProfile
	name string
	err  error
}

func (r racingIAM) fail(op, name string) error {
	if op == r.op && name == r.name {
		return r.err
	}
	return nil
}

func (r racingIAM) GetRole(ctx context.Context, in *iam.GetRoleInput, o ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	if err := r.fail("GetRole", aws.ToString(in.RoleName)); err != nil {
		return nil, err
	}
	return r.IAMAPI.GetRole(ctx, in, o...)
}

func (r racingIAM) ListRolePolicies(ctx context.Context, in *iam.ListRolePoliciesInput, o ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	if err := r.fail("ListRolePolicies", aws.ToString(in.RoleName)); err != nil {
		return nil, err
	}
	return r.IAMAPI.ListRolePolicies(ctx, in, o...)
}

func (r racingIAM) ListAttachedRolePolicies(ctx context.Context, in *iam.ListAttachedRolePoliciesInput, o ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	if err := r.fail("ListAttachedRolePolicies", aws.ToString(in.RoleName)); err != nil {
		return nil, err
	}
	return r.IAMAPI.ListAttachedRolePolicies(ctx, in, o...)
}

func (r racingIAM) GetInstanceProfile(ctx context.Context, in *iam.GetInstanceProfileInput, o ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error) {
	if err := r.fail("GetInstanceProfile", aws.ToString(in.InstanceProfileName)); err != nil {
		return nil, err
	}
	return r.IAMAPI.GetInstanceProfile(ctx, in, o...)
}

// A role or instance profile deleted between IAM's listing and its own read
// (a teardown running: NoSuchEntity) is gone, and left out of the snapshot;
// the rest of IAM is listed whole, so nothing of calque's is classed active
// for a listing that failed (calque#254: the spawn reaper read such a
// failure as activity, and took the running teardown's lease). Any other
// error still fails the listing.
func TestCollectLeavesOutIAMDeletedSinceTheListing(t *testing.T) {
	gone := &iamtypes.NoSuchEntityException{Message: aws.String("cannot be found")}
	for name, tc := range map[string]struct {
		op, name   string
		err        error
		incomplete bool
	}{
		"a role, at its read":                {"GetRole", FleetWorkerRole, gone, false},
		"a role, at its inline policies":     {"ListRolePolicies", FleetWorkerRole, gone, false},
		"a role, at its managed policies":    {"ListAttachedRolePolicies", FleetWorkerRole, gone, false},
		"an instance profile, at its read":   {"GetInstanceProfile", FleetWorkerRole, gone, false},
		"a role, throttled at its read":      {"GetRole", FleetWorkerRole, errors.New("Throttling: rate exceeded"), true},
		"a profile, throttled at its read":   {"GetInstanceProfile", FleetWorkerRole, errors.New("Throttling: rate exceeded"), true},
		"a role, NoSuchEntity by code alone": {"GetRole", FleetWorkerRole, &apiErr{code: "NoSuchEntity"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := ClientsFromConfig(seed().Config())
			c.IAM = racingIAM{IAMAPI: c.IAM, op: tc.op, name: tc.name, err: tc.err}
			s, err := Collect(context.Background(), c, Options{Account: acct, Regions: []string{"us-east-1", "us-west-2"}, AllRegions: true})
			if err != nil {
				t.Fatal(err)
			}
			if s.Incomplete["iam"] != tc.incomplete {
				t.Fatalf("IAM incomplete %v (warnings %v), want %v", s.Incomplete["iam"], s.Warnings, tc.incomplete)
			}
			if tc.incomplete {
				return
			}
			var roles, profiles []string
			for _, r := range s.Roles {
				roles = append(roles, r.Name)
			}
			for _, p := range s.Profiles {
				profiles = append(profiles, p.Name)
			}
			deletedRole := tc.op != "GetInstanceProfile"
			if slices.Contains(roles, FleetWorkerRole) == deletedRole || slices.Contains(profiles, FleetWorkerRole) != deletedRole {
				t.Errorf("roles %v, profiles %v: want only the one deleted since the listing left out", roles, profiles)
			}
			if !slices.Contains(roles, PoolWorkerRole) || !slices.Contains(profiles, PoolWorkerRole) {
				t.Errorf("roles %v, profiles %v: the rest of IAM is not listed", roles, profiles)
			}
		})
	}
}

// apiErr is a smithy.APIError with only a code, as an SDK error of a type
// the IAM model does not name arrives.
type apiErr struct{ code string }

func (e *apiErr) Error() string                 { return e.code }
func (e *apiErr) ErrorCode() string             { return e.code }
func (e *apiErr) ErrorMessage() string          { return e.code }
func (e *apiErr) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }
