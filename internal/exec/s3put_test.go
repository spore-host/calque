package exec

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/url"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spore-host/calque/internal/calquetags"
	"github.com/spore-host/libs/tags"
)

// hostileRunID and hostileKey hold every character a shell gives meaning
// to. A run id and the keys built from it are user input (--run-id), and
// none may break out of the words calque quotes them into.
const (
	hostileRunID = `r it's $(touch PWNED) ` + "`touch PWNED`" + ` ; & | "x" \ *`
	hostileKey   = "runs/" + hostileRunID + "/bootstrap.log"
)

// shells are the shells a script calque runs on an instance must work
// under: bash (cloud-init runs the #!/bin/bash script) and dash, sh on
// Ubuntu, which SSM's AWS-RunShellScript uses. Each that is installed.
func shells(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, sh := range []string{"bash", "dash"} {
		if p, err := osexec.LookPath(sh); err == nil {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		t.Skip("neither bash nor dash is installed")
	}
	return out
}

// stubAWS is an `aws` on PATH that records each call's arguments (and the
// body file's contents) under dir, and answers as STUB_MODE says: "" writes
// the object, deny-tagging refuses a tagged PutObject with AccessDenied as S3
// does without s3:PutObjectTagging, fail refuses every write. Its messages
// are the AWS CLI's own, checked against AWS CLI 2.44.5.
const stubAWS = `#!/bin/sh
i=0
while [ -e "$STUB_DIR/call.$i" ]; do i=$((i+1)); done
for a in "$@"; do printf '%s\0' "$a"; done > "$STUB_DIR/call.$i"
prev= body= tagged=
for a in "$@"; do
	if [ "$prev" = --body ]; then body=$a; fi
	if [ "$a" = --tagging ]; then tagged=1; fi
	prev=$a
done
if [ -n "$body" ]; then
	echo "$body" > "$STUB_DIR/bodypath.$i"
	cat "$body" > "$STUB_DIR/body.$i" 2>/dev/null || true
fi
case $STUB_MODE in
deny-tagging)
	if [ -n "$tagged" ]; then
		echo 'An error occurred (AccessDenied) when calling the PutObject operation: Access Denied' >&2
		exit 254
	fi ;;
fail)
	echo 'An error occurred (NoSuchBucket) when calling the PutObject operation: The specified bucket does not exist' >&2
	exit 254 ;;
esac
printf '{\n    "ETag": "\\"abc\\""\n}\n'
`

type awsCall struct {
	args     []string
	body     string // the body file's contents when aws read it
	bodyPath string
}

type shellRun struct {
	stdout, stderr string
	exit           int
	calls          []awsCall
	tmpDir         string
	tmpLeft        []string // files left in TMPDIR
	pwned          bool     // a hostile word ran as a command
}

// runShell runs script under shell with the stub aws first on PATH, in an
// empty working directory, with TMPDIR its own empty directory.
func runShell(t *testing.T, shell, script, stubMode string) shellRun {
	t.Helper()
	root := t.TempDir()
	bin, work, tmp, rec := filepath.Join(root, "bin"), filepath.Join(root, "work"), filepath.Join(root, "tmp"), filepath.Join(root, "rec")
	for _, d := range []string{bin, work, tmp, rec} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "aws"), []byte(stubAWS), 0o700); err != nil { // #nosec G306 -- the stub must be executable
		t.Fatal(err)
	}
	cmd := osexec.Command(shell, "-c", script) // #nosec G204 -- test runs a generated script with a stub aws
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+tmp, "STUB_DIR="+rec, "STUB_MODE="+stubMode)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r := shellRun{tmpDir: tmp}
	if err := cmd.Run(); err != nil {
		var ee *osexec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("%s: %v", shell, err)
		}
		r.exit = ee.ExitCode()
	}
	r.stdout, r.stderr = stdout.String(), stderr.String()
	for i := 0; ; i++ {
		raw, err := os.ReadFile(filepath.Join(rec, "call."+strconv.Itoa(i)))
		if err != nil {
			break
		}
		c := awsCall{args: strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")}
		if b, err := os.ReadFile(filepath.Join(rec, "body."+strconv.Itoa(i))); err == nil {
			c.body = string(b)
		}
		if b, err := os.ReadFile(filepath.Join(rec, "bodypath."+strconv.Itoa(i))); err == nil {
			c.bodyPath = strings.TrimSuffix(string(b), "\n")
		}
		r.calls = append(r.calls, c)
	}
	left, _ := os.ReadDir(tmp)
	for _, e := range left {
		r.tmpLeft = append(r.tmpLeft, e.Name())
	}
	if _, err := os.Stat(filepath.Join(work, "PWNED")); err == nil {
		r.pwned = true
	}
	return r
}

