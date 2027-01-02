package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/jophira/weft/internal/advice"
	"github.com/jophira/weft/internal/anchor"
	"github.com/jophira/weft/internal/collect"
	"github.com/jophira/weft/internal/config"
	"github.com/jophira/weft/internal/diff"
	"github.com/jophira/weft/internal/harness"
	"github.com/jophira/weft/internal/locate"
	"github.com/jophira/weft/internal/manifest"
	"github.com/jophira/weft/internal/merge"
	"github.com/jophira/weft/internal/pidlock"
	"github.com/jophira/weft/internal/profile"
	"github.com/jophira/weft/internal/rules"
	"github.com/jophira/weft/internal/runstate"
	"github.com/jophira/weft/internal/source"
	"github.com/jophira/weft/internal/validate"
	"github.com/jophira/weft/internal/watch"
)

// newProfileManager builds a FileManager using the configured profiles directory.
func newProfileManager() (*profile.FileManager, error) {
	dir := viper.GetString("profiles_dir")
	if dir == "" {
		cfg, err := config.Defaults()
		if err != nil {
			return nil, err
		}
		dir = cfg.ProfilesDir
	}
	return profile.NewFileManager(dir), nil
}

// managedFilter returns a merge.Filter that restricts merging to the union of
// managed paths across all sources: CLAUDE.md + each Structure subdirectory.
func managedFilter(sources []source.Source) merge.Filter {
	// Build the set of managed root-relative prefixes.
	prefixes := []string{"CLAUDE.md", harness.MCPFileName}
	seen := map[string]bool{"CLAUDE.md": true, harness.MCPFileName: true}
	for _, s := range sources {
		for _, d := range s.Structure.ManagedDirs() {
			if !seen[d] {
				prefixes = append(prefixes, d)
				seen[d] = true
			}
		}
	}
	return func(rel string) bool {
		// Normalise to forward slashes so the filter matches regardless of the
		// OS-native separator carried by the rel path (Windows uses "\").
		rel = filepath.ToSlash(rel)
		for _, p := range prefixes {
			p = filepath.ToSlash(p)
			if rel == p || strings.HasPrefix(rel, p+"/") {
				return true
			}
		}
		return false
	}
}

// buildAssembler returns a merge.Assembler that collects instruction files for
// each root using the InstructionGlob configured in the corresponding source.
// Managed subdirectory files (commands, agents, etc.) are always excluded so
// they are never assembled into the instruction content.
func buildAssembler(roots []string, srcs []source.Source) merge.Assembler {
	type entry struct {
		glob     string
		excludes []string
	}
	byRoot := make(map[string]entry, len(roots))
	for i, root := range roots {
		s := srcs[i]
		glob := s.Structure.InstructionGlob
		if glob == "" {
			glob = source.DefaultStructure().InstructionGlob
		}
		byRoot[root] = entry{glob: glob, excludes: s.Structure.InstructionExcludes()}
	}
	return func(root string) ([]byte, error) {
		e := byRoot[root]
		return collect.Collect(root, e.glob, e.excludes...)
	}
}

// resolveProfileRoots loads a profile by name, expands every source root, and
// verifies each root exists on disk. Returns the profile, expanded root paths,
// and the corresponding Source values in the same order.
func resolveProfileRoots(name string) (*profile.Profile, []string, []source.Source, error) {
	pm, err := newProfileManager()
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := pm.Get(name)
	if err != nil {
		return nil, nil, nil, err
	}
	reg, err := newRegistry()
	if err != nil {
		return nil, nil, nil, err
	}
	var roots []string
	var srcs []source.Source
	for _, srcName := range p.Sources {
		s, err := reg.Get(srcName)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("source %q referenced by profile not found: %w", srcName, err)
		}
		expanded := locate.ExpandHome(s.Root)
		if _, err := os.Stat(expanded); err != nil {
			return nil, nil, nil, fmt.Errorf(
				"source %q root %s does not exist — clone or create it first",
				s.Name, s.Root,
			)
		}
		s.Root = expanded
		srcs = append(srcs, *s)
	}

	// Order by priority: higher priority is emitted later so it wins on conflict
	// under the cascade/last-wins overlay. Stable, so sources sharing a priority
	// keep the profile's source order (the all-zero default is unchanged).
	source.SortByPriority(srcs)
	roots = make([]string, len(srcs))
	for i := range srcs {
		roots[i] = srcs[i].Root
	}
	return p, roots, srcs, nil
}

// stageProfile merges the profile's sources into outputDir. Returns the sorted
// list of written paths, an attribution map (rel -> contributing root indices)
// for files assembled from more than one root, and per-source instruction byte
// counts captured from the assembler (so callers avoid a second collect walk).
func stageProfile(p *profile.Profile, roots []string, srcs []source.Source, outputDir string) ([]string, map[string][]int, []sourceContrib, error) {
	if err := os.RemoveAll(outputDir); err != nil {
		return nil, nil, nil, fmt.Errorf("clearing output dir: %w", err)
	}

	// Build the assembler once and capture per-root byte counts while we run it.
	// This avoids a second collect.Collect walk inside computeProvenance later.
	// (cf. Java: we memoize by wrapping the function, not by a separate cache map)
	contribs := make([]sourceContrib, len(roots))
	rootIdx := make(map[string]int, len(roots))
	for i, r := range roots {
		contribs[i].name = srcs[i].Name
		rootIdx[r] = i
	}
	rawAssembler := buildAssembler(roots, srcs)
	capturingAssembler := func(root string) ([]byte, error) {
		data, err := rawAssembler(root)
		if err != nil {
			return nil, err
		}
		if i, ok := rootIdx[root]; ok {
			contribs[i].bytes = len(data)
		}
		return data, nil
	}

	written, attr, err := merge.New(p.Overlay).
		WithFilter(managedFilter(srcs)).
		WithAssembler(capturingAssembler).
		WithTransform(anchorTransform(srcs)).
		WithSkipLogger(func(rel string) {
			// harness/<name>/ holds per-harness files projected out-of-band
			// (settings.json); they are deliberately not staged.
			if strings.HasPrefix(filepath.ToSlash(rel), "harness/") {
				return
			}
			slog.Debug("source file not synced — not in a managed directory",
				"file", rel,
				"hint", "configure project_dir_names in source structure, or move to a managed dir (commands/, skills/, etc.)")
			// One hint however many files were skipped: the bus keeps a single
			// entry per code, and naming the first is enough to find the rest at
			// debug level.
			advice.Add(advice.Advice{
				Code:     advice.CodeSourceNotSynced,
				Severity: advice.Info,
				Message:  fmt.Sprintf("source file not projected, it is outside every managed directory: %s", rel),
				Fix:      "move it under commands/, agents/, skills/, or add its directory to project_dir_names; run with --log-level debug to list them all",
			})
		}).
		MergeRoots(namedRoots(roots, srcs), outputDir)
	return written, attr, contribs, err
}

// sourceRootMap maps each source name to its (expanded) root path, for
// resolving {{weft.source:NAME}} anchors.
func sourceRootMap(srcs []source.Source) map[string]string {
	m := make(map[string]string, len(srcs))
	for _, s := range srcs {
		m[s.Name] = s.Root
	}
	return m
}

// anchorTransform returns a merge transform that expands weft path anchors in
// each file, keyed by the owning source root (see package anchor).
func anchorTransform(srcs []source.Source) func(root string, data []byte) []byte {
	byName := sourceRootMap(srcs)
	home, docs := globalAnchors()
	return func(root string, data []byte) []byte {
		return anchor.Expand(data, anchor.Anchors{Root: root, Home: home, Docs: docs, ByName: byName})
	}
}

// settingsSources reads each source's harness/<name>/settings.json, in profile
// order, expanding path anchors. A source without the file contributes nothing.
// Any other read error stops the apply: skipping the source would read as the
// source having dropped its keys, and they would be removed from the live file.
func settingsSources(roots []string, srcs []source.Source, harnessName string) ([]harness.SettingsSource, error) {
	// Anchors land inside JSON strings, so each path is JSON-escaped first: a
	// Windows path's backslashes would otherwise make the document unparseable.
	byName := sourceRootMap(srcs)
	for name, root := range byName {
		byName[name] = jsonEscape(root)
	}
	home, docs := globalAnchors()
	var out []harness.SettingsSource
	for i, root := range roots {
		path := harness.SettingsSourcePath(root, harnessName)
		data, err := os.ReadFile(path) //nolint:gosec // path is under a registered source root
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		anchors := anchor.Anchors{
			Root: jsonEscape(root), Home: jsonEscape(home), Docs: jsonEscape(docs), ByName: byName,
		}
		data = anchor.Expand(data, anchors)
		out = append(out, harness.SettingsSource{Name: srcs[i].Name, Path: path, Data: data, Anchors: anchors})
	}
	return out, nil
}

