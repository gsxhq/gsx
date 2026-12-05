package gen

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/gsxhq/gsx/internal/attrclass"
	"github.com/gsxhq/gsx/internal/codegen"
	"github.com/gsxhq/gsx/internal/diag"
	"github.com/gsxhq/gsx/internal/fullmin"
	"github.com/gsxhq/gsx/internal/gsxfmt"
	"github.com/gsxhq/gsx/internal/pretty"
	"github.com/gsxhq/gsx/internal/rawfmt"
	"golang.org/x/term"
)

// Option configures Main. It is the option SHAPE for the gen composition root;
// no real options exist in this slice (opts currently do nothing). The
// extension seam — WithFilters / WithClassMerger, which will let a custom gsx
// binary swap the hardcoded codegen std for project-specific filters and a
// class merger — lands in a later slice.
type Option func(*config)

// config holds the resolved options for a Main invocation.
//
// filterPkgs is the ordered, de-duplicated list of filter-package import paths
// registered via WithFilters; it flows down to codegen with LAST-WINS name
// precedence (overrides go last). When empty, the stock binary == std codegen.
//
// errs collects option-construction problems (e.g. a bad WithFilters marker) so
// the run can fail with a clear message instead of silently dropping the option.
type config struct {
	filterPkgs []string
	aliases    []codegen.FilterAlias
	// renderers is the ordered [renderers]/WithRenderer registration list: the
	// file layer's registrations come first, option-layer ones appended after
	// (last-wins per TypeKey at harvest, matching aliases' convention). It is
	// carried on the config, folded into computeKey (see cachekey.go), and
	// threaded into codegen.Options.Renderers (generateModule's genOpts,
	// gen/cache.go); actually CONSULTING the harvested renderers at a render
	// boundary lands separately.
	renderers      []codegen.RendererAlias
	cssMin         func(string) (string, error)
	jsMin          func(string) (string, error)
	cssFmt         rawfmt.Formatter
	jsFmt          rawfmt.Formatter
	urlRules       attrclass.RuleSet
	urlTagRules    map[string]attrclass.RuleSet // url rules scoped to one element
	urlPresets     []string                     // names of enabled url-attribute presets (e.g. "htmx"): a preset is a predicate the classifier and runtime apply by name
	errs           []error
	printWidth     int                     // gsx.toml [formatter] print_width; 0 means "unset" → pretty.DefaultPrintWidth at use
	tabWidth       int                     // gsx.toml [formatter] tab_width; 0 means "unset" → pretty.DefaultTabWidth at use
	importsMode    gsxfmt.ImportsMode      // gsx.toml [formatter] imports; Unset → goimports at use
	cssMinLevel    MinifyLevel             // <style> minification level (zero = MinifyNone)
	jsMinLevel     MinifyLevel             // <script> minification level (zero = MinifyNone)
	minifyLevelSet bool                    // true once an option (WithMinifyLevel) pinned the levels
	classMerger    *codegen.ClassMergerRef // configured class merger (option or toml); nil = default

	serialization    Serialization // tag-shape serialization; zero = canonical
	serializationSet bool          // true once WithSerialization pinned it

	lint diag.LintPolicy // [lint] table merged with WithLint; nil = every lint at its default
}

// effectivePrintWidth returns the configured print width, defaulting to
// pretty.DefaultPrintWidth when unset (zero or negative).
func (c config) effectivePrintWidth() int {
	if c.printWidth <= 0 {
		return pretty.DefaultPrintWidth
	}
	return c.printWidth
}

// effectiveImportsMode returns the configured import-handling mode, defaulting
// to goimports (remove unused + reorder) when unset — matching gopls, where
// organizing imports is the norm and plain gofmt is the opt-out.
func (c config) effectiveImportsMode() gsxfmt.ImportsMode {
	return c.importsMode.Or(gsxfmt.DefaultImportsMode)
}

// hasCustomMinifier reports whether config carries a user-supplied minifier.
// Built-in full minification is selected by the levels and remains cacheable.
func (c config) hasCustomMinifier() bool {
	return c.cssMin != nil || c.jsMin != nil
}