// taggedPut is the argv calque_put gives aws for a tagged write.
func taggedPut(bucket, key, body, runID string) []string {
	return []string{"s3api", "put-object", "--bucket", bucket, "--key", key, "--body", body,
		"--tagging", calquetags.ObjectTagging(runID)}
}

// TestShellQuote_RoundTripsThroughTheShell: whatever s holds, the shell reads
// ShellQuote(s) back as the one word s, and runs nothing in it.
func TestShellQuote_RoundTripsThroughTheShell(t *testing.T) {
	words := []string{"", "runs/run-42/bootstrap.log", "a b", "it's", "''", "'", hostileRunID, hostileKey,
		"line\nbreak", "tab\there", "~", "a=b", "%3A&x=y", calquetags.ObjectTagging(hostileRunID)}
	for _, sh := range shells(t) {
		for _, w := range words {
			r := runShell(t, sh, "printf '%s' "+ShellQuote(w), "")
			if r.exit != 0 || r.stdout != w || r.pwned {
				t.Errorf("%s: ShellQuote(%q) = %s reads back as %q (exit %d, ran a command: %v)", sh, w, ShellQuote(w), r.stdout, r.exit, r.pwned)
			}
		}
	}
	if got := ShellQuote("runs/run-42/bootstrap.log"); got != "runs/run-42/bootstrap.log" {
		t.Errorf("a plain key is quoted needlessly: %s", got)
	}
}

// TestS3PutFuncDef_WritesTaggedAsTheGoWritesAre (calque#234): calque_put
// writes the file with put-object, tagged with exactly the tag string
// calque's Go writes use (calquetags.ObjectTagging), whose tags include
// spore-host:managed-by=calque and calque:run-id. The bucket, key and run id
// are quoted: hostile ones reach aws as they are, and run nothing.
func TestS3PutFuncDef_WritesTaggedAsTheGoWritesAre(t *testing.T) {
	q, err := url.ParseQuery(calquetags.ObjectTagging("run-42"))
	if err != nil {
		t.Fatal(err)
	}
	if q.Get(tags.ManagedBy) != "calque" || q.Get(calquetags.RunID) != "run-42" {
		t.Fatalf("ObjectTagging(run-42) = %v, want managed-by=calque and calque:run-id=run-42", q)
	}
	for _, sh := range shells(t) {
		for _, c := range []struct{ bucket, runID, key string }{
			{"bucket", "run-42", "runs/run-42/bootstrap.log"},
			{"bucket", hostileRunID, hostileKey},
		} {
			script := S3PutFuncDef(c.bucket, c.runID) + "\n" + S3PutCall("/tmp/calque-bootstrap.log", c.key)
			r := runShell(t, sh, script, "")
			if r.exit != 0 || r.pwned {
				t.Fatalf("%s: exit %d (ran a command: %v), stderr:\n%s", sh, r.exit, r.pwned, r.stderr)
			}
			want := taggedPut(c.bucket, c.key, "/tmp/calque-bootstrap.log", c.runID)
			if len(r.calls) != 1 || strings.Join(r.calls[0].args, "\x00") != strings.Join(want, "\x00") {
				t.Errorf("%s: aws calls = %q, want one: %q", sh, r.calls, want)
			}
			if r.stdout != "" {
				t.Errorf("%s: put-object's JSON reached stdout (the script's log): %q", sh, r.stdout)
			}
		}
	}
}

// TestS3PutFuncDef_StdinGoesThroughATempFile: put-object takes only a file,
// so `calque_put - KEY` writes stdin to a mktemp file, passes that, and
// removes it, whether the write succeeds or fails.
func TestS3PutFuncDef_StdinGoesThroughATempFile(t *testing.T) {
	for _, sh := range shells(t) {
		for _, mode := range []string{"", "deny-tagging", "fail"} {
			script := S3PutFuncDef("bucket", "run-42") + "\necho CALQUE_PREP_DONE | " + S3PutCall("-", "sessions/run-42/prep.done")
			r := runShell(t, sh, script, mode)
			if len(r.calls) == 0 {
				t.Fatalf("%s/%q: aws was not called; stderr:\n%s", sh, mode, r.stderr)
			}
			c := r.calls[0]
			if c.body != "CALQUE_PREP_DONE\n" || !strings.HasPrefix(c.bodyPath, r.tmpDir+"/") {
				t.Errorf("%s/%q: --body %q held %q, want a temp file in $TMPDIR holding CALQUE_PREP_DONE", sh, mode, c.bodyPath, c.body)
			}
			if len(r.tmpLeft) != 0 {
				t.Errorf("%s/%q: temp files left behind: %v", sh, mode, r.tmpLeft)
			}
		}
	}
}

