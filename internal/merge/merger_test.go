package merge_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jophira/weft/internal/collect"
	"github.com/jophira/weft/internal/merge"
	"github.com/jophira/weft/internal/profile"
)

// writeFile creates a file with given content inside dir, making parent dirs.
// nr builds a []NamedRoot slice with empty Names from bare paths. Use this for
// tests that don't care about attribution markers — empty names suppress wrapping.
func nr(paths ...string) []merge.NamedRoot {
	result := make([]merge.NamedRoot, len(paths))
	for i, p := range paths {
		result[i] = merge.NamedRoot{Path: p}
	}
	return result
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(data)
}

// ── Single source ─────────────────────────────────────────────────────────────

func TestMergeRoots_singleSource(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "# Rules")
	writeFile(t, src, "commands/hello.md", "say hi")

	manifest, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if len(manifest) != 2 {
		t.Errorf("manifest len = %d, want 2", len(manifest))
	}
	if got := readFile(t, out, "CLAUDE.md"); got != "# Rules" {
		t.Errorf("CLAUDE.md = %q, want %q", got, "# Rules")
	}
}

func TestMergeRoots_transformExpandsPerRoot(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "commands/ship.md", "load {{root}}/java/x.md")

	// Transform receives the owning root; expand a sentinel token to it.
	m := merge.New(profile.OverlayCascade).
		WithTransform(func(root string, data []byte) []byte {
			return []byte(strings.ReplaceAll(string(data), "{{root}}", root))
		})
	if _, _, err := m.MergeRoots(nr(src), out); err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if got, want := readFile(t, out, "commands/ship.md"), "load "+src+"/java/x.md"; got != want {
		t.Errorf("transformed file = %q, want %q", got, want)
	}
}

// ── Cascade: overlay wins on conflict ─────────────────────────────────────────

func TestMergeRoots_cascade_overlayWins(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "CLAUDE.md", "base rules")
	writeFile(t, overlay, "CLAUDE.md", "overlay rules")

	_, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if got := readFile(t, out, "CLAUDE.md"); got != "overlay rules" {
		t.Errorf("CLAUDE.md = %q, want overlay to win", got)
	}
}

func TestMergeRoots_cascade_baseKeptWhenOverlayMissing(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "CLAUDE.md", "base rules")
	writeFile(t, base, "commands/deploy.md", "deploy cmd")
	// overlay has no commands/deploy.md

	_, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if got := readFile(t, out, "commands/deploy.md"); got != "deploy cmd" {
		t.Errorf("commands/deploy.md = %q, want base value kept", got)
	}
}

// ── Append (merge strategy): both layers combined ─────────────────────────────

func TestMergeRoots_append_combinesContent(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "CLAUDE.md", "# Base")
	writeFile(t, overlay, "CLAUDE.md", "# Overlay")

	_, _, err := merge.New(profile.OverlayMerge).MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if got != "# Base\n# Overlay" {
		t.Errorf("CLAUDE.md = %q, want both sections combined", got)
	}
}

// ── LastWins ──────────────────────────────────────────────────────────────────

func TestMergeRoots_lastWins(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "CLAUDE.md", "base")
	writeFile(t, overlay, "CLAUDE.md", "last")

	_, _, err := merge.New(profile.OverlayLastWins).MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if got := readFile(t, out, "CLAUDE.md"); got != "last" {
		t.Errorf("CLAUDE.md = %q, want last", got)
	}
}

// ── Union of paths ────────────────────────────────────────────────────────────

func TestMergeRoots_unionOfPaths(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()

	writeFile(t, a, "commands/alpha.md", "alpha")
	writeFile(t, b, "commands/beta.md", "beta")

	manifest, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if len(manifest) != 2 {
		t.Errorf("manifest len = %d, want 2 (union of both sources)", len(manifest))
	}
}

// ── Hidden files and dirs are skipped ─────────────────────────────────────────

