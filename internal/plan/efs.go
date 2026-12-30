package plan

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/efs"

	"github.com/spore-host/libs/tags/ec2tags"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	spawnstorage "github.com/spore-host/spawn/pkg/storage"

	"github.com/spore-host/calque/internal/calquetags"
	"github.com/spore-host/calque/internal/ir"
	"github.com/spore-host/calque/internal/leak"
	"github.com/spore-host/calque/internal/lifecyclemark"
	"github.com/spore-host/calque/internal/shq"
	"github.com/spore-host/calque/pkg/calquefootprint"
)

// NetworkFileSystem plumbing (calque#91 Workstream B).
//
// Modal's NetworkFileSystem.from_name(...), used as a network_file_systems=
// value, mounts a LIVE-SHARED filesystem into the container — a
// fundamentally different shape from Volume's snapshot-and-sync S3 model
// (see volume.go) or CloudBucketMount's direct-bucket mountpoint-s3 model
// (see cloudbucketmount.go): every container sees the SAME live filesystem
// state simultaneously, no download/commit cycle at all. The AWS analog is
// EFS (Elastic File System) mounted via NFS.
//
// Design decision (approved plan, not revisited here): bring-your-own EFS,
// never auto-created. Modal's own create_if_missing=False default means a
// script that doesn't ask for auto-create is already describing this same
// "the filesystem must already exist" posture — requiring a pre-existing
// EFS filesystem, discovered by a calque:nfs-name=<name> tag convention, is
// a faithful translation, not a lesser one. create_if_missing=True in the
// source script is a LEAK ("auto-create not supported; pre-provision an EFS
// filesystem tagged calque:nfs-name=<name>"), never a hard failure — see
// DiscoverEFSFilesystem's own doc comment for the tag convention itself.
//
// IAM is explicitly OUT of scope for this pass — no
// elasticfilesystem:ClientMount/ClientWrite policy statements are added
// anywhere in this file or internal/plan/iam.go.

// NFSMountResolved is one resolved NetworkFileSystem mount: the in-container
// mount path plus the Modal NetworkFileSystem name from the script's own
// from_name(...) call — mirrors CloudBucketMountResolved's shape.
type NFSMountResolved struct {
	MountPath string
	Name      string // Modal NetworkFileSystem name, e.g. "shared-fs"
}

// ResolveNetworkFileSystems collects every modal.NetworkFileSystem.
// from_name(...) mounted by the app's classes/functions, deduped by mount
// path — mirrors ResolveCloudBucketMounts'/ResolveVolumes' exact
// collect/conflict/sort shape, applied to the sibling NetworkFileSystems
// map instead. A mount path claimed by two DIFFERENT NetworkFileSystems is
// a conflict we leak rather than guess through, same as the other two.
func ResolveNetworkFileSystems(app ir.App, rep *leak.Report) []NFSMountResolved {
	seen := map[string]ir.NetworkFileSystemMount{} // mountPath -> resolved mount
	collect := func(owner string, mounts map[string]ir.NetworkFileSystemMount, line int) {
		for mountPath, m := range mounts {
			if m.Name == "" {
				continue
			}
			if prev, ok := seen[mountPath]; ok && prev != m {
				rep.Addf(leak.PrimVolume, leak.KindUnhandledCase, app.Script, line,
					"%s: mount path %q maps to two different NetworkFileSystems (%+v vs %+v); mount overlap not modeled",
					owner, mountPath, prev, m)
				continue
			}
			seen[mountPath] = m
		}
	}
	for _, c := range app.Classes {
		collect(c.Name, c.NetworkFileSystems, c.Line)
	}
	for _, f := range app.Functions {
		collect(f.Name, f.NetworkFileSystems, f.Line)
	}

	// Deterministic order (stable plans / stable tests).
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	out := make([]NFSMountResolved, 0, len(paths))
	for _, p := range paths {
		out = append(out, NFSMountResolved{MountPath: p, Name: seen[p].Name})
	}
	return out
}

// nfsNameTag is the tag KEY convention DiscoverEFSFilesystem matches
// against (calque#91 Workstream B) — a NEW convention (CloudBucketMount's S3
// mount has no analogous discovery-by-tag need, since the script's own
// bucket_name IS the identifier already). An operator provisioning an EFS
// filesystem for a script's network_file_systems={"...": nfs} mount must tag
// it "calque:nfs-name" = the SAME string passed to
// NetworkFileSystem.from_name(...) in the script.
const nfsNameTag = "calque:nfs-name"

