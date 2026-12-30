package plan

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/spore-host/calque/internal/ir"
	"github.com/spore-host/calque/internal/leak"
	"github.com/spore-host/calque/internal/shq/shqtest"
)

func TestResolveVolumesDeterministicPrefix(t *testing.T) {
	rep := &leak.Report{}
	app := ir.App{
		Script: "s.py",
		Classes: []ir.Class{
			{Name: "Scorer", Volumes: map[string]string{"/models": "resnet-weights"}},
		},
		Functions: []ir.Function{
			{Name: "download", Volumes: map[string]string{"/models": "resnet-weights"}},
		},
	}
	mounts := ResolveVolumes(app, rep)
	if len(mounts) != 1 {
		t.Fatalf("mounts = %d, want 1 (same vol at same path, deduped)", len(mounts))
	}
	m := mounts[0]
	if m.Name != "resnet-weights" || m.MountPath != "/models" {
		t.Errorf("mount = %+v", m)
	}
	// Prefix must derive from the NAME (persists across runs -> cache reuse), not the run.
	if m.S3Prefix != "volumes/resnet-weights/" {
		t.Errorf("prefix = %q, want volumes/resnet-weights/", m.S3Prefix)
	}
	if got := m.URI("mybucket"); got != "s3://mybucket/volumes/resnet-weights" {
		t.Errorf("URI = %q", got)
	}
	if rep.Len() != 0 {
		t.Errorf("clean volumes should not leak: %+v", rep.Leaks)
	}
}

// TestSyncUsesSyncNotCp locks the cache-reuse semantic: staging must use
// `aws s3 sync` (delta-only, warm cache = near-noop), never `cp --recursive`
// (full re-download every run).
func TestSyncUsesSyncNotCp(t *testing.T) {
	mounts := []VolumeMount{{Name: "w", S3Prefix: "volumes/w/", MountPath: "/weights"}}
	lines := SyncCommands("b", mounts)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "aws s3 sync") {
		t.Errorf("must use `aws s3 sync` for warm-cache reuse, got:\n%s", joined)
	}
	if strings.Contains(joined, "cp --recursive") {
		t.Errorf("must NOT use cp --recursive (defeats cache reuse):\n%s", joined)
	}
	if !strings.Contains(joined, "mkdir -p /weights") {
		t.Errorf("must create the mount path:\n%s", joined)
	}
	if !strings.Contains(joined, "s3://b/volumes/w /weights") {
		t.Errorf("must sync the volume prefix to the mount path:\n%s", joined)
	}
}

// TestCommitReversesSync (E1): CommitCommands writes the mount BACK to S3 — the
// reverse direction of SyncCommands, so volume.commit() round-trips.
func TestCommitReversesSync(t *testing.T) {
	mounts := []VolumeMount{{Name: "w", S3Prefix: "volumes/w/", MountPath: "/weights"}}
	lines := CommitCommands("b", mounts)
	joined := strings.Join(lines, "\n")
	// Reverse of sync: source is the mount, dest is the S3 URI.
	if !strings.Contains(joined, "aws s3 sync --no-progress /weights s3://b/volumes/w") {
		t.Errorf("commit must sync mount -> S3 (reverse of download), got:\n%s", joined)
	}
}

// TestVolumeConflictLeaks: two different volumes at one mount path is a conflict
// we surface, not guess through.
func TestVolumeConflictLeaks(t *testing.T) {
	rep := &leak.Report{}
	app := ir.App{
		Script: "s.py",
		Classes: []ir.Class{
			{Name: "A", Volumes: map[string]string{"/mnt": "vol-one"}, Line: 5},
			{Name: "B", Volumes: map[string]string{"/mnt": "vol-two"}, Line: 9},
		},
	}
	ResolveVolumes(app, rep)
	if rep.Len() == 0 {
		t.Error("two volumes at one mount path should leak a conflict")
	}
}

func TestNoVolumesNoMounts(t *testing.T) {
	rep := &leak.Report{}
	app := ir.App{Script: "s.py", Classes: []ir.Class{{Name: "C"}}}
	if got := ResolveVolumes(app, rep); len(got) != 0 {
		t.Errorf("no volumes -> no mounts, got %+v", got)
	}
}

// TestVolumeCommands_ValuesAreOneWord (calque#279): a Volume's mount path
// (from the user's own script) and its S3 URI reach mkdir and aws s3 sync as
// exactly the one argument they were, both ways, under bash and dash, and
// nothing in them runs.
func TestVolumeCommands_ValuesAreOneWord(t *testing.T) {
	shells := shqtest.Shells(t)
	for i, v := range shqtest.Values {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			sb := shqtest.New(t, "aws", "mkdir")
			m := VolumeMount{Name: v, S3Prefix: "volumes/" + v + "/", MountPath: "/weights/" + v}
			uri := m.URI(v)
			sync := strings.Join(SyncCommands(v, []VolumeMount{m}), "\n")
			commit := strings.Join(CommitCommands(v, []VolumeMount{m}), "\n")
			for _, sh := range shells {
				shqtest.Syntax(t, sh, sync)
				shqtest.Expect(t, fmt.Sprintf("%s sync %q", sh, v), sb.Run(sh, sync), sync,
					[]string{"mkdir", "-p", m.MountPath},
					[]string{"aws", "s3", "sync", "--no-progress", uri, m.MountPath})
				shqtest.Syntax(t, sh, commit)
				shqtest.Expect(t, fmt.Sprintf("%s commit %q", sh, v), sb.Run(sh, commit), commit,
					[]string{"aws", "s3", "sync", "--no-progress", m.MountPath, uri})
			}
		})
	}
}
