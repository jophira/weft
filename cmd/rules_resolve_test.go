package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jophira/weft/internal/rules"
	"github.com/jophira/weft/internal/testutil"
)

// ruleTree writes a one-rule tree with a CEL detect of "true" and returns its
// root, so resolution always selects the single labelled rule.
func ruleTree(t *testing.T, label, body string) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, label+".md"),
		"---\nlabel: "+label+"\ndetect: \"true\"\n---\n"+body)
	return root
}

func TestResolveAcrossRoots_LayersInOrder(t *testing.T) {
	repo := t.TempDir()
	personal := ruleTree(t, "personal", "PERSONAL")
	work := ruleTree(t, "work", "WORK")

	roots := []namedRoot{
		{Name: "personal", Root: personal},
		{Name: "work", Root: work},
	}
	ress, err := resolveAcrossRoots(repo, roots, rules.CacheOptions{Disabled: true})
	if err != nil {
		t.Fatalf("resolveAcrossRoots: %v", err)
	}
	if len(ress) != 2 {
		t.Fatalf("expected 2 resolutions, got %d", len(ress))
	}
	if got, want := layerBundles(ress), "PERSONAL\n\nWORK"; got != want {
		t.Errorf("layered bundle = %q, want %q", got, want)
	}
}

// TestResolveAcrossRoots_SkipsBadNamedSource proves a profile source that cannot
// be resolved is skipped (with a warning) rather than aborting the resolve,
// while an unnamed explicit root would be fatal.
func TestResolveAcrossRoots_SkipsBadNamedSource(t *testing.T) {
	repo := t.TempDir()
	good := ruleTree(t, "good", "GOOD")
	roots := []namedRoot{
		{Name: "good", Root: good},
		{Name: "missing", Root: filepath.Join(t.TempDir(), "does-not-exist")},
	}
	ress, err := resolveAcrossRoots(repo, roots, rules.CacheOptions{Disabled: true})
	if err != nil {
		t.Fatalf("named-source failure should not abort: %v", err)
	}
	if len(ress) != 1 || ress[0].Source != "good" {
		t.Errorf("expected only the good source resolved, got %+v", ress)
	}
}

func TestResolveAcrossRoots_ExplicitRootErrorIsFatal(t *testing.T) {
	repo := t.TempDir()
	// An unnamed root stands for an explicit --rules-root, whose failure is fatal.
	roots := []namedRoot{{Root: filepath.Join(t.TempDir(), "nope")}}
	if _, err := resolveAcrossRoots(repo, roots, rules.CacheOptions{Disabled: true}); err == nil {
		t.Error("expected explicit-root resolution failure to be fatal")
	}
}

func TestBuildResolveRecord_FlattensSourcesInOrder(t *testing.T) {
	ress := []sourceResolution{
		{Source: "personal", Res: rules.Resolution{Loaded: []rules.LoadedRule{{Label: "p-common", Body: "P"}}}},
		{Source: "work", Res: rules.Resolution{Loaded: []rules.LoadedRule{{Label: "w-common", Body: "W"}}}},
	}
	rec := buildResolveRecord("/repo", "hybrid", ress, time.Unix(0, 0).UTC())
	if rec.Profile != "hybrid" || rec.Repo != "/repo" {
		t.Errorf("unexpected record header: %+v", rec)
	}
	if len(rec.Loaded) != 2 ||
		rec.Loaded[0].Source != "personal" || rec.Loaded[0].Label != "p-common" ||
		rec.Loaded[1].Source != "work" || rec.Loaded[1].Label != "w-common" {
		t.Errorf("loaded entries not flattened in order: %+v", rec.Loaded)
	}
	if rec.ResolutionHash == "" {
		t.Error("expected a resolution hash")
	}
}

func TestLayerBundles_DropsEmpty(t *testing.T) {
	ress := []sourceResolution{
		{Res: rules.Resolution{}},
		{Res: rules.Resolution{Loaded: []rules.LoadedRule{{Body: "ONLY"}}}},
	}
	if got := layerBundles(ress); got != "ONLY" {
		t.Errorf("layerBundles = %q, want %q", got, "ONLY")
	}
}

func TestPrintResolveManifest_FlatVsWrapped(t *testing.T) {
	repo := t.TempDir()
	single := []sourceResolution{{Root: "/r", Res: rules.Resolution{}}}
	multi := []sourceResolution{
		{Source: "a", Root: "/a", Res: rules.Resolution{}},
		{Source: "b", Root: "/b", Res: rules.Resolution{}},
	}

	var flat bytes.Buffer
	if err := printResolveManifest(&flat, single, repo, ""); err != nil {
		t.Fatalf("flat manifest: %v", err)
	}
	var flatObj map[string]json.RawMessage
	if err := json.Unmarshal(flat.Bytes(), &flatObj); err != nil {
		t.Fatalf("flat json: %v", err)
	}
	if _, ok := flatObj["resolution_hash"]; !ok {
		t.Error("flat manifest should have resolution_hash")
	}
	if _, ok := flatObj["sources"]; ok {
		t.Error("flat manifest should not be wrapped")
	}

	var wrapped bytes.Buffer
	if err := printResolveManifest(&wrapped, multi, repo, "hybrid"); err != nil {
		t.Fatalf("wrapped manifest: %v", err)
	}
	if !strings.Contains(wrapped.String(), "\"profile\": \"hybrid\"") {
		t.Errorf("wrapped manifest should name the profile:\n%s", wrapped.String())
	}
	var wrapObj struct {
		Sources []json.RawMessage `json:"sources"`
	}
	if err := json.Unmarshal(wrapped.Bytes(), &wrapObj); err != nil {
		t.Fatalf("wrapped json: %v", err)
	}
	if len(wrapObj.Sources) != 2 {
		t.Errorf("expected 2 source manifests, got %d", len(wrapObj.Sources))
	}
}

