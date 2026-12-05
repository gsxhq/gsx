package codegen

import (
	"bytes"
	"fmt"
	"go/token"
	"go/types"
	goversion "go/version"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gsxhq/gsx/internal/attrclass"
	"github.com/gsxhq/gsx/internal/diag"
	"github.com/gsxhq/gsx/internal/sourceview"
)

// DirOptions overrides Module-level options for a single package dir. The zero
// value means "inherit from Options".
//
// FilterPkgs, when non-nil, replaces Options.FilterPkgs for this dir's filter
// table. It must name only packages the Module already loaded — i.e. packages
// reachable from Options.FilterPkgs, Options.LoadPkgs, or the module's own
// "./..." — because the table is harvested from the loaded types with NO
// packages.Load. Naming an unloaded package is a hard error, never an empty
// table: a silently-empty table would make a "this filter must be rejected"
// test pass for the wrong reason.
type DirOptions struct {
	FilterPkgs  []string              // nil = inherit Options.FilterPkgs
	ClassMerger *ClassMergerRef       // nil = inherit Options.ClassMerger
	Classifier  *attrclass.Classifier // nil = inherit Options.Classifier
	// URLPresets names the url-attribute presets in effect for this dir (nil =
	// inherit Options.URLPresets). It is the string-identity companion to
	// Classifier: the Classifier carries the EXPANDED rules a preset contributes,
	// but the preset NAMES (e.g. "htmx") are retained separately here so a consumer
	// like the LSP can answer "is the htmx preset on?" without reverse-engineering
	// it from rule contents. See Module.urlPresetsFor.
	URLPresets []string
	// VerbatimTags, when non-nil, overrides Options.VerbatimTags for this dir's
	// tag-shape serialization (nil = inherit Options.VerbatimTags).
	VerbatimTags *bool
}

// Options configures a Module. ModuleRoot is the absolute module root (dir
// containing go.mod); ModulePath is its declared module path (from go.mod).
type Options struct {
	ModuleRoot string
	ModulePath string
	// GoCommandContext, when non-nil, supplies the immutable Go environment and
	// launcher snapshot used by normal-mode source selection. Pre-analysis
	// callers such as the persistent cache capture it once and use the same
	// context for their metadata queries, preventing split build universes.
	GoCommandContext *GoCommandContext
	// SourceManifest, when non-nil, is the immutable sourceview already consumed
	// by a pre-analysis cache metadata query. Normal codegen reuses that exact
	// manifest rather than independently walking the module a second time.
	SourceManifest *sourceview.Manifest
	// SourceOnly makes in-memory .gsx overrides the complete package source
	// universe. It is reserved for Bundle-backed virtual generation where no
	// host filesystem source may participate.
	SourceOnly bool
	// IndexGoPackages makes every check of a Go-only main-module package record
	// the identifier maps the symbol graph indexes, so GoPackageIndex (and a
	// Go-only PackageShard) indexes the very package importers bound to, checked
	// once. The language server sets it. Without it no maps are recorded — the
	// generate and watch paths never index, and a long-lived Module would hold
	// them for nothing — and GoPackageIndex refuses.
	IndexGoPackages bool
	// AnalysisWorkers caps how many packages one walk (Packages,
	// ReferenceShards) analyzes at once. 0 means GSX_ANALYSIS_WORKERS, else 8.
	// Internal perf knob, like GSX_FSET_REBUILD_BYTES: it changes how fast a
	// walk runs, never what it returns.
	AnalysisWorkers int
	// FilterPkgs is the module-wide filter set: it is both loaded into the
	// external importer AND harvested into the default filter table.
	FilterPkgs []string
	// LoadPkgs names extra packages to load into the external importer WITHOUT
	// giving them filter semantics. It is the union half of the union/per-dir
	// split: a caller that needs several dirs to see different filter tables
	// lists every filter package here (one load) and narrows each dir's table
	// via PerDir. A superset here is inert — it only makes more packages
	// importable — whereas a superset in a dir's table silently widens the
	// filter whitelist.
	LoadPkgs []string
	// PerDir maps a package dir to its option overrides. Keys are matched
	// against the dir strings passed to Generate/Package (cleaned), and are
	// also consulted for dirs reached transitively through imports, so an
	// imported sibling package resolves its own filter table. Unsupported in
	// Bundle mode (the Bundle carries exactly one prebuilt table).
	PerDir  map[string]DirOptions
	Aliases []FilterAlias
	// Renderers is the module-wide [renderers]/WithRenderer registration list:
	// each entry is harvested alongside FilterPkgs/Aliases (one packages.Load,
	// via harvestFilters) into the funcTables.renderers every dir's analyze
	// consults. Unlike FilterPkgs, Renderers has no PerDir override — a
	// registered renderer applies module-wide.
	Renderers  []RendererAlias
	Classifier *attrclass.Classifier
	// URLPresets names the module-wide url-attribute presets in effect (e.g.
	// "htmx"). It is the string-identity companion to Classifier: Classifier
	// carries the expanded rules; URLPresets retains the names so a consumer can
	// tell WHICH presets are on (see Module.urlPresetsFor / PackageResult.URLPresets).
	// A PerDir entry with non-nil URLPresets overrides this for that dir.
	URLPresets []string
	CSSMin     func(string) (string, error) // custom static-CSS minifier (nil = built-in when CSSMinify)
	JSMin      func(string) (string, error) // custom static-JS minifier (nil = built-in when JSMinify)
	// JSONMin minifies a JSON-shaped body (a data-island <script> and a
	// JSON-shaped js`…` attribute value). It follows the JS gate: callers set it
	// whenever JSMin's level is "full" (see gen's config.effectiveJSONMin), nil
	// otherwise. This field is consulted by cascadeJS and minifyJSSegmentsHoley
	// in jsmin to optimize JSON-valued attributes (htmx hx-vals/hx-headers/hx-vars).
	JSONMin   func(string) (string, error)
	CSSMinify bool // minify static <style> CSS
	JSMinify  bool // minify static <script> JS
	// VerbatimTags emits authored tag shapes verbatim instead of canonical
	// serialization; gsx.toml `serialization = "verbatim"`.
	VerbatimTags bool
	// Bundle, when non-nil, supplies the external importer and filter table
	// directly (a prebuilt Bundle) so the Module type-checks skeletons
	// with NO packages.Load / `go list` — the mode a WASM build uses. The Module
	// can additionally operate override-only when SourceOnly is set. Bundle mode
	// is GENERATION-ONLY: the bundle's *types.Package values live in a foreign
	// FileSet, so imported-object positions do not resolve against m.fset; use
	// Generate, not Package, in this mode.
	Bundle *Bundle
	// ClassMerger, when non-nil, names an exported package-level func of type
	// func([]string) string that codegen emits in place of gsx.DefaultClassMerge.
	// Codegen imports the package under the reserved alias _gsxcm and emits
	// _gsxcm.<FuncName> at every class merge site.
	ClassMerger *ClassMergerRef
	// Lint is the module's [lint] policy: it switches lint diagnostics off or
	// promotes them to errors in every diagnostic list the Module returns.
	Lint diag.LintPolicy
	// MetadataGraph, when non-nil, supplies the metadata-only package graph
	// the Module loads (gen serves it from the graph cache); nil lists it with
	// ListMetadataGraph. Unused in Bundle mode.
	MetadataGraph MetadataGraphSource
}