// effectiveCSSMin returns the CSS minifier to thread into codegen when the gate
// is on: a custom WithCSSMinifier wins; else the MinifyFull level installs the
// built-in aggressive minifier; else nil (the gate runs the built-in SAFE pass).
// Cache admission uses hasCustomMinifier so built-in full minification remains
// cacheable while user functions bypass the cache.
func (c config) effectiveCSSMin() func(string) (string, error) {
	if c.cssMin != nil {
		return c.cssMin
	}
	if c.cssMinLevel == MinifyFull {
		return fullmin.CSS
	}
	return nil
}

// effectiveJSMin mirrors effectiveCSSMin for <script> JS.
func (c config) effectiveJSMin() func(string) (string, error) {
	if c.jsMin != nil {
		return c.jsMin
	}
	if c.jsMinLevel == MinifyFull {
		return fullmin.JS
	}
	return nil
}

// effectiveJSONMin returns the JSON minifier to thread into codegen for
// JSON-shaped bodies (a data-island <script> and a JSON-shaped js`…`
// attribute value). JSON has no separate level of its own: it follows the JS
// gate, one level for both. There is no custom-override knob for JSON yet
// (unlike cssMin/jsMin), so MinifyFull is the only case that installs a
// minifier here.
func (c config) effectiveJSONMin() func(string) (string, error) {
	if c.jsMinLevel == MinifyFull {
		return fullmin.JSON
	}
	return nil
}

// classifier builds the resolved Classifier from the accumulated options. A
// config with no attr options yields a built-ins-only Classifier.
func (cfg *config) classifier() *attrclass.Classifier {
	return attrclass.New(attrclass.Rules{URL: cfg.urlRules, URLTags: cfg.urlTagRules, Presets: cfg.urlPresets})
}

// Main is the gsx process entry point: it builds a config from opts (currently
// a no-op), runs the CLI, and exits with the resulting code. All logic lives in
// the testable run; Main stays tiny so tests never call os.Exit.
func Main(opts ...Option) {
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}
	os.Exit(runConfig(os.Args[1:], os.Stdout, os.Stderr, cfg))
}

// run parses args, dispatches the command, and returns the process exit code
// (0 ok, 1 problems, 2 usage). It writes user-facing output to stdout and
// diagnostics to stderr, and never calls os.Exit so tests can drive it directly.
//
// Global flags may precede the command: -C <dir> (chdir before resolving path
// args), -q (quiet), -v (verbose). The chdir is restored before returning so a
// single process may invoke run repeatedly (e.g. tests) without leaking cwd.
func run(args []string, stdout, stderr io.Writer) int {
	return runConfig(args, stdout, stderr, config{})
}

