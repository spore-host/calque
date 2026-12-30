// Package shqtest runs the shell scripts calque generates under real shells,
// with stub commands, so a test sees the exact argv each command gets and
// whether anything in an interpolated value ran (calque#279).
//
// A stub records its argv (and, on request, environment variables) and
// exits 0. A value is quoted right when it reaches its command as exactly
// the one argument it was, under bash and under dash, and nothing in it ran:
// Hostile and Values hold every character a shell gives meaning to, and run
// `touch PWNED` wherever one escapes its quotes.
//
// Test-only by intent: nothing outside _test.go files imports it.
package shqtest

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Hostile holds every character a shell gives meaning to: spaces, single
// and double quotes, $( ) and backticks, ; & | and a newline each followed by
// a command, a backslash, a glob, $VAR and a leading ~. Each command it could
// run is `touch PWNED`; Result.Pwned reports one that did.
const Hostile = "~/a b 'c' \"d\" $(touch PWNED) `touch PWNED` ;touch PWNED; &touch PWNED& |touch PWNED| \\ * $HOME ${HOME}\ntouch PWNED\n"

// Values are Hostile and each kind of character in it alone, the way a
// single stray character in a real value would arrive.
var Values = []string{
	"a b",
	"it's",
	`say "hi"`,
	"$(touch PWNED)",
	"`touch PWNED`",
	"x;touch PWNED",
	"x&&touch PWNED",
	"x|touch PWNED",
	"x\ntouch PWNED",
	"*",
	"$HOME",
	"~",
	`back\slash`,
	Hostile,
}