// jsonEscape returns s as it must appear between the quotes of a JSON string.
func jsonEscape(s string) string {
	b, _ := json.Marshal(s) //nolint:errchkjson // marshalling a string cannot fail
	return string(b[1 : len(b)-1])
}

// namedRoots pairs each root path with the corresponding source name so the
// merger can generate attribution markers in multi-source merged files.
func namedRoots(roots []string, srcs []source.Source) []merge.NamedRoot {
	nr := make([]merge.NamedRoot, len(roots))
	for i, root := range roots {
		nr[i] = merge.NamedRoot{Name: srcs[i].Name, Path: root}
	}
	return nr
}

// sourceAttribution converts root-index attribution from stageProfile into
// source-name attribution suitable for storing in the manifest.
func sourceAttribution(attribution map[string][]int, srcs []source.Source) map[string][]string {
	if len(attribution) == 0 {
		return nil
	}
	result := make(map[string][]string, len(attribution))
	for rel, indices := range attribution {
		names := make([]string, len(indices))
		for i, idx := range indices {
			names[i] = srcs[idx].Name
		}
		result[rel] = names
	}
	return result
}

// parseSources splits a comma-separated source list and trims whitespace.
func parseSources(raw string) []string {
	var names []string
	for s := range strings.SplitSeq(raw, ",") {
		if name := strings.TrimSpace(s); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// activeProfileName returns the currently active profile name from config.
func activeProfileName() string {
	return viper.GetString("active_profile")
}

// ── Flags ─────────────────────────────────────────────────────────────────────

var (
	profileSources string
	profileOverlay string
	profileTargets []string
	profileNoWatch bool
	inspectFormat  string
)

// sourceContrib describes one source's byte contribution to the merged CLAUDE.md.
type sourceContrib struct {
	name  string
	bytes int
}

// fmtBytes formats a byte count as "X B" or "X.Y KB".
func fmtBytes(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024)
}

// printQualityReport reads the staged CLAUDE.md, prints a provenance line, and
// raises any size or duplicate-block warnings. contribs is the per-source byte
// count already captured during staging — no second collect walk is needed.
//
// quiet suppresses the provenance line only. The warnings always run, because
// an instruction file crossing the size threshold during a watch re-apply is
// exactly when the user most needs to hear about it, and the advice bus handles
// the repetition that the quiet flag used to prevent.
func printQualityReport(stagedDir string, p *profile.Profile, contribs []sourceContrib, quiet bool) {
	content, err := os.ReadFile(filepath.Join(stagedDir, "CLAUDE.md"))
	if err != nil {
		return // no instruction file; nothing to report
	}
	checkInstructionQuality(content)
	if quiet {
		return
	}

	if p.Overlay == profile.OverlayMerge && len(contribs) > 1 {
		parts := make([]string, len(contribs))
		for i, c := range contribs {
			parts[i] = fmt.Sprintf("%s: %s", c.name, fmtBytes(c.bytes))
		}
		fmt.Printf("  CLAUDE.md: %s  (%s)\n", fmtBytes(len(content)), strings.Join(parts, ", "))
	} else {
		var winner string
		for i := len(contribs) - 1; i >= 0; i-- {
			if contribs[i].bytes > 0 {
				winner = contribs[i].name
				break
			}
		}
		if winner != "" {
			fmt.Printf("  CLAUDE.md: %s  (from: %s)\n", fmtBytes(len(content)), winner)
		} else {
			fmt.Printf("  CLAUDE.md: %s\n", fmtBytes(len(content)))
		}
	}
}

// checkInstructionQuality raises the size and duplicate-block hints for the
// assembled instruction file.
func checkInstructionQuality(content []byte) {
	warnKB := viper.GetInt("warn_instruction_size_kb")
	if warnKB <= 0 {
		warnKB = validate.DefaultWarnSizeKB
	}
	r := validate.Instruction(content, warnKB)
	if r.SizeWarning {
		advice.Add(advice.Advice{
			Code:     advice.CodeInstructionSize,
			Severity: advice.Warn,
			Message: fmt.Sprintf("CLAUDE.md is %s, long instruction files may reduce model compliance",
				fmtBytes(len(content))),
			Fix: "raise the threshold with: weft config set warn-size <KB>",
		})
	}
	// Reported as one hint rather than one per block. The bus keeps a single
	// entry per code, and a wall of near-identical lines was never the useful
	// part: the count says how bad it is, the first example says where to look.
	if n := len(r.DuplicateBlocks); n > 0 {
		advice.Add(advice.Advice{
			Code:     advice.CodeDuplicateBlock,
			Severity: advice.Warn,
			Message:  fmt.Sprintf("%d duplicate block(s) in CLAUDE.md, first: %q", n, r.DuplicateBlocks[0]),
			Fix:      "run 'weft profile diff' to see which sources overlap",
		})
	}
}

// mergeAndApply runs the merge+apply pipeline for a resolved profile.
// quiet suppresses informational output (used during watch re-applies).
// mergeAndApply times and logs one apply, delegating the work to applyProfile.
//
// The wrapper exists so the timing and the outcome are recorded on every return
// path without applyProfile's dozen returns each having to remember to. Until
// now an apply left no trace at all, so "why did my rules change at 14:03" had
// no answer.
func mergeAndApply(p *profile.Profile, roots []string, srcs []source.Source, cfgDir string, quiet bool) error {
	started := time.Now()
	slog.Info("apply.start",
		slog.String("profile", p.Name),
		slog.Int("sources", len(roots)),
		slog.String("overlay", string(p.Overlay)),
		slog.Bool("quiet", quiet),
	)

	err := applyProfile(p, roots, srcs, cfgDir, quiet)

	attrs := []any{
		slog.String("profile", p.Name),
		slog.Duration("duration", time.Since(started)),
		slog.Bool("ok", err == nil),
	}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	slog.Info("apply.done", attrs...)
	return err
}

func applyProfile(p *profile.Profile, roots []string, srcs []source.Source, cfgDir string, quiet bool) error {
	stagedDir := filepath.Join(cfgDir, "staged", p.Name)

	if !quiet {
		fmt.Printf("Merging %d source(s) [%s] with strategy %q...\n",
			len(roots), strings.Join(p.Sources, ", "), p.Overlay)
	}

	// Scaffold a CLAUDE.md in any flat-mode source that lacks one so the source
	// always contributes a (possibly empty) instruction file to the layered output.
	for _, s := range srcs {
		created, scErr := s.EnsureInstructionFile()
		if scErr != nil {
			return fmt.Errorf("scaffolding instruction file for source %q: %w", s.Name, scErr)
		}
		if created && !quiet {
			fmt.Printf("  + scaffolded CLAUDE.md in source %q\n", s.Name)
		}
	}

	staged, rootAttribution, contribs, err := stageProfile(p, roots, srcs, stagedDir)
	if err != nil {
		return fmt.Errorf("merging sources: %w", err)
	}
	if err := expandProjectsPlaceholder(stagedDir, srcs); err != nil {
		return fmt.Errorf("expanding projects placeholder: %w", err)
	}
	// The projects-snippet is deprecated in favour of the convention-driven
	// resolver. Nudge only profiles that actually use it. No quiet gate: the
	// advice bus throttles by code, which is what kept watch mode from nagging.
	if stagedUsesProjectsSnippet(stagedDir) {
		warnProjectsSnippetDeprecated()
	}
	if err := expandSourcesPlaceholder(stagedDir, srcs, p); err != nil {
		return fmt.Errorf("expanding sources placeholder: %w", err)
	}
	// The sources read-map is deprecated in favour of the convention-driven
	// resolver. Nudge only profiles that actually use it. No quiet gate, for the
	// same reason as the projects-snippet above.
	if stagedUsesSourcesSnippet(stagedDir) {
		warnSourcesSnippetDeprecated()
	}
	if !quiet {
		fmt.Printf("  %d file(s) merged into staging\n", len(staged))
	}
	printQualityReport(stagedDir, p, contribs, quiet)

	targets := resolveApplyTargets(p, quiet)
	if len(targets) == 0 {
		if !quiet {
			fmt.Println("  no harness target — staged output is at:", stagedDir)
		}
		return nil
	}

	hReg := harness.NewRegistry(harness.Instances()...)
	attr := sourceAttribution(rootAttribution, srcs)

	var conflictOut io.Writer
	if !quiet {
		conflictOut = os.Stdout
	}

	// Find every source section two or more Tier B harnesses have both edited
	// since the last apply, BEFORE the write-back loop below fans the first
	// edit into the source and the second overwrites it (#257). instrDir still
	// holds the previous apply's staged copies at this point — stageInstructions
	// has not run yet — which is the base this comparison needs.
	instrDir := filepath.Join(cfgDir, "profiles", p.Name, "instructions")
	instrConflicts, icErr := detectInstructionConflicts(targets, hReg, cfgDir, instrDir)
	if icErr != nil {
		slog.Warn("conflict", slog.String("stage", "instructions-scan"), slog.String("error", icErr.Error()))
		advice.Add(advice.Advice{
			Code:     advice.CodeConflictScanFailed,
			Severity: advice.Warn,
			Message:  fmt.Sprintf("instruction conflict scan did not run: %v", icErr),
			Fix:      "run 'weft doctor' to check harness manifests",
		})
	}
	if len(instrConflicts) > 0 && conflictOut != nil {
		now := time.Now()
		for _, c := range instrConflicts {
			fmt.Fprint(conflictOut, c.report(now))
		}
	}
	instrHeld := holdInstructions(instrConflicts)

	// Preserve external edits to a Tier B harness's managed instruction block by
	// writing each source's section back to its source BEFORE re-assembling, so
	// the regenerated block reflects those edits instead of discarding them.
	// Sections instrHeld freezes are skipped: both edits stay exactly where the
	// user left them until `weft resolve` picks a winner.
	//
	// This runs on quiet applies too, unlike the startup write-back below (#286).
	// The two are not symmetrical: a sidecar file lives in m.Files, so the target
	// watcher sees a hand edit and writes it back as it happens. The instruction
	// file deliberately does not (only InstructionPath and InstructionBlock are
	// tracked), so nothing else is watching it. Skipping this on the watcher's
	// re-apply meant a single-harness block edit was silently overwritten by the
	// re-assembly: no write-back, no conflict (that needs two harnesses), no
	// backup. Re-running it costs nothing when there is no edit —
	// instructionWriteBack returns early when the on-disk block still hashes to
	// what weft last wrote, which is also what stops it ping-ponging with the
	// source watcher it feeds.
	for _, target := range targets {
		h, ok := hReg.Get(target)
		if !ok {
			continue
		}
		if wbErr := instructionWriteBack(h, cfgDir, instrDir, p, srcs, instrHeld.sources); wbErr != nil {
			slog.Warn("writeback", slog.String("stage", "instruction"),
				slog.String("target", target), slog.String("error", wbErr.Error()))
			advice.Add(advice.Advice{
				Code:     advice.CodeWriteBackFailed,
				Severity: advice.Warn,
				Message:  fmt.Sprintf("instruction write-back to %s did not complete: %v", target, wbErr),
				Fix:      "run 'weft doctor' to check the source and manifest state",
			})
		}
	}

	// Assemble weft-owned per-source instruction copies (priority-ordered), then
	// drop the merged CLAUDE.md from the staged tree: the instruction file is now
	// projected separately per harness tier, while harness Apply copies only the
	// sidecar assets (commands/, skills/, …).
	sourceInstrs, err := stageInstructions(roots, srcs, p, instrDir)
	if err != nil {
		return fmt.Errorf("staging instructions: %w", err)
	}
	if rmErr := os.Remove(filepath.Join(stagedDir, "CLAUDE.md")); rmErr != nil && !os.IsNotExist(rmErr) {
		return fmt.Errorf("removing merged instruction file from staging: %w", rmErr)
	}

	// Same treatment for the canonical MCP document: it is rendered per harness
	// dialect below, so it must not survive in the staged tree as a literal file.
	mcpCfg, err := stageMCPConfig(stagedDir)
	if err != nil {
		return err
	}

	// Find the files two or more harnesses have both changed since the last apply,
	// before anything is written back or overwritten. Each side is then held: the
	// write-back leaves it alone and the apply leaves it alone, so the user still
	// has both versions when they choose one with `weft resolve` (ADR 0004 D5).
	held, conflictCount, cErr := detectApplyConflicts(stagedDir, cfgDir, conflictOut)
	if cErr != nil {
		slog.Warn("conflict", slog.String("stage", "scan"), slog.String("error", cErr.Error()))
		advice.Add(advice.Advice{
			Code:     advice.CodeConflictScanFailed,
			Severity: advice.Warn,
			Message:  fmt.Sprintf("conflict scan did not run: %v", cErr),
			Fix:      "run 'weft doctor' to check harness manifests",
		})
	}
	conflictCount += len(instrConflicts)
	slog.Info("conflict", slog.String("stage", "detected"), slog.Int("count", conflictCount))
	// The status line reads these rather than recomputing them, so they are
	// recorded on every apply including the watcher's quiet ones (ADR 0004).
	recordStatusCounts(cfgDir, p.Name, conflictCount)

	for _, target := range targets {
		h, ok := hReg.Get(target)
		if !ok {
			return fmt.Errorf("unknown harness %q — run 'weft target list' to see supported harnesses", target)
		}

		// On the initial (non-quiet) apply, write back any externally-modified
		// target files to their source before overwriting them.
		if !quiet {
			if wbErr := startupWriteBack(stagedDir, target, cfgDir, p, srcs, held[target]); wbErr != nil {
				slog.Warn("writeback", slog.String("stage", "startup"),
					slog.String("target", target), slog.String("error", wbErr.Error()))
				advice.Add(advice.Advice{
					Code:     advice.CodeWriteBackFailed,
					Severity: advice.Warn,
					Message:  fmt.Sprintf("startup write-back for %s did not complete: %v", target, wbErr),
					Fix:      "run 'weft doctor' to check the source and manifest state",
				})
			}
		}

		if !quiet {
			fmt.Printf("Applying to %s...\n", target)
		}
		var applyOut io.Writer
		if !quiet {
			applyOut = os.Stdout
		}
		allowed, aErr := allowedClasses(p, target)
		if aErr != nil {
			return aErr
		}
		ctx := harness.ApplyCtx{
			ProfileName:       p.Name,
			CfgDir:            cfgDir,
			SourceAttribution: attr,
			Out:               applyOut,
			AllowedClasses:    allowed,
			Held:              held[target],
		}
		if err := h.Apply(stagedDir, ctx); err != nil {
			return fmt.Errorf("applying to %s: %w", target, err)
		}
		// Project the instruction file: a thin import block (Tier A) or inlined
		// content within managed markers (Tier B), preserving the user's own
		// content outside the block. A held section's content is overridden
		// with what this harness already has on disk (#257): the source was
		// left untouched, so the regenerated body would otherwise silently
		// revert the harness's copy back to the pre-conflict base.
		projInstrs := overrideHeldSections(sourceInstrs, instrHeld.content[target])
		if err := harness.ProjectInstruction(h, stagedDir, projInstrs, ctx); err != nil {
			return fmt.Errorf("projecting instructions to %s: %w", target, err)
		}
		// Render the canonical MCP document into the harness's own format. Like
		// the instruction file this merges into a document the tool owns rather
		// than writing a file of weft's own.
		if err := harness.ProjectMCP(h, mcpCfg, ctx); err != nil {
			return fmt.Errorf("projecting mcp config to %s: %w", target, err)
		}
		// Merge the sources' settings.json keys into the tool's own settings file.
		// Read straight from each source root, never staged, so the merger's
		// attribution comments cannot reach JSON.
		if _, ok := h.(harness.SettingsOwner); ok {
			settingsSrcs, sErr := settingsSources(roots, srcs, h.Name())
			if sErr != nil {
				return fmt.Errorf("projecting settings to %s: %w", target, sErr)
			}
			if err := harness.ProjectSettings(h, settingsSrcs, ctx); err != nil {
				return fmt.Errorf("projecting settings to %s: %w", target, err)
			}
		}
		// Point the tool at what was just written, for harnesses that load no
		// well-known path. Runs last: it records a manifest key of its own, and
		// the steps above rewrite the manifest wholesale.
		if err := harness.ProjectWiring(h, ctx); err != nil {
			return fmt.Errorf("wiring %s: %w", target, err)
		}
	}
	return nil
}

// resolveApplyTargets returns the list of harness targets to apply to.
// If the profile has no configured targets, it auto-detects installed harnesses.
func resolveApplyTargets(p *profile.Profile, quiet bool) []string {
	configured := p.ResolvedTargets()
	if len(configured) > 0 {
		// No quiet gate: the bus throttles by code, so a watcher re-applying
		// every few seconds mentions this once a day rather than never.
		hintUntargetedHarnesses(p)
		return configured
	}
	// Auto-detect: use any installed harness.
	var detected []string
	for _, h := range harness.Instances() {
		if h.Detect() {
			detected = append(detected, h.Name())
		}
	}
	if len(detected) == 1 && !quiet {
		fmt.Printf("  no target set — auto-detected: %s\n", detected[0])
	}
	return detected
}

// hintUntargetedHarnesses names harnesses that are installed but absent from the
// profile's target list. A printed line rather than a prompt: apply also runs
// under watch, where a question would hang with nobody to answer it.
func hintUntargetedHarnesses(p *profile.Profile) {
	pending := untargetedNames(profile.TargetReport(p, detectHarnesses()))
	if len(pending) == 0 {
		return
	}
	advice.Add(advice.Advice{
		Code:     advice.CodeUntargetedHarness,
		Severity: advice.Info,
		Message:  "installed but not targeted: " + strings.Join(pending, ", "),
		Fix:      "run 'weft target detect --add' to target them",
	})
}

// harnessTargetRoot returns the target directory last written by the given
// harness, as recorded in its manifest. Returns "" when no manifest exists yet.
func harnessTargetRoot(cfgDir, harnessName string) string {
	m, err := manifest.Load(cfgDir, harnessName)
	if err != nil || m.TargetRoot == "" {
		return ""
	}
	return m.TargetRoot
}

// targetWatchScope builds the write-back watch scope for a harness: its target
// root plus only the directories that hold files weft manages there.
//
// The scope matters because a target root is a live harness home. ~/.claude
// carries hundreds of directories of session state, plugin caches and history
// that weft neither writes nor cares about; watching it whole overran the
// watcher's directory ceiling and aborted `weft watch` outright.
//
// Returns ok=false when the harness has no manifest yet — nothing has been
// projected, so there is nothing to watch for external edits.
func targetWatchScope(cfgDir, harnessName string) (watch.TargetScope, bool) {
	m, err := manifest.Load(cfgDir, harnessName)
	if err != nil || m.TargetRoot == "" {
		return watch.TargetScope{}, false
	}
	rels := make([]string, 0, len(m.Files))
	for rel := range m.Files {
		if manifest.IsSidecarKey(rel) {
			continue // tracked outside the target root — not a path under it
		}
		rels = append(rels, rel)
	}
	return watch.ScopeForFiles(m.TargetRoot, rels), true
}

// ── Commands ──────────────────────────────────────────────────────────────────

var profileCmd = &cobra.Command{
	Use:   "profile",
	Short: "Manage rule profiles (named combinations of sources)",
}

var profileCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a profile combining multiple sources",
	Long: `Create a named profile that layers one or more sources.

  <name>       profile identifier, e.g. "hybrid" or "work-only"
  --sources    comma-separated source names that must already be registered
  --overlay    how to resolve conflicts: cascade (default) | merge | last-wins
  --target     harness to apply to; repeat for multiple: --target claude-code --target codex`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		names := parseSources(profileSources)
		if len(names) == 0 {
			return fmt.Errorf("--sources is required and cannot be empty")
		}

		// Validate overlay.
		if err := validateOverlay(profileOverlay); err != nil {
			return err
		}

		// Validate targets (optional field — only checked when provided).
		for _, t := range profileTargets {
			if err := validateTarget(t); err != nil {
				return err
			}
		}

		// Verify every referenced source is registered.
		reg, err := newRegistry()
		if err != nil {
			return err
		}
		for _, name := range names {
			if _, err := reg.Get(name); err != nil {
				registered, _ := reg.List()
				names := make([]string, len(registered))
				for i, s := range registered {
					names[i] = s.Name
				}
				hint := "no sources registered yet — add one with: weft source add <name> <path>"
				if len(names) > 0 {
					hint = "registered sources: " + strings.Join(names, ", ")
				}
				return fmt.Errorf("source %q not found — %s", name, hint)
			}
		}

		p := profile.Profile{
			Name:    args[0],
			Sources: names,
			Overlay: profile.Overlay(profileOverlay),
			Targets: profileTargets,
		}
		pm, err := newProfileManager()
		if err != nil {
			return err
		}
		if err := pm.Create(p); err != nil {
			return err
		}

		fmt.Printf("✓ Profile %q created\n", p.Name)
		fmt.Printf("  sources:  %s\n", strings.Join(names, ", "))
		fmt.Printf("  overlay:  %s\n", p.Overlay)
		if len(p.Targets) > 0 {
			fmt.Printf("  targets:  %s\n", strings.Join(p.Targets, ", "))
		}
		fmt.Printf("\nActivate with: weft profile use %s\n", p.Name)
		return nil
	},
}