// Module is a warm, in-process analysis graph for one module root. It is the
// single analysis core consumed by generate, watch, the LSP, fmt, and the
// playground.
//
// Concurrency contract: the analysis gate (gate.go) orders every top-level
// entry point. Analyses — Package, Generate, typesPackage, GoPackageIndex,
// ReferenceScope and a walk's planning — enter it shared, as tasks, and run side
// by side. Everything that changes what analysis reads enters it exclusive, as
// a mutation, and runs alone: an entry point's prologue (the fset rebuild,
// applyDirty, the merger validation and the external importer's load, run
// only when one of them has work to do), AnalyzeEphemeral, the source
// refreshes, ResolveImportCandidates and the export-symbol reads. A pending
// mutation stops new tasks; the running ones finish first. The internal
// recursive path (typesPackageWith → analyze → moduleImporter.Import →
// typesPackageWith) never enters the gate: it runs on its entry point's, and
// entering again would deadlock behind a pending mutation.
//
// A walk — Packages, ReferenceShards, GenerateAll — is planned (plan.go) and
// run by a scheduler (scheduler.go): each package of the plan is a task of its
// own, entering the gate as one and holding a token of the process-wide
// analysis pool, so independent packages are analyzed side by side, up to
// Options.AnalysisWorkers at a time. Tasks whose analysis could reach an
// import cycle run one after another, in plan order. A walk's context is
// checked before each task starts and again once it holds its pool token:
// after a cancel no further package starts, the running ones finish (an
// analysis itself is not cancellable), and the walk returns ctx.Err(), never
// a partial answer. GenerateAll takes no context; its callers (GenerateDirs,
// the watch batch) write files serially, in plan order, after the walk.
//
// Every per-package result is published through a slot (slot.go; parallel
// analysis spec, section 4.1): pkgTypes, goPkgAnalyses, targetDeclTypes,
// configuredDeclTypes, pkgResults and parseCache are slot tables, and funcTbl,
// rendererPkgs, rendererTbl, classMergers, refGraph and dirFuncTbls are
// once-cells. mu
// guards every table, and is never held while a slot is computed or waited
// on. Each entry point starts a walk, which owns the slots it claims and
// finishes every one of them on every path; each analysis checks through an
// error frame of its own, so a package's errors are its own imports' (section
// 4.6). Tasks share those slots: two tasks joining one key compute it once.
//
// TryAnalyzeEphemeral is a non-blocking variant of the AnalyzeEphemeral entry
// point: it enters the gate with tryMutation and returns acquired=false rather
// than waiting when anything holds it. It composes with this contract — the
// ephemeral analysis is still a mutation and the gate stays non-reentrant;
// tryMutation only changes wait-vs-decline, never the invariant.
//
// Cache invalidation: SetOverride and ClearOverride compare against the frozen
// saved-source state beneath the buffer and return the exact sorted affected
// closure for effective byte or membership transitions. Package and Generate
// call applyDirty at the start of each run: it drops that
// reverse-reflexive-transitive closure from both type-package caches, then
// clears dirty. This means only the affected subgraph is re-type-checked;
// unchanged packages and the warm ext importer stay cached. An authored-Go
// override is settled first (settleGoOverrides): an edit that leaves the
// file's load header unchanged swaps its retained syntax in place, and only
// a change to what cmd/go reads reloads the world. A configured
// module-local renderer dir is the intentional exception: its result
// classification is module-wide, so its declaration/table caches and every
// retained package analysis are dropped while the ext importer stays warm.
// RefreshDiskSources is the explicit saved-source transition for watch events;
// RefreshDiskSourcesAndInvalidate is the atomic saved-source plus retained-fact
// transition used by concurrent callers such as the LSP. Invalidate is the
// public entry point for callers that only need to evict a directory without
// changing the source snapshot.
//
// FileSets: every project position lives in the Module-lifetime m.fset and
// every external one in the external world's FileSet (m.worldFset), which
// reserves the range above sharedWorldBase and is never rebuilt. The two
// ranges are disjoint, so positionResolver routes a Pos numerically and
// cross-package go-to-def resolves a sibling's or a dependency's obj.Pos() to
// its own source.
//
// Growth bounding: re-analyzing a project package each edit (applyDirty clears
// pkgTypes → re-parse into the same fset) accumulates fset entries
// (token.FileSet is append-only). maybeRebuildFset (called at the start of
// Package/Generate) bounds this: when project re-parse growth
// (fset.Base() - fsetBaseline, less the main-module syntax first parsed since
// the load) exceeds fsetRebuildBytes, rebuildFset replaces
// the fset AND drops every project cache holding positions into it TOGETHER,
// so nothing live holds positions into the discarded fset. It is a
// project-only reset: the external world and its types survive. The import
// graph, dirty set, and overrides survive (path/content-based). Do NOT rebuild
// the fset per edit, and never reset the fset while keeping pkgTypes,
// targetDeclTypes, pkgResults or project syntax: that would orphan their
// positions.
type Module struct {
	opts                      Options
	buildEnv                  []string                            // immutable process environment used by the Module's authoritative Go build selection
	buildEnvErr               error                               // immutable Open-time normal-mode environment validation; surfaced only by semantic cold loads
	goContext                 *GoCommandContext                   // complete Open-time Go command provenance; validated around every cold load
	bundleProjectImportChecks map[string]bundleProjectImportCheck // Bundle local-Go transitive GSX guard, versioned by source membership epoch
	overrides                 map[string][]byte                   // abs .gsx path -> in-memory source
	ephemeral                 map[string][]byte                   // one-shot source overlay for AnalyzeEphemeral; non-nil only while it runs (a mutation)
	ext                       types.Importer                      // lazily built external importer: extView behind the back-edge guard
	extView                   *externalView                       // external packages typed on demand over metadata, into the external world
	externalImportPaths       map[string]bool                     // exact path set of the metadata graph; safe retained superset for later GSX import edits
	externalBackedges         map[string][]string                 // external path -> transitive main-module imports; rejected semantic boundary
	metadata                  *metadataGraph                      // the metadata graph ext serves; published and dropped with ext
	extClosure                *metadataClosure                    // external closure of the configured packages resolved and every package type-checked since ext was published; guarded by mu
	sourcePackages            map[string]projectSourcePackage     // abs dir -> authoritative active compiled Go files from the metadata graph
	projectSyntax             *projectSyntaxSource                // the load's input to every sourcePackages syntax store; nil without a load
	sourcePackageDirs         map[string]string                   // exact module-local import path -> clean abs dir, built once with sourcePackages
	sourceGsxDirs             map[string]bool                     // authoritative module-owned dirs containing GSX source; public watch output filter
	savedSourceManifest       *sourceview.Manifest                // immutable explicitly-refreshed saved bytes/membership beneath overrides
	savedFileSnapshots        map[string]sourceview.FileSnapshot  // exact pre-manifest saved states captured when buffer authority begins
	sourceManifest            *sourceview.Manifest                // immutable facts published by the last successful cold source selection
	helperGoSourceManifest    *sourceview.Manifest                // latest authoritative immutable helper-name Go view; refreshed even when build selection stays warm
	directHelperGoViews       map[string]helperGoView             // abs dir -> immutable helper Go view keyed by its manifest identity
	sourceInventoryFacts      map[string]gsxSourceInventoryFact   // current per-GSX package/import facts, including unpublished overrides/disk refreshes
	sourceReloadReasons       map[string]sourceview.ReloadReason  // current path -> exact reason it differs incompatibly from sourceManifest
	sourceSnapshotEpoch       uint64                              // increments for every effective transition and first buffer-authority capture; guards coherent snapshot publication
	sourceManifestEpoch       uint64                              // increments when an override or saved-disk refresh changes package/import/path facts used by the cold manifest
	sourceInventoryReady      bool                                // distinguishes an authoritative empty selection from Bundle/uninitialized mode
	sourceInventoryDirty      bool                                // source selection or an unpublished import changed; rebuild before the next analysis
	goSourceReload            bool                                // an authored-Go transition changed what cmd/go reads; the authoritative cold overlay must reload
	goOverridesPending        map[string]bool                     // abs .go paths whose override transition is not yet reflected in helperGoSourceManifest or retained syntax; settled by settleGoOverridesLocked before the next analysis
	reloadAttribution         reloadAttribution                   // persisted cause of a pending Go-source reload; goSourceReload has no per-path memory of its own. Cleared alongside goSourceReload (module.go landing sites)
	extLoads                  int                                 // count of world (metadata) loads by externalImporter (observability; test hook)
	funcTbl                   slotTable[funcTables]               // once-cell: lazily built filter-only fmt table, success or error (see cachedFuncTables)
	rendererPkgs              slotTable[rendererPackages]         // once-cell: resolved renderer packages, success or error
	rendererTbl               slotTable[rendererTable]            // once-cell: unlocalized, alias-free completed renderer table, success or error
	rendererDirs              map[string]bool                     // configured module-owned renderer dirs; source kind is resolved lazily
	configuredSourceDirs      map[string]bool                     // local configured filter/alias/renderer/merger roots resolved from authoritative source
	filterLoads               int                                 // count of filter-table loads performed (observability; test hook)
	dirFuncTbls               slotTable[funcTables]               // per-dir func-tables memo, keyed by consuming package + canonical FilterPkgs key; successes only
	classMergers              slotTable[mergerVerdict]            // once-cell: validateConfiguredMergers' verdict, unless transient
	fset                      *token.FileSet                      // module-wide shared FileSet (see "FileSet" / "Growth" notes above)
	pkgTypes                  slotTable[*types.Package]           // abs dir -> shipping-universe package slot, including retained Go-only intermediaries
	targetDeclTypes           slotTable[*types.Package]           // abs dir -> exact-signature declaration slot; never aliases the shipping Props cache
	targetDeclProvenance      componentTargetProvenanceCache      // abs dir -> logical component key -> exact authored declarations
	configuredDeclTypes       slotTable[*types.Package]           // abs dir -> configured declaration-universe package slot
	pkgResults                slotTable[*PackageResult]           // abs dir -> retained full analysis result slot (Package path only)
	goPkgAnalyses             slotTable[*goPackageAnalysis]       // abs dir -> retained Go-only package analysis slot (types.Info + identity index + symbol-graph shard)
	parseCache                slotTable[parseCacheEntry]          // abs .gsx path -> pristine per-file parse slot; served via ast.CloneFile so unchanged files skip re-parse. Flushed by rebuildFset (its token.Pos values live in m.fset).
	imports                   map[string][]string                 // dir -> authoritative module-local shipping dependencies (forward edges)
	importedBy                map[string]map[string]bool          // dep dir -> set of importer dirs (reverse edges)
	targetImports             map[string][]string                 // exact-target declaration graph forward edges
	targetImportedBy          map[string]map[string]bool          // exact-target declaration graph reverse edges
	sourceDeclImports         map[string][]string                 // configured declaration-source graph forward edges
	sourceDeclImportedBy      map[string]map[string]bool          // configured declaration-source graph reverse edges
	dirty                     map[string]bool                     // dirs with a pending content change (consumed by applyDirty)
	worldFset                 *token.FileSet                      // the external world's FileSet (positions above sharedWorldBase); set with ext, never reset by rebuildFset
	fsetBaseline              int                                 // m.fset.Base() captured after the last world load (growth measured since here)
	fsetRebuildBytes          int                                 // rebuild fset when fset.Base()-fsetBaseline exceeds this; 0 disables
	rebuildCount              int                                 // count of fset rebuilds performed (observability; exposed via rebuilds())
	sourceIndexBuildCount     int                                 // count of retained semantic index builds (observability; test hook)
	goPackageAnalyses         int                                 // count of Go-only package analyses actually performed (observability; test hook)
	shardBuilds               int                                 // count of package symbol-graph shards built (observability; IndexCounters)
	refGraph                  slotTable[*referenceGraph]          // once-cell: reverse import graph for ReferenceScope; nil once any package's edges may have changed
	refGraphBuilds            int                                 // count of refGraph builds (observability; IndexCounters)
	gsxParses                 int                                 // count of .gsx parse-cache misses (observability; IndexCounters)
	work                      moduleWorkCounters                  // atomics; IndexCounters
	factDirs                  map[string]int                      // dir -> number of sourceInventoryFacts entries in it, so isGsxPackage is a lookup; written only through setInventoryFactLocked, deleteInventoryFactLocked and replaceInventoryFactsLocked; guarded by mu
	importDirs                map[string]importDirsEntry          // dir -> its module-local import dirs (referenceImportDirs), evicted with the dir's analysis; guarded by mu
	companionIndexSkips       int                                 // hand-written .go siblings left out of the package index because the retained syntax and the current bytes disagree (observability; test hook)
	gcImporter                types.Importer                      // lazily built export-data importer for ResolveImportCandidates (see exportDataImporter); never used on the Package() hot path
	mu                        sync.Mutex                          // guards overrides, ext, both type caches/results/facts, both import graphs, dirty, and gcImporter publication
	gate                      analysisGate                        // orders analyses (shared tasks) against mutations (see concurrency contract)
	workers                   int                                 // a walk's tasks in flight at most (Options.AnalysisWorkers, GSX_ANALYSIS_WORKERS)
	beforeAnalysisTask        func(dir string)                    // test hook: called as each scheduler task starts, holding its token
}

