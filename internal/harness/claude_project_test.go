package harness

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestClaudeProjectSpec_userSettingsHonourClaudeConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	got := (&ClaudeCode{}).ProjectSpec().UserSettings
	want := []string{filepath.Join(dir, "settings.json")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UserSettings = %v, want %v", got, want)
	}
}

func TestClaudeProjectSpec_userSettingsIgnoreClaudeConfigDirWhenIsolated(t *testing.T) {
	home := t.TempDir()
	withHarnessHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	got := (&ClaudeCode{}).ProjectSpec().UserSettings
	want := []string{filepath.Join(home, ".claude", "settings.json")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UserSettings = %v, want %v", got, want)
	}
}
