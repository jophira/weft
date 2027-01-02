package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jophira/weft/internal/locate"
	"github.com/jophira/weft/internal/profile"
	"github.com/jophira/weft/internal/source"
)

func TestSourceRelocate_movesContentAndRepointsRegistry(t *testing.T) {
	// Under isolation, HOME and weft_home both resolve to base, and the sources
	// dir sits at base/sources.
	base := withIsolatedConfig(t)
	reg, err := newRegistry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	ext := filepath.Join(base, "external", "mysrc")
	writeFileT(t, filepath.Join(ext, "CLAUDE.md"), "rules")
	if err := reg.Add(source.Source{Name: "mysrc", Root: ext}); err != nil {
		t.Fatalf("add: %v", err)
	}

	runCmd(t, sourceRelocateCmd, []string{"mysrc"})

	dst := filepath.Join(base, "sources", "mysrc")
	if got, _ := os.ReadFile(filepath.Join(dst, "CLAUDE.md")); string(got) != "rules" {
		t.Errorf("content not moved to %s: %q", dst, got)
	}
	// Bridge at old path still resolves.
	if got, _ := os.ReadFile(filepath.Join(ext, "CLAUDE.md")); string(got) != "rules" {
		t.Errorf("bridge symlink does not resolve old path")
	}
	// Registry now points at the new root.
	s, err := reg.Get("mysrc")
	if err != nil {
		t.Fatalf("get after relocate: %v", err)
	}
	if locate.ExpandHome(s.Root) != dst {
		t.Errorf("registry root = %q, want %q", locate.ExpandHome(s.Root), dst)
	}

	// Idempotent: second relocate is a no-op.
	out := runCmd(t, sourceRelocateCmd, []string{"mysrc"})
	if !strings.Contains(out, "same path") && !strings.Contains(out, "already migrated") {
		t.Errorf("second relocate not idempotent:\n%s", out)
	}
}

func TestSourceRename_updatesRegistryAndProfiles(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	if err := reg.Add(source.Source{Name: "oldname", Root: t.TempDir()}); err != nil {
		t.Fatalf("add: %v", err)
	}
	pm, _ := newProfileManager()
	if err := pm.Create(profile.Profile{
		Name:      "p1",
		Sources:   []string{"oldname"},
		Overlay:   profile.OverlayCascade,
		WriteBack: profile.WriteBack{Default: "oldname"},
	}); err != nil {
		t.Fatalf("create profile: %v", err)
	}

	out := runCmd(t, sourceRenameCmd, []string{"oldname", "newname"})
	if !strings.Contains(out, "updated profile \"p1\"") {
		t.Errorf("rename did not report profile update:\n%s", out)
	}

	if _, err := reg.Get("oldname"); err == nil {
		t.Error("old source name still registered after rename")
	}
	if _, err := reg.Get("newname"); err != nil {
		t.Errorf("new source name not registered: %v", err)
	}
	p, err := pm.Get("p1")
	if err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if len(p.Sources) != 1 || p.Sources[0] != "newname" {
		t.Errorf("profile sources not rewritten: %v", p.Sources)
	}
	if p.WriteBack.Default != "newname" {
		t.Errorf("write-back default not rewritten: %q", p.WriteBack.Default)
	}
}

func TestSourceRename_refusesExistingTarget(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "a", Root: t.TempDir()})
	_ = reg.Add(source.Source{Name: "b", Root: t.TempDir()})
	holder := newHolderCmd()
	if err := sourceRenameCmd.RunE(holder, []string{"a", "b"}); err == nil {
		t.Fatal("expected error renaming onto an existing source name")
	}
	// 'a' must still exist (no destructive half-rename).
	if _, err := reg.Get("a"); err != nil {
		t.Errorf("source 'a' lost after failed rename: %v", err)
	}
}

func TestReportProfileIntegrity_flagsDanglingReference(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "real", Root: t.TempDir()})
	pm, _ := newProfileManager()
	_ = pm.Create(profile.Profile{Name: "broken", Sources: []string{"ghost"}, Overlay: profile.OverlayCascade})

	var sb strings.Builder
	reportProfileIntegrity(&sb)
	got := sb.String()
	if !strings.Contains(got, `profile "broken" references unregistered source "ghost"`) {
		t.Errorf("integrity check missed dangling reference:\n%s", got)
	}
	if !strings.Contains(got, "weft source rename") {
		t.Errorf("integrity check did not offer the fix:\n%s", got)
	}
}

func TestSourceRemove_dropsNameFromProfiles(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "x", Root: t.TempDir()})
	_ = reg.Add(source.Source{Name: "y", Root: t.TempDir()})
	pm, _ := newProfileManager()
	if err := pm.Create(profile.Profile{
		Name:    "p1",
		Sources: []string{"x", "y"},
		Overlay: profile.OverlayCascade,
		WriteBack: profile.WriteBack{
			Default:   "x",
			Overrides: map[string]string{"CLAUDE.md": "x"},
		},
	}); err != nil {
		t.Fatalf("create profile: %v", err)
	}

	out := runCmd(t, sourceRemoveCmd, []string{"x"})
	if !strings.Contains(out, `updated profile "p1"`) {
		t.Errorf("remove did not report profile update:\n%s", out)
	}
	if _, err := reg.Get("x"); err == nil {
		t.Error("source x still registered after remove")
	}
	p, err := pm.Get("p1")
	if err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if len(p.Sources) != 1 || p.Sources[0] != "y" {
		t.Errorf("profile sources not rewritten: %v", p.Sources)
	}
	if p.WriteBack.Default != "" {
		t.Errorf("write-back default = %q, want empty", p.WriteBack.Default)
	}
	if _, ok := p.WriteBack.Overrides["CLAUDE.md"]; ok {
		t.Errorf("override for removed source kept: %v", p.WriteBack.Overrides)
	}

	var sb strings.Builder
	reportProfileIntegrity(&sb)
	if sb.Len() != 0 {
		t.Errorf("integrity check reports problems after remove:\n%s", sb.String())
	}
}