// defaultFsetRebuildBytes bounds the module-lifetime FileSet's project re-parse
// growth: when fset.Base() climbs this many bytes past the post-load baseline, the
// Module rebuilds fset+ext+pkgTypes+pkgResults. 256 MiB is generous enough that a rebuild is
// rare (tens of full re-analyses of a large package) yet caps leaked token.File
// memory. Internal perf knob (not gsx.toml / computeKey); overridable via
// GSX_FSET_REBUILD_BYTES (0 disables; like GSXCACHE).
const defaultFsetRebuildBytes = 256 << 20

// fsetRebuildBytesFromEnv returns the GSX_FSET_REBUILD_BYTES override if set to a
// valid non-negative integer (0 disables rebuilding), else defaultFsetRebuildBytes.
func fsetRebuildBytesFromEnv() int {
	if v, ok := os.LookupEnv("GSX_FSET_REBUILD_BYTES"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return defaultFsetRebuildBytes
}

// Open constructs a Module. It captures the normal-mode Go environment but
// does not load packages; semantic package analysis remains lazy.
func Open(opts Options) (*Module, error) {
	cls := opts.Classifier
	if cls == nil {
		cls = attrclass.Builtin()
		opts.Classifier = cls
	}
	if opts.Bundle != nil {
		switch {
		case opts.Bundle.imp == nil:
			return nil, fmt.Errorf("codegen: Options.Bundle has no importer")
		case opts.Bundle.sizes == nil:
			return nil, fmt.Errorf("codegen: Options.Bundle has no target type sizes")
		case !goversion.IsValid(opts.Bundle.goVersion):
			return nil, fmt.Errorf("codegen: Options.Bundle has invalid Go language version %q", opts.Bundle.goVersion)
		}
	}
	if opts.SourceOnly && opts.Bundle == nil {
		return nil, fmt.Errorf("codegen: Options.SourceOnly requires Options.Bundle")
	}
	if opts.SourceManifest != nil {
		if opts.Bundle != nil {
			return nil, fmt.Errorf("codegen: Options.SourceManifest is unavailable in Bundle mode")
		}
		if filepath.Clean(opts.SourceManifest.ModuleRoot()) != filepath.Clean(opts.ModuleRoot) || opts.SourceManifest.ModulePath() != opts.ModulePath {
			return nil, fmt.Errorf("codegen: source manifest belongs to module %q at %q, not %q at %q",
				opts.SourceManifest.ModulePath(), opts.SourceManifest.ModuleRoot(), opts.ModulePath, opts.ModuleRoot)
		}
	}
	// A Bundle carries exactly one prebuilt importer and one prebuilt set of
	// func tables (filters + renderers), so per-dir narrowing has nothing to
	// narrow. Silently ignoring PerDir here would hand a dir the Bundle's whole
	// table — the union leak this design exists to prevent — so reject the
	// combination outright.
	if opts.Bundle != nil && (len(opts.PerDir) > 0 || len(opts.LoadPkgs) > 0) {
		return nil, fmt.Errorf("codegen: Options.Bundle is incompatible with PerDir/LoadPkgs (a Bundle carries one prebuilt set of func tables — filters and renderers)")
	}
	buildEnv := append([]string(nil), os.Environ()...)
	var buildEnvErr error
	var goContext *GoCommandContext
	if opts.Bundle == nil {
		goContext = opts.GoCommandContext
		if goContext == nil {
			goContext = CaptureGoCommandContext(opts.ModuleRoot)
		}
		if filepath.Clean(opts.ModuleRoot) != goContext.moduleRoot {
			buildEnvErr = fmt.Errorf("codegen: Go command context belongs to module root %q, not %q", goContext.moduleRoot, filepath.Clean(opts.ModuleRoot))
		} else {
			buildEnv = append([]string(nil), goContext.buildEnv...)
			buildEnvErr = goContext.buildEnvErr
		}
	}
	return &Module{
		opts:                      opts,
		buildEnv:                  buildEnv,
		buildEnvErr:               buildEnvErr,
		goContext:                 goContext,
		bundleProjectImportChecks: map[string]bundleProjectImportCheck{},
		overrides:                 map[string][]byte{},
		fset:                      token.NewFileSet(),
		rendererDirs:              map[string]bool{},
		configuredSourceDirs:      map[string]bool{},
		targetDeclTypes:           slotTable[*types.Package]{},
		targetDeclProvenance:      componentTargetProvenanceCache{},
		configuredDeclTypes:       slotTable[*types.Package]{},
		sourcePackages:            map[string]projectSourcePackage{},
		sourcePackageDirs:         map[string]string{},
		sourceGsxDirs:             map[string]bool{},
		savedSourceManifest:       opts.SourceManifest,
		savedFileSnapshots:        map[string]sourceview.FileSnapshot{},
		sourceInventoryFacts:      map[string]gsxSourceInventoryFact{},
		sourceReloadReasons:       map[string]sourceview.ReloadReason{},
		directHelperGoViews:       map[string]helperGoView{},
		externalImportPaths:       map[string]bool{},
		externalBackedges:         map[string][]string{},
		pkgResults:                slotTable[*PackageResult]{},
		parseCache:                slotTable[parseCacheEntry]{},
		imports:                   map[string][]string{},
		importedBy:                map[string]map[string]bool{},
		targetImports:             map[string][]string{},
		targetImportedBy:          map[string]map[string]bool{},
		sourceDeclImports:         map[string][]string{},
		sourceDeclImportedBy:      map[string]map[string]bool{},
		dirty:                     map[string]bool{},
		fsetRebuildBytes:          fsetRebuildBytesFromEnv(),
		workers:                   analysisWorkers(opts.AnalysisWorkers),
	}, nil
}

// SetOverride records one in-memory .gsx or .go source, shadowing the immutable
// saved state captured when buffer authority begins. It returns the exact sorted
// invalidation scope for an effective source transition; identical effective
// bytes return nil. Invalidation itself remains lazy until Package/Generate.
func (m *Module) SetOverride(absPath string, src []byte) []string {
	absPath = filepath.Clean(absPath)
	if !strings.HasSuffix(absPath, ".gsx") && !strings.HasSuffix(absPath, ".go") {
		return nil
	}
	owned, ownershipErr := sourceview.OwnsPath(m.opts.ModuleRoot, absPath)
	if ownershipErr != nil || !owned {
		return nil
	}
	src = bytes.Clone(src)
	for {
		m.mu.Lock()
		override, hadOverride := m.overrides[absPath]
		override = bytes.Clone(override)
		saved := m.savedSourceManifest
		savedSnapshot, savedSnapshotKnown := m.savedFileSnapshots[absPath]
		snapshotEpoch := m.sourceSnapshotEpoch
		m.mu.Unlock()

		base := sourceview.PresentFile(override)
		captureSaved := false
		if !hadOverride {
			base = savedSnapshot
			if !savedSnapshotKnown && saved != nil {
				base, savedSnapshotKnown = saved.FileSnapshot(absPath)
			}
			if !savedSnapshotKnown {
				if m.opts.SourceOnly {
					base = sourceview.AbsentFile()
				} else {
					base = sourceview.ReadFileSnapshot(absPath)
				}
				captureSaved = true
			}
		}
		changed := !fileSnapshotEquals(base, sourceview.PresentFile(src))
		tracksInventoryFact := strings.HasSuffix(absPath, ".gsx") && pathWithin(m.opts.ModuleRoot, absPath)
		baseSource, basePresent := base.Source()
		oldInventoryFact, _ := inspectGsxSourceInventory(absPath, baseSource, tracksInventoryFact && basePresent)
		newInventoryFact, _ := inspectGsxSourceInventory(absPath, src, tracksInventoryFact)

		m.mu.Lock()
		current, hasCurrent := m.overrides[absPath]
		if hasCurrent != hadOverride || hasCurrent && !bytes.Equal(current, override) ||
			m.savedSourceManifest != saved || m.sourceSnapshotEpoch != snapshotEpoch {
			m.mu.Unlock()
			continue
		}
		if captureSaved {
			m.savedFileSnapshots[absPath] = cloneSourceFileSnapshot(base)
		}
		m.overrides[absPath] = src
		var affected []string
		if changed {
			affected = m.affectedLocked([]string{filepath.Dir(absPath)}).sorted()
			if m.dirty == nil {
				m.dirty = map[string]bool{}
			}
			m.dirty[filepath.Dir(absPath)] = true
		}
		// Even when the bytes are equal, first buffer authority freezes the
		// saved state beneath it. Reject a cold load that began from live disk
		// before this capture; its result cannot be published over the now-frozen
		// source layers.
		if changed || !hadOverride {
			m.sourceSnapshotEpoch++
		}
		if tracksInventoryFact && oldInventoryFact != newInventoryFact {
			m.sourceManifestEpoch++
		}
		if tracksInventoryFact {
			m.setInventoryFactLocked(absPath, newInventoryFact)
			m.updateSourceReloadReasonLocked(absPath, newInventoryFact, true)
		}
		if strings.HasSuffix(absPath, ".go") && changed {
			m.goOverrideChangedLocked(absPath)
		}
		m.mu.Unlock()
		return affected
	}
}

// ClearOverride always ends buffer authority and exposes its exact saved state:
// present, absent, or unreadable. It returns the pre-clear affected closure even
// when unreadability also returns an operational error; callers must evict that
// stale scope rather than treating the error as a rollback signal.
func (m *Module) ClearOverride(absPath string) ([]string, error) {
	absPath = filepath.Clean(absPath)
	for {
		m.mu.Lock()
		override, found := m.overrides[absPath]
		override = bytes.Clone(override)
		saved := m.savedSourceManifest
		savedSnapshot, savedSnapshotKnown := m.savedFileSnapshots[absPath]
		snapshotEpoch := m.sourceSnapshotEpoch
		m.mu.Unlock()
		if !found {
			return nil, nil
		}

		base := savedSnapshot
		captureSaved := false
		if !savedSnapshotKnown && saved != nil {
			base, savedSnapshotKnown = saved.FileSnapshot(absPath)
		}
		if !savedSnapshotKnown {
			if m.opts.SourceOnly {
				base = sourceview.AbsentFile()
			} else {
				base = sourceview.ReadFileSnapshot(absPath)
			}
			captureSaved = true
		}
		changed := !fileSnapshotEquals(sourceview.PresentFile(override), base)
		tracksInventoryFact := strings.HasSuffix(absPath, ".gsx") && pathWithin(m.opts.ModuleRoot, absPath)
		oldFact, _ := inspectGsxSourceInventory(absPath, override, tracksInventoryFact)
		baseSource, basePresent := base.Source()
		newFact, _ := inspectGsxSourceInventory(absPath, baseSource, tracksInventoryFact && basePresent)

		m.mu.Lock()
		current, stillFound := m.overrides[absPath]
		if !stillFound {
			m.mu.Unlock()
			return nil, nil
		}
		if !bytes.Equal(current, override) || m.savedSourceManifest != saved || m.sourceSnapshotEpoch != snapshotEpoch {
			m.mu.Unlock()
			continue
		}
		if captureSaved {
			m.savedFileSnapshots[absPath] = cloneSourceFileSnapshot(base)
		}
		var affected []string
		if changed {
			affected = m.affectedLocked([]string{filepath.Dir(absPath)}).sorted()
		}
		delete(m.overrides, absPath)
		// Ending buffer authority is itself a snapshot-authority transition: the
		// saved layer becomes authoritative again, so a cold load that began under
		// the frozen-override view can no longer be published coherently. Advance
		// the snapshot epoch on every clear that removed an override, mirroring
		// SetOverride's first-authority bump, even when the effective bytes are
		// unchanged. Invalidation (the dirty mark and the returned affected scope)
		// stays gated on an effective byte change.
		m.sourceSnapshotEpoch++
		if changed {
			if m.dirty == nil {
				m.dirty = map[string]bool{}
			}
			m.dirty[filepath.Dir(absPath)] = true
		}
		if tracksInventoryFact {
			if oldFact != newFact {
				m.sourceManifestEpoch++
			}
			if basePresent {
				m.setInventoryFactLocked(absPath, newFact)
			} else {
				m.deleteInventoryFactLocked(absPath)
			}
			m.updateSourceReloadReasonLocked(absPath, newFact, basePresent)
		}
		if strings.HasSuffix(absPath, ".go") && changed {
			m.goOverrideChangedLocked(absPath)
		}
		m.mu.Unlock()
		if base.State() == sourceview.FileUnreadable {
			return affected, fmt.Errorf("codegen: clear override %s: read saved source: %w", absPath, base.Err())
		}
		return affected, nil
	}
}

func fileSnapshotEquals(left, right sourceview.FileSnapshot) bool {
	if left.State() != right.State() {
		return false
	}
	leftSource, leftPresent := left.Source()
	rightSource, rightPresent := right.Source()
	if leftPresent || rightPresent {
		return leftPresent == rightPresent && bytes.Equal(leftSource, rightSource)
	}
	return true
}

func cloneSourceFileSnapshot(snapshot sourceview.FileSnapshot) sourceview.FileSnapshot {
	switch snapshot.State() {
	case sourceview.FilePresent:
		source, _ := snapshot.Source()
		return sourceview.PresentFile(source)
	case sourceview.FileUnreadable:
		return sourceview.UnreadableFile(snapshot.Err())
	default:
		return sourceview.AbsentFile()
	}
}

func (m *Module) updateSourceReloadReasonLocked(path string, current gsxSourceInventoryFact, currentPresent bool) {
	if m.sourceReloadReasons == nil {
		m.sourceReloadReasons = map[string]sourceview.ReloadReason{}
	}
	if !m.sourceInventoryReady || m.sourceManifest == nil {
		delete(m.sourceReloadReasons, path)
		m.sourceInventoryDirty = m.goSourceReload
		return
	}
	published, publishedPresent := m.sourceManifest.Fact(path)
	if !publishedPresent {
		published = sourceview.Inspect(path, nil, false)
	}
	if !currentPresent {
		current = sourceview.Inspect(path, nil, false)
	}
	reason := sourceview.ReloadReasonFor(published, current, m.externalImportPaths)
	if reason == sourceview.ReloadNone {
		delete(m.sourceReloadReasons, path)
	} else {
		m.sourceReloadReasons[path] = reason
	}
	m.sourceInventoryDirty = m.goSourceReload || len(m.sourceReloadReasons) != 0
}

// currentSource returns the bytes currently backing absPath: the override, the
// frozen saved snapshot beneath it, or an initial saved observation when no
// manifest exists yet. It takes m.mu only briefly and performs an initial disk
// observation outside the lock.
func (m *Module) currentSource(absPath string) ([]byte, bool) {
	m.mu.Lock()
	if e, ok := m.ephemeral[absPath]; ok {
		e = bytes.Clone(e)
		m.mu.Unlock()
		return e, true
	}
	ov, ok := m.overrides[absPath]
	ov = bytes.Clone(ov)
	savedSnapshot, savedSnapshotKnown := m.savedFileSnapshots[absPath]
	saved := m.savedSourceManifest
	m.mu.Unlock()
	if ok {
		return ov, true
	}
	if savedSnapshotKnown {
		return savedSnapshot.Source()
	}
	if m.opts.SourceOnly {
		return nil, false
	}
	if saved != nil {
		if snapshot, known := saved.FileSnapshot(absPath); known {
			return snapshot.Source()
		}
	}
	return sourceview.ReadFileSnapshot(absPath).Source()
}

// source returns the effective bytes for absPath from the override/saved layers.
func (m *Module) source(absPath string) ([]byte, bool) {
	return m.currentSource(absPath)
}

// dirtyDirs returns the sorted pending-dirty dirs (test hook; does not clear).
func (m *Module) dirtyDirs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.dirty))
	for d := range m.dirty {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// externalImporter lazily loads the Module's metadata graph and the
// authoritative project source inventory once, and returns the importer of
// external types over that graph (externalView): each external package is
// typed on first use, into the process-wide external world. Semantic
// importers never use it for module-local packages: they re-check every local
// directory from retained source in their own declaration universe.
//
// The load, and the rebuildFset a stale load retries through, run only in a
// mutation: an entry point's prologue loads the importer before any of its
// analysis runs (prologueExternal), so a task only ever finds it published.
func (m *Module) externalImporter() (types.Importer, error) {
	if m.opts.Bundle != nil {
		// Bundle mode: the importer is prebuilt; no load. Returned directly
		// (not cached into m.ext) so rebuildFset's reset is harmless.
		return m.opts.Bundle.importer(), nil
	}
	m.mu.Lock()
	if m.ext != nil {
		ext := m.ext
		m.mu.Unlock()
		return ext, nil
	}
	m.mu.Unlock()
	if m.buildEnvErr != nil {
		return nil, m.buildEnvErr
	}
	for {
		m.mu.Lock()
		if m.ext != nil {
			ext := m.ext
			m.mu.Unlock()
			return ext, nil
		}
		epoch := m.sourceManifestEpoch
		snapshotEpoch := m.sourceSnapshotEpoch
		fset := m.fset
		m.mu.Unlock()
		savedManifest, manifest, err := m.buildSourceInventorySnapshots()
		if err != nil {
			return nil, err
		}
		packagesOverlay, err := manifest.PackagesOverlay()
		if err != nil {
			return nil, fmt.Errorf("codegen: project source overlay: %w", err)
		}
		if err := m.validateGoCommandContext(); err != nil {
			return nil, err
		}
		graph, loadErr := m.loadMetadataGraph(manifest, m.metadataLoadPaths(manifest))
		contextErr := m.validateGoCommandContext()
		m.mu.Lock()
		m.extLoads++
		staleManifest := m.sourceManifestEpoch != epoch || m.sourceSnapshotEpoch != snapshotEpoch || m.fset != fset
		m.mu.Unlock()
		if contextErr != nil {
			return nil, contextErr
		}
		if staleManifest {
			m.rebuildFset()
			continue
		}
		if loadErr != nil {
			return nil, loadErr
		}
		// Main-module syntax is parsed lazily, per package, into the Module
		// FileSet (project_syntax.go), so every
		// project position lives in m.fset and every external one in the
		// world's (positionResolver).
		sentinelFiles := make(map[string]bool)
		for _, path := range manifest.SentinelFiles() {
			sentinelFiles[path] = true
		}
		projectSyntax := &projectSyntaxSource{
			fset:          fset,
			hashes:        newParsedSourceHashes(manifest.ModuleRoot(), manifest.PhysicalRoot()),
			overlay:       packagesOverlay,
			manifest:      manifest,
			excludedFiles: sentinelFiles,
			moduleRoot:    manifest.ModuleRoot(),
			physicalRoot:  manifest.PhysicalRoot(),
		}
		sourcePackages := graph.projectSourcePackages(projectSyntax, m.opts.ModuleRoot)
		sourcePackageDirs := make(map[string]string, len(sourcePackages))
		for dir, sourcePackage := range sourcePackages {
			sourcePackageDirs[sourcePackage.pkgPath] = dir
		}
		externalImportPaths := make(map[string]bool, len(graph.packages))
		for importPath := range graph.packages {
			externalImportPaths[importPath] = true
		}
		world := acquireExternalWorld(m.externalWorldKey())
		view := newExternalView(world, graph, m.opts.ModuleRoot, m.goContext.sources)
		// External packages whose dependency graph re-enters the main module
		// cross the explicit one-way boundary: rejected, never typed.
		ext := externalBackedgeImporter{packages: view, backedges: graph.backedges}
		m.mu.Lock()
		if m.sourceManifestEpoch != epoch || m.sourceSnapshotEpoch != snapshotEpoch || m.fset != fset {
			m.mu.Unlock()
			m.rebuildFset()
			continue
		}
		m.ext = ext
		m.extView = view
		m.worldFset = world.fset
		m.externalImportPaths = externalImportPaths
		m.externalBackedges = graph.backedges
		m.metadata = graph
		m.extClosure = newMetadataClosure(graph)
		m.sourcePackages = sourcePackages
		m.projectSyntax = projectSyntax
		m.sourcePackageDirs = sourcePackageDirs
		m.savedSourceManifest = savedManifest
		m.sourceManifest = manifest
		m.helperGoSourceManifest = manifest
		m.sourceGsxDirs = manifest.GSXDirs()
		m.replaceInventoryFactsLocked(manifest.Facts())
		m.sourceReloadReasons = map[string]sourceview.ReloadReason{}
		m.sourceInventoryReady = true
		m.sourceInventoryDirty = false
		m.goSourceReload = false
		// The epoch check above proves every pending transition predates this
		// load's snapshot, so its syntax and helper view already carry them.
		m.goOverridesPending = nil
		m.reloadAttribution = reloadAttribution{}
		m.fsetBaseline = fset.Base()
		m.mu.Unlock()
		// Return the local, not m.ext: a concurrent rebuildFset (which nils m.ext
		// under m.mu) could otherwise be interleaved between the Unlock above and
		// an unguarded re-read of the field, racing with that write. ext is a
		// value we hold outside the map, so reading it needs no lock.
		return ext, nil
	}
}

// metadataLoadPaths is the metadata query's pattern set: the gsx runtime
// (every skeleton imports it), gsx/std, every configured package, the
// manifest's load roots and ./..., deduplicated in that order.
func (m *Module) metadataLoadPaths(manifest *sourceview.Manifest) []string {
	loadPaths := append(m.configuredLoadPaths(), manifest.LoadRoots()...)
	loadPaths = append(loadPaths, "./...")
	seen := make(map[string]bool, len(loadPaths))
	unique := loadPaths[:0]
	for _, path := range loadPaths {
		if path != "" && !seen[path] {
			seen[path] = true
			unique = append(unique, path)
		}
	}
	return unique
}

// configuredLoadPaths lists the gsx runtime, gsx/std and every package the
// configuration names: filters, LoadPkgs, aliases, renderers and class
// mergers, including per-directory ones.
func (m *Module) configuredLoadPaths() []string {
	loadPaths := append([]string{gsxRuntimeImportPath, stdImportPath}, m.opts.FilterPkgs...)
	loadPaths = append(loadPaths, m.opts.LoadPkgs...)
	for _, a := range m.opts.Aliases {
		loadPaths = append(loadPaths, a.PkgPath)
	}
	for _, r := range finalRendererAliases(m.opts.Renderers) {
		loadPaths = append(loadPaths, r.PkgPath)
	}
	if m.opts.ClassMerger != nil {
		loadPaths = append(loadPaths, m.opts.ClassMerger.PkgPath)
	}
	for _, options := range m.opts.PerDir {
		loadPaths = append(loadPaths, options.FilterPkgs...)
		if options.ClassMerger != nil {
			loadPaths = append(loadPaths, options.ClassMerger.PkgPath)
		}
	}
	return loadPaths
}

// externalLoads returns the number of external packages.Load calls performed
// (test hook). Together with filterTableLoads it guards the warm-regen perf
// invariant: a warm regeneration must trigger ZERO go-list reloads.
func (m *Module) externalLoads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.extLoads
}