// validateOverlay returns an error if s is not a known overlay strategy.
func validateOverlay(s string) error {
	valid := []profile.Overlay{profile.OverlayCascade, profile.OverlayMerge, profile.OverlayLastWins}
	if slices.Contains(valid, profile.Overlay(s)) {
		return nil
	}
	names := make([]string, len(valid))
	for i, v := range valid {
		names[i] = string(v)
	}
	return fmt.Errorf("unknown overlay %q — valid values: %s", s, strings.Join(names, ", "))
}

// validateTarget returns an error if s is not a known harness name.
func validateTarget(s string) error {
	reg := harness.NewRegistry(harness.Instances()...)
	if _, ok := reg.Get(s); ok {
		return nil
	}
	all := harness.All()
	names := make([]string, len(all))
	for i, h := range all {
		names[i] = h.H.Name()
	}
	return fmt.Errorf("unknown target %q — valid values: %s", s, strings.Join(names, ", "))
}

var profileListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all profiles",
	RunE: func(cmd *cobra.Command, args []string) error {
		pm, err := newProfileManager()
		if err != nil {
			return err
		}
		profiles, err := pm.List()
		if err != nil {
			return err
		}
		if len(profiles) == 0 {
			fmt.Println("No profiles created.")
			fmt.Println("Create one with: weft profile create <name> --sources <source,...>")
			return nil
		}

		active := activeProfileName()

		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "NAME\tSOURCES\tOVERLAY\tTARGETS\tSTATUS")
		for _, p := range profiles {
			status := ""
			if active != "" && p.Name == active {
				status = "active"
			}
			targets := p.ResolvedTargets()
			targetStr := "-"
			if len(targets) > 0 {
				targetStr = strings.Join(targets, ", ")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
				p.Name,
				strings.Join(p.Sources, ", "),
				p.Overlay,
				targetStr,
				status,
			)
		}
		return w.Flush()
	},
}

