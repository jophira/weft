package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/spf13/cobra"

	"github.com/jophira/weft/internal/locate"
	"github.com/jophira/weft/internal/rules"
	"github.com/jophira/weft/internal/source"
)

var (
	rulesRoot       string
	rulesShowManife bool
	rulesNoCache    bool
	rulesRebuild    bool
	rulesCachePath  string
	rulesRecord     bool
	rulesNoWork     bool
	rulesNoProject  bool

	rulesBuildRoot   string
	rulesBuildOutput string
)

var rulesCmd = &cobra.Command{
	Use:   "rules",
	Short: "Convention-driven rules resolution",
	Long: `Resolve which rule files apply to a repository based on its signals
(files present, declared dependencies) and their declared dependencies.

Distinct from "weft resolve", which reverse-looks-up the source that produced a
target file.`,
}

var rulesResolveCmd = &cobra.Command{
	Use:   "resolve [repo-path]",
	Short: "Select and assemble the rules that apply to a repository",
	Long: `Inspect a repository, evaluate each rule's front-matter detect predicate
against it, expand matches across their extends dependencies, and print the
assembled rule bundle in deterministic load order.

The repo path defaults to the current directory. The rules tree is taken from
--rules-root, or — when that is omitted — from the sources of the active
profile, resolved in priority order and layered (higher priority last). A
signals.yaml cache in each rules tree is used when fresh and rebuilt when stale;
the cache only affects speed, never the result.

With no arguments at all, "weft rules resolve" inspects the current directory
using the active profile and writes the bundle to stdout — the form a session
hook invokes.

With CLAUDE_PROJECT_DIR set and GEMINI_PROJECT_DIR unset, the command runs as a
Claude Code hook: it leaves out CLAUDE.md and .claude/CLAUDE.md, which Claude
Code loads itself. If the output is still over Claude Code's 10,000-character
hook limit, the first line is a "weft:" warning naming the largest parts, and
the exit code stays 0.

Examples:
  weft rules resolve
  weft rules resolve . --rules-root ~/weft-sources/ai-rules-personal-tech/dev
  weft rules resolve /path/to/repo --manifest`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		repoPath := "."
		if len(args) == 1 {
			repoPath = args[0]
		}
		repoAbs, err := expandAndAbs(repoPath)
		if err != nil {
			return fmt.Errorf("resolving repo path: %w", err)
		}

		roots, profileName, err := resolveRootSpecs()
		if err != nil {
			return err
		}

		opts := rules.CacheOptions{Disabled: rulesNoCache, ForceRebuild: rulesRebuild}
		if rulesRoot != "" && rulesCachePath != "" {
			if opts.Path, err = expandAndAbs(rulesCachePath); err != nil {
				return fmt.Errorf("resolving cache path: %w", err)
			}
		}

		resolveStart := time.Now()
		ress, err := resolveAcrossRoots(repoAbs, roots, opts)
		if err != nil {
			return err
		}
		logResolve(repoAbs, profileName, ress, time.Since(resolveStart))

		out := cmd.OutOrStdout()
		claudeHook := inClaudeCodeHook()
		if rulesShowManife {
			if err := printResolveManifest(out, ress, repoAbs, profileName); err != nil {
				return err
			}
		} else {
			bundle, sizes := hookOutput(repoAbs, ress, rulesNoWork, rulesNoProject, claudeHook, os.Stderr)
			// The warning goes first because Claude Code shows only the opening
			// of an oversize hook output; the exit code stays 0 so the preview
			// is not lost as well.
			if total := outputUnits(bundle + "\n"); claudeHook && total > claudeHookOutputLimit {
				fmt.Fprintln(out, hookSizeWarning(total, sizes))
			}
			fmt.Fprintln(out, bundle)
		}

		// Persistence is opt-in and best-effort: it must never corrupt the
		// stdout bundle a hook consumes, nor fail the resolve.
		if rulesRecord {
			if err := recordResolve(repoAbs, profileName, ress); err != nil {
				fmt.Fprintf(os.Stderr, "weft: could not record resolve: %v\n", err)
			}
		}
		return nil
	},
}

// claudeHookOutputLimit is the size, in characters, above which Claude Code
// persists a hook's output to a file and shows the model only a short preview.
const (
	claudeHookOutputLimit     = 10000
	claudeHookOutputLimitText = "10,000"
)

type labelSize struct {
	Label string
	Units int
}