// runConfig is run with an explicit config: it carries the resolved options
// (filterPkgs, option-construction errs) from Main down to the generate path.
// run delegates to it with a zero config (stock std codegen) so existing
// callers and tests can drive the CLI without building options.
func runConfig(args []string, stdout, stderr io.Writer, cfg config) int {
	// Surface any option-construction errors (e.g. a bad WithFilters marker)
	// before doing any work, so a misconfigured custom binary fails clearly.
	if len(cfg.errs) > 0 {
		for _, e := range cfg.errs {
			fmt.Fprintf(stderr, "gsx: %v\n", e)
		}
		return 2
	}
	fs := flag.NewFlagSet("gsx", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printUsage(stderr) }
	var (
		chdir   string
		quiet   bool
		verbose bool
	)
	fs.StringVar(&chdir, "C", "", "change to `dir` before running")
	fs.BoolVar(&quiet, "q", false, "quiet: suppress success output")
	fs.BoolVar(&verbose, "v", false, "verbose: list each written file")

	if err := fs.Parse(args); err != nil {
		// flag already printed the error and (for -h) the usage to stderr.
		if err == flag.ErrHelp {
			printUsage(stdout)
			return 0
		}
		return 2
	}

	rest := fs.Args()
	if len(rest) == 0 {
		printUsage(stdout)
		return 0
	}

	// workDir is the absolute directory that relative path arguments and gsx.toml
	// discovery resolve against: -C selects it, otherwise it is the process cwd at
	// startup. We deliberately do NOT os.Chdir — that mutates process-global state,
	// making the command non-reentrant and the in-process test suite unsafe to run
	// in parallel. Each command resolves its own paths against workDir instead.
	workDir, err := filepath.Abs(".")
	if err != nil {
		fmt.Fprintf(stderr, "gsx: %v\n", err)
		return 2
	}
	if chdir != "" {
		workDir, err = filepath.Abs(chdir)
		if err != nil {
			fmt.Fprintf(stderr, "gsx: -C %s: %v\n", chdir, err)
			return 2
		}
		if fi, statErr := os.Stat(workDir); statErr != nil || !fi.IsDir() {
			fmt.Fprintf(stderr, "gsx: -C %s: not a directory\n", chdir)
			return 2
		}
	}

	cmd, cmdArgs := rest[0], rest[1:]
	switch cmd {
	case "generate":
		// Only generate, dev and info consume gsx.toml; config-agnostic commands
		// (version/help/clean/fmt/lsp) must not load it, so a malformed config
		// can't break them. The working directory's config is resolved here so
		// a malformed file is a usage error (exit 2) before any work; each
		// discovered module then resolves its OWN gsx.toml inside runGenerate
		// (discoveredModuleConfig), since one walk may span several modules.
		if _, _, err := resolveConfig(cfg, workDir); err != nil {
			fmt.Fprintf(stderr, "gsx: %v\n", err)
			return 2
		}
		return runGenerate(cmdArgs, stdout, stderr, quiet, verbose, false, cfg, workDir)
	case "dev":
		devWorkDir := workDir
		if len(cmdArgs) > 0 && !strings.HasPrefix(cmdArgs[0], "-") {
			devWorkDir = absPaths(workDir, cmdArgs[:1])[0]
			cmdArgs = cmdArgs[1:]
		}
		// The [dev] table comes from the working directory's gsx.toml (resolved
		// here, so a malformed file is a usage error); codegen config is
		// resolved per module inside the watch session.
		_, configPath, err := resolveConfig(cfg, devWorkDir)
		if err != nil {
			fmt.Fprintf(stderr, "gsx: %v\n", err)
			return 2
		}
		return runDev(cmdArgs, stdout, stderr, cfg, devTomlFor(configPath), devWorkDir)
	case "clean":
		return runClean(cmdArgs, stdout, stderr)
	case "info":
		// Anchor the go/packages load at workDir (the -C dir, else startup cwd).
		merged, configPath, err := resolveConfig(cfg, workDir)
		if err != nil {
			fmt.Fprintf(stderr, "gsx: %v\n", err)
			return 2
		}
		return runInfo(stdout, stderr, workDir, configPath, merged.filterPkgs, merged.aliases, merged.renderers, merged.classifier(), merged.lint, cmdArgs, merged.cssMinLevel, merged.jsMinLevel, merged.effectivePrintWidth())
	case "fmt":
		// fmt respects gsx.toml printWidth/tabWidth per-file (via formatSettingsFor
		// inside runFmt) and tolerates a malformed config. The CSS/JS formatter
		// overrides are programmatic options (no gsx.toml entry), so they come
		// from cfg directly — not resolveConfig (which would hard-fail on a bad
		// config).
		//
		// The syntactic unused-import analysis is best-effort: resolveConfig
		// only feeds it (Classifier/Aliases/FilterPkgs — the knobs
		// that affect skeleton import references), resolved per module root
		// since one fmt walk may span several modules. ClassMerger and minify
		// are emit-only and are deliberately omitted, to avoid an unwanted
		// extra package load. On a malformed config we fall back to the builtin
		// classifier; files using named filters still skeletonize fine
		// (buildSkeleton tolerates unknown filters).
		fmtOpts := func(root string) codegen.Options {
			merged, _, cerr := resolveConfig(cfg, root)
			if cerr != nil {
				return codegen.Options{Classifier: attrclass.Builtin()}
			}
			return codegen.Options{
				Classifier: merged.classifier(),
				Aliases:    merged.aliases,
				FilterPkgs: merged.filterPkgs,
			}
		}
		return runFmt(os.Stdin, stdout, stderr, cmdArgs, cfg.cssFmt, cfg.jsFmt, fmtOpts, workDir)
	case "fix":
		return runFix(cmdArgs, stdout, stderr, workDir)
	case "init":
		return runInit(cmdArgs, os.Stdin, stdout, stderr, workDir)
	case "lsp":
		// lsp resolves gsx.toml per-file (best-effort) and merges these compiled-in
		// opts under it; cfg.errs are already surfaced at the top of runConfig.
		return runLSP(os.Stdin, stdout, stderr, cfg, cmdArgs)
	case "version":
		fmt.Fprintln(stdout, version())
		return 0
	case "help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "gsx: unknown command %q\nRun 'gsx help' for usage.\n", cmd)
		return 2
	}
}