var profileCurrentQuiet bool

var profileCurrentCmd = &cobra.Command{
	Use:   "current",
	Short: "Print the active profile (no apply, no watcher)",
	Long: `Print the name of the currently active profile, read fresh from config.yaml,
and exit. Unlike 'weft profile list' it has no side effects and does not start a
watcher — handy for confirming state after a hot-swap hand-off.

With --quiet, print only the bare name (or nothing when none is active), suitable
for scripting.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		active, err := config.ReadActiveProfile()
		if err != nil {
			return err
		}
		if profileCurrentQuiet {
			if active != "" {
				fmt.Println(active)
			}
			return nil
		}
		if active == "" {
			fmt.Println("No active profile. Activate one with: weft profile use <name>")
			return nil
		}
		fmt.Println(active)
		return nil
	},
}

var profileUseCmd = &cobra.Command{
	Use:   "use <name>",
	Short: "Activate a profile: merge sources and apply to the target harness",
	Long: `Activate a profile by merging its sources and writing the result to the harness config.

By default the command stays running and re-applies automatically whenever a
file inside any source root changes. Pass --no-watch to apply once and exit
(useful in CI or scripts).

If a weft watcher is already running, this command hands the requested profile
off to it: the running watcher hot-swaps to the new profile and re-applies in
place, and this invocation exits immediately. No need to stop and restart the
watcher to switch profiles.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runProfileUse(args[0], !profileNoWatch)
	},
}

