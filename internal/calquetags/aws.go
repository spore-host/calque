package calquetags

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	smithy "github.com/aws/smithy-go"

	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/iamtags"
)

// Warn is where tagging warnings go. A variable so tests can capture it.
var Warn io.Writer = os.Stderr

// IAMAPI is the slice of the IAM SDK EnsureRoleTags needs. A real *iam.Client
// satisfies it.
type IAMAPI interface {
	GetRole(ctx context.Context, in *iam.GetRoleInput, opts ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	GetInstanceProfile(ctx context.Context, in *iam.GetInstanceProfileInput, opts ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error)
	TagRole(ctx context.Context, in *iam.TagRoleInput, opts ...func(*iam.Options)) (*iam.TagRoleOutput, error)
	TagInstanceProfile(ctx context.Context, in *iam.TagInstanceProfileInput, opts ...func(*iam.Options)) (*iam.TagInstanceProfileOutput, error)
	UntagRole(ctx context.Context, in *iam.UntagRoleInput, opts ...func(*iam.Options)) (*iam.UntagRoleOutput, error)
	UntagInstanceProfile(ctx context.Context, in *iam.UntagInstanceProfileInput, opts ...func(*iam.Options)) (*iam.UntagInstanceProfileOutput, error)
}

// spawnLegacyKeys are the tags spawn's library (pkg/aws buildIAMTags) added
// to every IAM role and instance profile it created, for any caller, until
// spawn v0.186.0 (spawn#1806). calque's real-run and worker roles, created
// through CreateOrGetInstanceProfile, carry them beside
// spore-host:managed-by=calque. spawn:managed=true and spawn:created-by claim
// the resource for spawn as well (libs#87); spawn:created-at and
// spawn:created are spawn's creation stamps, which nothing reads on a
// resource spawn does not own.
var spawnLegacyKeys = []string{"spawn:managed", "spawn:created-by", "spawn:created-at", "spawn:created"}

// legacySpawnKeys returns the spawnLegacyKeys that have carries, when have
// is tagged spore-host:managed-by=calque, and nil otherwise: a resource
// managed by another tool, or by none, keeps whatever spawn put on it.
func legacySpawnKeys(have map[string]string) []string {
	if !tags.IsManagedBy(have, tags.ToolCalque) {
		return nil
	}
	var keys []string
	for _, k := range spawnLegacyKeys {
		if _, ok := have[k]; ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// CheckRole is the ownership check calque makes before it hands the IAM role
// name to spawn's CreateOrGetInstanceProfile, which writes to a role and
// instance profile it finds (their boundary, policies and the role in the
// profile) whoever they belong to. It reads the role and the instance profile
// of the same name (spawn names them alike) and returns:
//
//   - nil when each is missing (spawn creates it, tagged with calque's tags:
//     a role or profile created by that call is calque's) or tagged
//     spore-host:managed-by=calque;
//   - a *NotCalquesError for each that exists without calque's managed-by:
//     one that names another tool (calque#266), and one that names none,
//     such as a role an older calque made carrying only spawn's spawn:* tags
//     (calque#230). The caller refuses the role, before anything is written;
//   - the read error, when a read fails: ownership is then unknown, so the
//     caller stops too. spawn's call makes the same two reads.
//
// It needs iam:GetRole and iam:GetInstanceProfile, which spawn's role setup
// already needs.
//
// spawn's CreateOrGetInstanceProfile does not say whether it created the
// role or found it, so this read, made before it, is how calque tells: what
// CheckRole found missing and then exists was created by that call, tagged
// as calque's, and EnsureRoleTags then reads it as calque's.
func CheckRole(ctx context.Context, api IAMAPI, name string) error {
	var errs []error
	role, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	switch {
	case isNoSuchEntity(err):
	case err != nil:
		errs = append(errs, fmt.Errorf("read role %s to check it is calque's: %w", name, err))
	default:
		errs = append(errs, CheckOwned(KindRole, name, "", roleTags(role)))
	}
	prof, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	switch {
	case isNoSuchEntity(err):
	case err != nil:
		errs = append(errs, fmt.Errorf("read instance profile %s to check it is calque's: %w", name, err))
	default:
		errs = append(errs, CheckOwned(KindInstanceProfile, name, "", profileTags(prof)))
	}
	return errors.Join(errs...)
}

// EnsureRoleTags brings the IAM role name, and the instance profile of the
// same name (spawn's CreateOrGetInstanceProfile names them alike), up to want.
// It is called after every CreateOrGetInstanceProfile, new role or not, and
// writes only what is missing or wrong (see Converge), so the common case is
// two reads and no write. It also makes calque's tags win if spawn ever
// stamps its own on create.
//
// It writes only to a role and profile that are calque's: both must be read
// tagged spore-host:managed-by=calque. If either is read without it, naming
// another tool (calque#266) or none (calque#230), nothing is written to
// either, and the error is a *NotCalquesError for each (errors.Is
// ErrNotCalques): the caller refuses the role for the run. CheckRole, called
// before spawn's call, refuses such a role first; this catches one that
// changed hands in between. A role spawn's call just created carries
// calque's tags (IAMRoleConfig.Tags, applied at CreateRole and
// CreateInstanceProfile), so it is read as calque's.
//
// It also removes spawn's legacy ownership tags (spawnLegacyKeys) from the
// role and from the profile (libs#87, calque#264). spawn stopped adding them
// to another tool's IAM in v0.186.0, but a role or profile made before that
// still claims to be spawn's as well as calque's. The removal is one
// UntagRole or UntagInstanceProfile naming exactly the keys present, so a
// role already clean costs no write.
//
// Needs iam:TagRole and iam:TagInstanceProfile, and iam:UntagRole and
// iam:UntagInstanceProfile for the removal; the reads use iam:GetRole and
// iam:GetInstanceProfile, which spawn already needs. Any error but the
// refusal is for the caller to warn about: an untagged role is a cleanup
// gap, and a role still carrying spawn's tags is claimed twice, neither a
// reason to fail a run.
func EnsureRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) error {
	refusal, tagErr, untagErr := ensureRoleTags(ctx, api, name, want)
	return errors.Join(refusal, tagErr, untagErr)
}

// ensureRoleTags is EnsureRoleTags with its failures kept apart: refusal for
// a role or profile that is not calque's, tagErr for reading or tagging,
// untagErr for removing spawn's legacy tags.
func ensureRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) (refusal, tagErr, untagErr error) {
	var tagErrs, untagErrs []error
	var roleHave, profHave map[string]string
	role, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	if err != nil {
		tagErrs = append(tagErrs, fmt.Errorf("read role %s tags: %w", name, err))
	} else {
		roleHave = roleTags(role)
	}
	prof, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	if err != nil {
		tagErrs = append(tagErrs, fmt.Errorf("read instance profile %s tags: %w", name, err))
	} else {
		profHave = profileTags(prof)
	}
	// Ownership before any write: a role or profile that is not calque's is
	// left exactly as it was, and so is the other one.
	var refusals []error
	if role != nil {
		refusals = append(refusals, CheckOwned(KindRole, name, "", roleHave))
	}
	if prof != nil {
		refusals = append(refusals, CheckOwned(KindInstanceProfile, name, "", profHave))
	}
	if refusal = errors.Join(refusals...); refusal != nil {
		return refusal, nil, nil
	}
	if role != nil {
		if add := Converge(roleHave, want); len(add) > 0 {
			if _, err := api.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(name), Tags: iamtags.FromMap(add)}); err != nil {
				tagErrs = append(tagErrs, fmt.Errorf("tag role %s: %w", name, err))
			}
		}
		if keys := legacySpawnKeys(roleHave); len(keys) > 0 {
			if _, err := api.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(name), TagKeys: keys}); err != nil {
				untagErrs = append(untagErrs, fmt.Errorf("remove %s from role %s: %w", strings.Join(keys, ", "), name, err))
			}
		}
	}
	if prof != nil {
		if add := Converge(profHave, want); len(add) > 0 {
			if _, err := api.TagInstanceProfile(ctx, &iam.TagInstanceProfileInput{InstanceProfileName: aws.String(name), Tags: iamtags.FromMap(add)}); err != nil {
				tagErrs = append(tagErrs, fmt.Errorf("tag instance profile %s: %w", name, err))
			}
		}
		if keys := legacySpawnKeys(profHave); len(keys) > 0 {
			if _, err := api.UntagInstanceProfile(ctx, &iam.UntagInstanceProfileInput{InstanceProfileName: aws.String(name), TagKeys: keys}); err != nil {
				untagErrs = append(untagErrs, fmt.Errorf("remove %s from instance profile %s: %w", strings.Join(keys, ", "), name, err))
			}
		}
	}
	return nil, errors.Join(tagErrs...), errors.Join(untagErrs...)
}