func TestSourceRemove_refusesWhenProfileWouldBeEmpty(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "x", Root: t.TempDir()})
	pm, _ := newProfileManager()
	if err := pm.Create(profile.Profile{Name: "p1", Sources: []string{"x"}, Overlay: profile.OverlayCascade}); err != nil {
		t.Fatalf("create profile: %v", err)
	}

	err := sourceRemoveCmd.RunE(newHolderCmd(), []string{"x"})
	if err == nil {
		t.Fatal("expected error removing the only source of a profile")
	}
	if !strings.Contains(err.Error(), "p1") {
		t.Errorf("error does not name the profile: %v", err)
	}
	if _, err := reg.Get("x"); err != nil {
		t.Errorf("source x deregistered by a refused remove: %v", err)
	}
	p, _ := pm.Get("p1")
	if len(p.Sources) != 1 || p.Sources[0] != "x" {
		t.Errorf("profile changed by a refused remove: %v", p.Sources)
	}
}

func TestSourceRemove_alreadyEmptyProfileDoesNotBlock(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "x", Root: t.TempDir()})
	_ = reg.Add(source.Source{Name: "y", Root: t.TempDir()})
	pm, _ := newProfileManager()
	if err := pm.Create(profile.Profile{Name: "p0", Sources: []string{"y"}, Overlay: profile.OverlayCascade}); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	// Update skips validation, which is how a hand-edited empty profile arises.
	p0, _ := pm.Get("p0")
	p0.Sources = nil
	p0.WriteBack = profile.WriteBack{Default: "x"}
	if err := pm.Update(*p0); err != nil {
		t.Fatalf("update profile: %v", err)
	}

	runCmd(t, sourceRemoveCmd, []string{"x"})

	if _, err := reg.Get("x"); err == nil {
		t.Error("source x still registered")
	}
	got, _ := pm.Get("p0")
	if got.WriteBack.Default != "" {
		t.Errorf("write_back.default = %q, want empty", got.WriteBack.Default)
	}
}

func TestSourceRemove_reapplyResolvesFreshSources(t *testing.T) {
	withIsolatedConfig(t)
	cfgDir := t.TempDir()
	xRoot, yRoot := t.TempDir(), t.TempDir()
	writeFileT(t, filepath.Join(xRoot, "CLAUDE.md"), "# x rules\n")
	writeFileT(t, filepath.Join(yRoot, "CLAUDE.md"), "# y rules\n")
	reg, _ := newRegistry()
	ds := source.DefaultStructure()
	_ = reg.Add(source.Source{Name: "x", Root: xRoot, Structure: ds})
	_ = reg.Add(source.Source{Name: "y", Root: yRoot, Structure: ds})
	pm, _ := newProfileManager()
	if err := pm.Create(profile.Profile{
		Name:    "p1",
		Sources: []string{"x", "y"},
		Overlay: profile.OverlayCascade,
		Targets: []string{"claude-code"},
	}); err != nil {
		t.Fatalf("create profile: %v", err)
	}

	runCmd(t, sourceRemoveCmd, []string{"x"})
	xFile := filepath.Join(xRoot, "CLAUDE.md")
	if err := os.Remove(xFile); err != nil {
		t.Fatal(err)
	}

	_, _, srcs, err := reapplyFromDisk("p1", cfgDir)
	if err != nil {
		t.Fatalf("reapplyFromDisk: %v", err)
	}
	for _, s := range srcs {
		if s.Name == "x" {
			t.Errorf("reapply still uses removed source x: %v", srcs)
		}
	}
	if _, err := os.Stat(xFile); !os.IsNotExist(err) {
		t.Errorf("reapply scaffolded CLAUDE.md in removed source root (stat err %v)", err)
	}
}

func TestSourceRename_dedupesExistingTarget(t *testing.T) {
	withIsolatedConfig(t)
	reg, _ := newRegistry()
	_ = reg.Add(source.Source{Name: "work-tech", Root: t.TempDir()})
	_ = reg.Add(source.Source{Name: "pers-tech", Root: t.TempDir()})
	pm, _ := newProfileManager()
	// "pers" is listed but unregistered, the only state in which rename can meet it.
	if err := pm.Create(profile.Profile{
		Name:    "p1",
		Sources: []string{"work-tech", "pers-tech", "pers"},
		Overlay: profile.OverlayCascade,
		WriteBack: profile.WriteBack{
			Default:   "work-tech",
			Overrides: map[string]string{"CLAUDE.md": "pers-tech", "AGENTS.md": "pers"},
		},
	}); err != nil {
		t.Fatalf("create profile: %v", err)
	}

	runCmd(t, sourceRenameCmd, []string{"pers-tech", "pers"})

	p, err := pm.Get("p1")
	if err != nil {
		t.Fatalf("get profile: %v", err)
	}
	if got := strings.Join(p.Sources, ","); got != "work-tech,pers" {
		t.Errorf("sources = %v, want [work-tech pers]", p.Sources)
	}
	for k, v := range p.WriteBack.Overrides {
		if v != "pers" {
			t.Errorf("override %s = %q, want pers", k, v)
		}
	}
}