// TestS3PutFuncDef_AccessDeniedWritesUntagged: as calquetags.PutObject does,
// a tagged write S3 refuses with AccessDenied (no s3:PutObjectTagging) is
// resent untagged with a warning, rather than fail a run over a tag.
func TestS3PutFuncDef_AccessDeniedWritesUntagged(t *testing.T) {
	for _, sh := range shells(t) {
		script := S3PutFuncDef("bucket", "run-42") + "\n" + S3PutCall("/tmp/calque-occ.json", "runs/run-42/occ.json")
		r := runShell(t, sh, script, "deny-tagging")
		if r.exit != 0 {
			t.Errorf("%s: exit %d, want 0 (the untagged write succeeded); stderr:\n%s", sh, r.exit, r.stderr)
		}
		untagged := []string{"s3api", "put-object", "--bucket", "bucket", "--key", "runs/run-42/occ.json", "--body", "/tmp/calque-occ.json"}
		if len(r.calls) != 2 || strings.Join(r.calls[1].args, "\x00") != strings.Join(untagged, "\x00") {
			t.Errorf("%s: aws calls = %q, want the tagged write then %q", sh, r.calls, untagged)
		}
		if !strings.Contains(r.stderr, "[tags] WARNING: s3://bucket/runs/run-42/occ.json") {
			t.Errorf("%s: no [tags] WARNING on stderr:\n%s", sh, r.stderr)
		}
	}
}

// TestS3PutFuncDef_OtherFailuresFail: any other refusal is not retried and
// is returned, with the CLI's message, so `|| true` and `set -e` around a
// write behave as they did with `aws s3 cp`: a failed marker write still
// stops the script.
func TestS3PutFuncDef_OtherFailuresFail(t *testing.T) {
	for _, sh := range shells(t) {
		script := S3PutFuncDef("bucket", "run-42") + "\nset -e\necho done | " + S3PutCall("-", "ami-bake/run-42/done") + "\necho AFTER"
		r := runShell(t, sh, script, "fail")
		if r.exit == 0 || strings.Contains(r.stdout, "AFTER") {
			t.Errorf("%s: a failed marker write did not stop a set -e script (exit %d, stdout %q)", sh, r.exit, r.stdout)
		}
		if len(r.calls) != 1 {
			t.Errorf("%s: aws calls = %q, want just the one refused write", sh, r.calls)
		}
		if !strings.Contains(r.stderr, "NoSuchBucket") {
			t.Errorf("%s: the CLI's error is lost:\n%s", sh, r.stderr)
		}
	}
}

// instanceScript is one script calque runs on an instance, and the objects it
// writes to calque's bucket: file -> key.
type instanceScript struct {
	name, script, bucket, runID string
	writes                      map[string]string
}

func instanceScripts(bucket, runID string) []instanceScript {
	base := "runs/" + runID
	boot := BootstrapConfig{BaseImage: "vllm/vllm-openai:latest", Bucket: bucket, ArtifactPrefix: base + "/artifacts",
		ManifestKey: base + "/manifest.json", Region: "us-west-2", LogKey: base + "/bootstrap.log", RunID: runID}
	host := boot
	host.HostMode = true
	prep := SessionPrep{BaseImage: "img", Bucket: bucket, WorkerDir: "/tmp/calque", Region: "us-east-1",
		LogKey: "sessions/" + runID + "/prep.log", DoneKey: "sessions/" + runID + "/prep.done", RunID: runID}
	rung := "sessions/" + runID + "/rung-4"
	return []instanceScript{
		{"bootstrap (docker)", boot.Command(), bucket, runID, map[string]string{"/tmp/calque-bootstrap.log": boot.LogKey}},
		{"bootstrap (host)", host.Command(), bucket, runID, map[string]string{"/tmp/calque-bootstrap.log": host.LogKey}},
		{"session prep", prep.PrepCommand("sessions/" + runID + "/artifacts"), bucket, runID, map[string]string{
			"/tmp/calque-prep.log": prep.LogKey, "-": prep.DoneKey}},
		{"session test run", TestRunCommand("img", "/tmp/calque", "us-east-1", bucket, runID, rung+"/manifest.json", "m",
			rung+"/test.log", rung+"/occupancy-host.json", rung+"/occupancy-host.jsonl"), bucket, runID, map[string]string{
			"/tmp/calque-test.log": rung + "/test.log", "/tmp/calque-occ.json": rung + "/occupancy-host.json",
			"/tmp/calque-occ.jsonl": rung + "/occupancy-host.jsonl"}},
	}
}