func roleTags(out *iam.GetRoleOutput) map[string]string {
	if out == nil || out.Role == nil {
		return nil
	}
	return iamtags.ToMap(out.Role.Tags)
}

func profileTags(out *iam.GetInstanceProfileOutput) map[string]string {
	if out == nil || out.InstanceProfile == nil {
		return nil
	}
	return iamtags.ToMap(out.InstanceProfile.Tags)
}

// WarnRoleTags runs EnsureRoleTags and writes its tagging failures to Warn,
// one warning for the tagging and one for the removal of spawn's legacy
// tags. It returns the refusal, a *NotCalquesError for a role or profile
// that is not calque's: the one outcome a run must not go on past, since
// running calque's workers under another tool's role, or one nobody can
// show is calque's, mixes ownership.
func WarnRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) error {
	refusal, tagErr, untagErr := ensureRoleTags(ctx, api, name, want)
	if tagErr != nil {
		_, _ = fmt.Fprintf(Warn, "[tags] WARNING: could not tag IAM role/instance profile %s (needs iam:TagRole and iam:TagInstanceProfile); "+
			"it works, but calque's cleanup will not recognise it: %v\n", name, tagErr)
	}
	if untagErr != nil {
		_, _ = fmt.Fprintf(Warn, "[tags] WARNING: could not remove spawn's legacy ownership tags from IAM role/instance profile %s "+
			"(needs iam:UntagRole and iam:UntagInstanceProfile); it works, and calque's cleanup still recognises it, "+
			"but it stays claimed by spawn as well as calque: %v\n", name, untagErr)
	}
	return refusal
}