func TestMergeRoots_skipsHidden(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()

	writeFile(t, src, "CLAUDE.md", "visible")
	writeFile(t, src, ".gitignore", "hidden file")
	writeFile(t, src, ".git/config", "git internals")

	manifest, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if len(manifest) != 1 {
		t.Errorf("manifest = %v, want only CLAUDE.md (hidden files skipped)", manifest)
	}
}

// ── WithFilter only processes matching paths ──────────────────────────────────

func TestMergeRoots_withFilter(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()

	writeFile(t, src, "CLAUDE.md", "rules")
	writeFile(t, src, "commands/hello.md", "cmd")
	writeFile(t, src, "sessions/abc.json", "internal state")
	writeFile(t, src, "cache/data.json", "cache")

	// Only include CLAUDE.md and commands/
	filter := func(rel string) bool {
		return rel == "CLAUDE.md" ||
			strings.HasPrefix(rel, "commands"+string(filepath.Separator))
	}

	manifest, _, err := merge.New(profile.OverlayCascade).WithFilter(filter).MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if len(manifest) != 2 {
		t.Errorf("manifest = %v, want [CLAUDE.md commands/hello.md]", manifest)
	}
	// sessions and cache must not appear in output
	if _, err := os.Stat(filepath.Join(out, "sessions")); !os.IsNotExist(err) {
		t.Error("sessions/ should not be in output")
	}
}

// ── Root with a hidden name (e.g. ~/.claude) is NOT skipped ──────────────────

func TestMergeRoots_hiddenRootDirIsWalked(t *testing.T) {
	// Create a temp dir, then rename it to a hidden name to simulate ~/.claude.
	parent := t.TempDir()
	hiddenRoot := filepath.Join(parent, ".hidden-root")
	if err := os.Mkdir(hiddenRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, hiddenRoot, "CLAUDE.md", "rules from hidden root")

	out := t.TempDir()
	manifest, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(hiddenRoot), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if len(manifest) != 1 {
		t.Errorf("manifest = %v, want [CLAUDE.md] — hidden root dir was skipped", manifest)
	}
}

// ── Manifest is sorted ────────────────────────────────────────────────────────

func TestMergeRoots_manifestSorted(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()

	writeFile(t, src, "zzz.md", "z")
	writeFile(t, src, "aaa.md", "a")
	writeFile(t, src, "mmm.md", "m")

	manifest, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	for i := 1; i < len(manifest); i++ {
		if manifest[i-1] > manifest[i] {
			t.Errorf("manifest not sorted: %v", manifest)
			break
		}
	}
}

// ── WithAssembler: hierarchical instruction files ─────────────────────────────

// assemblerFor builds a merge.Assembler using collect.Collect with the given glob.
func assemblerFor(glob string, excludes ...string) merge.Assembler {
	return func(root string) ([]byte, error) {
		return collect.Collect(root, glob, excludes...)
	}
}

func TestMergeRoots_assembler_singleRoot_hierarchyAssembled(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "global")
	writeFile(t, src, "Backend/BACKEND.md", "backend")
	writeFile(t, src, "Frontend/FRONTEND.md", "frontend")

	_, _, err := merge.New(profile.OverlayCascade).
		WithAssembler(assemblerFor("**/*.md")).
		MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	want := "global\nbackend\nfrontend"
	if got != want {
		t.Errorf("assembled CLAUDE.md =\n%q\nwant\n%q", got, want)
	}
}

func TestMergeRoots_assembler_twoRoots_mergedWithCascade(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	// base has a hierarchy; overlay has only a root CLAUDE.md override.
	writeFile(t, base, "CLAUDE.md", "base-global")
	writeFile(t, base, "Backend/BACKEND.md", "base-backend")
	writeFile(t, overlay, "CLAUDE.md", "overlay-rules")

	_, _, err := merge.New(profile.OverlayCascade).
		WithAssembler(assemblerFor("**/*.md")).
		MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	// Cascade: overlay wins — overlay's assembled content replaces base.
	got := readFile(t, out, "CLAUDE.md")
	if got != "overlay-rules" {
		t.Errorf("cascade should use overlay's assembled content, got %q", got)
	}
}