// cachedFuncTables memoizes the filter table for buildPackageSkeletons' fmt
// fast path. It deliberately excludes renderers: declaration resolution needs
// the full external importer and local GSX package graph, while this path exists
// specifically to avoid that load. The table is the harvest of a packages.Load
// over only the filter packages — an external go-list + type-check that costs
// ~150ms — and it depends ONLY on inputs that are immutable for a Module:
// opts.ModuleRoot, opts.FilterPkgs, and opts.Aliases. So it is
// loaded once and reused across every analyze() call, instead of reloading on each
// warm regen (the pre-cache behaviour, which made every --watch cycle pay the full
// packages.Load and turned ~10ms warm regens into ~150ms ones).
//
// Lifetime/invalidation: cleared by rebuildFset (alongside ext), and a filter
// package is Go source — any .go/go.mod change drives the watch loop
// through reopen(), which builds fresh Modules, so an edit is naturally picked
// up. Concurrent tasks asking for it share one load through the once-cell.
func (m *Module) cachedFuncTables() (funcTables, error) {
	if m.opts.Bundle != nil {
		return m.opts.Bundle.tables(), nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return onceLocked(&m.mu, &m.funcTbl, cellKey, &walk{}, func() (funcTables, error) {
		filters, _, err := loadFilterTableMulti(m.opts.ModuleRoot, dedupFilterPkgs(m.opts.FilterPkgs), m.opts.Aliases, nil)
		m.mu.Lock()
		m.filterLoads++
		m.mu.Unlock()
		return funcTables{filters: filters, renderers: rendererTable{}}, err
	}, keepAlways[funcTables])
}

// keepAlways keeps a once-cell's result, success or error.
func keepAlways[V any](V, error) bool { return true }

// keepSuccess keeps a once-cell's result only when it succeeded.
func keepSuccess[V any](_ V, err error) bool { return err == nil }

// filterTableLoads returns the number of filter-table loads performed (test hook).
func (m *Module) filterTableLoads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filterLoads
}