// TestInstanceScripts_TagEveryWrite (calque#234): every object an instance
// script writes to calque's bucket (the bootstrap log, the session prep log
// and done marker, the test log, the occupancy json and jsonl) goes through
// calque_put, defined once with the run's tags, and none is left to an
// untagged `aws s3 cp`. Each script parses under bash and dash.
func TestInstanceScripts_TagEveryWrite(t *testing.T) {
	for _, s := range instanceScripts("bucket", "run-42") {
		def := S3PutFuncDef(s.bucket, s.runID)
		if n := strings.Count(s.script, def); n != 1 {
			t.Errorf("%s: calque_put for bucket/run-42 is defined %d times, want 1:\n%s", s.name, n, s.script)
		}
		if strings.Index(s.script, def) > strings.Index(s.script, S3PutFunc+" ") {
			t.Errorf("%s: calque_put is called before it is defined:\n%s", s.name, s.script)
		}
		for file, key := range s.writes {
			if !strings.Contains(s.script, S3PutCall(file, key)) {
				t.Errorf("%s: %s is not written to %s with calque_put:\n%s", s.name, file, key, s.script)
			}
		}
		if bad := untaggedS3Writes(s.script); len(bad) > 0 {
			t.Errorf("%s: untagged S3 writes %q:\n%s", s.name, bad, s.script)
		}
		if n := strings.Count(s.script, "s3api put-object"); n != 2 {
			t.Errorf("%s: %d put-objects, want only calque_put's two (tagged, and untagged on AccessDenied):\n%s", s.name, n, s.script)
		}
		for _, sh := range shells(t) {
			if out, err := osexec.Command(sh, "-n", "-c", s.script).CombinedOutput(); err != nil { // #nosec G204 -- syntax check of a generated script
				t.Errorf("%s: %s -n: %v\n%s\n%s", s.name, sh, err, out, s.script)
			}
		}
	}
}

// TestInstanceScripts_NoLogKeyNoWrite: a bootstrap without a LogKey writes
// nothing, so defines no calque_put, as before.
func TestInstanceScripts_NoLogKeyNoWrite(t *testing.T) {
	c := BootstrapConfig{Bucket: "b", ArtifactPrefix: "runs/x/art", ManifestKey: "runs/x/manifest.json", Region: "us-west-2", RunID: "x"}
	if cmd := c.Command(); strings.Contains(cmd, S3PutFunc) || strings.Contains(cmd, "trap ") {
		t.Errorf("no LogKey, but the bootstrap writes to S3:\n%s", cmd)
	}
}

// TestInstanceScripts_TrapsWriteTaggedWithHostileKeys: the EXIT traps that
// upload the bootstrap, prep and test logs nest a quoted key inside the
// trap's own quoting. Run, each writes its log, tagged, to exactly its key,
// with the script's exit status kept, and runs nothing in a hostile run id.
func TestInstanceScripts_TrapsWriteTaggedWithHostileKeys(t *testing.T) {
	for _, s := range instanceScripts("bucket", hostileRunID) {
		var log, key string
		for f, k := range s.writes {
			if strings.HasPrefix(f, "/tmp/") && strings.HasSuffix(f, ".log") {
				log, key = f, k
			}
		}
		// The function and the trap, without the `exec >` redirect into
		// /tmp or the prep's 20 s heartbeat loop.
		lines := strings.Split(s.script, "\n")
		start := -1
		var keep []string
		for i, l := range lines {
			if strings.HasPrefix(l, S3PutFunc+"() {") {
				start = i
			}
			if start < 0 || strings.HasPrefix(l, "( while true") {
				continue
			}
			keep = append(keep, l)
			if strings.HasPrefix(l, "trap ") {
				break
			}
		}
		script := strings.Join(keep, "\n") + "\nexit 3"
		for _, sh := range shells(t) {
			r := runShell(t, sh, script, "")
			want := taggedPut("bucket", key, log, hostileRunID)
			if r.exit != 3 || r.pwned || len(r.calls) != 1 || strings.Join(r.calls[0].args, "\x00") != strings.Join(want, "\x00") {
				t.Errorf("%s/%s: exit %d (want 3), ran a command: %v, aws calls %q, want %q; stderr:\n%s\nscript:\n%s",
					s.name, sh, r.exit, r.pwned, r.calls, want, r.stderr, script)
			}
		}
	}
}