// runProfileUse activates profile name: merge, apply, persist active_profile,
// and — when watch is true — hold the singleton lock and stay running.
//
// It is the single entry point for activation, shared by `weft profile use`
// and by `weft autostart run` (the command the installed unit invokes). Sharing
// it is what makes the autostarted watcher and a hand-launched one identical:
// both take the same lock, so one always hands off to the other instead of
// double-watching.
func runProfileUse(name string, watchMode bool) error {
	// 1. Resolve config dir early so we can acquire the lock before any work.
	//    Honours --config so custom config isolates all state (staged,
	//    manifests, profile instructions), not just the source registry.
	cfgDir := configDir()
	if cfgDir == "" {
		return fmt.Errorf("resolving config directory")
	}

	// 2. In watch mode, acquire the singleton watcher lock before doing any
	//    work. If another weft watcher already holds it, hand this profile
	//    off to that running watcher instead of failing: it watches
	//    config.yaml and hot-swaps when active_profile changes.
	if watchMode {
		lock, lockErr := pidlock.Acquire(filepath.Join(cfgDir, "weft.lock"))
		if errors.Is(lockErr, pidlock.ErrLocked) {
			return handOffToRunningWatcher(cfgDir, name)
		}
		if lockErr != nil {
			return lockErr
		}
		defer func() { _ = lock.Release() }()
	} else if rs, _ := runstate.Read(cfgDir); rs != nil {
		// --no-watch does not take the lock, so it cannot detect a live
		// watcher that way. Warn: this one-shot apply will race with the
		// watcher, which will re-apply on its next trigger. Writing
		// active_profile below also hands the new profile off to it.
		fmt.Fprintf(os.Stderr,
			"[weft] warning: a watcher is running (pid %d, profile %q). This --no-watch apply may be re-applied by it; run without --no-watch to hand off cleanly, or stop the watcher first.\n",
			rs.PID, rs.Profile)
	}

	// 3. Load the profile and resolve source roots.
	p, roots, srcs, err := resolveProfileRoots(name)
	if err != nil {
		return err
	}

	stagedDir := filepath.Join(cfgDir, "staged", name)

	// 4. Initial merge + apply.
	if err := mergeAndApply(p, roots, srcs, cfgDir, false); err != nil {
		return err
	}

	// 5. Persist the active profile in config.yaml.
	if err := config.SetActiveProfile(name); err != nil {
		return fmt.Errorf("saving active profile: %w", err)
	}

	fmt.Printf("\n✓ Profile %q is now active\n", name)
	if resolvedTargets := p.ResolvedTargets(); len(resolvedTargets) > 0 {
		fmt.Printf("  targets: %s\n", strings.Join(resolvedTargets, ", "))
	}
	fmt.Printf("  staged: %s\n", stagedDir)

	// 6. Enter watch mode unless opted out.
	if watchMode {
		// NotifyContext turns SIGINT/SIGTERM into ctx cancellation (cf. Java: a shutdown hook).
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runWatchLoop(ctx, name, p, roots, srcs, cfgDir)
	}

	return nil
}

// writeRunState publishes rs as the watcher's runstate sidecar, stamping this
// process's pid. A write failure is only logged, since the sidecar is advisory.
func writeRunState(cfgDir string, rs runstate.RunState) {
	rs.PID = os.Getpid()
	rs.ConfigDir = cfgDir
	if err := runstate.Write(cfgDir, rs); err != nil {
		slog.Warn("writing watcher runstate", slog.Any("error", err))
	}
}

// handoffTimeout bounds how long a handing-off CLI waits for the watcher's
// acknowledgement; a variable so tests can shorten it.
var handoffTimeout = 30 * time.Second

// handOffToRunningWatcher persists name as the active profile so a weft watcher
// already running (holding the singleton lock) rebuilds it from disk via its
// config.yaml watch, then waits for the watcher to confirm in runstate. The
// profile is resolved first so a typo fails here, in the caller's terminal.
func handOffToRunningWatcher(cfgDir, name string) error {
	if _, _, _, err := resolveProfileRoots(name); err != nil {
		return err
	}
	requested := time.Now()
	if err := config.SetActiveProfile(name); err != nil {
		return fmt.Errorf("handing off to running watcher: %w", err)
	}
	for deadline := requested.Add(handoffTimeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		rs, err := runstate.Read(cfgDir)
		// No runstate is a watcher still starting or one that died; probing the
		// lock to tell them apart would race a starting watcher, so the deadline decides.
		if err != nil || rs == nil {
			continue
		}
		if !rs.HandoffAt.After(requested) || rs.HandoffProfile != name {
			continue
		}
		if rs.HandoffError != "" {
			return fmt.Errorf("watcher (pid %d) could not apply %q: %s; still serving %q", rs.PID, name, rs.HandoffError, rs.Profile)
		}
		fmt.Printf("✓ %q re-applied by the running weft watcher (pid %d)\n", name, rs.PID)
		return nil
	}
	return fmt.Errorf("handoff to %q was not confirmed by the watcher within %s; run \"weft profile use %s --no-watch\" to apply it now",
		name, handoffTimeout, name)
}

// runWatchLoop keeps weft running until ctx is cancelled, re-applying on source
// changes and writing back external target edits. It also watches config.yaml
// so that a second `weft profile use` (which hands off via
// handOffToRunningWatcher) rebuilds the named profile in place, tearing down the
// current watchers and standing up a fresh set with no restart.
func runWatchLoop(ctx context.Context, name string, p *profile.Profile, roots []string, srcs []source.Source, cfgDir string) error {
	fmt.Println("\nWatching for changes... (Ctrl-C to stop)")

	// Signalled (coalesced) whenever config.yaml changes; the loop then reads
	// the authoritative active_profile fresh, so a dropped signal never loses
	// the latest value.
	swap := make(chan struct{}, 1)
	if cfgFile, err := config.FilePath(); err != nil {
		fmt.Fprintf(os.Stderr, "[weft] hot-swap disabled: %v\n", err)
	} else if stopCfg, cfgErr := watch.DebouncedFile(cfgFile, 200*time.Millisecond, func() {
		select {
		case swap <- struct{}{}:
		default: // a signal is already pending — coalesce
		}
	}); cfgErr != nil {
		fmt.Fprintf(os.Stderr, "[weft] hot-swap disabled: %v\n", cfgErr)
	} else {
		defer stopCfg()
	}

	current := name
	stopWatchers, err := startProfileWatchers(p, roots, srcs, cfgDir)
	if err != nil {
		return err
	}

	// Publish watcher runstate so other commands can report "already running"
	// with detail and `weft status` can show it. Best-effort: a failure to
	// write the sidecar must not stop the watcher.
	// StartedAt is set once here so `weft status` uptime survives every swap.
	state := runstate.RunState{Profile: current, StartedAt: time.Now().UTC()}
	writeRunState(cfgDir, state)
	defer func() { _ = runstate.Clear(cfgDir) }()

	for {
		select {
		case <-ctx.Done():
			stopWatchers()
			fmt.Println("\nWatcher stopped.")
			return nil

		case <-swap:
			// Taken before the read, so an acknowledgement never confirms a
			// request written after this apply read its profile.
			readAt := time.Now().UTC()
			next, readErr := config.ReadActiveProfile()
			if readErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] reading active profile: %v; staying on %q\n", readErr, current)
				continue
			}
			if next == "" {
				continue
			}
			state.HandoffAt, state.HandoffProfile = readAt, next
			// Resolve the new profile before tearing anything down, so a bad
			// hand-off leaves the current watchers untouched.
			np, nroots, nsrcs, rErr := resolveProfileRoots(next)
			if rErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] hot-swap to %q failed: %v; staying on %q\n", next, rErr, current)
				state.HandoffError = rErr.Error()
				writeRunState(cfgDir, state)
				slog.Error("watch.handoff", slog.String("profile", next), slog.Bool("ok", false), slog.String("error", rErr.Error()))
				continue
			}
			stopWatchers()
			if applyErr := mergeAndApply(np, nroots, nsrcs, cfgDir, false); applyErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] hot-swap apply for %q failed: %v; reverting to %q\n", next, applyErr, current)
				if stopWatchers, err = startProfileWatchers(p, roots, srcs, cfgDir); err != nil {
					return err
				}
				state.HandoffError = applyErr.Error()
				writeRunState(cfgDir, state)
				slog.Error("watch.handoff", slog.String("profile", next), slog.Bool("ok", false), slog.String("error", applyErr.Error()))
				continue
			}
			verb := "switched"
			if next == current {
				verb = "re-applied"
			}
			p, roots, srcs, current = np, nroots, nsrcs, next
			if stopWatchers, err = startProfileWatchers(p, roots, srcs, cfgDir); err != nil {
				return err
			}
			state.Profile, state.HandoffError = current, ""
			writeRunState(cfgDir, state)
			slog.Info("watch.handoff", slog.String("profile", next), slog.Bool("ok", true))
			fmt.Printf("\n[weft] profile %s → %s\n", verb, current)
			if resolvedTargets := p.ResolvedTargets(); len(resolvedTargets) > 0 {
				fmt.Printf("[weft] targets: %s\n", strings.Join(resolvedTargets, ", "))
			}
		}
	}
}