func TestMergeRoots_assembler_twoRoots_mergedWithAppend(t *testing.T) {
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "Backend/BACKEND.md", "base-backend")
	writeFile(t, overlay, "Frontend/FRONTEND.md", "overlay-frontend")

	_, _, err := merge.New(profile.OverlayMerge).
		WithAssembler(assemblerFor("**/*.md")).
		MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	// Merge strategy: both assembled contents concatenated.
	got := readFile(t, out, "CLAUDE.md")
	want := "base-backend\noverlay-frontend"
	if got != want {
		t.Errorf("append merge =\n%q\nwant\n%q", got, want)
	}
}

func TestMergeRoots_assembler_excludesHonoured(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "rules")
	writeFile(t, src, "skills/my-skill.md", "skill content") // should be excluded

	_, _, err := merge.New(profile.OverlayCascade).
		WithAssembler(assemblerFor("**/*.md", "skills")).
		MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if got != "rules" {
		t.Errorf("skills/ content leaked into CLAUDE.md: %q", got)
	}
}

func TestMergeRoots_assembler_rootNoMatchContributesNothing(t *testing.T) {
	// base has no .md files → contributes nil → only overlay appears.
	base := t.TempDir()
	overlay := t.TempDir()
	out := t.TempDir()

	writeFile(t, base, "commands/foo.yaml", "cmd") // non-matching
	writeFile(t, overlay, "CLAUDE.md", "overlay-only")

	_, _, err := merge.New(profile.OverlayCascade).
		WithAssembler(assemblerFor("**/*.md")).
		MergeRoots(nr(base, overlay), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if got != "overlay-only" {
		t.Errorf("got %q, want only overlay content", got)
	}
}

// ── Attribution map ───────────────────────────────────────────────────────────

func TestMergeRoots_attribution_appendStrategy_multipleRoots(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "from A")
	writeFile(t, b, "CLAUDE.md", "from B")

	_, attr, err := merge.New(profile.OverlayMerge).MergeRoots(nr(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got, ok := attr["CLAUDE.md"]
	if !ok {
		t.Fatal("attribution missing CLAUDE.md entry for multi-root AppendStrategy file")
	}
	if len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("attribution[CLAUDE.md] = %v, want [0 1]", got)
	}
}

func TestMergeRoots_attribution_singleSource_noEntry(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "rules")

	_, attr, err := merge.New(profile.OverlayMerge).MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if _, ok := attr["CLAUDE.md"]; ok {
		t.Errorf("single-source file should not appear in attribution, got %v", attr)
	}
}

