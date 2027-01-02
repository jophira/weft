package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jophira/weft/internal/manifest"
	"github.com/jophira/weft/internal/profile"
	"github.com/jophira/weft/internal/source"
	"github.com/jophira/weft/internal/watch"
)

// ── rebuildMerged ─────────────────────────────────────────────────────────────

func TestRebuildMerged_TwoBodies(t *testing.T) {
	got := rebuildMerged([][]byte{[]byte("A\nB\n"), []byte("C\n")})
	if string(got) != "A\nB\nC\n" {
		t.Errorf("got %q, want %q", got, "A\nB\nC\n")
	}
}

func TestRebuildMerged_AddsNewlineSeparator(t *testing.T) {
	got := rebuildMerged([][]byte{[]byte("A\nB"), []byte("C\n")})
	if string(got) != "A\nB\nC\n" {
		t.Errorf("got %q, want %q", got, "A\nB\nC\n")
	}
}

func TestRebuildMerged_SkipsNilBodies(t *testing.T) {
	got := rebuildMerged([][]byte{[]byte("A\n"), nil, []byte("B\n")})
	if string(got) != "A\nB\n" {
		t.Errorf("got %q, want %q", got, "A\nB\n")
	}
}

// ── mergedLineBoundaries ──────────────────────────────────────────────────────

func TestMergedLineBoundaries_BothEndWithNL(t *testing.T) {
	bodies := [][]byte{[]byte("line0\nline1\n"), []byte("line2\nline3\n")}
	bounds := mergedLineBoundaries(bodies)
	if bounds[0] != [2]int{0, 1} {
		t.Errorf("bounds[0] = %v, want [0 1]", bounds[0])
	}
	if bounds[1] != [2]int{2, 3} {
		t.Errorf("bounds[1] = %v, want [2 3]", bounds[1])
	}
}

func TestMergedLineBoundaries_FirstLacksTrailingNL(t *testing.T) {
	// body0 has no trailing \n → AppendStrategy inserts separator
	bodies := [][]byte{[]byte("line0\nline1"), []byte("line2\nline3\n")}
	bounds := mergedLineBoundaries(bodies)
	if bounds[0] != [2]int{0, 1} {
		t.Errorf("bounds[0] = %v, want [0 1]", bounds[0])
	}
	if bounds[1] != [2]int{2, 3} {
		t.Errorf("bounds[1] = %v, want [2 3]", bounds[1])
	}
}

func TestMergedLineBoundaries_EmptyBody(t *testing.T) {
	bodies := [][]byte{[]byte("A\n"), nil, []byte("B\n")}
	bounds := mergedLineBoundaries(bodies)
	if bounds[0] != [2]int{0, 0} {
		t.Errorf("bounds[0] = %v, want [0 0]", bounds[0])
	}
	if bounds[1] != [2]int{-1, -1} {
		t.Errorf("bounds[1] = %v, want [-1 -1]", bounds[1])
	}
	if bounds[2] != [2]int{1, 1} {
		t.Errorf("bounds[2] = %v, want [1 1]", bounds[2])
	}
}

// ── splitLines ────────────────────────────────────────────────────────────────

