package exec

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spore-host/calque/internal/shq/shqtest"
)

// TestSessionPrepCompletionSignalling guards the fix for the prep-visibility bug
// (#18): the done marker must be written AFTER the pull, a heartbeat must stream
// the log while the pull runs, and there must be exactly one EXIT trap (bash keeps
// only the last, so a second trap would silently drop the heartbeat kill).
func TestSessionPrepCompletionSignalling(t *testing.T) {
	p := SessionPrep{
		BaseImage: "vllm/vllm-openai:latest", Bucket: "b", WorkerDir: "/tmp/calque",
		Region: "us-east-1", LogKey: "sessions/s/prep.log", DoneKey: "sessions/s/prep.done",
	}
	cmd := p.PrepCommand("sessions/s/artifacts")

	// Done marker uploaded to the DoneKey, tagged (calque#234).
	if !strings.Contains(cmd, "echo CALQUE_PREP_DONE | calque_put - sessions/s/prep.done") {
		t.Errorf("prep does not write the done marker:\n%s", cmd)
	}
	// Heartbeat streams the log while running.
	if !strings.Contains(cmd, "while true; do sleep 20;") {
		t.Errorf("prep has no heartbeat loop:\n%s", cmd)
	}
	// Exactly one EXIT trap — a second would clobber the first in bash.
	if n := strings.Count(cmd, "trap "); n != 1 {
		t.Errorf("want exactly 1 trap, got %d:\n%s", n, cmd)
	}

	// Ordering: the done marker MUST come after the docker pull, or a slow/failed
	// pull could still signal success. `set -e` + this ordering is the guarantee.
	pull := strings.Index(cmd, "docker pull")
	done := strings.LastIndex(cmd, "prep.done")
	if pull < 0 || done < 0 || done < pull {
		t.Errorf("done marker (idx %d) must come after docker pull (idx %d):\n%s", done, pull, cmd)
	}
}

// TestSessionPrepNoDoneKeyOmitsMarker: an empty DoneKey (older callers) must not
// emit a marker line — back-compat.
func TestSessionPrepNoDoneKeyOmitsMarker(t *testing.T) {
	p := SessionPrep{BaseImage: "img", Bucket: "b", LogKey: "k/prep.log"}
	cmd := p.PrepCommand("k/art")
	if strings.Contains(cmd, "prep.done") {
		t.Errorf("no DoneKey set but marker emitted:\n%s", cmd)
	}
}

// TestTestRunCommandUploadsRawSamples proves the per-rung command uploads the
// sampler's RAW timestamped JSONL, not just its summary (#71). In the session path
// the sampler runs on the HOST (dcgmi isn't in the vLLM image) while warmd runs in
// the container, so warmd cannot see these samples — the control plane does the
// inference-window re-average, and it needs this file to do it.
func TestTestRunCommandUploadsRawSamples(t *testing.T) {
	cmd := TestRunCommand("img", "/tmp/calque", "us-east-1", "buk", "x", "runs/x/manifest.json",
		"Qwen/Qwen2.5-1.5B-Instruct", "runs/x/test.log", "runs/x/occ.json", "runs/x/occ.jsonl")

	if !strings.Contains(cmd, "calque_put /tmp/calque-occ.jsonl runs/x/occ.jsonl") {
		t.Errorf("command does not upload the raw sample stream:\n%s", cmd)
	}
	if !strings.Contains(cmd, "/tmp/calque-occ.jsonl") {
		t.Errorf("command does not reference the sampler's --out path:\n%s", cmd)
	}
	// The upload must happen AFTER the sampler is stopped, or the file is truncated.
	stop := strings.Index(cmd, "kill -TERM $OCC")
	up := strings.Index(cmd, "calque_put /tmp/calque-occ.jsonl ")
	if stop < 0 || up < 0 || up < stop {
		t.Errorf("raw samples must upload after the sampler is SIGTERM'd:\n%s", cmd)
	}
	// And the container's exit code must still be what the command returns.
	if !strings.Contains(cmd, "exit $RC") {
		t.Errorf("command lost its exit-code propagation:\n%s", cmd)
	}
}