// awsS3Cmd finds an `aws s3 cp|mv|sync`; its arguments run to the end of
// the command.
var awsS3Cmd = regexp.MustCompile(`aws\s+s3\s+(cp|mv|sync)\b([^|;&)\n]*)`)

// untaggedS3Writes returns each `aws s3` command in script that writes to
// S3: an mv, a cp from stdin, or a cp/sync with an s3:// destination. They
// cannot tag what they write (calque#234). A cp or sync from S3 (the
// artifact download) reads only. A destination written as a format verb
// (%s) cannot be told and is let through: TestInstanceScripts_TagEveryWrite
// checks the scripts themselves.
func untaggedS3Writes(script string) []string {
	var out []string
	for _, m := range awsS3Cmd.FindAllStringSubmatch(script, -1) {
		var pos []string
		for _, f := range strings.Fields(m[2]) {
			if f = strings.Trim(f, `'"`); f != "" && !strings.HasPrefix(f, "--") {
				pos = append(pos, f)
			}
		}
		write := m[1] == "mv" || (len(pos) > 0 && pos[0] == "-")
		for _, p := range pos[min(1, len(pos)):] {
			write = write || strings.HasPrefix(p, "s3://")
		}
		if write {
			out = append(out, strings.TrimSpace(m[0]))
		}
	}
	return out
}

func TestUntaggedS3Writes(t *testing.T) {
	for _, c := range []struct {
		script string
		writes bool
	}{
		{"aws s3 cp /tmp/calque-prep.log s3://b/k || true", true},
		{"trap 'aws s3 cp /tmp/calque-bootstrap.log s3://%s/%s || true' EXIT", true},
		{"echo CALQUE_PREP_DONE | aws s3 cp - s3://%s/%s", true},
		{"aws s3 mv s3://b/a s3://b/c", true},
		{"aws s3 sync --no-progress /data s3://b/volumes/v", true},
		{"aws s3 cp --recursive s3://b/runs/x/art/ /opt/calque/", false},
		{"aws s3 cp --recursive %s/ %s/", false},
		{"aws s3 sync --no-progress %s %s", false},
		{"calque_put /tmp/calque-prep.log sessions/s/prep.log || true", false},
	} {
		if got := len(untaggedS3Writes(c.script)) > 0; got != c.writes {
			t.Errorf("untaggedS3Writes(%q) found a write: %v, want %v", c.script, got, c.writes)
		}
	}
}

// TestNoUntaggedS3WriteInGoSource (calque#234) is the guard over every shell
// string in calque's Go: no string literal outside tests uploads with `aws s3
// cp`/`mv`/`sync` to an s3:// destination or from stdin, and only calque_put
// (s3put.go) calls put-object. A new instance write goes through calque_put,
// so it is tagged. Volume commits are warmd's exec of `aws s3 sync` with
// separate arguments, which this does not see: they are user data, meant to
// outlive the run, and stay untagged.
func TestNoUntaggedS3WriteInGoSource(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	self := filepath.Join(root, "internal", "exec", "s3put.go")
	files := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || n == "vendor" || (strings.HasPrefix(n, ".") && path != root) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		files++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			rel, _ := filepath.Rel(root, path)
			for _, w := range untaggedS3Writes(s) {
				t.Errorf("%s:%d: %q writes to S3 untagged; write it with calque_put (S3PutFuncDef, calque#234)", rel, fset.Position(lit.Pos()).Line, w)
			}
			if path != self && strings.Contains(s, "put-object") {
				t.Errorf("%s:%d: put-object outside calque_put (s3put.go): %q", rel, fset.Position(lit.Pos()).Line, s)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 50 {
		t.Fatalf("walked only %d Go files under %s", files, root)
	}
}
