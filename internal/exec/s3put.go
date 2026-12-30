package exec

import (
	"regexp"
	"strings"

	"github.com/spore-host/calque/internal/calquetags"
)

// S3PutFunc is the shell function a script calque runs on an instance writes
// every object to calque's bucket with: its logs, markers and occupancy files
// (calque#234). S3PutFuncDef defines it; S3PutCall calls it.
const S3PutFunc = "calque_put"

// S3PutFuncDef is the definition of the shell function calque_put for a
// script that writes to bucket for runID. A script defines it once, before
// its first write.
//
// `calque_put FILE KEY` writes FILE to s3://bucket/KEY with `aws s3api
// put-object --tagging`, tagged as calque's Go writes are:
// calquetags.ObjectTagging(runID), so spore-host:managed-by=calque and
// calque:run-id (calque#227). `aws s3 cp` cannot tag. A FILE of "-" reads the
// body from stdin into a mktemp file in $TMPDIR (/tmp when unset), removed
// afterwards: put-object takes only a file, and the AWS CLI refuses --body
// /dev/stdin ("Blob values must be a path to a file").
//
// As calquetags.PutObject does, when S3 refuses the tagged write with
// AccessDenied (a role without s3:PutObjectTagging), calque_put warns and
// writes the object untagged, rather than fail a run over a tag. It returns
// any other failure, so a caller's own handling of one (`|| true` in an EXIT
// trap, `set -e` for a marker) is what it was with `aws s3 cp`.
//
// bucket is shell-quoted. The tag string is built from runID by
// calquetags.ObjectTagging, which makes it a legal tag value and URL-encodes
// it, and is shell-quoted as well. The body is POSIX sh plus `local`, which
// bash and dash both run: SSM's AWS-RunShellScript runs a script with sh.
func S3PutFuncDef(bucket, runID string) string {
	b := ShellQuote(bucket)
	t := ShellQuote(calquetags.ObjectTagging(runID))
	return strings.Join([]string{
		S3PutFunc + "() {",
		`	local body="$1" tmp='' err='' rc=0`,
		`	if [ "$body" = - ]; then`,
		`		tmp=$(mktemp "${TMPDIR:-/tmp}/calque-put.XXXXXX") || return 1`,
		`		body=$tmp`,
		`		cat > "$body" || rc=$?`,
		`	fi`,
		`	if [ "$rc" -eq 0 ]; then`,
		`		err=$(aws s3api put-object --bucket ` + b + ` --key "$2" --body "$body" --tagging ` + t + ` 2>&1 >/dev/null) || rc=$?`,
		`		if [ "$rc" -ne 0 ]; then`,
		`			case $err in`,
		`			*AccessDenied*)`,
		`				printf '[tags] WARNING: s3://%s/%s refused a tagged PutObject (AccessDenied; s3:PutObjectTagging is missing), so it is written untagged\n' ` + b + ` "$2" >&2`,
		`				rc=0`,
		`				aws s3api put-object --bucket ` + b + ` --key "$2" --body "$body" >/dev/null || rc=$?`,
		`				;;`,
		`			*) printf '%s\n' "$err" >&2 ;;`,
		`			esac`,
		`		fi`,
		`	fi`,
		`	if [ -n "$tmp" ]; then rm -f "$tmp"; fi`,
		`	return "$rc"`,
		`}`,
	}, "\n")
}

// S3PutCall is the shell command that writes file to key with calque_put
// (S3PutFuncDef). A file of "-" writes stdin.
func S3PutCall(file, key string) string {
	return S3PutFunc + " " + ShellQuote(file) + " " + ShellQuote(key)
}

// shellSafe matches a word no POSIX shell expands or splits, so ShellQuote
// can leave it as it is.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// ShellQuote returns s as one shell word: unchanged when it holds only
// characters a shell gives no meaning (shellSafe), and otherwise in single
// quotes, each single quote in s ending the quoted run, escaped, and starting
// a new one. Quoting a whole command this way nests:
// `trap ` + ShellQuote(cmd) + ` EXIT` runs cmd as written, whatever cmd's
// own quoted words hold.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