// TestTestRunCommandNoSamplesKeyOmitsUpload proves the upload is opt-in: an empty key
// yields no raw-sample copy (back-compat with callers that only want the summary).
func TestTestRunCommandNoSamplesKeyOmitsUpload(t *testing.T) {
	cmd := TestRunCommand("img", "/tmp/calque", "us-east-1", "buk", "x", "m.json", "", "log", "occ.json", "")
	if strings.Contains(cmd, "calque_put /tmp/calque-occ.jsonl") {
		t.Errorf("no samples key given, but the command still uploads a JSONL:\n%s", cmd)
	}
}

// TestInstanceScripts_SessionValuesAreOneWord (calque#279): the session prep
// script's worker dir, artifact URI and image, and the test run's image,
// worker dir, region, manifest URI and model, each reach their command as
// exactly the one argument they were, and nothing in them runs. The keys the
// test run writes are hostile too. Run under bash, with stub commands.
func TestInstanceScripts_SessionValuesAreOneWord(t *testing.T) {
	bash := shqtest.Bash(t)
	for i, v := range shqtest.Values {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			sb := shqtest.New(t, "aws", "mkdir", "chmod", "sudo", "python3")
			wd := filepath.Join(sb.Root, "w", v)

			// The prep's log and done marker are calque_put's (calque#277);
			// without them the prep is its own lines only.
			p := SessionPrep{BaseImage: v, Bucket: v, WorkerDir: wd, Region: v, RunID: v}
			script := p.PrepCommand("sessions/" + v + "/artifacts")
			for _, sh := range shqtest.Shells(t) {
				shqtest.Syntax(t, sh, script)
			}
			shqtest.Expect(t, fmt.Sprintf("prep/%q", v), sb.Run(bash, script), script,
				[]string{"mkdir", "-p", wd},
				[]string{"aws", "s3", "cp", "--recursive", "s3://" + v + "/sessions/" + v + "/artifacts/", wd + "/"},
				[]string{"chmod", "+x", wd + "/warmd"},
				[]string{"sudo", "docker", "pull", v})

			rung := "sessions/" + v + "/rung-4"
			script = TestRunCommand(v, wd, v, v, v, rung+"/manifest.json", v, rung+"/test.log", rung+"/occ.json", rung+"/occ.jsonl")
			for _, sh := range shqtest.Shells(t) {
				shqtest.Syntax(t, sh, script)
			}
			put := func(file, key string) []string {
				return append([]string{"aws"}, taggedPut(v, key, sb.Tmp+"/"+file, v)...)
			}
			// The sampler runs in the background and is stopped with `kill
			// -TERM $OCC`: ignoring TERM lets its stub record its argv first.
			shqtest.Expect(t, fmt.Sprintf("test run/%q", v), sb.Run(bash, "trap '' TERM\n"+script), script,
				[]string{"python3", wd + "/occupancy.py", "sample", "--interval", "1.0", "--out", sb.Tmp + "/calque-occ.jsonl"},
				[]string{"sudo", "docker", "run", "--rm", "--gpus", "all", "-e", "AWS_REGION=" + v,
					"-e", "HF_HOME=/root/.cache/huggingface", "-v", "/root/.cache/huggingface:/root/.cache/huggingface",
					"-v", wd + ":" + wd, "-e", "CALQUE_MODEL=" + v, "--entrypoint", wd + "/warmd", v,
					"run", "--manifest", "s3://" + v + "/" + rung + "/manifest.json"},
				put("calque-occ.json", rung+"/occ.json"),
				put("calque-occ.jsonl", rung+"/occ.jsonl"),
				put("calque-test.log", rung+"/test.log"))
		})
	}
}