// hookOutput writes errors on the optional parts to errOut, since a hook must
// never lose its output over them.
func hookOutput(repoAbs string, ress []sourceResolution, noWork, noProject, claudeHook bool, errOut io.Writer) (string, []labelSize) {
	var sizes []labelSize
	for _, r := range ress {
		for _, lr := range r.Res.Loaded {
			body := strings.Trim(lr.Body, "\n")
			if body == "" {
				continue
			}
			label := lr.Label
			if r.Source != "" {
				label = r.Source + "/" + lr.Label
			}
			sizes = append(sizes, labelSize{Label: label, Units: outputUnits(body)})
		}
	}

	bundle := layerBundles(ress)
	// The work-plane knowledge base is more specific than any source rule, so
	// it comes after them.
	if !noWork {
		if wb, wErr := workPlaneBundle(repoAbs); wErr != nil {
			fmt.Fprintf(errOut, "weft: work-plane knowledge skipped: %v\n", wErr)
		} else if wb != "" {
			if bundle != "" {
				bundle += "\n\n"
			}
			bundle += wb
			sizes = append(sizes, labelSize{Label: "work-plane kb", Units: outputUnits(wb)})
		}
	}
	// The repository's own instruction files come last, so a rule written in
	// the repo beats a general one, and a rule in CLAUDE.md reaches every
	// hook-delivered harness working in the repository.
	if !noProject {
		if pb, inputs, pErr := projectInputBundle(repoAbs, claudeHook); pErr != nil {
			fmt.Fprintf(errOut, "weft: project instructions skipped: %v\n", pErr)
		} else if pb != "" {
			if bundle != "" {
				bundle += "\n\n"
			}
			bundle += pb
			for _, in := range inputs {
				sizes = append(sizes, labelSize{Label: in.Rel, Units: outputUnits(in.Content)})
			}
		}
	}
	return bundle, sizes
}

// outputUnits counts UTF-16 units, as JavaScript String.length does in Claude
// Code, and is never below the rune count, so the warning errs early.
func outputUnits(s string) int {
	return len(utf16.Encode([]rune(s)))
}

// inClaudeCodeHook uses os.Getenv since a harness-home override must not hide
// the caller's variables, and excludes Gemini CLI, which may export
// CLAUDE_PROJECT_DIR to its own hooks as an alias.
func inClaudeCodeHook() bool {
	return os.Getenv("CLAUDE_PROJECT_DIR") != "" && os.Getenv("GEMINI_PROJECT_DIR") == ""
}

// topLabels breaks ties by label so the warning is stable between runs.
func topLabels(sizes []labelSize, n int) string {
	sorted := slices.Clone(sizes)
	slices.SortFunc(sorted, func(a, b labelSize) int {
		if a.Units != b.Units {
			return b.Units - a.Units
		}
		return strings.Compare(a.Label, b.Label)
	})
	if len(sorted) > n {
		sorted = sorted[:n]
	}
	parts := make([]string, 0, len(sorted))
	for _, s := range sorted {
		parts = append(parts, fmt.Sprintf("%s (%d)", s.Label, s.Units))
	}
	return strings.Join(parts, ", ")
}

func hookSizeWarning(total int, sizes []labelSize) string {
	return fmt.Sprintf("weft: hook output is %d characters, over Claude Code's %s limit, so only a preview loads. Largest: %s",
		total, claudeHookOutputLimitText, topLabels(sizes, 3))
}

// logResolve records one resolve to the event log.
//
// Separate from recordResolve, which is the opt-in audit trail written into the
// repo. This one is unconditional and goes to weft's own log: a resolve running
// from a session hook is the single most frequent thing weft does, and until now
// it left no trace, so "did the hook fire, and what did it pick" had no answer
// outside --record.
func logResolve(repoAbs, profileName string, ress []sourceResolution, took time.Duration) {
	rec := buildResolveRecord(repoAbs, profileName, ress, time.Now().UTC())
	slog.Info("resolve.done",
		slog.String("repo", rec.Repo),
		slog.String("profile", profileName),
		slog.String("resolution_hash", rec.ResolutionHash),
		slog.Int("rules_loaded", len(rec.Loaded)),
		slog.Duration("duration", took),
	)
}

// recordResolve persists an audit record of the resolve to the repo's
// .weft/ logs and the global monthly rollup.
func recordResolve(repoAbs, profileName string, ress []sourceResolution) error {
	rec := buildResolveRecord(repoAbs, profileName, ress, time.Now().UTC())

	targets := rules.RecordTargets{
		RepoLog: filepath.Join(repoAbs, ".weft", "resolve.log.jsonl"),
		Latest:  filepath.Join(repoAbs, ".weft", "resolve.latest.json"),
	}
	if ad := auditDir(); ad != "" {
		targets.GlobalLog = filepath.Join(ad, rec.Timestamp.Format("2006-01")+".jsonl")
	}

	_, err := rules.PersistRecord(rec, targets)
	return err
}