// validateConfiguredMergers validates the module-wide merger and every PerDir
// override from authoritative configured declaration packages.
func (m *Module) validateConfiguredMergers() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := onceLocked(&m.mu, &m.classMergers, cellKey, &walk{}, m.validateConfiguredMergersOnce,
		func(verdict mergerVerdict, _ error) bool { return !verdict.transient })
	return err
}

// mergerVerdict is validateConfiguredMergers' memoized outcome. A transient
// verdict — an operational load failure, worth retrying — is not kept.
type mergerVerdict struct{ transient bool }

func (m *Module) validateConfiguredMergersOnce() (mergerVerdict, error) {
	var refs []*ClassMergerRef
	if m.opts.ClassMerger != nil {
		refs = append(refs, m.opts.ClassMerger)
	}
	dirs := make([]string, 0, len(m.opts.PerDir))
	for dir := range m.opts.PerDir {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		if merger := m.opts.PerDir[dir].ClassMerger; merger != nil {
			refs = append(refs, merger)
		}
	}
	if len(refs) == 0 {
		return mergerVerdict{}, nil
	}
	requests := make([]configuredPackageRequest, 0, len(refs))
	for _, ref := range refs {
		requests = append(requests, configuredPackageRequest{
			path:  ref.PkgPath,
			where: fmt.Sprintf("class_merger package %q", ref.PkgPath),
		})
	}
	packages, _, err := m.configuredSourcePackages(requests)
	if err != nil {
		return mergerVerdict{transient: true}, err
	}
	for _, ref := range refs {
		pkg := packages[ref.PkgPath]
		if pkg == nil {
			return mergerVerdict{}, fmt.Errorf("class_merger: package %q was not loaded", ref.PkgPath)
		}
		if err := validateClassMergerObj(pkg, ref); err != nil {
			return mergerVerdict{}, err
		}
	}
	return mergerVerdict{}, nil
}

// dirOptionsFor returns the PerDir entry for dir, if any.
func (m *Module) dirOptionsFor(dir string) (DirOptions, bool) {
	if len(m.opts.PerDir) == 0 {
		return DirOptions{}, false
	}
	d, ok := m.opts.PerDir[filepath.Clean(dir)]
	return d, ok
}

// classMergerFor returns the class merger that applies to dir.
func (m *Module) classMergerFor(dir string) *ClassMergerRef {
	if d, ok := m.dirOptionsFor(dir); ok && d.ClassMerger != nil {
		return d.ClassMerger
	}
	return m.opts.ClassMerger
}

// classifierFor returns the attrclass.Classifier that applies to dir, mirroring
// classMergerFor: a PerDir entry with a non-nil Classifier overrides
// Options.Classifier for that dir only; every other dir keeps the module-wide
// default (Open always resolves opts.Classifier to attrclass.Builtin() when the
// caller leaves it nil, so this never returns nil).
func (m *Module) classifierFor(dir string) *attrclass.Classifier {
	if d, ok := m.dirOptionsFor(dir); ok && d.Classifier != nil {
		return d.Classifier
	}
	return m.opts.Classifier
}

// urlPresetsFor returns the url-attribute preset NAMES that apply to dir,
// mirroring classifierFor exactly: a PerDir entry with a non-nil URLPresets
// overrides Options.URLPresets for that dir only; every other dir keeps the
// module-wide default. This is the string-identity companion to classifierFor
// — the same effective configuration, but the preset names rather than the
// expanded classifier rules — so a consumer (the LSP) can answer "is the htmx
// preset on for this dir?" without inferring it from rule contents.
func (m *Module) urlPresetsFor(dir string) []string {
	if d, ok := m.dirOptionsFor(dir); ok && d.URLPresets != nil {
		return d.URLPresets
	}
	return m.opts.URLPresets
}

// verbatimTagsFor resolves the tag-serialization mode for dir: a DirOptions
// override wins, else the module-wide Options value.
func (m *Module) verbatimTagsFor(dir string) bool {
	if d, ok := m.dirOptionsFor(dir); ok && d.VerbatimTags != nil {
		return *d.VerbatimTags
	}
	return m.opts.VerbatimTags
}

