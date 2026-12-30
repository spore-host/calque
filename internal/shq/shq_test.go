package shq_test

import (
	"strings"
	"testing"

	"github.com/spore-host/calque/internal/shq"
	"github.com/spore-host/calque/internal/shq/shqtest"
)

// TestQuote_OneWordThatExpandsToItself (calque#279): whatever s holds, bash
// and dash read Quote(s) back as the one word s, and run nothing in it. Join
// gives each of its words the same.
func TestQuote_OneWordThatExpandsToItself(t *testing.T) {
	words := append([]string{"", "runs/abc", "it''s", "'", "a=b", "tab\there", "-n"}, shqtest.Values...)
	for _, sh := range shqtest.Shells(t) {
		sb := shqtest.New(t, "argv")
		for _, w := range words {
			script := "argv " + shq.Quote(w)
			shqtest.Syntax(t, sh, script)
			shqtest.Expect(t, sh+" "+script, sb.Run(sh, script), script, []string{"argv", w})
		}
		script := "argv " + shq.Join(words...)
		shqtest.Expect(t, sh+" Join", sb.Run(sh, script), script, append([]string{"argv"}, words...))
	}
}

// TestQuote_SafeWordsStayAsTheyAre: a word the shell gives no meaning to is
// left unquoted, so the scripts stay readable and most lines are unchanged.
func TestQuote_SafeWordsStayAsTheyAre(t *testing.T) {
	for _, w := range []string{"runs/abc", "s3://bucket/runs/x/manifest.json", "vllm/vllm-openai:latest", "us-west-2",
		"AWS_REGION=us-west-2", "torch==2.4.1", "/opt/calque/.venv/bin", "123456789012.dkr.ecr.us-west-2.amazonaws.com/repo:tag",
		"nfsvers=4.1,rsize=1048576", "user@host", "100%"} {
		if got := shq.Quote(w); got != w {
			t.Errorf("Quote(%q) = %s, want it unchanged", w, got)
		}
	}
	for _, w := range []string{"a b", "torch>=2.4", "it's", "$HOME", "~", "*", "x;y", "a\nb"} {
		if got := shq.Quote(w); !strings.HasPrefix(got, "'") {
			t.Errorf("Quote(%q) = %s, want it quoted", w, got)
		}
	}
}