func TestMergeRoots_attribution_onlyOneRootHasFile_noEntry(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "only in A")
	// b has a different file entirely

	_, attr, err := merge.New(profile.OverlayCascade).MergeRoots(nr(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	if _, ok := attr["CLAUDE.md"]; ok {
		t.Errorf("file present in only one root should not appear in attribution, got %v", attr)
	}
}

func TestMergeRoots_attribution_cascadeMultipleRoots_tracked(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "base rules")
	writeFile(t, b, "CLAUDE.md", "overlay rules")

	_, attr, err := merge.New(profile.OverlayCascade).MergeRoots(nr(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got, ok := attr["CLAUDE.md"]
	if !ok {
		t.Fatal("attribution missing CLAUDE.md entry when both roots have the file")
	}
	if len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("attribution[CLAUDE.md] = %v, want [0 1]", got)
	}
}

func TestMergeRoots_assembler_backwardCompat_plainFilename(t *testing.T) {
	// "CLAUDE.md" pattern = plain filename = backward compatible: reads only root file.
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "root rules")
	writeFile(t, src, "Backend/BACKEND.md", "should not be assembled")

	_, _, err := merge.New(profile.OverlayCascade).
		WithAssembler(assemblerFor("CLAUDE.md")).
		MergeRoots(nr(src), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if got != "root rules" {
		t.Errorf("backward compat broken: got %q", got)
	}
}

// ── Source attribution markers ────────────────────────────────────────────────

func TestMergeRoots_attributionMarkers_addedForMultiSource(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "# Source A rules")
	writeFile(t, b, "CLAUDE.md", "# Source B rules")

	roots := []merge.NamedRoot{
		{Name: "source-a", Path: a},
		{Name: "source-b", Path: b},
	}
	_, _, err := merge.New(profile.OverlayMerge).MergeRoots(roots, out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if !strings.Contains(got, `<!-- weft:source:begin name="source-a" -->`) {
		t.Errorf("expected source-a begin marker, got:\n%s", got)
	}
	if !strings.Contains(got, `<!-- weft:source:end name="source-a" -->`) {
		t.Errorf("expected source-a end marker, got:\n%s", got)
	}
	if !strings.Contains(got, `<!-- weft:source:begin name="source-b" -->`) {
		t.Errorf("expected source-b begin marker, got:\n%s", got)
	}
	if !strings.Contains(got, "# Source A rules") {
		t.Errorf("expected content from source-a, got:\n%s", got)
	}
	if !strings.Contains(got, "# Source B rules") {
		t.Errorf("expected content from source-b, got:\n%s", got)
	}
}

func TestMergeRoots_attributionMarkers_notAddedForSingleSource(t *testing.T) {
	src := t.TempDir()
	out := t.TempDir()
	writeFile(t, src, "CLAUDE.md", "# Rules")

	roots := []merge.NamedRoot{{Name: "my-source", Path: src}}
	_, _, err := merge.New(profile.OverlayMerge).MergeRoots(roots, out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if strings.Contains(got, "weft:source:begin") {
		t.Errorf("single-source should not have attribution markers, got:\n%s", got)
	}
	if got != "# Rules" {
		t.Errorf("single-source content should be unmodified, got %q", got)
	}
}

func TestMergeRoots_attributionMarkers_notAddedWhenNameEmpty(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "# A")
	writeFile(t, b, "CLAUDE.md", "# B")

	// Roots with empty names → no markers, even with multiple contributors.
	_, _, err := merge.New(profile.OverlayMerge).MergeRoots(nr(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "CLAUDE.md")
	if strings.Contains(got, "weft:source:begin") {
		t.Errorf("empty-name roots should not produce attribution markers, got:\n%s", got)
	}
}

func TestMergeRoots_attributionMarkers_fileUniqueToOneRoot_noMarkers(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	out := t.TempDir()
	writeFile(t, a, "commands/deploy.md", "deploy cmd")
	// b does not have commands/deploy.md

	roots := []merge.NamedRoot{
		{Name: "source-a", Path: a},
		{Name: "source-b", Path: b},
	}
	_, _, err := merge.New(profile.OverlayCascade).MergeRoots(roots, out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	got := readFile(t, out, "commands/deploy.md")
	if strings.Contains(got, "weft:source") {
		t.Errorf("file unique to one root should not have markers, got:\n%s", got)
	}
	if got != "deploy cmd" {
		t.Errorf("content should be unmodified, got %q", got)
	}
}

// ── Empty higher-priority sources (#287) ──────────────────────────────────────

// An empty or whitespace-only file in a higher-priority source must not erase a
// populated lower-priority one. Before the fix, attribution wrapping turned the
// empty contribution into a non-empty marker block that won the cascade.
func TestMergeRoots_emptyHigherPrioritySource_keepsPopulated(t *testing.T) {
	for _, tc := range []struct {
		name    string
		overlay profile.Overlay
		empty   string
	}{
		{"cascade/empty", profile.OverlayCascade, ""},
		{"cascade/whitespace", profile.OverlayCascade, "\n  \n\t\n"},
		{"lastWins/empty", profile.OverlayLastWins, ""},
		{"lastWins/whitespace", profile.OverlayLastWins, "\n  \n"},
		{"merge/empty", profile.OverlayMerge, ""},
		{"merge/whitespace", profile.OverlayMerge, "   \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := t.TempDir()
			b := t.TempDir()
			out := t.TempDir()
			writeFile(t, a, "CLAUDE.md", "# Source A rules")
			writeFile(t, a, "commands/deploy.md", "run the deploy")
			writeFile(t, b, "CLAUDE.md", tc.empty)
			writeFile(t, b, "commands/deploy.md", tc.empty)

			roots := []merge.NamedRoot{
				{Name: "source-a", Path: a},
				{Name: "source-b", Path: b},
			}
			_, attr, err := merge.New(tc.overlay).MergeRoots(roots, out)
			if err != nil {
				t.Fatalf("MergeRoots: %v", err)
			}
			for _, rel := range []string{"CLAUDE.md", "commands/deploy.md"} {
				got := readFile(t, out, rel)
				if !strings.Contains(got, "Source A rules") && !strings.Contains(got, "run the deploy") {
					t.Errorf("%s: source-a content lost, got %q", rel, got)
				}
				if strings.Contains(got, "weft:source:") {
					t.Errorf("%s: empty source must not contribute a marker block, got %q", rel, got)
				}
				if _, ok := attr[rel]; ok {
					t.Errorf("%s: empty source must not be recorded as a contributor, got %v", rel, attr[rel])
				}
			}
		})
	}
}

// Inspect is the dry-run for the same merge, so it must agree with the apply
// about who wins: the empty source is not a contributor.
func TestInspect_emptyHigherPrioritySource_notAContributor(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	writeFile(t, a, "CLAUDE.md", "# Source A rules")
	writeFile(t, b, "CLAUDE.md", "")

	report, err := merge.New(profile.OverlayCascade).Inspect([]string{a, b})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	var entry *merge.FileEntry
	for i := range report.Entries {
		if report.Entries[i].Rel == "CLAUDE.md" {
			entry = &report.Entries[i]
		}
	}
	if entry == nil {
		t.Fatal("Inspect dropped CLAUDE.md entirely")
	}
	if len(entry.Roots) != 1 || entry.Roots[0] != a {
		t.Errorf("Roots = %v, want only the populated root %s", entry.Roots, a)
	}
	if entry.WinnerRoot != a {
		t.Errorf("WinnerRoot = %s, want the populated root %s", entry.WinnerRoot, a)
	}
}

// TestMergeRoots_keepsExecuteBit: the staged copy of an executable source file
// stays executable, so apply can pass the bit on to the harness (#309).
func TestMergeRoots_keepsExecuteBit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no execute bits on Windows")
	}
	src, out := t.TempDir(), t.TempDir()
	writeFile(t, src, "skills/x/run.sh", "#!/bin/sh\n")
	writeFile(t, src, "skills/x/SKILL.md", "skill")
	if err := os.Chmod(filepath.Join(src, "skills", "x", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := merge.New(profile.OverlayCascade).MergeRoots(nr(src), out); err != nil {
		t.Fatal(err)
	}
	for rel, wantExec := range map[string]bool{"skills/x/run.sh": true, "skills/x/SKILL.md": false} {
		info, err := os.Stat(filepath.Join(out, rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm()&0o100 != 0; got != wantExec {
			t.Errorf("%s staged as %v, want executable=%v", rel, info.Mode().Perm(), wantExec)
		}
	}
}

// ── Whole-file projection ─────────────────────────────────────────────────────

func wrapped(name, body string) string {
	return `<!-- weft:source:begin name="` + name + `" -->` + "\n" + strings.TrimRight(body, "\n") +
		"\n" + `<!-- weft:source:end name="` + name + `" -->` + "\n"
}

func namedAB(a, b string) []merge.NamedRoot {
	return []merge.NamedRoot{{Name: "a", Path: a}, {Name: "b", Path: b}}
}

// A file held by two sources is staged as the winner's exact bytes whenever
// concatenation would break it, so the harness can still read its front matter.
func TestMergeRoots_wholeFile(t *testing.T) {
	fmA := "---\nname: x\ndescription: from a\n---\nbody a\n"
	fmB := "---\nname: x\ndescription: from b\n---\nbody b\n"
	plainA, plainB := "plain a\n", "plain b\n"
	cases := []struct {
		name string
		rel  string
		a, b string
		// wantMerge overrides the expected bytes under OverlayMerge; "" means b's bytes.
		wantMerge string
	}{
		{name: "skill", rel: "skills/x/SKILL.md", a: fmA, b: fmB},
		{name: "agent", rel: "agents/a.md", a: fmA, b: fmB},
		{name: "command", rel: "commands/c.md", a: fmA, b: fmB},
		{name: "only lower has front matter", rel: "skills/x/SKILL.md", a: fmA, b: plainB},
		{name: "plugin manifest", rel: "skills/mill/.claude-plugin/plugin.json", a: `{"name":"mill"}`, b: `{"name":"mill","version":"2"}`},
		{name: "command without front matter", rel: "commands/c.md", a: plainA, b: plainB,
			wantMerge: wrapped("a", plainA) + wrapped("b", plainB)},
		// The staged MCP file is harness.MCPFileName, which is mcp.yaml.
		{name: "mcp config", rel: "mcp.yaml", a: "servers:\n  a: {}\n", b: "servers:\n  b: {}\n",
			wantMerge: wrapped("a", "servers:\n  a: {}\n") + wrapped("b", "servers:\n  b: {}\n")},
	}
	for _, tc := range cases {
		for _, overlay := range []profile.Overlay{profile.OverlayCascade, profile.OverlayLastWins, profile.OverlayMerge} {
			t.Run(tc.name+"/"+string(overlay), func(t *testing.T) {
				a, b, out := t.TempDir(), t.TempDir(), t.TempDir()
				writeFile(t, a, tc.rel, tc.a)
				writeFile(t, b, tc.rel, tc.b)
				_, attr, err := merge.New(overlay).MergeRoots(namedAB(a, b), out)
				if err != nil {
					t.Fatalf("MergeRoots: %v", err)
				}
				want := tc.b
				if overlay == profile.OverlayMerge && tc.wantMerge != "" {
					want = tc.wantMerge
				}
				if got := readFile(t, out, tc.rel); got != want {
					t.Errorf("staged %s = %q, want %q", tc.rel, got, want)
				}
				if got := attr[filepath.FromSlash(tc.rel)]; len(got) != 2 {
					t.Errorf("attribution[%s] = %v, want both roots", tc.rel, got)
				}
			})
		}
	}
}

// Markers wrap copies only when the merge overlay line-merges a file.
func TestMergeRoots_noMarkersUnlessMerge(t *testing.T) {
	for _, overlay := range []profile.Overlay{profile.OverlayCascade, profile.OverlayLastWins} {
		t.Run(string(overlay), func(t *testing.T) {
			a, b, out := t.TempDir(), t.TempDir(), t.TempDir()
			writeFile(t, a, "CLAUDE.md", "# A rules\n")
			writeFile(t, b, "CLAUDE.md", "# B rules\n")
			writeFile(t, a, "commands/c.md", "plain a\n")
			writeFile(t, b, "commands/c.md", "plain b\n")
			writeFile(t, a, "hooks/h.sh", "#!/bin/sh\necho a\n")
			writeFile(t, b, "hooks/h.sh", "#!/bin/sh\necho b\n")

			written, _, err := merge.New(overlay).MergeRoots(namedAB(a, b), out)
			if err != nil {
				t.Fatalf("MergeRoots: %v", err)
			}
			for _, rel := range written {
				if got := readFile(t, out, rel); strings.Contains(got, "weft:source") {
					t.Errorf("%s carries a marker under %s:\n%s", rel, overlay, got)
				}
			}
		})
	}
}