// Shells returns each of bash and dash that is installed: bash runs the
// #!/bin/bash scripts (cloud-init, spawn's user data), and dash is sh on
// Ubuntu. It skips the test when neither is.
func Shells(t testing.TB) []string {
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

// Bash returns bash's path, for a script that needs bash (set -o pipefail),
// and skips the test when bash is not installed.
func Bash(t testing.TB) string {
	t.Helper()
	p, err := osexec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	return p
}

// Syntax fails t when shell cannot parse script (`shell -n`).
func Syntax(t testing.TB, shell, script string) {
	t.Helper()
	if out, err := osexec.Command(shell, "-n", "-c", script).CombinedOutput(); err != nil { // #nosec G204 -- syntax check of a generated script in a test
		t.Errorf("%s -n: %v\n%s\nscript:\n%s", shell, err, out, script)
	}
}

// stub records its argv, NUL-separated, in a file of its own under
// $STUB_REC, then each variable named in $STUB_ENV as NAME=VALUE in a .env
// file beside it, and exits 0. Creating the file under noclobber claims the
// next number atomically, so a pipeline's concurrent stubs never share one.
// The attempt runs in a subshell: dash, sh on Ubuntu, exits outright with
// status 2 when a redirection on the special builtin : fails, so a bare
// `: > taken` would end the stub at its first taken number. It uses only
// builtins and subshells, so any command may be stubbed, and says on stderr
// why it could not record a call. Its #! line is stubShell's.
const stub = `
if [ ! -d "$STUB_REC" ]; then
	echo "shqtest stub $0: no record directory STUB_REC=$STUB_REC" >&2
	exit 125
fi
i=0
while ! (set -C; : > "$STUB_REC/$i") 2>/dev/null; do
	i=$((i+1))
	if [ "$i" -gt 1000 ]; then
		echo "shqtest stub $0: cannot create a record in $STUB_REC" >&2
		exit 125
	fi
done
if ! printf '%s\0' "$0" "$@" >> "$STUB_REC/$i"; then
	echo "shqtest stub $0: cannot write $STUB_REC/$i" >&2
	exit 125
fi
printf '' >> "$STUB_REC/$i.env"
for v in $STUB_ENV; do
	eval "printf '%s=%s\0' \"\$v\" \"\${$v-}\"" >> "$STUB_REC/$i.env"
done
exit 0
`

// stubShell is the shell the stubs run under: dash where it is installed,
// so a stub meets the strictest of the shells calque's scripts run under
// (sh on Ubuntu) on every machine, and /bin/sh otherwise.
func stubShell() string {
	if p, err := osexec.LookPath("dash"); err == nil && safePath.MatchString(p) {
		return p
	}
	return "/bin/sh"
}

// Sandbox is a directory tree a script runs in: an empty working directory,
// a bin directory of stubs first on PATH, and its own TMPDIR and HOME.
type Sandbox struct {
	t    testing.TB
	Root string // holds everything below; a Hostile path under it is the test's to make
	Work string // the script's working directory
	Bin  string // stubs, first on PATH
	Tmp  string // $TMPDIR, and where the scripts' /tmp/calque-* files go
	rec  string
	// Env names environment variables each stub records, e.g. AWS_REGION
	// for `AWS_REGION=... warmd run`.
	Env []string
}

// New makes a sandbox with a stub for each of stubs (see Stub). The working
// directory holds one file, "globbed", so an unquoted * expands to it.
func New(t testing.TB, stubs ...string) *Sandbox {
	t.Helper()
	root := t.TempDir()
	s := &Sandbox{t: t, Root: root, Work: filepath.Join(root, "work"), Bin: filepath.Join(root, "bin"),
		Tmp: filepath.Join(root, "tmp"), rec: filepath.Join(root, "rec")}
	for _, d := range []string{s.Work, s.Bin, s.Tmp, s.rec, filepath.Join(root, "home")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if !safePath.MatchString(s.Tmp) {
		// Run writes Tmp into the script as it is, inside quoted strings
		// too, so it must be a word the shell gives no meaning to. A
		// TMPDIR with a space in it is not.
		tmp, err := os.MkdirTemp("/tmp", "shqtest")
		if err != nil || !safePath.MatchString(tmp) {
			t.Fatalf("no shell-safe temporary directory: %q is not one (%v)", tmp, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
		s.Tmp = tmp
	}
	if err := os.WriteFile(filepath.Join(s.Work, "globbed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.Stub(stubs...)
	return s
}

// Stub puts a stub at each of names: a bare command name in Bin, on PATH; an
// absolute path (a worker dir's warmd, say) where it says, its parent
// directories made first.
func (s *Sandbox) Stub(names ...string) {
	s.t.Helper()
	for _, n := range names {
		p := n
		if !filepath.IsAbs(n) {
			p = filepath.Join(s.Bin, n)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			s.t.Fatal(err)
		}
		if err := writeExecutable(p, []byte("#!"+stubShell()+stub)); err != nil {
			s.t.Fatal(err)
		}
	}
}

// writeExecutable writes an executable file holding syscall.ForkLock for
// reading, so no fork in this process happens while the file is open for
// writing. Otherwise a child forked meanwhile (a parallel test starting its
// shell) holds the write descriptor until it execs, and running the file in
// that window fails with ETXTBSY, "Text file busy" (go.dev/issue/22315).
func writeExecutable(p string, b []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(p, b, 0o700) // #nosec G306 -- a stub must be executable
}

// Call is one run of a stub.
type Call struct {
	Path string            // the stub's path, as the shell found it
	Args []string          // its arguments
	Env  map[string]string // the variables Sandbox.Env names that were set
}

// Argv is the call's command name (Path's base name) and its arguments.
func (c Call) Argv() []string { return append([]string{filepath.Base(c.Path)}, c.Args...) }

// Result is what a script did in a sandbox.
type Result struct {
	Calls          []Call // every stub run, in the order they started
	Stdout, Stderr string
	Exit           int
	Pwned          []string // each PWNED a value's escaped command made, anywhere in the sandbox
}

// Find returns the calls whose Argv starts with prefix.
func (r Result) Find(prefix ...string) []Call {
	var out []Call
	for _, c := range r.Calls {
		a := c.Argv()
		if len(a) >= len(prefix) && equal(a[:len(prefix)], prefix) {
			out = append(out, c)
		}
	}
	return out
}

// Has reports whether some call's Argv is exactly argv.
func (r Result) Has(argv ...string) bool {
	for _, c := range r.Calls {
		if equal(c.Argv(), argv) {
			return true
		}
	}
	return false
}

// Expect fails t unless the run exited 0, ran nothing from a value, and
// made exactly the calls want, each argv as given, in any order (a
// pipeline's stubs start together).
func Expect(t testing.TB, what string, r Result, script string, want ...[]string) {
	t.Helper()
	key := func(argv []string) string { return strings.Join(argv, "\x00") }
	got := make([]string, 0, len(r.Calls))
	for _, c := range r.Calls {
		got = append(got, key(c.Argv()))
	}
	exp := make([]string, 0, len(want))
	for _, w := range want {
		exp = append(exp, key(w))
	}
	sort.Strings(got)
	sort.Strings(exp)
	if r.Exit != 0 || len(r.Pwned) > 0 || !equal(got, exp) {
		t.Errorf("%s: exit %d, ran a command from a value: %q\ncalls: %q\nwant:  %q\nstderr:\n%s\nscript:\n%s",
			what, r.Exit, r.Pwned, argvs(r.Calls), want, r.Stderr, script)
	}
}

func argvs(calls []Call) [][]string {
	out := make([][]string, len(calls))
	for i, c := range calls {
		out[i] = c.Argv()
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// safePath matches a path Run can write into a script unquoted.
var safePath = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

// logRedirect is a script's `exec > /tmp/calque-X.log 2>&1`, which would
// hide the run's output from the test.
var logRedirect = regexp.MustCompile(`(?m)^exec > /tmp/calque-[a-z-]+\.log 2>&1$`)

// Run runs script under shell in the sandbox, with Bin first on PATH, and
// returns what it did. Two fixed parts of calque's scripts, which hold no
// interpolated value, are changed so a run stays inside the sandbox: an
// `exec > /tmp/calque-X.log 2>&1` line is dropped, so the output reaches
// Result, and every other /tmp/calque- path moves into Tmp.
func (s *Sandbox) Run(shell, script string) Result {
	s.t.Helper()
	script = logRedirect.ReplaceAllString(script, "")
	script = strings.ReplaceAll(script, "/tmp/calque-", s.Tmp+"/calque-")
	cmd := osexec.Command(shell, "-c", script) // #nosec G204 -- runs a generated script against stubs in a test
	cmd.Dir = s.Work
	cmd.Env = append(os.Environ(),
		"PATH="+s.Bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+s.Tmp, "HOME="+filepath.Join(s.Root, "home"),
		"STUB_REC="+s.rec, "STUB_ENV="+strings.Join(s.Env, " "))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var r Result
	if err := cmd.Run(); err != nil {
		var ee *osexec.ExitError
		if !errors.As(err, &ee) {
			s.t.Fatalf("%s: %v", shell, err)
		}
		r.Exit = ee.ExitCode()
	}
	r.Stdout, r.Stderr = stdout.String(), stderr.String()
	if r.Exit != 0 {
		// Shown when the test fails (or under -v): the script's own account
		// of why, including a stub's, next to the failure.
		s.t.Logf("%s exited %d; stderr:\n%s", shell, r.Exit, r.Stderr)
	}
	r.Calls = s.calls()
	_ = filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "PWNED" {
			r.Pwned = append(r.Pwned, p)
		}
		return nil
	})
	s.reset()
	return r
}

// calls reads the stubs' records, in the order the stubs started.
func (s *Sandbox) calls() []Call {
	s.t.Helper()
	ents, err := os.ReadDir(s.rec)
	if err != nil {
		s.t.Fatal(err)
	}
	idx := make([]int, 0, len(ents))
	for _, e := range ents {
		if i, err := strconv.Atoi(e.Name()); err == nil {
			idx = append(idx, i)
		}
	}
	sort.Ints(idx)
	out := make([]Call, 0, len(idx))
	for _, i := range idx {
		rec := filepath.Join(s.rec, strconv.Itoa(i))
		raw, err := os.ReadFile(rec) // #nosec G304 -- a stub's record in the test's sandbox
		if err != nil {
			s.t.Fatal(err)
		}
		argv := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
		c := Call{Path: argv[0], Args: argv[1:], Env: map[string]string{}}
		if env, err := os.ReadFile(rec + ".env"); err == nil { // #nosec G304 -- a stub's record in the test's sandbox
			for _, kv := range strings.Split(strings.TrimSuffix(string(env), "\x00"), "\x00") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					c.Env[k] = v
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// reset clears the stubs' records and any PWNED, so the sandbox can run
// another script.
func (s *Sandbox) reset() {
	s.t.Helper()
	if err := os.RemoveAll(s.rec); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Mkdir(s.rec, 0o700); err != nil {
		s.t.Fatal(err)
	}
	_ = filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "PWNED" {
			_ = os.Remove(p)
		}
		return nil
	})
}