// resolveConfig discovers a gsx.toml from the (post-chdir) working dir, loads it
// as the BASE config, and merges the programmatic optCfg ON TOP so opts win under
// the existing last-wins resolution. It returns the merged config and the
// discovered path ("" when none found, which info reports as "config: none").
//
// It is called ONLY by the commands that consume config (generate, info) — not
// by version/help/clean/fmt/lsp — so a malformed/ typo'd gsx.toml cannot break a
// config-agnostic command. A LOAD error (malformed TOML / unknown key / bad
// alias) is returned naming the path so the caller can fail clearly (exit 2).
//
// With no gsx.toml this is a no-op returning optCfg unchanged and an empty path,
// preserving byte-identical stock behavior. The resolved values populate the
// SAME config fields opts already do, so the cache key folds a config change
// automatically (no separate config hash). Option-construction errs on optCfg are
// already surfaced at the top of runConfig before dispatch, so they need no
// recheck here.
func resolveConfig(optCfg config, workDir string) (merged config, configPath string, err error) {
	// Layer 1: file defaults (base is the zero config when no gsx.toml exists).
	// Discovery starts at workDir (-C dir, else startup cwd) and walks up.
	var base config
	path, ok := discoverConfig(workDir)
	if ok {
		base, err = loadConfig(path)
		if err != nil {
			return config{}, "", err
		}
		configPath = path
	}
	// Layer 3: env overrides the file. Applied to base BEFORE the merge so the
	// final precedence is option > env > config (mergeConfig lets opts win).
	base, err = applyEnvOverrides(base)
	if err != nil {
		return config{}, "", err
	}
	// Layer 2: programmatic options win (existing last-wins merge).
	return mergeConfig(base, optCfg), configPath, nil
}

// runClean implements the `clean` command. Currently the only flag is --cache,
// which removes the gsx cache directory (resolved via cacheDir). When the cache
// is disabled no-ops are printed and the function returns 0. Without any flags
// the usage for `clean` is printed and the function returns 0.
func runClean(args []string, stdout, stderr io.Writer) int {
	cfs := flag.NewFlagSet("clean", flag.ContinueOnError)
	cfs.SetOutput(stderr)
	var cache bool
	cfs.BoolVar(&cache, "cache", false, "remove the gsx cache directory")
	if err := cfs.Parse(args); err != nil {
		return 2
	}
	if !cache {
		fmt.Fprint(stdout, "gsx clean: no flags given.\n\nUsage:\n\tgsx clean --cache   remove the gsx cache directory\n")
		return 0
	}
	dir, enabled := cacheDir()
	if !enabled {
		fmt.Fprintln(stdout, "gsx clean: cache is disabled (GSXCACHE=off or no usable cache dir); nothing to remove")
		return 0
	}
	// If the directory doesn't exist there's nothing to remove — success.
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		fmt.Fprintf(stdout, "gsx clean: cache dir does not exist: %s\n", dir)
		return 0
	}
	// Require the CACHEDIR.TAG sentinel to prevent accidentally nuking a
	// non-cache dir (e.g. GSXCACHE=$HOME would otherwise delete $HOME).
	tag := filepath.Join(dir, "CACHEDIR.TAG")
	if _, err := os.Stat(tag); os.IsNotExist(err) {
		fmt.Fprintf(stderr, "gsx: refusing to remove %q: not a gsx cache dir (no CACHEDIR.TAG)\n", dir)
		return 1
	}
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintf(stderr, "gsx: clean --cache: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "removed gsx cache: %s\n", dir)
	return 0
}