func TestSplitLines(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"a\nb\n", []string{"a", "b"}},
		{"a\nb", []string{"a", "b"}},
		{"", nil},
		{"\n", []string{""}},
	}
	for _, tc := range cases {
		got := splitLines(tc.input)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("splitLines(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

// ── lcsEditScript ─────────────────────────────────────────────────────────────

func TestLCSEditScript_NoChange(t *testing.T) {
	lines := []string{"a", "b", "c"}
	ops := lcsEditScript(lines, lines)
	for _, op := range ops {
		if op.kind != 'e' {
			t.Errorf("expected all equal ops, got kind %c", op.kind)
		}
	}
}

func TestLCSEditScript_InPlaceEdit(t *testing.T) {
	baseline := []string{"a", "b", "c"}
	edited := []string{"a", "B", "c"}
	ops := lcsEditScript(baseline, edited)

	kinds := make([]byte, len(ops))
	for i, op := range ops {
		kinds[i] = op.kind
	}
	// Should be: equal(a), delete(b), insert(B), equal(c)
	expected := []byte{'e', 'd', 'i', 'e'}
	if string(kinds) != string(expected) {
		t.Errorf("op kinds = %s, want %s", kinds, expected)
	}
}

func TestLCSEditScript_Insert(t *testing.T) {
	baseline := []string{"a", "c"}
	edited := []string{"a", "b", "c"}
	ops := lcsEditScript(baseline, edited)
	kinds := make([]byte, len(ops))
	for i, op := range ops {
		kinds[i] = op.kind
	}
	// equal(a), insert(b), equal(c)
	expected := []byte{'e', 'i', 'e'}
	if string(kinds) != string(expected) {
		t.Errorf("op kinds = %s, want %s", kinds, expected)
	}
}

func TestLCSEditScript_Delete(t *testing.T) {
	baseline := []string{"a", "b", "c"}
	edited := []string{"a", "c"}
	ops := lcsEditScript(baseline, edited)
	kinds := make([]byte, len(ops))
	for i, op := range ops {
		kinds[i] = op.kind
	}
	// equal(a), delete(b), equal(c)
	expected := []byte{'e', 'd', 'e'}
	if string(kinds) != string(expected) {
		t.Errorf("op kinds = %s, want %s", kinds, expected)
	}
}

// ── writeBackMergedSource ─────────────────────────────────────────────────────

func TestWriteBackMergedSource_EditInFirstSource(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	// Source A: 2 lines; Source B: 2 lines.
	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule 1\nwork rule 2\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule 1\npersonal rule 2\n")
	// Harness edited work rule 2.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule 1\nWORK RULE 2 EDITED\npersonal rule 1\npersonal rule 2\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files: map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{
			"CLAUDE.md": {"work", "personal"},
		},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	// Source A should have the edited line.
	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "work rule 1\nWORK RULE 2 EDITED\n" {
		t.Errorf("source A CLAUDE.md = %q, want %q", got, "work rule 1\nWORK RULE 2 EDITED\n")
	}
	// Source B should be unchanged.
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "personal rule 1\npersonal rule 2\n" {
		t.Errorf("source B CLAUDE.md = %q, want %q", got, "personal rule 1\npersonal rule 2\n")
	}
}

func TestWriteBackMergedSource_EditInSecondSource(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule 1\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule 1\npersonal rule 2\n")
	// Harness edited personal rule 1.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule 1\nPERSONAL RULE 1 EDITED\npersonal rule 2\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "work rule 1\n" {
		t.Errorf("source A unchanged = %q, want %q", got, "work rule 1\n")
	}
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "PERSONAL RULE 1 EDITED\npersonal rule 2\n" {
		t.Errorf("source B CLAUDE.md = %q, want %q", got, "PERSONAL RULE 1 EDITED\npersonal rule 2\n")
	}
}

func TestWriteBackMergedSource_AppendToFirstSource(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule 1\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule 1\n")
	// Harness inserted a new work rule at the boundary between A and B.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule 1\nwork rule 2\npersonal rule 1\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	// Inserted line attributed to the preceding source (work).
	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "work rule 1\nwork rule 2\n" {
		t.Errorf("source A = %q, want %q", got, "work rule 1\nwork rule 2\n")
	}
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "personal rule 1\n" {
		t.Errorf("source B unchanged = %q, want %q", got, "personal rule 1\n")
	}
}

func TestWriteBackMergedSource_DeleteLineFromFirstSource(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule 1\nwork rule 2\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule 1\n")
	// Harness deleted work rule 2.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule 1\npersonal rule 1\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "work rule 1\n" {
		t.Errorf("source A = %q, want %q", got, "work rule 1\n")
	}
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "personal rule 1\n" {
		t.Errorf("source B unchanged = %q, want %q", got, "personal rule 1\n")
	}
}

func TestWriteBackMergedSource_NoChange(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule\n")
	// Target matches the expected merge baseline — no change.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule\npersonal rule\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if performed {
		t.Error("expected performed=false when target matches baseline")
	}
}

func TestWriteBackMergedSource_SingleSourceSkipped(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "rule\n")
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "edited rule\n")

	srcs := []source.Source{newSource("work", srcARoot)}
	p := newProfile(srcs)
	m := &manifest.Manifest{
		Files: map[string]string{"CLAUDE.md": "sha256:abc"},
		// No SourceFiles entry → single-source → skip.
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if performed {
		t.Error("expected performed=false for single-source file")
	}
}