// hookWorld builds the shared resolve fixture: an isolated config with one
// source "pers" holding ruleFiles, an active profile over it, and a harness home
// where Claude Code and Gemini are detected by config dir whatever is on PATH.
// It returns the harness home.
func hookWorld(t *testing.T, ruleFiles map[string]string) string {
	t.Helper()
	base := withIsolatedConfig(t)
	// addSource writes only the files it is given, so a source with no rules
	// still needs its root.
	if err := os.MkdirAll(filepath.Join(base, "srcs", "pers"), 0o755); err != nil {
		t.Fatal(err)
	}
	addSource(t, base, "pers", 10, ruleFiles)
	createProfile(t, "hooky", "pers")
	activate(t, "hooky")
	home := isolateHomeT(t)
	for _, d := range []string{".claude", ".gemini"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// resolveHookT runs resolve on repo with the two hook variables set as given,
// and returns stdout. Resolve flags are package globals, so they are restored.
func resolveHookT(t *testing.T, repo, claudeDir, geminiDir string, manifest bool) string {
	t.Helper()
	t.Setenv("CLAUDE_PROJECT_DIR", claudeDir)
	t.Setenv("GEMINI_PROJECT_DIR", geminiDir)
	savedRoot, savedNoCache, savedNoWork := rulesRoot, rulesNoCache, rulesNoWork
	savedRecord, savedManifest, savedNoProject := rulesRecord, rulesShowManife, rulesNoProject
	t.Cleanup(func() {
		rulesRoot, rulesNoCache, rulesNoWork = savedRoot, savedNoCache, savedNoWork
		rulesRecord, rulesShowManife, rulesNoProject = savedRecord, savedManifest, savedNoProject
	})
	rulesRoot, rulesNoCache, rulesNoWork, rulesRecord, rulesShowManife, rulesNoProject = "", true, true, false, manifest, false
	return runCmd(t, rulesResolveCmd, []string{repo})
}

func TestResolve_withoutHookEnvKeepsClaudeMd(t *testing.T) {
	hookWorld(t, map[string]string{"one.md": testutil.RuleFile("one", "true", "ONE_RULE")})
	repo := t.TempDir()
	writeFileT(t, filepath.Join(repo, "CLAUDE.md"), "CLAUDE_TEXT\n")
	writeFileT(t, filepath.Join(repo, "GEMINI.md"), "GEMINI_TEXT\n")

	got := resolveHookT(t, repo, "", "", false)
	const want = "ONE_RULE\n\n# Project instructions\n\nFrom this repository's own instruction files.\n" +
		"\n<!-- weft:project:begin path=\"CLAUDE.md\" -->\nCLAUDE_TEXT\n<!-- weft:project:end path=\"CLAUDE.md\" -->\n" +
		"\n<!-- weft:project:begin path=\"GEMINI.md\" -->\nGEMINI_TEXT\n<!-- weft:project:end path=\"GEMINI.md\" -->\n\n"
	if got != want {
		t.Errorf("stdout without the hook variable changed:\ngot  %q\nwant %q", got, want)
	}
}

// claudeRepo writes a repo holding both Claude Code inputs and a GEMINI.md.
func claudeRepo(t *testing.T, gemini string) string {
	t.Helper()
	repo := t.TempDir()
	writeFileT(t, filepath.Join(repo, "CLAUDE.md"), "CLAUDE_TEXT\n")
	writeFileT(t, filepath.Join(repo, ".claude", "CLAUDE.md"), "DOT_CLAUDE_TEXT\n")
	writeFileT(t, filepath.Join(repo, "GEMINI.md"), gemini)
	return repo
}

var oneRule = map[string]string{"one.md": testutil.RuleFile("one", "true", "ONE_RULE")}

func TestResolve_claudeHookOmitsClaudeMd(t *testing.T) {
	cases := []struct {
		name       string
		claudeDir  string
		wantClaude bool
	}{
		{"without the hook variable", "", true},
		{"as a Claude Code hook", "/x", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hookWorld(t, oneRule)
			got := resolveHookT(t, claudeRepo(t, "GEMINI_TEXT\n"), tc.claudeDir, "", false)
			for _, text := range []string{"CLAUDE_TEXT", "DOT_CLAUDE_TEXT"} {
				if strings.Contains(got, text) != tc.wantClaude {
					t.Errorf("contains %q = %v, want %v:\n%s", text, !tc.wantClaude, tc.wantClaude, got)
				}
			}
		})
	}
}

func TestResolve_claudeHookKeepsOtherInputs(t *testing.T) {
	hookWorld(t, oneRule)
	got := resolveHookT(t, claudeRepo(t, "GEMINI_TEXT\n"), "/x", "", false)
	if !strings.Contains(got, "GEMINI_TEXT") {
		t.Errorf("hook output dropped GEMINI.md:\n%s", got)
	}
}

func TestResolve_geminiHookKeepsClaudeMd(t *testing.T) {
	hookWorld(t, oneRule)
	got := resolveHookT(t, claudeRepo(t, strings.Repeat("g", 12000)), "/x", "/x", false)
	if !strings.Contains(got, "CLAUDE_TEXT") {
		t.Errorf("a Gemini hook lost CLAUDE.md:\n%.300s", got)
	}
	if strings.HasPrefix(got, "weft:") {
		t.Errorf("a Gemini hook got the Claude Code size warning:\n%.300s", got)
	}
}

func TestResolve_hookOverLimitWarnsFirstLine(t *testing.T) {
	hookWorld(t, map[string]string{
		"big.md":   testutil.RuleFile("big", "true", strings.Repeat("a", 3000)),
		"small.md": testutil.RuleFile("small", "true", strings.Repeat("b", 1000)),
	})
	repo := t.TempDir()
	writeFileT(t, filepath.Join(repo, "GEMINI.md"), strings.Repeat("g", 12000))

	got := resolveHookT(t, repo, "/x", "", false)
	first, rest, _ := strings.Cut(got, "\n")
	if !strings.HasPrefix(first, "weft: hook output is ") {
		t.Fatalf("line 1 is not the warning: %.200q", first)
	}
	for _, want := range []string{
		fmt.Sprintf("%d characters", outputUnits(rest)),
		"10,000",
		"Largest: GEMINI.md (12000), pers/big (3000), pers/small (1000)",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("warning %q lacks %q", first, want)
		}
	}
}