// reapplyFromDisk re-reads the profile and the registry before applying, so a
// source removed since the watcher started is neither applied nor scaffolded.
func reapplyFromDisk(name, cfgDir string) (*profile.Profile, []string, []source.Source, error) {
	p, roots, srcs, err := resolveProfileRoots(name)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := mergeAndApply(p, roots, srcs, cfgDir, true); err != nil {
		return nil, nil, nil, err
	}
	return p, roots, srcs, nil
}

// startProfileWatchers wires up the source watcher and the per-target write-back
// watchers for one active profile, returning a single stop function that shuts
// all of them down. On a hot-swap the caller stops the previous set and starts a
// fresh one for the new profile.
func startProfileWatchers(p *profile.Profile, roots []string, srcs []source.Source, cfgDir string) (func(), error) {
	var guard watch.ApplyGuard

	// Declared before the source watcher because its callback rebuilds the set
	// after every apply.
	targets := &targetWatcherSet{}

	// Pre-warm the resolver cache once up front so the first hook resolve after
	// activation is already fast.
	prewarmRulesCaches(roots)

	// Source watcher: re-apply when source files change.
	stopSrc, err := watch.Debounced(roots, 300*time.Millisecond, func() {
		fmt.Printf("\n[weft] source change detected — re-applying...\n")
		reapplyStart := time.Now()
		guard.Lock()
		defer guard.Unlock()
		// The watcher outlives PersistentPostRun by hours, so it flushes the bus
		// itself. Without this the throttled hints would queue up and only reach
		// the terminal when the user finally stopped the watcher.
		defer advice.Emit(os.Stderr)
		// Fresh locals on purpose: the captured p/roots/srcs go stale once a source
		// is removed, and runWatchLoop still needs the originals to revert a hot-swap.
		fp, froots, _, applyErr := reapplyFromDisk(p.Name, cfgDir)
		if applyErr != nil {
			fmt.Fprintf(os.Stderr, "[weft] error: %v\n", applyErr)
			slog.Error("watch.reapply", slog.String("trigger", "source"),
				slog.Duration("duration", time.Since(reapplyStart)),
				slog.Bool("ok", false), slog.String("error", applyErr.Error()))
			return
		}
		// Registered repositories are refreshed too, since a source change alters
		// what their bundles should hold. The cost is bounded by how many
		// repositories the user actually works in, not by what is on the disk,
		// which is the whole reason the registry is built from visits.
		syncActiveProjects(detectedHarnesses(), io.Discard)
		slog.Info("watch.reapply", slog.String("trigger", "source"),
			slog.Duration("duration", time.Since(reapplyStart)), slog.Bool("ok", true))
		fmt.Printf("[weft] applied at %s\n", time.Now().Format("15:04:05"))
		// The apply may have projected the first file into a directory that did
		// not exist when the watchers were built, which leaves that directory
		// unwatched until the scope is recomputed (#230). Rebuilding here is
		// cheap: it only tears a watcher down when its directory set actually
		// changed, which is rare.
		if rebuildErr := targets.rebuild(fp, cfgDir, &guard); rebuildErr != nil {
			fmt.Fprintf(os.Stderr, "[weft] error: %v\n", rebuildErr)
			slog.Error("rebuilding target watchers after apply", slog.Any("error", rebuildErr))
		}
		// Keep each tree's signals.yaml current so the resolver hook never pays
		// the rebuild. Optimization-only and best-effort.
		prewarmRulesCaches(froots)
	})
	if err != nil {
		return nil, fmt.Errorf("starting source watcher: %w", err)
	}

	// Target watchers: watch each configured target directory for external edits.
	if watchErr := targets.rebuild(p, cfgDir, &guard); watchErr != nil {
		stopSrc()
		return nil, watchErr
	}

	return func() {
		stopSrc()
		targets.stopAll()
	}, nil
}

// targetWatcherSet owns the per-target write-back watchers and the scope each
// was built from, so a scope that goes stale can be rebuilt in place.
//
// The scope is fixed when a watcher starts: targetWatchScope reads the manifest
// and watches the target root plus the directories holding managed files. An
// apply that projects the first file into a new top-level directory therefore
// leaves that directory unwatched, and external edits inside it are missed until
// the watchers are rebuilt. expandTargetScope covers directories created inside
// a subtree weft already manages, but deliberately refuses a new direct child of
// the target root, because following those is what exhausts the watch budget on
// a live harness home (#230).
//
// cf. Java: a small class holding a Map<String, Runnable> of teardown handles
// behind a lock. Go has no synchronized methods, so the mutex is explicit.
type targetWatcherSet struct {
	mu    sync.Mutex
	stops map[string]func()   // target name -> teardown
	dirs  map[string][]string // target name -> scope dirs the watcher was built from
}

// rebuild starts a watcher for every target whose scope is absent or has
// changed, and stops watchers for targets that no longer resolve a scope.
//
// Only the affected targets are torn down. A profile applying to several
// harnesses usually gains a directory in one of them, and restarting the rest
// would drop events during the gap for no reason.
func (ts *targetWatcherSet) rebuild(p *profile.Profile, cfgDir string, guard *watch.ApplyGuard) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if ts.stops == nil {
		ts.stops = map[string]func(){}
		ts.dirs = map[string][]string{}
	}

	live := map[string]bool{}
	for _, tgt := range resolveApplyTargets(p, true) {
		scope, ok := targetWatchScope(cfgDir, tgt)
		if !ok {
			continue // nothing projected yet — nothing to watch
		}
		live[tgt] = true
		if slices.Equal(ts.dirs[tgt], scope.Dirs) {
			continue // scope unchanged — leave the running watcher alone
		}
		if stop, running := ts.stops[tgt]; running {
			stop()
			delete(ts.stops, tgt)
			fmt.Printf("[weft] %s: watch scope changed — rebuilding target watcher\n", tgt)
			slog.Info("rebuilding target watcher after scope change",
				slog.String("target", tgt), slog.Int("dirs", len(scope.Dirs)))
		}
		stopTgt, watchErr := startTargetWatcher(tgt, scope, p.Name, cfgDir, guard)
		if watchErr != nil {
			ts.stopAllLocked()
			return watchErr
		}
		ts.stops[tgt] = stopTgt
		ts.dirs[tgt] = scope.Dirs
	}

	// A target that no longer resolves a scope has had its manifest removed, so
	// its watcher is watching a tree weft no longer owns.
	for tgt, stop := range ts.stops {
		if !live[tgt] {
			stop()
			delete(ts.stops, tgt)
			delete(ts.dirs, tgt)
		}
	}
	return nil
}

func (ts *targetWatcherSet) stopAll() {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.stopAllLocked()
}

func (ts *targetWatcherSet) stopAllLocked() {
	for tgt, stop := range ts.stops {
		stop()
		delete(ts.stops, tgt)
		delete(ts.dirs, tgt)
	}
}

