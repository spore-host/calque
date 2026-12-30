// Package shq quotes values for the shell scripts calque generates for an
// instance: the bootstrap, the session prep and test run, the AMI bake, the
// pool and fleet worker user data, and the mount, MIG and MPS lines spliced
// into them (calque#277, calque#279).
//
// Every value such a script interpolates goes through Quote, wherever it came
// from, so the shell reads it back as the one word it is and runs nothing in
// it. A value meant to be expanded on the instance ($PATH, $HOME, $HEARTBEAT)
// stays outside the quotes: the literal parts around it are quoted instead.
//
// A leaf package, with no calque imports, so internal/exec, internal/plan,
// internal/pool, internal/mig and internal/mps can all use it without an
// import cycle.
package shq

import (
	"regexp"
	"strings"
)

// safe matches a word no POSIX shell expands or splits, so Quote can leave it
// as it is.
var safe = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// Quote returns s as one shell word: unchanged when it holds only characters
// a shell gives no meaning (safe), and otherwise in single quotes, each single
// quote in s ending the quoted run, escaped, and starting a new one. Quoting a
// whole command this way nests: `trap ` + Quote(cmd) + ` EXIT` runs cmd as
// written, whatever cmd's own quoted words hold.
func Quote(s string) string {
	if s == "" {
		return "''"
	}
	if safe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Join quotes each of words with Quote and joins them with spaces: a command
// line whose every argument is one word.
func Join(words ...string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = Quote(w)
	}
	return strings.Join(q, " ")
}
