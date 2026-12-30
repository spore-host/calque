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

// EnsureRoleTags brings the IAM role name, and the instance profile of the
// same name (spawn's CreateOrGetInstanceProfile names them alike), up to want.
//
// spawn's CreateOrGetInstanceProfile tags a role only when it creates it, so a
// role an older calque created, which carries only spawn's spawn:* tags, would
// otherwise stay invisible to cleanup forever. It is called after every
// CreateOrGetInstanceProfile, new role or not, and writes only what is missing
// or wrong (see Converge), so the common case is two reads and no write. It
// also makes calque's managed-by win if spawn ever stamps its own on create.
//
// It also removes spawn's legacy ownership tags (spawnLegacyKeys) from the
// role and from the profile, each when it was read tagged
// spore-host:managed-by=calque (libs#87, calque#264). spawn stopped adding
// them to another tool's IAM in v0.186.0, but a role or profile made before
// that still claims to be spawn's as well as calque's. A role or profile
// read with another tool's managed-by, or with none, is left as it is: its
// spawn:* keys are not calque's to remove. The removal is one UntagRole or
// UntagInstanceProfile naming exactly the keys present, so a role already
// clean costs no write.
//
// Needs iam:TagRole and iam:TagInstanceProfile, and iam:UntagRole and
// iam:UntagInstanceProfile for the removal; the reads use iam:GetRole and
// iam:GetInstanceProfile, which spawn already needs. The error is for the
// caller to warn about: an untagged role is a cleanup gap, and a role still
// carrying spawn's tags is claimed twice, neither a reason to fail a run.
func EnsureRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) error {
	tagErr, untagErr := ensureRoleTags(ctx, api, name, want)
	return errors.Join(tagErr, untagErr)
}

// ensureRoleTags is EnsureRoleTags with its failures kept apart: tagErr for
// reading or tagging, untagErr for removing spawn's legacy tags.
func ensureRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) (tagErr, untagErr error) {
	var tagErrs, untagErrs []error
	role, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	if err != nil {
		tagErrs = append(tagErrs, fmt.Errorf("read role %s tags: %w", name, err))
	} else {
		have := roleTags(role)
		if add := Converge(have, want); len(add) > 0 {
			if _, err := api.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(name), Tags: iamtags.FromMap(add)}); err != nil {
				tagErrs = append(tagErrs, fmt.Errorf("tag role %s: %w", name, err))
			}
		}
		if keys := legacySpawnKeys(have); len(keys) > 0 {
			if _, err := api.UntagRole(ctx, &iam.UntagRoleInput{RoleName: aws.String(name), TagKeys: keys}); err != nil {
				untagErrs = append(untagErrs, fmt.Errorf("remove %s from role %s: %w", strings.Join(keys, ", "), name, err))
			}
		}
	}
	prof, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	if err != nil {
		tagErrs = append(tagErrs, fmt.Errorf("read instance profile %s tags: %w", name, err))
	} else {
		have := profileTags(prof)
		if add := Converge(have, want); len(add) > 0 {
			if _, err := api.TagInstanceProfile(ctx, &iam.TagInstanceProfileInput{InstanceProfileName: aws.String(name), Tags: iamtags.FromMap(add)}); err != nil {
				tagErrs = append(tagErrs, fmt.Errorf("tag instance profile %s: %w", name, err))
			}
		}
		if keys := legacySpawnKeys(have); len(keys) > 0 {
			if _, err := api.UntagInstanceProfile(ctx, &iam.UntagInstanceProfileInput{InstanceProfileName: aws.String(name), TagKeys: keys}); err != nil {
				untagErrs = append(untagErrs, fmt.Errorf("remove %s from instance profile %s: %w", strings.Join(keys, ", "), name, err))
			}
		}
	}
	return errors.Join(tagErrs...), errors.Join(untagErrs...)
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

// WarnRoleTags runs EnsureRoleTags and writes any error to Warn, one warning
// for the tagging and one for the removal of spawn's legacy tags.
func WarnRoleTags(ctx context.Context, api IAMAPI, name string, want map[string]string) {
	tagErr, untagErr := ensureRoleTags(ctx, api, name, want)
	if tagErr != nil {
		_, _ = fmt.Fprintf(Warn, "[tags] WARNING: could not tag IAM role/instance profile %s (needs iam:TagRole and iam:TagInstanceProfile); "+
			"it works, but calque's cleanup will not recognise it: %v\n", name, tagErr)
	}
	if untagErr != nil {
		_, _ = fmt.Fprintf(Warn, "[tags] WARNING: could not remove spawn's legacy ownership tags from IAM role/instance profile %s "+
			"(needs iam:UntagRole and iam:UntagInstanceProfile); it works, and calque's cleanup still recognises it, "+
			"but it stays claimed by spawn as well as calque: %v\n", name, untagErr)
	}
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
