package calquefootprint

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestS3PrefixesCoverEveryWriter (calque#278): every key prefix a calque
// command builds a run's S3 layout under ("<prefix>/" + runID, or
// "<prefix>/%s" in a format) is in S3Prefixes, so `calque footprint` and
// `teardown` see what each command wrote. It reads the writers' source,
// so a new command with a new prefix fails here until the list has it.
func TestS3PrefixesCoverEveryWriter(t *testing.T) {
	// "runs/" + runID, "fleet/" + o.runID, "ami-bake/%s/done".
	re := regexp.MustCompile(`"([a-z][a-z0-9-]*)/"\s*\+\s*(?:o\.)?runID\b|"([a-z][a-z0-9-]*)/%s/`)
	var found []string
	for _, dir := range []string{"../../cmd/calque", "../../internal/exec"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f) // #nosec G304 -- the test reads the repo's own sources
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range re.FindAllStringSubmatch(string(b), -1) {
				p := m[1]
				if p == "" {
					p = m[2]
				}
				found = append(found, p+"/")
			}
		}
	}
	for _, want := range []string{"runs/", "fleet/", "ami-bake/", "sessions/", "spawn/"} {
		if !slices.Contains(found, want) {
			t.Errorf("the source scan found no writer under %s: the pattern no longer matches how the layout is built (found %v)", want, found)
		}
	}
	for _, p := range found {
		if !slices.Contains(S3Prefixes, p) {
			t.Errorf("a calque command writes under %s<run-id>/, which S3Prefixes %v does not list: footprint and teardown would not see it", p, S3Prefixes)
		}
	}
}

// TestObjectPatternCoversEveryPrefix (calque#278): an object under each of
// S3Prefixes is named like calque's, so the footprint never lists one its
// teardown refuses as not calque's; a key outside them, or a bare prefix, is
// not.
func TestObjectPatternCoversEveryPrefix(t *testing.T) {
	for _, p := range S3Prefixes {
		if !matchesName(TypeObject, p+"r1/log") {
			t.Errorf("an object under %s is not named like calque's", p)
		}
		if matchesName(TypeObject, p) {
			t.Errorf("the bare prefix %s is named like an object of calque's", p)
		}
	}
	for _, k := range []string{"results/r1/out.json", "notes.txt", "xruns/r1/log", "sessionsx/r1/log"} {
		if matchesName(TypeObject, k) {
			t.Errorf("%s is named like calque's", k)
		}
	}
}