// DiscoverEFSFilesystem resolves name (the script's own
// NetworkFileSystem.from_name(...) argument) to a real, pre-provisioned EFS
// filesystem ID by matching the calque:nfs-name tag (see nfsNameTag) against
// every filesystem in the account/region. EFS's DescribeFileSystems has no
// server-side tag filter (unlike e.g. EC2's DescribeImages) but DOES return
// each filesystem's own Tags inline in FileSystemDescription — no separate
// ListTagsForResource round-trip is needed.
//
// Returns a hard error (not a leak) when zero filesystems carry the tag (a
// genuinely missing required resource — the operator must pre-provision it,
// per this package's bring-your-own design) or when more than one does
// (ambiguous — the operator must dedupe the tag before this can proceed).
func DiscoverEFSFilesystem(ctx context.Context, efsClient *efs.Client, name string) (string, error) {
	var matches []string
	paginator := efs.NewDescribeFileSystemsPaginator(efsClient, &efs.DescribeFileSystemsInput{})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("discover EFS filesystem for %q: describe file systems: %w", name, err)
		}
		for _, fs := range page.FileSystems {
			for _, tag := range fs.Tags {
				if tag.Key != nil && *tag.Key == nfsNameTag && tag.Value != nil && *tag.Value == name {
					if fs.FileSystemId != nil {
						matches = append(matches, *fs.FileSystemId)
					}
					break
				}
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no EFS filesystem tagged %s=%q found — network_file_systems={...: NetworkFileSystem.from_name(%q)} is bring-your-own (calque never auto-creates an EFS filesystem); pre-provision one and tag it %s=%q", nfsNameTag, name, name, nfsNameTag, name)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("%d EFS filesystems tagged %s=%q found (ambiguous) — exactly one filesystem must carry this tag", len(matches), nfsNameTag, name)
	}
}

// ResolveMountTargetsForAZs checks which of azs already have a live EFS
// mount target for filesystemID, returning the DNS name to mount at for
// each covered AZ plus the list of AZs with NO mount target at all.
// GetEFSDNSName's own result is filesystem-wide (not per-mount-target — EFS
// exposes ONE DNS name resolving differently depending on which AZ the
// resolving instance is in, per its own doc comment), so dnsPerAZ's values
// are identical strings for every covered AZ; this function's real job is
// determining COVERAGE, not varying the DNS string itself.
func ResolveMountTargetsForAZs(ctx context.Context, efsClient *efs.Client, filesystemID, region string, azs []string) (dnsPerAZ map[string]string, missingAZs []string, err error) {
	out, err := efsClient.DescribeMountTargets(ctx, &efs.DescribeMountTargetsInput{FileSystemId: &filesystemID})
	if err != nil {
		return nil, nil, fmt.Errorf("resolve mount targets for %s: describe mount targets: %w", filesystemID, err)
	}
	covered := map[string]bool{}
	for _, mt := range out.MountTargets {
		if mt.AvailabilityZoneName != nil {
			covered[*mt.AvailabilityZoneName] = true
		}
	}
	dns := spawnaws.GetEFSDNSName(filesystemID, region)
	dnsPerAZ = map[string]string{}
	for _, az := range azs {
		if covered[az] {
			dnsPerAZ[az] = dns
		} else {
			missingAZs = append(missingAZs, az)
		}
	}
	return dnsPerAZ, missingAZs, nil
}

// NFSMountCommands returns the shell lines to mount each resolved
// NetworkFileSystem via NFS. dnsByName maps a resolved mount's Name (the
// Modal NetworkFileSystem name, e.g. "shared-fs") to the EFS DNS name the
// caller resolved for it (DiscoverEFSFilesystem + spawnaws.GetEFSDNSName) —
// keyed by NAME rather than a single flat DNS string because two DIFFERENT
// NetworkFileSystems (distinct names, distinct mount paths) resolve to
// DIFFERENT EFS filesystems, each with its own DNS name; GetEFSDNSName's own
// per-filesystem result IS constant across every AZ (per its own doc
// comment), so no further per-AZ variation is needed once dnsByName is
// built. A mount whose Name has no entry in dnsByName is skipped (the
// caller's own resolution step already hard-errors before reaching here in
// that case — see cmd/calque/realrun.go's networkFileSystemSpecsForApp).
//
// Rendered lines: an idempotent nfs-common install check (matching this
// repo's existing `command -v X >/dev/null || (sudo apt-get update && sudo
// apt-get install -y X)` idiom, internal/exec/bootstrap.go), then `mkdir -p`
// the mount path, then `mount -t nfs4 -o <options> <dns>:/ <mountpath>`.
// Mount options come from spawn/pkg/storage's "general" EFS profile
// (spawnstorage.GetEFSProfile), falling back to an equivalent hand-rolled
// default if that call ever errors (it doesn't for the "general" profile
// today, but this avoids a mount line silently going missing if it ever
// did).
//
// The mount options, the DNS name and the mount path (from the user's own
// script) are each one shell word (shq.Quote, calque#279).
func NFSMountCommands(mounts []NFSMountResolved, dnsByName map[string]string) []string {
	opts, err := spawnstorage.GetEFSProfile(spawnstorage.EFSProfileGeneral)
	mountOpts := "nfsvers=4.1,rsize=1048576,wsize=1048576,hard,timeo=600,retrans=2,noresvport,_netdev"
	if err == nil {
		mountOpts = opts.ToMountString() + ",_netdev"
	}
	var lines []string
	for _, m := range mounts {
		dns, ok := dnsByName[m.Name]
		if !ok {
			continue
		}
		lines = append(lines,
			`command -v mount.nfs4 >/dev/null || (sudo apt-get update && sudo apt-get install -y nfs-common)`,
			"mkdir -p "+shq.Quote(m.MountPath),
			"mount -t nfs4 -o "+shq.Quote(mountOpts)+" "+shq.Quote(dns+":/")+" "+shq.Quote(m.MountPath),
		)
	}
	return lines
}