// startTargetWatcher wires the write-back callback for one target.
func startTargetWatcher(
	tgt string,
	scope watch.TargetScope,
	profileName string,
	cfgDir string,
	guard *watch.ApplyGuard,
) (func(), error) {
	stopTgt, watchErr := watch.DebouncedTarget(
		[]watch.TargetScope{scope}, 300*time.Millisecond, guard,
		func(changes []watch.TargetChange) {
			m, loadErr := manifest.Load(cfgDir, tgt)
			if loadErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] loading manifest: %v\n", loadErr)
				slog.Error("loading manifest", slog.String("target", tgt), slog.Any("error", loadErr))
				return
			}
			// Re-read the profile and registry per batch, so a source removed since
			// the watcher started never receives a write-back.
			p, _, srcs, resolveErr := resolveProfileRoots(profileName)
			if resolveErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] error: %v\n", resolveErr)
				slog.Error("write-back: resolving profile", slog.String("target", tgt), slog.Any("error", resolveErr))
				return
			}
			// Build srcMap once per batch, shared across all changes in this callback.
			// cf. Java: compute a HashMap<String,Source> before the for-each loop.
			wbSrcMap := buildSrcMap(srcs)
			// Re-check for conflicts on every batch rather than reusing the apply's
			// scan: the watcher runs for hours, and the second harness's edit is
			// exactly the event that arrives after the last apply looked.
			held, conflictCount, cErr := detectApplyConflicts(filepath.Join(cfgDir, "staged", p.Name), cfgDir, os.Stdout)
			if cErr != nil {
				fmt.Fprintf(os.Stderr, "[weft] conflict scan failed: %v\n", cErr)
				slog.Warn("conflict scan failed", slog.String("target", tgt), slog.Any("error", cErr))
			}
			// A conflict that appears mid-watch must reach the status line too,
			// otherwise the count only ever refreshes on a full apply.
			recordStatusCounts(cfgDir, p.Name, conflictCount)
			// Track whether any write-back refreshed a manifest hash, so the
			// batch is persisted once instead of per file.
			dirty := false
			for _, c := range changes {
				if _, owned := m.Files[c.Rel]; !owned {
					continue // not a weft-managed file — ignore silently
				}
				fmt.Printf("\n[weft] target changed: %s\n", c.Rel)
				if held[tgt][c.Rel] {
					fmt.Printf("[weft] %s: held — another harness changed it too; run 'weft resolve' to pick a side\n", c.Rel)
					continue
				}
				performed, wbErr := dispatchWriteBack(m, c, p, wbSrcMap)
				if wbErr != nil {
					fmt.Fprintf(os.Stderr, "[weft] write-back error for %s: %v\n", c.Rel, wbErr)
					slog.Error("write-back failed", slog.String("file", c.Rel), slog.Any("error", wbErr))
					continue
				}
				if performed {
					dirty = true
					fmt.Printf("[weft] wrote %s back to source (source watcher will re-apply)\n", c.Rel)
				} else {
					fmt.Printf("[weft] %s: no owning source found — set write_back.default in profile\n", c.Rel)
				}
			}
			// Persist the refreshed hashes so the re-apply this triggers sees the
			// files as reconciled rather than externally modified.
			if dirty {
				if saveErr := manifest.Save(cfgDir, m); saveErr != nil {
					fmt.Fprintf(os.Stderr, "[weft] saving manifest after write-back: %v\n", saveErr)
					slog.Error("saving manifest after write-back", slog.String("target", tgt), slog.Any("error", saveErr))
				}
			}
		},
	)
	if watchErr != nil {
		return nil, fmt.Errorf("starting target watcher for %s: %w", tgt, watchErr)
	}
	return stopTgt, nil
}

// prewarmRulesCaches refreshes the signals.yaml resolution cache for each source
// root, but only for roots that already have one. A root without a cache is one
// the user has not opted into the resolver for, so watch mode must not
// materialise a surprise signals.yaml there. Refreshing an existing cache is
// optimization-only and best-effort: failures warn and are skipped, and because
// the fingerprint ignores the cache file, the write cannot make the source
// watcher loop.
func prewarmRulesCaches(roots []string) {
	for _, root := range roots {
		cachePath := rules.DefaultCachePath(root)
		if _, err := os.Stat(cachePath); err != nil {
			continue // no existing cache to keep warm — leave the tree untouched
		}
		status, err := rules.RefreshCache(root, time.Now().UTC())
		if err != nil {
			fmt.Fprintf(os.Stderr, "[weft] rules cache refresh for %s: %v\n", root, err)
			slog.Warn("rules cache refresh failed", slog.String("root", root), slog.Any("error", err))
			continue
		}
		if status.Wrote {
			fmt.Printf("[weft] rebuilt rules cache: %s\n", status.Path)
		}
	}
}

var diffVerbose bool