// runGenerate runs the generate command over paths (default ["."]) and prints a
// summary. It distinguishes a usage error (a path that does not exist →
// discovery fails → exit 2) from a codegen error (one or more error-severity
// diagnostics → exit 1). Success returns 0.
// noCache bypasses the content-hash cache and forces a full regeneration.
// renderers flows into both the cache key (computeKey, via generateCached) and
// codegen.Options.Renderers (generateModule's genOpts, gen/cache.go): a
// registered renderer's package now joins the module's ONE packages.Load and
// its rendererTable is harvested, but nothing yet CONSULTS that table at a
// render boundary — that consumer lands in a later slice.
func runGenerate(args []string, stdout, stderr io.Writer, quiet, verbose, noCache bool, optCfg config, workDir string) int {
	gfs := flag.NewFlagSet("generate", flag.ContinueOnError)
	gfs.SetOutput(stderr)
	var nocacheFlag bool
	var jsonFlag bool
	var watchFlag bool
	var formatFlag string
	// -q/-v are output flags that belong to generate (cf. `go build -v`), so they
	// work in any position after the command. Their defaults are the global
	// values, which OR-combines a global `gsx -v generate` with a per-command
	// `gsx generate -v` — either turns the behaviour on.
	quietFlag, verboseFlag := quiet, verbose
	gfs.BoolVar(&nocacheFlag, "no-cache", noCache, "bypass the content-hash cache; regenerate all")
	gfs.BoolVar(&jsonFlag, "json", false, "emit diagnostics as a JSON array to stdout")
	gfs.BoolVar(&watchFlag, "watch", false, "watch sources and regenerate on change (long-lived)")
	gfs.StringVar(&formatFlag, "format", "", "output format for --watch: \"ndjson\" for machine consumption")
	gfs.BoolVar(&quietFlag, "q", quiet, "quiet: suppress success output")
	gfs.BoolVar(&verboseFlag, "v", verbose, "verbose: list each written file")
	// Partition args into flag tokens (starting with "-") and positional paths
	// so that flags work in any position relative to path arguments.
	// Note: only boolean flags are supported here; -flag value pairs are not.
	var flagArgs, paths []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			paths = append(paths, a)
		}
	}
	if err := gfs.Parse(flagArgs); err != nil {
		return 2
	}
	// Anchor relative path arguments (and the default ".") at workDir, then hand
	// absolute paths to discovery/codegen — so resolution never consults the
	// process-global cwd.
	paths = absPaths(workDir, paths)
	if !nocacheFlag {
		defer trimPersistentCache()
	}
	if watchFlag {
		return runWatch(watchConfig{
			paths: paths, format: formatFlag,
			stdout: stdout, stderr: stderr, quiet: quiet, verbose: verbose,
			moduleConfig: discoveredModuleConfig(optCfg, nocacheFlag),
		})
	}
	// Each discovered module resolves its own gsx.toml (walking up from its
	// root) under optCfg. The cache is bypassed when --no-cache is set OR when
	// a custom minifier is configured: user funcs are not hashable, unlike
	// built-in full minifiers.
	res, report, err := generateCachedWithReport(paths, discoveredModuleConfig(optCfg, nocacheFlag))

	// Operational errors (I/O, module-graph failures): these are not diagnostics.
	// Print each with the gsx: prefix and return early.
	if len(res.Errs) > 0 {
		for _, e := range res.Errs {
			fmt.Fprintf(stderr, "gsx: %v\n", e)
		}
		return 1
	}
	// If generate failed with no operational errors and no error diagnostics,
	// it must be a discovery/usage error (e.g. path does not exist).
	if err != nil && !anyErrorDiag(res.Diags) {
		fmt.Fprintf(stderr, "gsx: %v\n", err)
		return 2
	}

	// Sort the merged diagnostics deterministically: filename→line→column.
	sort.SliceStable(res.Diags, func(i, j int) bool {
		a, b := res.Diags[i].Start, res.Diags[j].Start
		if a.Filename != b.Filename {
			return a.Filename < b.Filename
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})

	// Render diagnostics.
	if jsonFlag {
		// JSON mode: write to stdout, nothing to stderr.
		_ = diag.RenderJSON(stdout, res.Diags)
	} else if isTTY(stderr) {
		// Rich mode: rustc-style with source snippet + caret.
		src := func(name string) ([]byte, bool) {
			b, e := os.ReadFile(name)
			return b, e == nil
		}
		diag.RenderRich(stderr, res.Diags, src)
	} else {
		// Compact mode: one line per diagnostic.
		diag.RenderCompact(stderr, res.Diags)
	}

	// Exit 1 if any error-severity diagnostic.
	if anyErrorDiag(res.Diags) {
		return 1
	}

	// JSON mode owns stdout: the array is its entire content.
	if quietFlag || jsonFlag {
		return 0
	}
	if verboseFlag {
		for _, line := range report.verboseLines() {
			fmt.Fprintln(stdout, line)
		}
		for _, w := range res.Written {
			fmt.Fprintln(stdout, w)
		}
		for _, r := range res.Removed {
			fmt.Fprintf(stdout, "removed %s\n", r)
		}
	}
	// Always report what happened — including a no-op run where everything was
	// already current — so a bare or -v run is never silently empty.
	n, u, rm := len(res.Written), res.UpToDate, len(res.Removed)
	var parts []string
	if n > 0 {
		parts = append(parts, fmt.Sprintf("wrote %d file(s)", n))
	}
	// Removed gsx-owned orphan .x.go (their .gsx was deleted) — reported
	// alongside written/up-to-date, following the same style.
	if rm > 0 {
		parts = append(parts, fmt.Sprintf("removed %d file(s)", rm))
	}
	if u > 0 {
		parts = append(parts, fmt.Sprintf("%d up to date", u))
	}
	if len(parts) > 0 {
		fmt.Fprintf(stdout, "gsx: %s\n", strings.Join(parts, ", "))
	}
	return 0
}