// nfsSecurityGroupName is the (idempotency) lookup key EnsureNFSSecurityGroup
// uses — a fixed name, one per VPC, reused across runs rather than created
// fresh every time (mirrors RealRunInstanceProfile's per-bucket IAM role
// reuse-not-recreate posture in iam.go).
const nfsSecurityGroupName = calquefootprint.NFSSecurityGroupName

// EnsureNFSSecurityGroup resolves (creating if needed) a security group in
// vpcID allowing NFS (TCP/2049) ingress from ITSELF — the standard
// self-referential pattern letting any instance placed in this SG reach any
// EFS mount target also reachable from this SG (an EFS mount target's own
// SG must in turn allow ingress from THIS group; that association is the
// operator's responsibility when provisioning the mount target — outside
// this function's scope, which only creates/finds the launched-instance
// side of the pairing).
//
// Idempotent: if the group already exists (by name, mirroring
// nfsSecurityGroupName), CreateSecurityGroup fails with
// InvalidGroup.Duplicate and this falls back to DescribeSecurityGroups
// instead of erroring.
//
// calque#227: the group is tagged at create (NFSSecurityGroupTags:
// spore-host:managed-by=calque, scope vpc:<vpc-id>, calque:managed=true). A
// group found instead of created is used only if it is tagged
// spore-host:managed-by=calque (calque#230, calque#266): one that names
// another tool, or none (such as one an older calque made untagged, no longer
// adopted by its name), is refused with a *calquetags.NotCalquesError naming
// it, and nothing is written to it. A group of calque's has its tags brought
// up to date with CreateTags; failing that is a warning, since the group
// still works.
//
// calque#252: cfg is the account's AWS config. The group's EC2 calls are
// made with it, after calque's lifecycle lease is marked with it
// (lifecyclemark.Mark): while a teardown is running nothing is created, or
// found and handed to a launch, since the teardown may delete the group.
func EnsureNFSSecurityGroup(ctx context.Context, cfg aws.Config, vpcID string) (string, error) {
	if err := lifecyclemark.Mark(ctx, cfg); err != nil { // before the group (calque#252)
		return "", fmt.Errorf("ensure NFS security group: %w", err)
	}
	ec2Client := ec2.NewFromConfig(cfg)
	want := NFSSecurityGroupTags(vpcID, time.Now())
	if sg, err := findNFSSecurityGroup(ctx, ec2Client, vpcID); err == nil && sg.id != "" {
		return useFoundNFSSecurityGroup(ctx, ec2Client, sg, want)
	}

	desc := "calque NFS/EFS ingress (calque#91 Workstream B)"
	created, err := ec2Client.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName:         strPtr(nfsSecurityGroupName),
		Description:       strPtr(desc),
		VpcId:             strPtr(vpcID),
		TagSpecifications: ec2tags.Specifications(want, ec2types.ResourceTypeSecurityGroup),
	})
	if err != nil {
		// Idempotency: someone else (a concurrent run, or a prior one whose
		// DescribeSecurityGroups lookup above raced) already created it.
		if isDuplicateGroupErr(err) {
			sg, ferr := findNFSSecurityGroup(ctx, ec2Client, vpcID)
			if ferr != nil {
				return "", ferr
			}
			return useFoundNFSSecurityGroup(ctx, ec2Client, sg, want)
		}
		return "", fmt.Errorf("create NFS security group: %w", err)
	}
	sgID := *created.GroupId

	// Self-referential ingress: the SG's own ID isn't known until after
	// creation, so authorizing ingress FROM it is necessarily a second call.
	_, err = ec2Client.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: strPtr(sgID),
		IpPermissions: []ec2types.IpPermission{
			{
				IpProtocol:       strPtr("tcp"),
				FromPort:         int32Ptr(2049),
				ToPort:           int32Ptr(2049),
				UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: strPtr(sgID)}},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("authorize NFS ingress on %s: %w", sgID, err)
	}
	return sgID, nil
}