func TestWriteBackMergedSource_ThreeSources(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()
	srcCRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "A1\nA2\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "B1\n")
	writeFile(t, filepath.Join(srcCRoot, "CLAUDE.md"), "C1\nC2\n")
	// Harness edited B1 → BEDIT and C1 → CEDIT.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "A1\nA2\nBEDIT\nCEDIT\nC2\n")

	srcs := []source.Source{
		newSource("work", srcARoot),
		newSource("team", srcBRoot),
		newSource("personal", srcCRoot),
	}
	p := &profile.Profile{
		Name:    "test",
		Sources: []string{"work", "team", "personal"},
		Overlay: profile.OverlayMerge,
	}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "team", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "A1\nA2\n" {
		t.Errorf("source A = %q, want %q", got, "A1\nA2\n")
	}
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "BEDIT\n" {
		t.Errorf("source B = %q, want %q", got, "BEDIT\n")
	}
	if got := readFile(t, filepath.Join(srcCRoot, "CLAUDE.md")); got != "CEDIT\nC2\n" {
		t.Errorf("source C = %q, want %q", got, "CEDIT\nC2\n")
	}
}

func TestWriteBackMergedSource_AppendAtEnd(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "work rule\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "personal rule\n")
	// Harness appended a new line at the very end.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "work rule\npersonal rule\nnew rule\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	// New line appended after personal rule → attributed to personal (last source before insertion).
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "personal rule\nnew rule\n" {
		t.Errorf("source B = %q, want %q", got, "personal rule\nnew rule\n")
	}
	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "work rule\n" {
		t.Errorf("source A unchanged = %q, want %q", got, "work rule\n")
	}
}

// ── cascade overlay write-back ────────────────────────────────────────────────

// TestWriteBackMergedSource_Cascade_WritesToLastSource verifies that for a
// cascade-overlay profile the entire edited target is written back to the last
// (winning) source, and earlier sources are untouched.
func TestWriteBackMergedSource_Cascade_WritesToLastSource(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	// Both sources have the file; cascade winner is source B (last).
	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "base content\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "overlay content\n")
	// User edited the target (which shows the cascade winner's content).
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "overlay content edited\n")

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayCascade}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	// Last source (personal) receives the full edited content.
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "overlay content edited\n" {
		t.Errorf("source B CLAUDE.md = %q, want %q", got, "overlay content edited\n")
	}
	// First source (work) must not be modified.
	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "base content\n" {
		t.Errorf("source A CLAUDE.md = %q, want %q (must be unchanged)", got, "base content\n")
	}
}

// TestWriteBackMergedSource_Cascade_NoChangeWhenContentMatches verifies that
// performed=false is returned when the edited target already matches the cascade
// winner's current content.
func TestWriteBackMergedSource_Cascade_NoChangeWhenContentMatches(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()

	const content = "overlay content\n"
	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "base content\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), content)
	// Target already matches the cascade winner — nothing to write back.
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), content)

	srcs := []source.Source{newSource("work", srcARoot), newSource("personal", srcBRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"work", "personal"}, Overlay: profile.OverlayCascade}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if performed {
		t.Error("expected performed=false when target already matches cascade winner")
	}
}