// filterTableFor returns the filter+renderer tables that apply to dir.
//
// withExt says whether the caller is on a path that loads the external importer.
// Every such caller (Generate, Package, typesPackage → analyze) already paid one
// packages.Load that includes the gsx runtime, FilterPkgs, LoadPkgs, the
// Aliases' packages, AND the Renderers' packages — so the tables are HARVESTED
// from those types rather than re-loaded. That kills a second `go list` per
// Module: filter-table loads were running 1:1 with importer loads (148 vs 127
// across the gen suite alone).
//
// buildPackageSkeletons passes withExt=false. That path is `gsx fmt`'s syntactic
// fast lane, which deliberately never loads the importer (it is what took
// `gsx fmt -l` from ~16s to 0.58s); harvesting from types there would ADD the
// full "./..." load it exists to avoid. It keeps the standalone
// loadFilterTableMulti, which loads only the filter packages. Renderer
// resolution is intentionally absent from this path.
//
// A PerDir override always harvests from types, forcing the importer if needed:
// N dirs with N different filter sets then cost ONE load between them. Renderers
// have no PerDir override (Options.Renderers is module-wide), so the per-dir
// memo key below combines the consuming package import path (renderer locality)
// with its canonical filter package set (reserved alias allocation).
//
// A dir naming a filter package the importer never loaded is an error. It must
// never degrade to an empty table — a corpus case that asserts "this filter is
// rejected because its package is not whitelisted" would then pass while
// testing nothing.
func (m *Module) filterTableFor(dir string, withExt bool) (funcTables, error) {
	if m.opts.Bundle != nil {
		return m.opts.Bundle.tables(), nil
	}
	pkgs := m.opts.FilterPkgs
	if d, ok := m.dirOptionsFor(dir); ok && d.FilterPkgs != nil {
		pkgs, withExt = d.FilterPkgs, true
	}
	if !withExt {
		return m.cachedFuncTables()
	}
	pkgs = dedupFilterPkgs(pkgs)
	pkgPath, ok := importPathForDir(m.opts.ModuleRoot, m.opts.ModulePath, dir)
	if !ok {
		return funcTables{}, fmt.Errorf("codegen: package dir %s is outside module root %s", dir, m.opts.ModuleRoot)
	}
	key := pkgPath + "\x00" + strings.Join(pkgs, "\x00")

	m.mu.Lock()
	defer m.mu.Unlock()
	return onceLocked(&m.mu, &m.dirFuncTbls, key, &walk{}, func() (funcTables, error) {
		// The importer's types are the harvest source, so it must be loaded
		// first. Generate/Package already did this; the call is a cache hit there.
		if _, err := m.externalImporter(); err != nil {
			return funcTables{}, err
		}
		tbl, err := m.funcTablesFromSource(dir, pkgs)
		if err != nil {
			return funcTables{}, fmt.Errorf("codegen: filter table for %s: %w", dir, err)
		}
		return tbl, nil
	}, keepSuccess[funcTables])
}

// filterTableFromSource harvests filters from configured declaration packages.
// Module-local packages come from declaration-only shipping skeletons or
// retained Go syntax; only packages outside the module use the cold external
// importer. Missing or invalid packages remain hard errors rather than silently
// producing a thinner table.
func (m *Module) filterTableFromSource(pkgs []string) (filterTable, error) {
	requests := make([]configuredPackageRequest, 0, len(pkgs)+len(m.opts.Aliases))
	for _, p := range pkgs {
		requests = append(requests, configuredPackageRequest{path: p, where: fmt.Sprintf("filter package %q", p)})
	}
	for _, a := range m.opts.Aliases {
		requests = append(requests, configuredPackageRequest{path: a.PkgPath, where: fmt.Sprintf("WithFilter %q: package %q", a.Name, a.PkgPath)})
	}
	packages, _, err := m.configuredSourcePackages(requests)
	if err != nil {
		return nil, err
	}
	// configuredSourcePackages resolves local requests against the Module's own
	// m.fset and external ones against the shared world's FileSet (see
	// externalImporter). The two reserve disjoint Pos ranges, so m.positionFor
	// routes each declaration to its owner — a filterEntry.pos captured here is
	// directly usable, with no further resolution, by the LSP completion
	// (T9/T10 lazy doc resolve) wherever the declaration lives.
	table, _, err := loadFilterTableFromTypes(packages, pkgs, m.opts.Aliases, nil, m.positionFor)
	return table, err
}

// funcTablesFromSource harvests both configured function-table kinds from
// their authoritative declaration sources.
func (m *Module) funcTablesFromSource(dir string, pkgs []string) (funcTables, error) {
	filters, err := m.filterTableFromSource(pkgs)
	if err != nil {
		return funcTables{}, err
	}
	renderers, err := m.rendererTableFor(dir, pkgs)
	if err != nil {
		return funcTables{}, err
	}
	return funcTables{filters: filters, renderers: renderers}, nil
}

// finalRendererAliases returns only the last registration for each TypeKey,
// preserving the relative order of those winning registrations. Package
// resolution and alias assignment operate on this completed registry: a
// shadowed registration cannot require or invalidate an otherwise unused
// package.
func finalRendererAliases(renderers []RendererAlias) []RendererAlias {
	seen := make(map[string]bool, len(renderers))
	winners := make([]RendererAlias, 0, len(renderers))
	for i := len(renderers) - 1; i >= 0; i-- {
		r := renderers[i]
		if seen[r.TypeKey] {
			continue
		}
		seen[r.TypeKey] = true
		winners = append(winners, r)
	}
	for i, j := 0, len(winners)-1; i < j; i, j = i+1, j-1 {
		winners[i], winners[j] = winners[j], winners[i]
	}
	return winners
}

// rendererPackagesFromExt resolves the completed last-wins registry through
// the shared configured-source resolver. Despite the historical name, local
// packages and semantic external boundaries are rebuilt from retained source;
// only source-independent dependencies come directly from the external load.
func (m *Module) rendererPackagesFromExt() (map[string]*types.Package, map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	resolved, err := onceLocked(&m.mu, &m.rendererPkgs, cellKey, &walk{}, m.resolveRendererPackages, keepAlways[rendererPackages])
	return resolved.byPath, resolved.local, err
}

// rendererPackages is the renderer once-cell's value: the final renderer
// packages, with module-local GSX packages replaced by declaration skeleton
// types, and which of their paths are module-local GSX packages.
type rendererPackages struct {
	byPath map[string]*types.Package
	local  map[string]bool
}

func (m *Module) resolveRendererPackages() (rendererPackages, error) {
	winners := finalRendererAliases(m.opts.Renderers)
	requests := make([]configuredPackageRequest, 0, len(winners))
	seen := make(map[string]bool, len(winners))
	for _, r := range winners {
		if seen[r.PkgPath] {
			continue
		}
		seen[r.PkgPath] = true
		requests = append(requests, configuredPackageRequest{
			path:  r.PkgPath,
			where: fmt.Sprintf("renderer for %q: package %q", r.TypeKey, r.PkgPath),
		})
	}
	byPath, local, err := m.configuredSourcePackages(requests)
	if err != nil {
		return rendererPackages{}, err
	}
	m.mu.Lock()
	for _, request := range requests {
		if dir := m.sourcePackageDirs[request.path]; dir != "" {
			m.rendererDirs[dir] = true
		}
	}
	m.mu.Unlock()
	return rendererPackages{byPath: byPath, local: local}, nil
}

// rendererBaseTable resolves, harvests, and globally validates the completed
// registry exactly once. It intentionally stores neither consuming-package
// locality nor reserved aliases; both are presentation details applied to a
// cloned table by rendererTableFor.
func (m *Module) rendererBaseTable() (rendererTable, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return onceLocked(&m.mu, &m.rendererTbl, cellKey, &walk{}, func() (rendererTable, error) {
		byPath, _, err := m.rendererPackagesFromExt()
		var table rendererTable
		if err == nil {
			table, err = harvestRendererEntries(byPath, finalRendererAliases(m.opts.Renderers), nil)
			if err == nil {
				err = validateRendererTable(table)
			}
		}
		return table, err
	}, keepAlways[rendererTable])
}

// rendererTableFor clones the module-wide base registry for one consuming
// package, assigning the reserved aliases implied by that package's filter set
// and marking only exact package ownership as a local direct call.
func (m *Module) rendererTableFor(dir string, filterPkgs []string) (rendererTable, error) {
	base, err := m.rendererBaseTable()
	if err != nil {
		return nil, err
	}
	pkgPath, ok := importPathForDir(m.opts.ModuleRoot, m.opts.ModulePath, dir)
	if !ok {
		return nil, fmt.Errorf("codegen: package dir %s is outside module root %s", dir, m.opts.ModuleRoot)
	}
	aliasPaths := append([]string{}, filterPkgs...)
	for _, a := range m.opts.Aliases {
		aliasPaths = append(aliasPaths, a.PkgPath)
	}
	for _, r := range finalRendererAliases(m.opts.Renderers) {
		aliasPaths = append(aliasPaths, r.PkgPath)
	}
	aliases := filterAliases(aliasPaths)
	aliased := make(rendererTable, len(base))
	for key, entry := range base {
		entry.alias = aliases[entry.pkgPath]
		aliased[key] = entry
	}
	return aliased.forPackage(pkgPath), nil
}

// maybeRebuildFset rebuilds the FileSet (and ext/pkgTypes/pkgResults) when project re-parse
// growth since the last load exceeds fsetRebuildBytes. Main-module syntax parsed
// for the first time after the load is not growth: the load parsed it eagerly
// before (project_syntax.go). A zero threshold disables it.
// Called by an entry point's prologue (a mutation; runPrologue), before applyDirty.
func (m *Module) maybeRebuildFset() {
	m.settleGoOverrides()
	m.mu.Lock()
	over := m.fsetRebuildDueLocked()
	m.mu.Unlock()
	if over {
		m.rebuildFset()
	}
}

// fsetRebuildDueLocked reports whether maybeRebuildFset would rebuild: the
// source inventory needs its atomic rebuild, or project re-parse growth is over
// the threshold. Assumes mu.
func (m *Module) fsetRebuildDueLocked() bool {
	return m.sourceInventoryDirty || m.fsetRebuildBytes > 0 && m.fset.Base()-m.fsetBaseline-m.projectSyntax.firstParsed() > m.fsetRebuildBytes
}