// bundlePart drops the warning line, if there is one.
func bundlePart(out string) string {
	if strings.HasPrefix(out, "weft:") {
		_, rest, _ := strings.Cut(out, "\n")
		return rest
	}
	return out
}

func TestResolve_exactlyLimitNoWarning(t *testing.T) {
	hookWorld(t, nil)
	repo := t.TempDir()
	gemini := filepath.Join(repo, "GEMINI.md")
	writeFileT(t, gemini, "é")
	// The wrapper is everything printed around the body: header, markers and
	// the trailing newline.
	w := outputUnits(resolveHookT(t, repo, "/x", "", false)) - 1

	cases := []struct {
		name  string
		body  string
		emoji bool
		warn  bool
	}{
		{"10,000 units", strings.Repeat("é", 10000-w), false, false},
		{"10,001 units", strings.Repeat("é", 10001-w), false, true},
		{"emoji", strings.Repeat("é", 10000-w-1) + "😀", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeFileT(t, gemini, tc.body)
			got := resolveHookT(t, repo, "/x", "", false)
			if tc.emoji {
				stdout := bundlePart(got)
				if n := utf8.RuneCountInString(stdout); n != 10000 {
					t.Fatalf("emoji fixture is %d runes, want 10000", n)
				}
				if n := outputUnits(stdout); n != 10001 {
					t.Fatalf("emoji fixture is %d units, want 10001", n)
				}
			}
			if warned := strings.HasPrefix(got, "weft: hook output is "); warned != tc.warn {
				t.Errorf("warned = %v, want %v; line 1: %.120q", warned, tc.warn, got)
			}
		})
	}
}

var generatedAt = regexp.MustCompile(`"generated_at": "[^"]*"`)

func TestResolve_manifestUnchangedUnderHook(t *testing.T) {
	hookWorld(t, oneRule)
	repo := claudeRepo(t, strings.Repeat("g", 12000))

	hook := resolveHookT(t, repo, "/x", "", true)
	plain := resolveHookT(t, repo, "", "", true)
	if !json.Valid([]byte(hook)) {
		t.Fatalf("manifest under the hook is not JSON:\n%s", hook)
	}
	if strings.HasPrefix(hook, "weft:") {
		t.Errorf("manifest under the hook starts with a warning")
	}
	if a, b := generatedAt.ReplaceAllString(hook, ""), generatedAt.ReplaceAllString(plain, ""); a != b {
		t.Errorf("manifest differs under the hook:\nhook  %s\nplain %s", a, b)
	}
}

func TestRulesResolveHelp_describesHookBehaviour(t *testing.T) {
	for _, want := range []string{"CLAUDE_PROJECT_DIR", "10,000"} {
		if !strings.Contains(rulesResolveCmd.Long, want) {
			t.Errorf("resolve --help lacks %q", want)
		}
	}
}
