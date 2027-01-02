package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jophira/weft/internal/testutil"
)

func TestReportHookOutputSize(t *testing.T) {
	cases := []struct {
		name     string
		gemini   int
		noGit    bool
		noClaude bool
		want     string
	}{
		{name: "over the limit", gemini: 12000, want: "\nClaude Code hook output:\n  ✗ "},
		{name: "under the limit", gemini: 100},
		{name: "outside a repository", gemini: 12000, noGit: true},
		{name: "Claude Code not installed", gemini: 12000, noClaude: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := hookWorld(t, map[string]string{
				"small.md": testutil.RuleFile("small", "true", strings.Repeat("s", 100)),
			})
			t.Setenv("CLAUDE_PROJECT_DIR", "")
			if tc.noClaude {
				if err := os.Remove(filepath.Join(home, ".claude")); err != nil {
					t.Fatal(err)
				}
				// A claude binary on the developer's PATH would detect Claude Code.
				t.Setenv("PATH", t.TempDir())
			}
			repo := t.TempDir()
			if !tc.noGit {
				if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			writeFileT(t, filepath.Join(repo, "GEMINI.md"), strings.Repeat("g", tc.gemini))
			t.Chdir(repo)

			var buf bytes.Buffer
			reportHookOutputSize(&buf)
			got := buf.String()
			if tc.want == "" {
				if got != "" {
					t.Errorf("printed %q, want nothing", got)
				}
				return
			}
			for _, want := range []string{tc.want, "10,000", "GEMINI.md (12000)", "pers/small (100)"} {
				if !strings.Contains(got, want) {
					t.Errorf("report %q lacks %q", got, want)
				}
			}
		})
	}
}