// rebuildFset discards the grown project FileSet and the caches that hold positions
// into it — project syntax, pkgTypes, targetDeclTypes, and pkgResults — together, so
// nothing live references the old fset (no orphaned positions). The next
// externalImporter reloads the metadata graph and project syntax into the fresh fset
// and recaptures fsetBaseline; analyze re-parses into it. External types are not
// dropped: they live in the external world, whose FileSet is never rebuilt. The import graph, dirty set, and overrides
// survive (path/content-based), so reverse-dependency invalidation keeps working.
// Assumes the analysis gate held exclusive (a mutation); takes m.mu for the writes.
func (m *Module) rebuildFset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordInvalidation(m.retainedDirsLocked())
	m.fset = token.NewFileSet()
	// The view goes with the project syntax its metadata selected; the world
	// it typed into, and worldFset, stay. Retained PackageResults are
	// unaffected (their resolvers captured the pair at construction).
	m.ext = nil
	m.extView = nil
	m.metadata = nil
	m.extClosure = nil
	m.externalImportPaths = map[string]bool{}
	m.externalBackedges = map[string][]string{}
	m.sourcePackages = map[string]projectSourcePackage{}
	m.projectSyntax = nil
	m.sourcePackageDirs = map[string]string{}
	m.sourceGsxDirs = map[string]bool{}
	m.sourceManifest = nil
	m.helperGoSourceManifest = nil
	m.directHelperGoViews = map[string]helperGoView{}
	m.replaceInventoryFactsLocked(map[string]gsxSourceInventoryFact{})
	m.sourceReloadReasons = map[string]sourceview.ReloadReason{}
	m.sourceInventoryReady = false
	m.sourceInventoryDirty = false
	m.goSourceReload = false
	m.goOverridesPending = nil
	m.reloadAttribution = reloadAttribution{}
	m.funcTbl, m.rendererPkgs, m.rendererTbl = nil, nil, nil
	m.dirFuncTbls, m.classMergers = nil, nil
	m.pkgTypes = slotTable[*types.Package]{}
	m.targetDeclTypes = slotTable[*types.Package]{}
	m.targetDeclProvenance = componentTargetProvenanceCache{}
	m.configuredDeclTypes = slotTable[*types.Package]{}
	m.pkgResults = slotTable[*PackageResult]{}
	m.goPkgAnalyses = slotTable[*goPackageAnalysis]{}
	m.importDirs = nil
	m.refGraph = nil
	// The parse cache's token.Pos values reference token.File entries in the old
	// fset; a fresh fset orphans them, so it must be flushed in the same critical
	// section that replaces the fset.
	m.parseCache = slotTable[parseCacheEntry]{}
	m.fsetBaseline = 0
	m.rebuildCount++
}

// rebuilds returns the number of fset rebuilds performed (test hook).
func (m *Module) rebuilds() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rebuildCount
}

// sourceIndexBuilds returns the number of retained semantic indexes built by
// this Module (test hook).
func (m *Module) sourceIndexBuilds() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sourceIndexBuildCount
}

// companionIndexSkipCount returns how many hand-written .go siblings were left
// out of a package index because their retained syntax and their current bytes
// disagreed on size (test hook; see analyze's companion mapped-file loop).
func (m *Module) companionIndexSkipCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.companionIndexSkips
}

// Package returns the full retained analysis for a single gsx package dir,
// without codegen (Files stays empty; Generate fills it). It populates the
// FileSets, *types.Info,
// *types.Package, ExprMap, GSXFiles, and the cross/nav indexes used by the LSP.
// A dir with no .gsx source is not a gsx package and returns (nil, nil) without
// loading anything: an editor opening a Go-only file must not pay for the
// module-wide load.
func (m *Module) Package(dir string) (*PackageResult, error) {
	exit, err := m.enterTask(func() prologue {
		if m.isGsxPackage(dir) {
			return prologueRefresh | prologueMergers | prologueExternal
		}
		return prologueRefresh
	})
	if err != nil {
		return nil, err
	}
	defer exit()
	w := newWalk()
	defer w.done()
	return m.packageOn(dir, w)
}