// isNoSuchEntity reports whether err is IAM's NoSuchEntity.
func isNoSuchEntity(err error) bool {
	var nse *iamtypes.NoSuchEntityException
	if errors.As(err, &nse) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchEntity"
}

// PutObjectAPI is the one S3 call PutObject needs.
type PutObjectAPI interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

var (
	objectTaggingDenied atomic.Bool
	objectTaggingWarn   sync.Once
)

// PutObject sends in with its Tagging set to tagging (see ObjectTagging).
//
// Tagging an object at PutObject needs s3:PutObjectTagging as well as
// s3:PutObject. calque grants it to the instance roles it manages, but a
// pool worker still on a grant from an older calque, or a caller whose own
// policy predates calque#227, lacks it. S3 then refuses the WHOLE write with
// AccessDenied. Rather than fail a run over a tag, PutObject resends the
// object untagged, warns once, and stops asking for tags for the rest of the
// process. The resend needs the body to be rewindable (every calque caller
// passes a file or an in-memory reader); one that isn't gets the original
// error.
func PutObject(ctx context.Context, c PutObjectAPI, in *s3.PutObjectInput, tagging string) (*s3.PutObjectOutput, error) {
	if tagging == "" || objectTaggingDenied.Load() {
		return c.PutObject(ctx, in)
	}
	tagged := *in
	tagged.Tagging = aws.String(tagging)
	out, err := c.PutObject(ctx, &tagged)
	if err == nil || !IsAccessDenied(err) {
		return out, err
	}
	if in.Body != nil {
		s, ok := in.Body.(io.Seeker)
		if !ok {
			return out, err
		}
		if _, serr := s.Seek(0, io.SeekStart); serr != nil {
			return out, err
		}
	}
	out2, err2 := c.PutObject(ctx, in)
	if err2 != nil {
		return out2, err2 // not the tagging: the untagged write is refused too
	}
	objectTaggingDenied.Store(true)
	objectTaggingWarn.Do(func() {
		_, _ = fmt.Fprintf(Warn, "[tags] WARNING: s3://%s refused a tagged PutObject (AccessDenied; s3:PutObjectTagging is missing), "+
			"so calque is writing this run's objects untagged. A lifecycle rule keyed on %s will not expire them: %v\n",
			aws.ToString(in.Bucket), "spore-host:managed-by=calque", err)
	})
	return out2, nil
}

// IsAccessDenied reports whether err is an AccessDenied refusal, in any
// service's spelling of it (AccessDenied, AccessDeniedException,
// AWS.SimpleQueueService.AccessDenied, ...).
func IsAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && strings.Contains(apiErr.ErrorCode(), "AccessDenied")
}