// buildResolveRecord converts the per-source resolutions into a combined audit
// record.
func buildResolveRecord(repoAbs, profileName string, ress []sourceResolution, now time.Time) rules.ResolveRecord {
	parts := make([]rules.RecordPart, 0, len(ress))
	for _, r := range ress {
		parts = append(parts, rules.RecordPart{Source: r.Source, Res: r.Res})
	}
	return rules.NewResolveRecord(repoAbs, profileName, parts, now)
}

var rulesBuildCmd = &cobra.Command{
	Use:   "build",
	Short: "Generate the signals.yaml resolution cache for a rules tree",
	Long: `Walk a rules tree, parse every rule's front-matter, and write a
pre-resolved signals.yaml cache so subsequent "weft rules resolve" runs skip the
tree walk. The cache is an optimization only: resolve self-heals a stale or
missing cache, so building by hand is never required for correctness.

Examples:
  weft rules build --rules-root ./dev
  weft rules build --rules-root ./dev -o /tmp/signals.yaml`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if rulesBuildRoot == "" {
			return fmt.Errorf("--rules-root is required")
		}
		rootAbs, err := expandAndAbs(rulesBuildRoot)
		if err != nil {
			return fmt.Errorf("resolving rules root: %w", err)
		}
		cache, skipped, err := rules.BuildCache(rootAbs, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("building cache: %w", err)
		}
		outPath := rules.DefaultCachePath(rootAbs)
		if rulesBuildOutput != "" {
			if outPath, err = expandAndAbs(rulesBuildOutput); err != nil {
				return fmt.Errorf("resolving output path: %w", err)
			}
		}
		if err := cache.Save(outPath); err != nil {
			return fmt.Errorf("writing cache: %w", err)
		}

		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "wrote %d label(s) to %s\n", len(cache.Labels), outPath)
		for _, s := range skipped {
			fmt.Fprintf(out, "  skipped %s: %s\n", s.Path, s.Reason)
		}
		return nil
	},
}

// namedRoot is a rules tree to resolve, optionally tagged with the profile
// source it came from (empty for an explicit --rules-root).
type namedRoot struct {
	Name string
	Root string
}

// sourceResolution is one rules tree's resolution result.
type sourceResolution struct {
	Source string
	Root   string
	Res    rules.Resolution
	Status rules.CacheStatus
}

// resolveRootSpecs determines which rules tree(s) to resolve: the explicit
// --rules-root when set, otherwise the active profile's sources in priority
// order. profileName is empty in the explicit-root case.
func resolveRootSpecs() (roots []namedRoot, profileName string, err error) {
	if rulesRoot != "" {
		rootAbs, absErr := expandAndAbs(rulesRoot)
		if absErr != nil {
			return nil, "", fmt.Errorf("resolving rules root: %w", absErr)
		}
		return []namedRoot{{Root: rootAbs}}, "", nil
	}

	profileName = activeProfileName()
	if profileName == "" {
		return nil, "", fmt.Errorf("no active profile; pass --rules-root or run 'weft profile use <name>'")
	}
	srcs, srcErr := profileSourcesByPriority(profileName)
	if srcErr != nil {
		return nil, "", srcErr
	}
	if len(srcs) == 0 {
		return nil, "", fmt.Errorf("active profile %q has no resolvable sources", profileName)
	}
	roots = make([]namedRoot, 0, len(srcs))
	for _, s := range srcs {
		roots = append(roots, namedRoot{Name: s.Name, Root: locate.ExpandHome(s.Root)})
	}
	return roots, profileName, nil
}

// profileSourcesByPriority returns the profile's registered sources sorted into
// priority (low→high) order. Sources named by the profile but absent from the
// registry are skipped with a warning.
func profileSourcesByPriority(profileName string) ([]source.Source, error) {
	pm, err := newProfileManager()
	if err != nil {
		return nil, err
	}
	p, err := pm.Get(profileName)
	if err != nil {
		return nil, fmt.Errorf("loading profile %q: %w", profileName, err)
	}
	reg, err := newRegistry()
	if err != nil {
		return nil, err
	}
	all, err := reg.List()
	if err != nil {
		return nil, fmt.Errorf("listing sources: %w", err)
	}
	byName := make(map[string]source.Source, len(all))
	for _, s := range all {
		byName[s.Name] = s
	}
	srcs := make([]source.Source, 0, len(p.Sources))
	for _, name := range p.Sources {
		if s, ok := byName[name]; ok {
			srcs = append(srcs, s)
		} else {
			fmt.Fprintf(os.Stderr, "weft: profile source %q not registered; skipping\n", name)
		}
	}
	source.SortByPriority(srcs)
	return srcs, nil
}

