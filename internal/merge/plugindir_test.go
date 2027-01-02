package merge_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/jophira/weft/internal/merge"
	"github.com/jophira/weft/internal/profile"
)

func TestIsPluginDir(t *testing.T) {
	cases := map[string]bool{
		"skills/mill/.claude-plugin":          true,
		"/src/skills/mill/.claude-plugin":     true,
		".claude-plugin":                      false,
		"skills/.claude-plugin":               false,
		"skills/mill/skills/.claude-plugin":   false,
		"skills/mill/skills/x/.claude-plugin": true, // a namespace's own skills/ has the same shape
		"agents/mill/.claude-plugin":          false,
		"skills/mill/.git":                    false,
		"skills/mill":                         false,
	}
	for path, want := range cases {
		if got := merge.IsPluginDir(filepath.FromSlash(path)); got != want {
			t.Errorf("IsPluginDir(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestMergeRoots_deliversPluginDirAndNoOtherHiddenFile(t *testing.T) {
	a, b, out := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, a, "skills/mill/.claude-plugin/plugin.json", `{"name":"mill"}`)
	writeFile(t, a, "skills/mill/skills/land/SKILL.md", "land")
	writeFile(t, b, "skills/mill/skills/millwright/SKILL.md", "millwright")
	for _, hidden := range []string{
		".claude-plugin/plugin.json",
		"agents/mill/.claude-plugin/plugin.json",
		"skills/.DS_Store",
		"skills/mill/.DS_Store",
		"skills/mill/.git/config",
		"skills/mill/.claude-plugin/.DS_Store",
		"skills/mill/.claude-plugin/.git/config",
	} {
		writeFile(t, a, hidden, "hidden")
	}

	got, _, err := merge.New(profile.OverlayCascade).MergeRoots(namedAB(a, b), out)
	if err != nil {
		t.Fatalf("MergeRoots: %v", err)
	}
	want := []string{
		filepath.FromSlash("skills/mill/.claude-plugin/plugin.json"),
		filepath.FromSlash("skills/mill/skills/land/SKILL.md"),
		filepath.FromSlash("skills/mill/skills/millwright/SKILL.md"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("staged = %v, want %v", got, want)
	}
}