// packageOn is Package on walk w, inside the gate: a scheduler task runs it
// on its own walk.
func (m *Module) packageOn(dir string, w *walk) (*PackageResult, error) {
	if !m.isGsxPackage(dir) {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Only a full analysis is retained: a diagnostics-only shell reaches the
	// computation's waiters and is computed again by the next caller.
	shell := false
	return onceLocked(&m.mu, &m.pkgResults, dir, w, func() (res *PackageResult, err error) {
		res, shell, err = m.retainedPackage(dir, w)
		return res, err
	}, func(_ *PackageResult, err error) bool { return err == nil && !shell })
}

// retainedPackage computes Package's result for dir on walk w; shell reports a
// diagnostics-only result, which source breakage produces.
func (m *Module) retainedPackage(dir string, w *walk) (res *PackageResult, shell bool, err error) {
	if err := m.validateConfiguredMergers(); err != nil {
		return nil, false, err
	}
	ext, err := m.externalImporter()
	if err != nil {
		return nil, false, err
	}
	mi := newModuleImporterOn(m, ext, w)
	a, err := m.analyze(dir, mi, analysisRetainedPackage, m.claimShippingRoot(dir, w))
	if err != nil {
		if diags, ok := diagnosticsFromSourceError(err); ok {
			return &PackageResult{Files: map[string][]byte{}, Diags: diags}, true, nil
		}
		return nil, false, err
	}
	res = &PackageResult{
		Files:               map[string][]byte{},
		GSXFset:             a.gsxFset,
		Fset:                a.skelFset,
		PositionFor:         positionResolver(a.skelFset, m.snapshotSharedFset()),
		PositionForPhysical: positionResolverPhysical(a.skelFset, m.snapshotSharedFset()),
		Info:                a.info,
		Types:               a.pkg,
		GSXFiles:            a.gsxFiles,
		ExprMap:             a.exprMap,
		CtrlMap:             a.ctrlMap,
		SigTypes:            a.sigTypes,
		SourceIndex:         a.sourceIndex,
	}
	// Run emit for side-effect diagnostics only (unknown filter, attr-error, etc.).
	// Gated on len(a.typeErrs)==0, exactly like Generate: running generateFile on a
	// type-error package adds spurious secondary diagnostics (e.g. "could not resolve
	// type of interpolation") because resolved lacks entries for identifiers the
	// type-checker flagged. The type-error diagnostics themselves are already in the
	// bag (added in analyze). We discard the generated bytes; only bag side-effects matter.
	//
	// Also gated on !a.bag.HasErrors(): an analyze-time bag.Errorf (e.g.
	// "unsupported-node", "literal-in-stage-args") can leave a skeleton that
	// STILL type-checks (typeErrs==0) while the SAME AST shape would splice
	// invalid Go if generateFile's independent, real lowering ran over it —
	// running generateFile anyway would either silently emit that invalid Go or
	// have it choke gofmt's format.Source, adding a spurious, unpositioned
	// "format generated source" diagnostic on top of the real one. Skipping
	// generateFile whenever the bag already holds an error mirrors the
	// type-error semantics one level up: any analyze-time error, not just a
	// type-check one, blocks emission for the whole package.
	//
	// Safe despite emit's in-place AST mutation: analyze re-parses a fresh gsx AST
	// on every call, so there is no previously-mutated tree that could be corrupted
	// by a concurrent or repeated generateFile pass on the same nodes.
	if len(a.typeErrs) == 0 && !a.bag.HasErrors() {
		for _, f := range a.gsxFiles {
			generateFile(f, a.pkg, a.resolved, a.table, a.gsxFset, a.classifier, a.bag, nil, nil, nil, true, true, false, a.merger, a.componentPlan, a.positionalPlan, a.evalFacts, true)
		}
	}
	res.Diags = m.opts.Lint.Apply(a.bag.Sorted())
	res.Filters = filterCandidates(a.table)
	res.URLPresets = m.urlPresetsFor(dir)
	res.ComponentCalls = a.componentCalls
	res.ComponentDecls = a.componentDecls
	if !a.bag.HasErrors() && len(a.typeErrs) == 0 {
		res.ComponentParamDecls, err = componentParamDeclarationFacts(
			a.compByKey, a.objKey, a.compsByXGo, a.goFiles, &a.componentPlan, a.info, a.gsxFset, a.pkg.Path(),
		)
		if err != nil {
			return nil, false, err
		}
		res.ComponentParamRefs = componentParamReferenceFacts(res.ComponentCalls, res.ComponentParamDecls, a.gsxFset)
		res.ComponentParamRefs = append(res.ComponentParamRefs, componentParamBodyReferenceFacts(
			res.ComponentParamDecls, a.objKey, a.exprMap, a.ctrlMap, a.gsxFiles, a.sourceIndex, a.info, a.gsxFset,
		)...)
	}
	// Unused imports come from analyze's syntactic classifier (unusedFromSkeletons,
	// computed alongside the type-check) — the same classifier the `gsx fmt` CLI
	// trusts (Module.UnusedImports) — never from correlating raw type-error
	// positions. See docs/superpowers/specs/2026-07-09-lsp-unused-imports-design.md.
	res.UnusedImports = a.unusedImports
	// Missing imports come from the same type-checked skeletons, alongside the
	// unused-import classification above (missingFromSkeletons). See
	// MissingImport's doc for why the Name is left unresolved to an import path.
	res.MissingImports = a.missingImports
	// Retention policy (P3, perf-hunt #2): this result is about to be cached in
	// m.pkgResults and held for the life of the LSP session. checkSkeletonPackage
	// populates Info.Scopes with one *types.Scope per func/block/if/for/switch,
	// but the only retained-package consumer (importQualifierCandidates, via
	// componentDeclPackage's ephemeral-then-retained fallback) reads only the
	// *ast.File-keyed entries — prune to that subset before caching.
	//
	// Called here, immediately before the cache write, rather than right after
	// analyze returns: every other a.info consumer above
	// (componentParamDeclarationFacts, componentParamBodyReferenceFacts) runs
	// first, so none of them ever observes a pruned Info.Scopes. Positioning the
	// prune any earlier would be a silent trap for a future consumer inserted
	// between analyze and this line.
	//
	// MEASURED: this frees only the Info.Scopes index entries themselves (~1 MB
	// on one-learning ui/), not the *types.Scope objects they point to — those
	// remain fully reachable regardless, via res.Types.Scope()'s parent/children
	// tree (go/types.NewScope unconditionally links every scope into that tree,
	// independent of whether a Checker's Info records it — see scope.go). Types
	// is retained for unrelated reasons (hover's qualifier, import resolution),
	// so the ~96 MB the perf-hunt report attributed to "Info.Scopes" was actually
	// pinned by Types all along; this policy narrows the supported/observable
	// surface (and the small index overhead) without claiming a heap win it
	// cannot deliver. See perf-hunt-2-report.md "P3 pass" for the measurement.
	//
	// AnalyzeEphemeral does NOT call this: its result is never cached, and the
	// Go-completion scope walk (innermostScopeAt et al.) needs the full index.
	retainFileScopesOnly(a.info)
	return res, false, nil
}

// AnalyzeEphemeral runs one warm analysis of dir with absPath's source replaced
// by src, WITHOUT recording the result: pkgResults is never written, the
// analysis never claims dir's pkgTypes slot, and the targetDeclProvenance entry
// analyze writes for dir is snapshotted and restored afterward. Dependency
// packages analyzed (and cached) along the way use their real sources — that
// warmth is shared and desirable. Runs as a mutation: the overlay it installs
// is read by every analysis, so no task runs beside it. Source-level breakage returns a diagnostics-only
// PackageResult (nil Info/Types), mirroring Package's shell semantics.
//
// Cache-write audit (analyze's full body, module_importer.go:1032+, and every
// function it calls with the analyzed dir): the ONLY module caches keyed by dir
// that analyze writes from the patched source is targetDeclProvenance[dir],
// snapshot/restored below; pkgTypes[dir] is written only through a claimed
// slot, and this root claims none.
// goPkgAnalyses is keyed only by Go-only dirs (goPackageAnalysisWith rejects a
// gsx dir outright), so the analyzed dir never has an entry; the entries its
// Go-only dependencies get are checked from their own real sources, which the
// patch never touches — shared warmth, like the dependency packages below.
// targetDeclTypes[dir] is NOT written for the analyzed dir — analyze marks it
// loading in the componentTargetImporter, so a recursive
// targetDeclarationPackage(dir) cycle-errors before its write. The import-graph
// writes for dir — recordImports (shipping) and recordTargetImports (exact
// target, via discoverComponentTargets) — replace dir's forward edges and its
// reverse edges with the SAME set the live buffer records: the repair only
// patches bytes at the cursor, so the import specs are byte-identical and the
// rewrite is idempotent, exactly as the shipping-graph reasoning already
// accepts (recordImports' own doc: "the edited package always re-analyzes in
// the same turn"). sourceIndexBuildCount++ is a monotonic observability
// counter, not a per-dir correctness cache. All other dir-keyed writes
// (dirFuncTbls, typeEnvironment, configuredDeclTypes, recordSourceDeclImports)
// key on config/import-derived dirs whose real sources the overlay never
// touches — shared warmth, not corruption.
func (m *Module) AnalyzeEphemeral(dir, absPath string, src []byte) (*PackageResult, error) {
	m.gate.enterMutation()
	defer m.gate.exitMutation()
	return m.analyzeEphemeralLocked(dir, absPath, src)
}

// TryAnalyzeEphemeral is the non-blocking sibling of AnalyzeEphemeral. It
// enters the analysis gate with tryMutation; if anything already holds the
// gate (a background Package/Generate task, a walk, or another mutation) it
// returns (nil, false, nil) immediately instead of blocking. On entry
// (acquired == true) it runs the identical body as AnalyzeEphemeral and
// returns the same (result, err) pair — when the Module is uncontended the
// entry succeeds at once, so the caller sees no difference.
//
// This is the insurance the LSP completion/nav handlers use unconditionally:
// they run inline on the single dispatch goroutine, so blocking on the gate
// behind a ~1 s background Package would stall the whole server. Declining lets
// them fall back to a retained-snapshot answer (or reply empty/null) instead.
// It composes cleanly with the concurrency contract above: the ephemeral
// analysis is still a mutation and the gate is still non-reentrant —
// TryAnalyzeEphemeral simply declines to enter rather than waiting, and the
// not-acquired path touches no gate-ordered state at all.
func (m *Module) TryAnalyzeEphemeral(dir, absPath string, src []byte) (*PackageResult, bool, error) {
	if !m.gate.tryMutation() {
		m.work.ephemeralDeclines.Add(1)
		return nil, false, nil
	}
	defer m.gate.exitMutation()
	res, err := m.analyzeEphemeralLocked(dir, absPath, src)
	return res, true, err
}

// analyzeEphemeralLocked is the shared body of AnalyzeEphemeral and
// TryAnalyzeEphemeral. It assumes the caller holds the analysis gate exclusive
// (non-reentrant, per the concurrency contract) and does not enter or leave
// it.
func (m *Module) analyzeEphemeralLocked(dir, absPath string, src []byte) (*PackageResult, error) {
	m.maybeRebuildFset()
	m.applyDirty()
	if err := m.validateConfiguredMergers(); err != nil {
		return nil, err
	}
	ext, err := m.externalImporter()
	if err != nil {
		return nil, err
	}

	// Install the one-shot overlay and snapshot the cache entry analyze writes
	// for dir (see the cache-write audit above).
	m.mu.Lock()
	m.ephemeral = map[string][]byte{absPath: src}
	var prevProv map[string]componentTargetDeclarationProvenance
	var hadProv bool
	if m.targetDeclProvenance != nil {
		prevProv, hadProv = m.targetDeclProvenance[dir]
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.ephemeral = nil
		if m.targetDeclProvenance != nil {
			if hadProv {
				m.targetDeclProvenance[dir] = prevProv
			} else {
				delete(m.targetDeclProvenance, dir)
			}
		}
		m.mu.Unlock()
	}()

	// The ephemeral root never claims dir's shipping slot: its package, checked
	// from the patched source, stays private to its result.
	mi := newModuleImporter(m, ext)
	defer mi.walk.done()
	a, err := m.analyze(dir, mi, analysisRetainedPackage, nil)
	if err != nil {
		if diags, ok := diagnosticsFromSourceError(err); ok {
			return &PackageResult{Files: map[string][]byte{}, Diags: diags}, nil
		}
		return nil, err
	}
	res := &PackageResult{
		Files:               map[string][]byte{},
		GSXFset:             a.gsxFset,
		Fset:                a.skelFset,
		PositionFor:         positionResolver(a.skelFset, m.snapshotSharedFset()),
		PositionForPhysical: positionResolverPhysical(a.skelFset, m.snapshotSharedFset()),
		Info:                a.info,
		Types:               a.pkg,
		GSXFiles:            a.gsxFiles,
		ExprMap:             a.exprMap,
		CtrlMap:             a.ctrlMap,
		SigTypes:            a.sigTypes,
		SourceIndex:         a.sourceIndex,
	}
	res.Diags = m.opts.Lint.Apply(a.bag.Sorted())
	res.ComponentCalls = a.componentCalls
	res.ComponentDecls = a.componentDecls
	res.Filters = filterCandidates(a.table)
	res.URLPresets = m.urlPresetsFor(dir)
	// NOT stored in m.pkgResults, NOT running generateFile (emit-side
	// diagnostics are irrelevant to completion), no param decl/ref facts
	// (rename-only surface).
	return res, nil
}

// Generate runs analysis on dir and emits a .x.go for every .gsx file in the
// package. It returns the generated bytes keyed by the gsx file's absolute path,
// any diagnostics (including script-resolution errors from analyze), and a hard
// error only when analysis itself fails (parse error, load error, etc.).
// Emit errors (per-component) are soft: they surface as diagnostics in the
// returned slice and the file is omitted from out.
//
// Type-error semantics: a package that fails to type-check emits NOTHING (the
// emit loop below is gated on len(a.typeErrs)==0), and the type-error
// diagnostics collected by checkSkeletonPackage are surfaced via the returned
// slice (analyze adds them to the bag). The golden corpus test drives this path
// directly, so type-error corpus cases are validated byte-for-byte.
func (m *Module) Generate(dir string) (map[string][]byte, []diag.Diagnostic, error) {
	exit, err := m.enterTask(steps(prologueRefresh | prologueMergers | prologueExternal))
	if err != nil {
		return nil, nil, err
	}
	defer exit()
	w := newWalk()
	defer w.done()
	return m.generateOn(dir, w)
}

// generateOn is Generate's work on walk w, inside the gate: a GenerateAll task
// runs it on the task's walk.
func (m *Module) generateOn(dir string, w *walk) (map[string][]byte, []diag.Diagnostic, error) {
	if err := m.validateConfiguredMergers(); err != nil {
		return nil, nil, err
	}
	ext, err := m.externalImporter()
	if err != nil {
		return nil, nil, err
	}
	mi := newModuleImporterOn(m, ext, w)
	a, err := m.analyze(dir, mi, analysisGeneration, m.claimShippingRoot(dir, w))
	if err != nil {
		if diags, ok := diagnosticsFromSourceError(err); ok {
			return map[string][]byte{}, diags, nil
		}
		return nil, nil, err
	}
	// Use the bag created in analyze (shares fset, carries script-resolution diags).
	bag := a.bag
	out := map[string][]byte{}
	// When a package has type errors, skip generateFile entirely — only the
	// type-error diagnostics are surfaced. Running generateFile on a type-error
	// package emits spurious secondary diagnostics (e.g. "could not resolve type of
	// interpolation") because resolved lacks entries for identifiers the type-checker
	// flagged as undefined. Also skip when the bag already holds an analyze-time
	// error (e.g. "literal-in-stage-args") even though typeErrs is clean — see the
	// matching gate/comment in Package above.
	if len(a.typeErrs) == 0 && !bag.HasErrors() {
		for path, f := range a.gsxFiles {
			gen, ok := generateFile(f, a.pkg, a.resolved, a.table, a.gsxFset, a.classifier, bag, m.opts.CSSMin, m.opts.JSMin, m.opts.JSONMin, m.opts.CSSMinify, m.opts.JSMinify, m.verbatimTagsFor(dir), a.merger, a.componentPlan, a.positionalPlan, a.evalFacts, false)
			if !ok {
				continue
			}
			out[path] = gen
		}
	}
	return out, m.opts.Lint.Apply(bag.Sorted()), nil
}
