package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jophira/weft/internal/merge"
	"github.com/jophira/weft/internal/profile"
)

// A front-matter skill is projected whole under every overlay, so inspect must
// name its winner and never report it as merged.
func TestPrintInspectText_wholeFileNamesWinner(t *testing.T) {
	rel := filepath.FromSlash("skills/x/SKILL.md")
	for _, overlay := range []profile.Overlay{profile.OverlayCascade, profile.OverlayLastWins, profile.OverlayMerge} {
		t.Run(string(overlay), func(t *testing.T) {
			a, b := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(a, rel), "---\nname: x\n---\nfrom a\n")
			writeFile(t, filepath.Join(b, rel), "---\nname: x\n---\nfrom b\n")

			report, err := merge.New(overlay).Inspect([]string{a, b})
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}
			p := &profile.Profile{Name: "dup", Sources: []string{"srcA", "srcB"}, Overlay: overlay}
			out := captureStdout(t, func() {
				printInspectText(report, map[string]string{a: "srcA", b: "srcB"}, p.Sources, p)
			})

			conflicts, _, _ := strings.Cut(out, "Unique")
			if !strings.Contains(out, "Conflicts") {
				t.Fatalf("no Conflicts section:\n%s", out)
			}
			var row string
			for line := range strings.SplitSeq(conflicts, "\n") {
				if strings.Contains(line, rel) {
					row = line
				}
			}
			if row == "" {
				t.Fatalf("%s not listed under Conflicts:\n%s", rel, out)
			}
			// The winner column follows the "srcA, srcB" sources column.
			_, afterSources, ok := strings.Cut(row, "srcA, srcB")
			if !ok {
				t.Fatalf("row does not list both sources: %q", row)
			}
			if !strings.Contains(afterSources, "srcB") {
				t.Errorf("row does not name winner srcB: %q", row)
			}
			if strings.Contains(out, "all (merged)") {
				t.Errorf("whole-file entry reported as merged:\n%s", out)
			}
		})
	}
}

// captureStdout returns what fn writes to os.Stdout. It swaps a global, so use
// it only while no watch-loop goroutine is printing.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	done := make(chan string)
	// The reader drains the pipe concurrently so a large print cannot block on a full buffer.
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}