// isTTY reports whether v is an *os.File open on a terminal. A character-device
// check is not enough: /dev/null and /dev/zero are character devices too. The
// fd is read through SyscallConn because Fd() would switch it to blocking mode.
func isTTY(v any) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	tty := false
	if err := rc.Control(func(fd uintptr) { tty = term.IsTerminal(int(fd)) }); err != nil {
		return false
	}
	return tty
}

// bareVersion reports just the gsx module version (e.g. "v1.2.3"), or "(devel)"
// when none is embedded. It is the one-line form embedded by `info`; the
// `version` command uses the richer banner from version().
func bareVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" {
			return v
		}
	}
	return "(devel)"
}

// version reports the gsx version banner for the `version` command. It reads the
// build info's main-module version, or "(devel)" when none is embedded (e.g.
// `go run` or a local build), and enriches it with the VCS revision/time/dirty
// state and the Go toolchain version when available — so a dev build still
// reports a useful commit for bug reports. The banner already begins with
// "gsx "; callers embedding a one-line version should use bareVersion instead.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "gsx (devel)"
	}
	return formatBuildVersion(info)
}

// formatBuildVersion renders the multi-line version banner from build info. It
// is split out from version() so it can be tested deterministically with a
// synthetic *debug.BuildInfo rather than the ambient build environment.
func formatBuildVersion(info *debug.BuildInfo) string {
	ver := info.Main.Version
	if ver == "" {
		ver = "(devel)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "gsx %s", ver)

	// Extract VCS settings (present when built with buildvcs from a repo).
	var rev, vcsTime string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.time":
			vcsTime = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" {
		short := rev
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, "\n  commit: %s", short)
		var paren []string
		if vcsTime != "" {
			paren = append(paren, vcsTime)
		}
		if dirty {
			paren = append(paren, "dirty")
		}
		if len(paren) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(paren, ", "))
		}
	}
	if info.GoVersion != "" {
		fmt.Fprintf(&b, "\n  go:     %s", info.GoVersion)
	}
	return b.String()
}

// printUsage writes the top-level usage text listing the available commands.
func printUsage(w io.Writer) {
	fmt.Fprint(w, `gsx — JSX-like HTML templating for Go.

Usage:
	gsx [global flags] <command> [arguments]

Commands:
	generate [paths...]   generate .x.go from .gsx files (default: .)
	dev [flags]           warm generate + build-then-swap server + browser reload (dev loop)
	fmt [paths...]        format .gsx files (canonical, idempotent; -stdin-filename reads stdin)
	fix whitespace [paths...]  fix line breaks that render a space before punctuation (run before fmt when upgrading)
	init [dir]            scaffold a gsx + Vite starter app (--template, --module)
	clean --cache         remove the gsx cache directory
	info                  list the resolved pipeline filters
	lsp                   run the language server over stdio (JSON-RPC)
	version               print the gsx version
	help                  show this help

Global flags (must precede the command):
	-C dir   change to dir before running

generate flags (accepted in any position):
	-q       quiet: suppress success output
	-v       verbose: list each written file
	--json   emit diagnostics as a JSON array to stdout
	--no-cache   bypass the content-hash cache; regenerate all
`)
}
