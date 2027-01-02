//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// Two sources fill one skills namespace, and dropping it from the sources
// takes it out of Claude Code again.
func TestSkillsNamespaceE2E(t *testing.T) {
	home := t.TempDir()
	mustMkdirAll(t, filepath.Join(home, ".claude"))
	core, pers := filepath.Join(t.TempDir(), "core"), filepath.Join(t.TempDir(), "pers")

	const manifest = `{"name":"mill"}`
	srcPlugin := filepath.Join(core, "skills", "mill", ".claude-plugin", "plugin.json")
	writeFile(t, filepath.Join(core, "CLAUDE.md"), "# core\n")
	writeFile(t, srcPlugin, manifest)
	writeFile(t, filepath.Join(core, "skills", "mill", ".DS_Store"), "junk")
	writeFile(t, filepath.Join(core, "skills", "mill", "skills", "land", "SKILL.md"), "---\nname: land\n---\nland\n")
	writeFile(t, filepath.Join(pers, "CLAUDE.md"), "# pers\n")
	writeFile(t, filepath.Join(pers, "skills", "mill", "skills", "millwright", "SKILL.md"), "---\nname: millwright\n---\nmillwright\n")

	runWeft(t, home, "source", "add", "core", core)
	runWeft(t, home, "source", "add", "pers", pers)
	runWeft(t, home, "profile", "create", "both", "--sources", "core,pers", "--target", "claude-code")
	runWeft(t, home, "profile", "use", "both", "--no-watch")

	mill := filepath.Join(home, ".claude", "skills", "mill")
	if got := readFile(t, filepath.Join(mill, ".claude-plugin", "plugin.json")); got != manifest {
		t.Errorf("plugin.json = %q, want %q", got, manifest)
	}
	mustContain(t, "core's skill", readFile(t, filepath.Join(mill, "skills", "land", "SKILL.md")), "land")
	mustContain(t, "pers's skill", readFile(t, filepath.Join(mill, "skills", "millwright", "SKILL.md")), "millwright")
	if _, err := os.Stat(filepath.Join(mill, ".DS_Store")); !os.IsNotExist(err) {
		t.Errorf(".DS_Store reached the target (stat err = %v)", err)
	}

	for _, root := range []string{core, pers} {
		if err := os.RemoveAll(filepath.Join(root, "skills", "mill")); err != nil {
			t.Fatal(err)
		}
	}
	runWeft(t, home, "profile", "use", "both", "--no-watch")
	if _, err := os.Stat(mill); !os.IsNotExist(err) {
		t.Errorf("%s is still there after the sources dropped it (stat err = %v)", mill, err)
	}
}