// resolveAcrossRoots resolves each root against the repo in order. A failure on
// an explicit (unnamed) root is fatal; a failure on a named profile source is
// skipped with a warning so one bad source cannot abort the whole resolve.
func resolveAcrossRoots(repoAbs string, roots []namedRoot, opts rules.CacheOptions) ([]sourceResolution, error) {
	ctx, err := rules.BuildContext(repoAbs)
	if err != nil {
		return nil, fmt.Errorf("inspecting repo %s: %w", repoAbs, err)
	}
	ev, err := rules.NewCELEvaluator()
	if err != nil {
		return nil, err
	}

	out := make([]sourceResolution, 0, len(roots))
	for _, nr := range roots {
		res, status, resErr := rules.ResolveWithCache(nr.Root, ctx, ev, opts)
		if resErr != nil {
			if nr.Name == "" {
				return nil, fmt.Errorf("resolving rules: %w", resErr)
			}
			fmt.Fprintf(os.Stderr, "weft: skipping source %q: %v\n", nr.Name, resErr)
			continue
		}
		out = append(out, sourceResolution{Source: nr.Name, Root: nr.Root, Res: res, Status: status})
	}
	return out, nil
}

// layerBundles concatenates the per-source bundles in resolution (priority)
// order, separated by blank lines, dropping empties.
func layerBundles(ress []sourceResolution) string {
	parts := make([]string, 0, len(ress))
	for _, r := range ress {
		if b := r.Res.Bundle(); b != "" {
			parts = append(parts, b)
		}
	}
	return strings.Join(parts, "\n\n")
}

// profileResolveManifest wraps per-source manifests for a profile-derived
// resolve.
type profileResolveManifest struct {
	GeneratedAt time.Time        `json:"generated_at"`
	RepoRoot    string           `json:"repo_root"`
	Profile     string           `json:"profile"`
	Sources     []rules.Manifest `json:"sources"`
}

// printResolveManifest emits the JSON audit manifest. A single explicit
// --rules-root prints the flat per-tree manifest; a profile-derived resolve
// prints the wrapped per-source form.
func printResolveManifest(out io.Writer, ress []sourceResolution, repoAbs, profileName string) error {
	now := time.Now().UTC()
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")

	if profileName == "" && len(ress) == 1 {
		m := rules.NewManifest(ress[0].Res, ress[0].Root, repoAbs, now).WithCache(ress[0].Status)
		return enc.Encode(m)
	}

	wrap := profileResolveManifest{GeneratedAt: now, RepoRoot: repoAbs, Profile: profileName}
	for _, r := range ress {
		wrap.Sources = append(wrap.Sources, rules.NewManifest(r.Res, r.Root, repoAbs, now).WithCache(r.Status))
	}
	return enc.Encode(wrap)
}

func init() {
	rulesResolveCmd.Flags().StringVar(&rulesRoot, "rules-root", "", "rules tree to resolve against (default: active profile's sources)")
	rulesResolveCmd.Flags().BoolVar(&rulesShowManife, "manifest", false, "print the JSON audit manifest instead of the assembled bundle")
	rulesResolveCmd.Flags().BoolVar(&rulesNoCache, "no-cache", false, "bypass the signals.yaml cache and resolve from the tree")
	rulesResolveCmd.Flags().BoolVar(&rulesRebuild, "rebuild-cache", false, "ignore any existing cache and regenerate it")
	rulesResolveCmd.Flags().StringVar(&rulesCachePath, "cache", "", "cache file path (only with --rules-root; default: <rules-root>/signals.yaml)")
	rulesResolveCmd.Flags().BoolVar(&rulesRecord, "record", false, "append a deduped audit record to <repo>/.weft/ and the global ~/.config/weft/audit rollup")
	rulesResolveCmd.Flags().BoolVar(&rulesNoProject, "no-project", false, "do not append this repository's own instruction files")
	rulesResolveCmd.Flags().BoolVar(&rulesNoWork, "no-work", false, "do not append the repo's work-plane knowledge base (~/weft/work/projects/<repo>/kb)")

	rulesBuildCmd.Flags().StringVar(&rulesBuildRoot, "rules-root", "", "path to the rules tree to index (required)")
	rulesBuildCmd.Flags().StringVarP(&rulesBuildOutput, "output", "o", "", "cache output path (default: <rules-root>/signals.yaml)")

	rulesCmd.AddCommand(rulesResolveCmd)
	rulesCmd.AddCommand(rulesBuildCmd)
	rootCmd.AddCommand(rulesCmd)
}