var profileDiffCmd = &cobra.Command{
	Use:   "diff <profile-a> <profile-b>",
	Short: "Show what changes when switching from profile-a to profile-b",
	Long: `Stage both profiles and compare the merged outputs file by file.

Summary (default): lists added, removed, and changed files with counts.
Verbose (--verbose / -v): also shows line-level diffs for every changed,
added, or removed file.`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		nameA, nameB := args[0], args[1]

		// 1. Resolve both profiles.
		pA, rootsA, srcsA, err := resolveProfileRoots(nameA)
		if err != nil {
			return fmt.Errorf("profile %q: %w", nameA, err)
		}
		pB, rootsB, srcsB, err := resolveProfileRoots(nameB)
		if err != nil {
			return fmt.Errorf("profile %q: %w", nameB, err)
		}

		// 2. Stage both into temp directories.
		dirA, err := os.MkdirTemp("", "weft-diff-a-*")
		if err != nil {
			return fmt.Errorf("creating temp dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(dirA) }()

		dirB, err := os.MkdirTemp("", "weft-diff-b-*")
		if err != nil {
			return fmt.Errorf("creating temp dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(dirB) }()

		if _, _, _, err := stageProfile(pA, rootsA, srcsA, dirA); err != nil {
			return fmt.Errorf("staging %q: %w", nameA, err)
		}
		if _, _, _, err := stageProfile(pB, rootsB, srcsB, dirB); err != nil {
			return fmt.Errorf("staging %q: %w", nameB, err)
		}

		// 3. Compare.
		files, err := diff.Compare(dirA, dirB)
		if err != nil {
			return fmt.Errorf("comparing profiles: %w", err)
		}

		// 4. Print.
		printProfileDiff(nameA, nameB, pA, pB, files, dirA, dirB, diffVerbose)
		return nil
	},
}

func printProfileDiff(nameA, nameB string, pA, pB *profile.Profile, files []diff.File, dirA, dirB string, verbose bool) {
	fmt.Printf("Diff  %s → %s\n", nameA, nameB)
	if pA.Overlay != pB.Overlay {
		fmt.Printf("  strategy: %s → %s\n", pA.Overlay, pB.Overlay)
	}
	fmt.Println()

	var added, removed, changed, same int
	for _, f := range files {
		switch f.Kind {
		case diff.Added:
			added++
		case diff.Removed:
			removed++
		case diff.Changed:
			changed++
		case diff.Same:
			same++
		}
	}

	if added+removed+changed == 0 {
		fmt.Println("  No differences — profiles produce identical output.")
		fmt.Printf("  %d file(s) unchanged\n", same)
		return
	}

	if !verbose {
		// Summary: one line per non-same file.
		for _, f := range files {
			switch f.Kind {
			case diff.Added:
				fmt.Printf("  + %s\n", f.Rel)
			case diff.Removed:
				fmt.Printf("  - %s\n", f.Rel)
			case diff.Changed:
				fmt.Printf("  ~ %s\n", f.Rel)
			}
		}
		fmt.Println()
		fmt.Printf("  %d added  %d removed  %d changed  %d unchanged\n",
			added, removed, changed, same)
		return
	}

	// Verbose: line-level diff per changed/added/removed file.
	const separator = "────────────────────────────────────────────────────────"
	for _, f := range files {
		switch f.Kind {
		case diff.Same:
			continue
		case diff.Changed:
			fmt.Printf("~ %s\n%s\n", f.Rel, separator)
			contA, _ := os.ReadFile(filepath.Join(dirA, f.Rel))
			contB, _ := os.ReadFile(filepath.Join(dirB, f.Rel))
			fmt.Print(diff.LineDiff(string(contA), string(contB)))
		case diff.Added:
			fmt.Printf("+ %s\n%s\n", f.Rel, separator)
			fmt.Print(diff.ContentLines(filepath.Join(dirB, f.Rel), "+ ", diff.ColorCodeGreen))
		case diff.Removed:
			fmt.Printf("- %s\n%s\n", f.Rel, separator)
			fmt.Print(diff.ContentLines(filepath.Join(dirA, f.Rel), "- ", diff.ColorCodeRed))
		}
		fmt.Println()
	}
	fmt.Printf("%d added  %d removed  %d changed  %d unchanged\n",
		added, removed, changed, same)
}

var profileInspectCmd = &cobra.Command{
	Use:   "inspect <name>",
	Short: "Dry-run a profile: show conflicts and merge winners without applying",
	Long: `Inspect resolves a profile's sources and reports which files conflict,
which source wins, and what the merge result will be — without writing anything to disk.

Formats:
  --format text     human-readable table (default)
  --format mermaid  flowchart showing the merge topology`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]

		p, roots, srcs, err := resolveProfileRoots(name)
		if err != nil {
			return err
		}

		sourceNames := p.Sources
		// Wire the assembler so that sources using instruction_glob are represented
		// correctly — without it, Inspect only sees raw disk files and misses any
		// synthetic CLAUDE.md assembled from glob-matched fragments. (#101)
		report, err := merge.New(p.Overlay).
			WithFilter(managedFilter(srcs)).
			WithAssembler(buildAssembler(roots, srcs)).
			Inspect(roots)
		if err != nil {
			return fmt.Errorf("inspecting sources: %w", err)
		}

		rootToName := make(map[string]string, len(roots))
		for i, root := range roots {
			rootToName[root] = sourceNames[i]
		}

		switch inspectFormat {
		case "mermaid":
			printInspectMermaid(report, rootToName, sourceNames)
		default:
			printInspectText(report, rootToName, sourceNames, p)
		}

		// Stage to a temp dir so we can run the quality report on merged content.
		tmpDir, err := os.MkdirTemp("", "weft-inspect-*")
		if err != nil {
			return fmt.Errorf("creating temp dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		if _, _, contribs, stageErr := stageProfile(p, roots, srcs, tmpDir); stageErr == nil {
			_ = expandProjectsPlaceholder(tmpDir, srcs)   // best-effort for inspect
			_ = expandSourcesPlaceholder(tmpDir, srcs, p) // best-effort for inspect
			fmt.Println()
			fmt.Println("Quality report:")
			printQualityReport(tmpDir, p, contribs, false)
		}

		return nil
	},
}

// printInspectText renders a human-readable conflict report.
func printInspectText(report *merge.InspectReport, rootToName map[string]string, sourceNames []string, p *profile.Profile) {
	conflicts := report.Conflicts()
	unique := report.Unique()

	fmt.Printf("Profile %q — inspect\n", p.Name)
	fmt.Printf("  strategy: %s\n", p.Overlay)
	fmt.Printf("  sources:  %s\n", strings.Join(sourceNames, " → "))
	if targets := p.ResolvedTargets(); len(targets) > 0 {
		fmt.Printf("  targets:  %s\n", strings.Join(targets, ", "))
	}
	fmt.Println()

	if len(conflicts) > 0 {
		fmt.Printf("Conflicts — %d file(s):\n", len(conflicts))
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  FILE\tIN SOURCES\tWINNER\tNOTE")
		for _, e := range conflicts {
			srcNames := make([]string, len(e.Roots))
			for i, root := range e.Roots {
				srcNames[i] = rootToName[root]
			}
			winner, note := "all (merged)", "all sources combined"
			if e.WinnerRoot != "" {
				winner = rootToName[e.WinnerRoot]
				note = "last overlay wins"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n",
				e.Rel, strings.Join(srcNames, ", "), winner, note)
		}
		_ = w.Flush()
		fmt.Println()
	} else {
		fmt.Println("No conflicts — all files are unique across sources.")
		fmt.Println()
	}

	if len(unique) > 0 {
		fmt.Printf("Unique — %d file(s):\n", len(unique))
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  FILE\tSOURCE")
		for _, e := range unique {
			fmt.Fprintf(w, "  %s\t%s\n", e.Rel, rootToName[e.Roots[0]])
		}
		_ = w.Flush()
		fmt.Println()
	}

	fmt.Printf("Total: %d file(s)  (%d conflict, %d unique)\n",
		len(report.Entries), len(conflicts), len(unique))
}

// printInspectMermaid renders a flowchart showing the merge topology.
func printInspectMermaid(report *merge.InspectReport, rootToName map[string]string, sourceNames []string) {
	fmt.Println("```mermaid")
	fmt.Println("flowchart LR")

	for _, name := range sourceNames {
		fmt.Printf("  s_%s[\"%s\"]\n", mermaidNodeID(name), name)
	}

	conflicts := report.Conflicts()
	for _, e := range conflicts {
		nodeID := "f_" + mermaidNodeID(e.Rel)
		fmt.Printf("  %s[\"%s\"]\n", nodeID, e.Rel)
		for _, root := range e.Roots {
			srcID := "s_" + mermaidNodeID(rootToName[root])
			switch {
			case e.WinnerRoot == "":
				fmt.Printf("  %s -->|merged| %s\n", srcID, nodeID)
			case root == e.WinnerRoot:
				fmt.Printf("  %s -->|wins| %s\n", srcID, nodeID)
			default:
				fmt.Printf("  %s --> %s\n", srcID, nodeID)
			}
		}
	}

	// Per-source unique file count summary nodes.
	uniqueCount := make(map[string]int, len(sourceNames))
	for _, e := range report.Unique() {
		uniqueCount[rootToName[e.Roots[0]]]++
	}
	for _, name := range sourceNames {
		n := uniqueCount[name]
		if n == 0 {
			continue
		}
		uID := "u_" + mermaidNodeID(name)
		fmt.Printf("  %s[\"%d unique file(s)\"]\n", uID, n)
		fmt.Printf("  s_%s --> %s\n", mermaidNodeID(name), uID)
	}

	// Class assignments.
	if len(conflicts) > 0 {
		ids := make([]string, len(conflicts))
		for i, e := range conflicts {
			ids[i] = "f_" + mermaidNodeID(e.Rel)
		}
		fmt.Printf("  class %s conflict\n", strings.Join(ids, ","))
	}
	var uIDs []string
	for _, name := range sourceNames {
		if uniqueCount[name] > 0 {
			uIDs = append(uIDs, "u_"+mermaidNodeID(name))
		}
	}
	if len(uIDs) > 0 {
		fmt.Printf("  class %s unique\n", strings.Join(uIDs, ","))
	}

	fmt.Println()
	fmt.Println("  classDef conflict fill:#fbbf24,stroke:#f59e0b,color:#1f2937,font-weight:bold")
	fmt.Println("  classDef unique fill:#e5e7eb,stroke:#d1d5db,color:#374151")
	fmt.Println("```")
}

// mermaidNodeID sanitizes a string for use as a Mermaid node identifier.
func mermaidNodeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	return b.String()
}

var profileDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a profile (does not affect sources)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pm, err := newProfileManager()
		if err != nil {
			return err
		}
		if err := pm.Delete(args[0]); err != nil {
			return err
		}
		fmt.Printf("✓ Profile %q deleted\n", args[0])
		return nil
	},
}

func init() {
	rootCmd.AddCommand(profileCmd)
	profileCmd.AddCommand(
		profileCreateCmd,
		profileUseCmd,
		profileListCmd,
		profileCurrentCmd,
		profileInspectCmd,
		profileDiffCmd,
		profileDeleteCmd,
	)

	profileCurrentCmd.Flags().BoolVarP(&profileCurrentQuiet, "quiet", "q", false, "print only the bare profile name")

	profileCreateCmd.Flags().StringVar(&profileSources, "sources", "", "comma-separated source names (required)")
	profileCreateCmd.Flags().StringVar(&profileOverlay, "overlay", "cascade", "cascade|merge|last-wins")
	profileCreateCmd.Flags().StringArrayVar(&profileTargets, "target", nil, "harness to apply to; repeat for multiple (see: weft target list)")
	_ = profileCreateCmd.MarkFlagRequired("sources")

	profileUseCmd.Flags().BoolVar(&profileNoWatch, "no-watch", false, "apply once and exit without watching for changes")

	profileInspectCmd.Flags().StringVar(&inspectFormat, "format", "text", "output format: text|mermaid")

	profileDiffCmd.Flags().BoolVarP(&diffVerbose, "verbose", "v", false, "show line-level diff for changed, added, and removed files")
}
