package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jophira/weft/internal/config"
	"github.com/jophira/weft/internal/pidlock"
	"github.com/jophira/weft/internal/runstate"
	"github.com/jophira/weft/internal/source"
)

// eventually polls cond until it holds or 20s pass, since fsnotify timing is
// not deterministic.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// captureStdout swaps os.Stdout for a pipe while fn runs. It reassigns a
// global, so it is only safe while no watch-loop goroutine is printing.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	// Drain concurrently so a large write cannot block on a full pipe buffer.
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	fn()
	_ = w.Close()
	return <-out
}

// setTargets gives profile name the claude-code target (createProfile sets none).
func setTargets(t *testing.T, name string) {
	t.Helper()
	pm, err := newProfileManager()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pm.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	p.Targets = []string{"claude-code"}
	if err := pm.Update(*p); err != nil {
		t.Fatal(err)
	}
}

// setSources rewrites the source list of profile name on disk.
func setSources(t *testing.T, name string, sources ...string) {
	t.Helper()
	pm, err := newProfileManager()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pm.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	p.Sources = sources
	if err := pm.Update(*p); err != nil {
		t.Fatal(err)
	}
}

// startLoop activates name, applies it and runs runWatchLoop in the background
// until the test ends.
func startLoop(t *testing.T, cfgDir, name string) {
	t.Helper()
	if err := config.SetActiveProfile(name); err != nil {
		t.Fatal(err)
	}
	p, roots, srcs, err := resolveProfileRoots(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := mergeAndApply(p, roots, srcs, cfgDir, true); err != nil {
		t.Fatal(err)
	}
	lock, err := pidlock.Acquire(filepath.Join(cfgDir, "weft.lock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	// The goroutine lives until cancel; the cleanup waits on done so the loop
	// is gone before withIsolatedConfig resets viper and TempDir is removed.
	go func() {
		defer close(done)
		if err := runWatchLoop(ctx, name, p, roots, srcs, cfgDir); err != nil {
			t.Errorf("runWatchLoop: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = lock.Release()
	})
	eventually(t, "watcher runstate", func() bool {
		rs, _ := runstate.Read(cfgDir)
		return rs != nil
	})
}

// servingP builds profile p over sources x and y, starts the loop on it and
// returns the base dir, the config dir and the claude-code target file.
func servingP(t *testing.T) (base, cfgDir, target string) {
	t.Helper()
	base = withIsolatedConfig(t)
	cfgDir = configDir()
	addSource(t, base, "x", 0, map[string]string{"CLAUDE.md": "# x\nx-rule\n"})
	addSource(t, base, "y", 0, map[string]string{"CLAUDE.md": "# y\ny-rule\n"})
	createProfile(t, "p", "x", "y")
	setTargets(t, "p")
	target = filepath.Join(base, ".claude", "CLAUDE.md")
	startLoop(t, cfgDir, "p")
	got := loadedInstructions(target)
	if !strings.Contains(got, "x-rule") || !strings.Contains(got, "y-rule") {
		t.Fatalf("initial apply missing a source:\n%s", got)
	}
	return base, cfgDir, target
}

// loadedInstructions returns the target CLAUDE.md with every @-imported file
// inlined, which is what the harness actually loads. Imports are read through
// an os.Root at the test base (HOME and config dir), so a path outside it reads
// as empty, as does an import an apply has dropped.
func loadedInstructions(target string) string {
	data, err := os.ReadFile(target)
	if err != nil {
		return ""
	}
	base := filepath.Dir(filepath.Dir(target)) // <base>/.claude/CLAUDE.md
	root, err := os.OpenRoot(base)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	var b strings.Builder
	for _, line := range strings.Split(string(data), "\n") {
		b.WriteString(line + "\n")
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "@")
		if !ok {
			continue
		}
		if rel, relErr := filepath.Rel(base, path); relErr == nil {
			imported, _ := root.ReadFile(rel)
			b.Write(imported)
		}
	}
	return b.String()
}

func readRunState(t *testing.T, cfgDir string) *runstate.RunState {
	t.Helper()
	rs, err := runstate.Read(cfgDir)
	if err != nil || rs == nil {
		t.Fatalf("runstate.Read = %+v, %v", rs, err)
	}
	return rs
}

func TestHandoff_SameProfile_DroppedSource(t *testing.T) {
	_, cfgDir, target := servingP(t)
	setSources(t, "p", "x")

	if err := handOffToRunningWatcher(cfgDir, "p"); err != nil {
		t.Fatalf("handoff: %v", err)
	}

	got := loadedInstructions(target)
	if strings.Contains(got, "y-rule") {
		t.Errorf("dropped source y still applied:\n%s", got)
	}
	if !strings.Contains(got, "x-rule") {
		t.Errorf("source x lost:\n%s", got)
	}
	if rs := readRunState(t, cfgDir); rs.HandoffError != "" {
		t.Errorf("HandoffError = %q, want empty", rs.HandoffError)
	}
}

func TestHandoff_SameProfile_AddedSourceIsWatched(t *testing.T) {
	base, cfgDir, target := servingP(t)
	addSource(t, base, "z", 0, map[string]string{"CLAUDE.md": "# z\nz-one\n"})
	setSources(t, "p", "x", "y", "z")

	if err := handOffToRunningWatcher(cfgDir, "p"); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if got := loadedInstructions(target); !strings.Contains(got, "z-one") {
		t.Fatalf("added source z not applied:\n%s", got)
	}

	writeFileT(t, filepath.Join(base, "srcs", "z", "CLAUDE.md"), "# z\nz-two\n")
	eventually(t, "z-two in the target", func() bool {
		return strings.Contains(loadedInstructions(target), "z-two")
	})
}

func TestHandoff_Unconfirmed_ExitsNonZero(t *testing.T) {
	base := withIsolatedConfig(t)
	cfgDir := configDir()
	addSource(t, base, "x", 0, map[string]string{"CLAUDE.md": "x-rule\n"})
	createProfile(t, "p", "x")
	if err := runstate.Write(cfgDir, runstate.RunState{PID: os.Getpid(), Profile: "p", StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	saved := handoffTimeout
	handoffTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handoffTimeout = saved })

	var err error
	out := captureStdout(t, func() { err = handOffToRunningWatcher(cfgDir, "p") })

	if err == nil || !strings.Contains(err.Error(), "--no-watch") {
		t.Errorf("err = %v, want a timeout naming --no-watch", err)
	}
	if strings.Contains(out, "re-applied") {
		t.Errorf("stdout claims success:\n%s", out)
	}
}

// A watcher that holds the lock but has not yet written runstate is starting,
// so the handoff waits for it until the timeout.
func TestHandoff_StartingWatcher_WaitsForTimeout(t *testing.T) {
	base := withIsolatedConfig(t)
	cfgDir := configDir()
	addSource(t, base, "x", 0, map[string]string{"CLAUDE.md": "x-rule\n"})
	createProfile(t, "p", "x")
	lock, err := pidlock.Acquire(filepath.Join(cfgDir, "weft.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	saved := handoffTimeout
	handoffTimeout = 300 * time.Millisecond
	t.Cleanup(func() { handoffTimeout = saved })

	err = handOffToRunningWatcher(cfgDir, "p")

	if err == nil || !strings.Contains(err.Error(), "not confirmed") {
		t.Errorf("err = %v, want the unconfirmed-handoff timeout", err)
	}
}

func TestHandoff_OtherProfile_Swaps(t *testing.T) {
	base, cfgDir, target := servingP(t)
	addSource(t, base, "w", 0, map[string]string{"CLAUDE.md": "# w\nq-rule\n"})
	createProfile(t, "q", "w")
	setTargets(t, "q")
	startedAt := readRunState(t, cfgDir).StartedAt

	if err := handOffToRunningWatcher(cfgDir, "q"); err != nil {
		t.Fatalf("handoff: %v", err)
	}

	rs := readRunState(t, cfgDir)
	if rs.Profile != "q" {
		t.Errorf("Profile = %q, want q", rs.Profile)
	}
	if !rs.StartedAt.Equal(startedAt) {
		t.Errorf("StartedAt = %v, want %v (uptime reset by the swap)", rs.StartedAt, startedAt)
	}
	if got := loadedInstructions(target); !strings.Contains(got, "q-rule") {
		t.Errorf("profile q not applied:\n%s", got)
	}
}

func TestHandoff_ApplyFails_ReportsAndKeepsProfile(t *testing.T) {
	t.Run("apply", func(t *testing.T) {
		base, cfgDir, _ := servingP(t)
		notADir := filepath.Join(base, "notadir")
		writeFileT(t, notADir, "x")
		reg, err := newRegistry()
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Add(source.Source{Name: "bad-src", Root: notADir, Structure: source.DefaultStructure()}); err != nil {
			t.Fatal(err)
		}
		createProfile(t, "bad", "bad-src")
		setTargets(t, "bad")

		err = handOffToRunningWatcher(cfgDir, "bad")

		if err == nil || !strings.Contains(err.Error(), "could not apply") {
			t.Errorf("err = %v, want the watcher's apply failure", err)
		}
		if rs := readRunState(t, cfgDir); rs.Profile != "p" {
			t.Errorf("Profile = %q, want p", rs.Profile)
		}
	})

	t.Run("resolve", func(t *testing.T) {
		_, cfgDir, _ := servingP(t)
		requested := time.Now()
		if err := config.SetActiveProfile("missing"); err != nil {
			t.Fatal(err)
		}

		var rs *runstate.RunState
		eventually(t, "handoff stamp", func() bool {
			rs, _ = runstate.Read(cfgDir)
			return rs != nil && rs.HandoffAt.After(requested)
		})

		if rs.HandoffProfile != "missing" || rs.HandoffError == "" || rs.Profile != "p" {
			t.Errorf("runstate = %+v, want a failed stamp for missing while serving p", rs)
		}
	})
}