// DefaultVPCID resolves the account/region's default VPC ID — the same VPC
// AZsForInstance's own default-subnet sweep (internal/exec/azs.go) already
// implicitly targets, needed here because EnsureNFSSecurityGroup requires a
// VPC ID explicitly (CreateSecurityGroup has no "use the default VPC"
// implicit behavior the way RunInstances does for SubnetID).
func DefaultVPCID(ctx context.Context, ec2Client *ec2.Client) (string, error) {
	out, err := ec2Client.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{
		Filters: []ec2types.Filter{{Name: strPtr("is-default"), Values: []string{"true"}}},
	})
	if err != nil {
		return "", fmt.Errorf("describe default vpc: %w", err)
	}
	if len(out.Vpcs) == 0 || out.Vpcs[0].VpcId == nil {
		return "", fmt.Errorf("no default VPC found in this account/region")
	}
	return *out.Vpcs[0].VpcId, nil
}

// NFSSecurityGroupTags is the tag set of the calque-nfs-sg group in vpcID
// (calque#227). The group is shared by every run in the VPC, so its scope is
// the VPC.
func NFSSecurityGroupTags(vpcID string, now time.Time) map[string]string {
	return calquetags.For(calquetags.VPCScope(vpcID), now)
}

// nfsSecurityGroup is a found calque-nfs-sg: its ID and current tags.
type nfsSecurityGroup struct {
	id   string
	tags map[string]string
}

func findNFSSecurityGroup(ctx context.Context, ec2Client *ec2.Client, vpcID string) (nfsSecurityGroup, error) {
	out, err := ec2Client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{
			{Name: strPtr("group-name"), Values: []string{nfsSecurityGroupName}},
			{Name: strPtr("vpc-id"), Values: []string{vpcID}},
		},
	})
	if err != nil {
		return nfsSecurityGroup{}, fmt.Errorf("describe NFS security group: %w", err)
	}
	if len(out.SecurityGroups) == 0 || out.SecurityGroups[0].GroupId == nil {
		return nfsSecurityGroup{}, fmt.Errorf("no existing %s security group in vpc %s", nfsSecurityGroupName, vpcID)
	}
	g := out.SecurityGroups[0]
	return nfsSecurityGroup{id: *g.GroupId, tags: ec2tags.ToMap(g.Tags)}, nil
}

// useFoundNFSSecurityGroup returns the ID of a calque-nfs-sg that was found
// rather than created, once its tags show it is calque's, and brings its
// tags up to date. A group that is not calque's is refused, unchanged.
func useFoundNFSSecurityGroup(ctx context.Context, ec2Client *ec2.Client, sg nfsSecurityGroup, want map[string]string) (string, error) {
	if err := calquetags.CheckOwned(calquetags.KindSecurityGroup, nfsSecurityGroupName, sg.id, sg.tags); err != nil {
		return "", fmt.Errorf("ensure NFS security group: %w", err)
	}
	convergeSGTags(ctx, ec2Client, sg, want)
	return sg.id, nil
}

// convergeSGTags adds whatever of want an existing group of calque's lacks
// (see calquetags.Converge). Best-effort: a failure is warned about, not
// returned.
func convergeSGTags(ctx context.Context, ec2Client *ec2.Client, sg nfsSecurityGroup, want map[string]string) {
	add := calquetags.Converge(sg.tags, want)
	if len(add) == 0 {
		return
	}
	if _, err := ec2Client.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{sg.id},
		Tags:      ec2tags.FromMap(add),
	}); err != nil {
		_, _ = fmt.Fprintf(calquetags.Warn, "[tags] WARNING: could not tag security group %s (%s; needs ec2:CreateTags); "+
			"it works, but calque's cleanup will not recognise it: %v\n", sg.id, nfsSecurityGroupName, err)
	}
}

// isDuplicateGroupErr reports whether err is EC2's InvalidGroup.Duplicate —
// the error CreateSecurityGroup returns when a group with the requested
// name already exists in the VPC (matched by substring since smithy-go's
// APIError interface exposes ErrorCode() as a plain string, no distinct
// generated type per code the way some AWS SDKs model client errors).
func isDuplicateGroupErr(err error) bool {
	var apiErr interface{ ErrorCode() string }
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "InvalidGroup.Duplicate"
	}
	return false
}

func strPtr(s string) *string { return &s }
func int32Ptr(i int32) *int32 { return &i }