// TestWriteBackMergedSource_Cascade_ThreeSources_LastWins verifies that with
// three cascade sources the last source (not the middle one) receives the write.
func TestWriteBackMergedSource_Cascade_ThreeSources_LastWins(t *testing.T) {
	targetRoot := t.TempDir()
	srcARoot := t.TempDir()
	srcBRoot := t.TempDir()
	srcCRoot := t.TempDir()

	writeFile(t, filepath.Join(srcARoot, "CLAUDE.md"), "base\n")
	writeFile(t, filepath.Join(srcBRoot, "CLAUDE.md"), "middle\n")
	writeFile(t, filepath.Join(srcCRoot, "CLAUDE.md"), "top\n")
	// User edited the target (which reflects the cascade winner: source C).
	writeFile(t, filepath.Join(targetRoot, "CLAUDE.md"), "top edited\n")

	srcs := []source.Source{
		newSource("work", srcARoot),
		newSource("team", srcBRoot),
		newSource("personal", srcCRoot),
	}
	p := &profile.Profile{
		Name:    "test",
		Sources: []string{"work", "team", "personal"},
		Overlay: profile.OverlayCascade,
	}
	m := &manifest.Manifest{
		Files:       map[string]string{"CLAUDE.md": "sha256:abc"},
		SourceFiles: map[string][]string{"CLAUDE.md": {"work", "team", "personal"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: "CLAUDE.md"}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}

	// Only the last source (personal / C) receives the edited content.
	if got := readFile(t, filepath.Join(srcCRoot, "CLAUDE.md")); got != "top edited\n" {
		t.Errorf("source C CLAUDE.md = %q, want %q", got, "top edited\n")
	}
	if got := readFile(t, filepath.Join(srcARoot, "CLAUDE.md")); got != "base\n" {
		t.Errorf("source A CLAUDE.md = %q, want unchanged %q", got, "base\n")
	}
	if got := readFile(t, filepath.Join(srcBRoot, "CLAUDE.md")); got != "middle\n" {
		t.Errorf("source B CLAUDE.md = %q, want unchanged %q", got, "middle\n")
	}
}

// A whole-file target holds one source's copy, so under merge and last-wins an
// edit must land in the winner only and leave the lower source's bytes alone.
func TestWriteBackMergedSource_WholeFile(t *testing.T) {
	const rel = "skills/x/SKILL.md"
	lower := "---\nname: x\n---\nlower body\n"
	cases := []struct{ name, body string }{
		{name: "plain", body: "winner body\n"},
		// A skill that documents weft's markers is still a whole-file copy.
		{name: "mentions marker", body: "Markers look like `<!-- weft:source:begin name=\"a\" -->`.\n"},
	}
	for _, tc := range cases {
		winner := "---\nname: x\n---\n" + tc.body
		edited := winner + "EDITED\n"
		for _, overlay := range []profile.Overlay{profile.OverlayMerge, profile.OverlayLastWins} {
			t.Run(tc.name+"/"+string(overlay), func(t *testing.T) {
				targetRoot, aRoot, bRoot := t.TempDir(), t.TempDir(), t.TempDir()
				writeFile(t, filepath.Join(aRoot, rel), lower)
				writeFile(t, filepath.Join(bRoot, rel), winner)
				writeFile(t, filepath.Join(targetRoot, rel), edited)

				srcs := []source.Source{newSource("a", aRoot), newSource("b", bRoot)}
				p := &profile.Profile{Name: "test", Sources: []string{"a", "b"}, Overlay: overlay}
				m := &manifest.Manifest{
					Files:       map[string]string{rel: "sha256:abc"},
					SourceFiles: map[string][]string{rel: {"a", "b"}},
				}
				c := watch.TargetChange{Root: targetRoot, Rel: rel}

				performed, err := writeBackMergedSource(m, c, p, srcs)
				if err != nil {
					t.Fatalf("writeBackMergedSource: %v", err)
				}
				if !performed {
					t.Fatal("expected performed=true")
				}
				if got := readFile(t, filepath.Join(bRoot, rel)); got != edited {
					t.Errorf("winner = %q, want %q", got, edited)
				}
				if got := readFile(t, filepath.Join(aRoot, rel)); got != lower {
					t.Errorf("lower source = %q, want unchanged %q", got, lower)
				}
			})
		}
	}
}

// An edit to a target an older weft wrote as both copies appended must go
// back line by line, or the winner receives the lower copy too.
func TestWriteBackMergedSource_WholeFile_legacyWrappedTarget(t *testing.T) {
	const rel = "skills/x/SKILL.md"
	lower := "---\nname: x\n---\nlower body\n"
	winner := "---\nname: x\n---\nwinner body\n"
	wrappedEdited := "<!-- weft:source:begin name=\"a\" -->\n" + lower +
		"<!-- weft:source:end name=\"a\" -->\n" +
		"<!-- weft:source:begin name=\"b\" -->\n" +
		"---\nname: x\n---\nwinner body EDITED\n" +
		"<!-- weft:source:end name=\"b\" -->\n"

	targetRoot, aRoot, bRoot := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(aRoot, rel), lower)
	writeFile(t, filepath.Join(bRoot, rel), winner)
	writeFile(t, filepath.Join(targetRoot, rel), wrappedEdited)

	srcs := []source.Source{newSource("a", aRoot), newSource("b", bRoot)}
	p := &profile.Profile{Name: "test", Sources: []string{"a", "b"}, Overlay: profile.OverlayMerge}
	m := &manifest.Manifest{
		Files:       map[string]string{rel: "sha256:abc"},
		SourceFiles: map[string][]string{rel: {"a", "b"}},
	}
	c := watch.TargetChange{Root: targetRoot, Rel: rel}

	performed, err := writeBackMergedSource(m, c, p, srcs)
	if err != nil {
		t.Fatalf("writeBackMergedSource: %v", err)
	}
	if !performed {
		t.Fatal("expected performed=true")
	}
	if got, want := readFile(t, filepath.Join(bRoot, rel)), "---\nname: x\n---\nwinner body EDITED\n"; got != want {
		t.Errorf("winner = %q, want %q", got, want)
	}
	if got := readFile(t, filepath.Join(aRoot, rel)); got != lower {
		t.Errorf("lower source = %q, want unchanged %q", got, lower)
	}
}
