package codegen

import (
	"context"
	"go/types"
	"path/filepath"
	"slices"
	"sort"

	gsxast "github.com/gsxhq/gsx/ast"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

// IndexCounters are the Module's cumulative index-work counters: what the
// language server's performance gates (docs/superpowers/specs/
// 2026-12-02-lsp-performance-criteria.md, section 3) assert on instead of wall
// time. Every field is monotonic; a cache hit counts nothing.
type IndexCounters struct {
	// PackageAnalyses counts retained gsx package analyses (a Package miss).
	PackageAnalyses int
	// GoPackageAnalyses counts Go-only package type-checks.
	GoPackageAnalyses int
	// ShardBuilds counts package symbol-graph shards keyed (PackageShard misses).
	ShardBuilds int
	// ImportGraphBuilds counts reverse import graph builds (ReferenceScope after
	// an invalidation dropped the graph).
	ImportGraphBuilds int
	// GSXParses counts .gsx files parsed (parse-cache misses): a scope walk
	// that parsed packages outside the scope would show here.
	GSXParses int
	// GSXAnalyses counts every gsx package analysis (parse, skeleton,
	// type-check), whatever its purpose: PackageAnalyses plus the analyses of
	// imported packages and generation, which build no index.
	GSXAnalyses int
	// DeclarationChecks counts component-target and renderer declaration
	// type-checks.
	DeclarationChecks int
	// Invalidations counts evictions of at least one retained package;
	// PackagesInvalidated sums the packages they evicted, and
	// MaxPackagesInvalidated is the largest single eviction (a high-water mark).
	Invalidations          int
	PackagesInvalidated    int
	MaxPackagesInvalidated int
	// EphemeralLockDeclines counts TryAnalyzeEphemeral calls that found an
	// analysis running and declined.
	EphemeralLockDeclines int
	// AnalysesInFlightMax is the most walks that have run an analysis at once
	// (a high-water mark): 1 while analysis is serial. A walk counts once
	// however deep its inline dependency analyses nest.
	AnalysesInFlightMax int
	// PlannedAnalyses counts the tasks walks planned (planShipping): one per
	// package a walk analyzes as its own task.
	PlannedAnalyses int
	// UnplannedImports counts analyses a scheduler task ran for a package its
	// plan did not schedule there: a dependency a stale plan missed. Zero
	// when every plan is current.
	UnplannedImports int
	// SchedulerYields counts the times a walk's scheduler held back its next
	// task for a pending mutation (an edit's prologue, an ephemeral analysis).
	SchedulerYields int
	// DeclarationJoinWaits counts declaration-universe joins that waited on
	// another walk's in-flight check: how often declaration checks, which
	// walks do not plan, land on a walk's critical path.
	DeclarationJoinWaits int
	// AnalysesNotStarted counts the planned tasks cancelled walks dropped:
	// the tasks still unstarted when their walk's context was done.
	AnalysesNotStarted int
}

// Add returns the counters of c and o together: sums, and the larger
// high-water mark.
func (c IndexCounters) Add(o IndexCounters) IndexCounters {
	return IndexCounters{
		PackageAnalyses:        c.PackageAnalyses + o.PackageAnalyses,
		GoPackageAnalyses:      c.GoPackageAnalyses + o.GoPackageAnalyses,
		ShardBuilds:            c.ShardBuilds + o.ShardBuilds,
		ImportGraphBuilds:      c.ImportGraphBuilds + o.ImportGraphBuilds,
		GSXParses:              c.GSXParses + o.GSXParses,
		GSXAnalyses:            c.GSXAnalyses + o.GSXAnalyses,
		DeclarationChecks:      c.DeclarationChecks + o.DeclarationChecks,
		Invalidations:          c.Invalidations + o.Invalidations,
		PackagesInvalidated:    c.PackagesInvalidated + o.PackagesInvalidated,
		MaxPackagesInvalidated: max(c.MaxPackagesInvalidated, o.MaxPackagesInvalidated),
		EphemeralLockDeclines:  c.EphemeralLockDeclines + o.EphemeralLockDeclines,
		AnalysesInFlightMax:    max(c.AnalysesInFlightMax, o.AnalysesInFlightMax),
		PlannedAnalyses:        c.PlannedAnalyses + o.PlannedAnalyses,
		UnplannedImports:       c.UnplannedImports + o.UnplannedImports,
		SchedulerYields:        c.SchedulerYields + o.SchedulerYields,
		DeclarationJoinWaits:   c.DeclarationJoinWaits + o.DeclarationJoinWaits,
		AnalysesNotStarted:     c.AnalysesNotStarted + o.AnalysesNotStarted,
	}
}

// IndexCounters returns the Module's index-work counters.
func (m *Module) IndexCounters() IndexCounters {
	m.mu.Lock()
	defer m.mu.Unlock()
	return IndexCounters{
		PackageAnalyses:   m.sourceIndexBuildCount,
		GoPackageAnalyses: m.goPackageAnalyses,
		ShardBuilds:       m.shardBuilds,
		ImportGraphBuilds: m.refGraphBuilds,
		GSXParses:         m.gsxParses,

		GSXAnalyses:            int(m.work.gsxAnalyses.Load()),
		DeclarationChecks:      int(m.work.declarationChecks.Load()),
		Invalidations:          int(m.work.invalidations.Load()),
		PackagesInvalidated:    int(m.work.packagesInvalidated.Load()),
		MaxPackagesInvalidated: int(m.work.maxInvalidated.Load()),
		AnalysesInFlightMax:    int(m.work.analysesInFlightMax.Load()),
		EphemeralLockDeclines:  int(m.work.ephemeralDeclines.Load()),
		PlannedAnalyses:        int(m.work.plannedAnalyses.Load()),
		UnplannedImports:       int(m.work.unplannedImports.Load()),
		SchedulerYields:        int(m.work.schedulerYields.Load()),
		DeclarationJoinWaits:   int(m.work.declarationJoinWaits.Load()),
		AnalysesNotStarted:     int(m.work.analysesNotStarted.Load()),
	}
}

// PackageShard returns the symbol graph of the one package in dir — a gsx
// package's retained analysis, or a Go-only package's index — keyed by that
// package's own Keyer. The shard is cached on the analysis it is built from,
// so it is evicted exactly when that analysis is (an edit's affected set, a
// world reload), and an unaffected package's shard survives every edit.
//
// A nil shard with a nil error means dir holds nothing keyable: a gsx package
// whose analysis has only diagnostics.
//
// Package-local keys ("#n") are numbered per Keyer, and the Keyer is fixed per
// shard, so a key resolved in one shard instance must be looked up in that same
// instance; foreign keys are Keyer-independent and may be looked up anywhere.
func (m *Module) PackageShard(dir string) (*sourceintel.SymbolGraph, error) {
	dir = filepath.Clean(dir)
	if m.isGsxPackage(dir) {
		result, err := m.Package(dir)
		return m.resultShard(result, err)
	}
	analysis, err := m.goPackageIndexAnalysis(dir)
	return m.analysisShard(analysis, err)
}

// packageShardOn is PackageShard on walk w, inside the gate: a scheduler task
// builds its root's shard on its own walk.
func (m *Module) packageShardOn(dir string, w *walk) (*sourceintel.SymbolGraph, error) {
	if m.isGsxPackage(dir) {
		result, err := m.packageOn(dir, w)
		return m.resultShard(result, err)
	}
	if err := m.requireGoPackageIndex(dir); err != nil {
		return nil, err
	}
	analysis, err := m.goPackageIndexAnalysisOn(dir, w)
	return m.analysisShard(analysis, err)
}

// resultShard is the shard of a gsx package's retained analysis; nil for a
// result with only diagnostics.
func (m *Module) resultShard(result *PackageResult, err error) (*sourceintel.SymbolGraph, error) {
	if err != nil || result == nil || result.SourceIndex == nil || result.Types == nil {
		return nil, err
	}
	return m.cachedShard(&result.shard, result.SourceIndex, result.Types)
}

// analysisShard is the shard of a Go-only package's index.
func (m *Module) analysisShard(analysis *goPackageAnalysis, err error) (*sourceintel.SymbolGraph, error) {
	if err != nil {
		return nil, err
	}
	return m.cachedShard(&analysis.shard, analysis.index, analysis.pkg)
}

// cachedShard returns cell's shard, keying index into it once: concurrent
// callers share one build. cell is a field of the analysis index and pkg come
// from, which is what ties the shard's lifetime to that analysis.
func (m *Module) cachedShard(cell *slotTable[*sourceintel.SymbolGraph], index *sourceintel.Index, pkg *types.Package) (*sourceintel.SymbolGraph, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return onceLocked(&m.mu, cell, cellKey, &walk{}, func() (*sourceintel.SymbolGraph, error) {
		shard := sourceintel.NewPackageShard(index, sourceintel.NewKeyer(pkg))
		m.mu.Lock()
		m.shardBuilds++
		m.mu.Unlock()
		return shard, nil
	}, keepAlways[*sourceintel.SymbolGraph])
}

// ReferenceScope returns the sorted dirs whose shards can hold an occurrence of
// an object declared in importPath: importPath's own main-module package and
// every main-module package that transitively imports it. An object can only
// be named by a package whose type-check reached its declaring package, and
// module-local packages are reachable only through module-local import edges
// (external back-edges are rejected), so nothing outside this closure can
// reference it. The edges are the ones analysis itself follows: authored
// import specs plus, for a GSX consumer, the packages its configuration
// implies (filters, aliases, renderers, class merger — configuredImportPaths).
//
// When importPath is not a main-module package (the standard library, a
// dependency), every gsx package and every package that transitively imports
// one is returned instead: an object of another module can be named from
// anywhere, and only those packages are indexed.
//
// A package whose imports cannot be read completely (a .gsx that does not
// parse) might import anything, so it is in every scope, and so are its
// importers: a caller that must be complete — rename — then sees it, and its
// errors, rather than skipping a package that may name the object.
//
// gsxOnly keeps only packages that author .gsx: the caller answering a .go
// cursor wants .gsx locations alone, and only gsx packages index .gsx files.
func (m *Module) ReferenceScope(importPath string, gsxOnly bool) ([]string, error) {
	exit, err := m.enterTask(steps(prologueRefresh | prologueExternal))
	if err != nil {
		return nil, err
	}
	defer exit()
	if _, err := m.externalImporter(); err != nil {
		return nil, err
	}
	graph := m.cachedReferenceGraph()
	seeds := graph.gsxDirs
	if declDir, local := m.sourcePackageDir(importPath); local {
		seeds = []string{declDir}
	}
	scope := graph.closure(seeds)
	if gsxOnly {
		kept := scope[:0]
		for _, dir := range scope {
			if graph.gsx[dir] {
				kept = append(kept, dir)
			}
		}
		scope = kept
	}
	return scope, nil
}

// ReferenceShards returns the shards of every ReferenceScope dir except
// exclude (the caller's cursor package, whose shard it already holds), in
// scope order. The scope is planned and analyzed on the analysis pool
// (Packages), dependencies first so each package is type-checked once, and
// each shard is built inside its package's task. A dir that cannot be
// analyzed contributes nothing: references tolerate a partial answer. Once ctx
// is done no new package is started and ctx.Err() is returned: the packages
// that finished stay retained, but the shards are not a complete answer.
// progress, when not nil, receives the walk's progress.
func (m *Module) ReferenceShards(ctx context.Context, exclude, importPath string, gsxOnly bool, progress Progress) ([]*sourceintel.SymbolGraph, error) {
	dirs, err := m.ReferenceScope(importPath, gsxOnly)
	if err != nil {
		return nil, err
	}
	exclude = filepath.Clean(exclude)
	kept := dirs[:0:0]
	for _, dir := range dirs {
		if dir != exclude {
			kept = append(kept, dir)
		}
	}
	shards := m.referenceShardsOf(ctx, kept, progress)
	if err := ctx.Err(); err != nil {
		return nil, err // a cancelled walk's shards are partial
	}
	return shards, nil
}

// referenceGraph is the module's reverse import graph, built once from facts
// the Module already retains — each .gsx file's inventory imports, each Go
// file's retained syntax, and the configuration — without parsing or reading
// anything. It is dropped whenever a package's edges may have changed (see
// cachedImportDirs) and rebuilt on the next scope request.
type referenceGraph struct {
	importers map[string][]string // dir → the dirs that import it directly
	unknown   []string            // dirs whose imports could not be read completely
	gsx       map[string]bool     // dirs that author .gsx
	gsxDirs   []string            // sorted keys of gsx
}

// closure returns the sorted reverse-reflexive-transitive closure of seeds,
// plus every unknown dir and its importers.
func (g *referenceGraph) closure(seeds []string) []string {
	seen := map[string]bool{}
	var queue []string
	for _, dir := range append(append([]string(nil), seeds...), g.unknown...) {
		if !seen[dir] {
			seen[dir] = true
			queue = append(queue, dir)
		}
	}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		for _, importer := range g.importers[dir] {
			if !seen[importer] {
				seen[importer] = true
				queue = append(queue, importer)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

// cachedReferenceGraph returns the reverse import graph, building it once when
// an invalidation dropped it: concurrent scopes share one build. Assumes a
// task's entry and a ready inventory.
func (m *Module) cachedReferenceGraph() *referenceGraph {
	m.mu.Lock()
	defer m.mu.Unlock()
	graph, _ := onceLocked(&m.mu, &m.refGraph, cellKey, &walk{}, func() (*referenceGraph, error) {
		return m.buildReferenceGraph(), nil
	}, keepAlways)
	return graph
}

// buildReferenceGraph builds the reverse import graph from the source
// inventory and every package's import dirs.
func (m *Module) buildReferenceGraph() *referenceGraph {
	m.mu.Lock()
	gsxPaths := map[string][]string{}
	incomplete := map[string]bool{}
	// A dir is a gsx package exactly when isGsxPackage says so: it holds any
	// inventory fact (an absent file's fact has no imports and is complete).
	for path, fact := range m.sourceInventoryFacts {
		dir := filepath.Dir(path)
		gsxPaths[dir] = append(gsxPaths[dir], path)
		if !fact.ImportsComplete() {
			incomplete[dir] = true
		}
	}
	candidates := make([]string, 0, len(m.sourcePackages)+len(gsxPaths))
	for dir := range m.sourcePackages {
		candidates = append(candidates, dir)
	}
	m.mu.Unlock()
	for dir := range gsxPaths {
		candidates = append(candidates, dir)
	}
	sort.Strings(candidates)
	candidates = slices.Compact(candidates)

	graph := &referenceGraph{importers: map[string][]string{}, gsx: map[string]bool{}}
	for _, dir := range candidates {
		if len(gsxPaths[dir]) != 0 {
			graph.gsx[dir] = true
			graph.gsxDirs = append(graph.gsxDirs, dir)
		}
		deps, known := m.cachedImportDirs(dir, gsxPaths[dir], incomplete[dir])
		for _, dep := range deps {
			graph.importers[dep] = append(graph.importers[dep], dir)
		}
		if !known {
			graph.unknown = append(graph.unknown, dir)
		}
	}
	m.mu.Lock()
	m.refGraphBuilds++
	m.mu.Unlock()
	return graph
}

// cachedImportDirs memoizes referenceImportDirs per dir. An entry is evicted
// with the dir's analysis (invalidateScopeLocked), which also drops the
// reverse graph: only an edit to dir's own sources changes its import specs,
// and an edit's affected set always contains the edited dir. A world reload
// (rebuildFset) or a whole-scope invalidation drops every entry. Assumes a
// task's entry; concurrent tasks asking for one dir may both compute it, and
// write the same answer.
func (m *Module) cachedImportDirs(dir string, gsxPaths []string, factsIncomplete bool) ([]string, bool) {
	m.mu.Lock()
	entry, ok := m.importDirs[dir]
	m.mu.Unlock()
	if ok {
		return entry.deps, entry.known
	}
	deps, known := m.referenceImportDirs(dir, gsxPaths, factsIncomplete)
	m.mu.Lock()
	if m.importDirs == nil {
		m.importDirs = map[string]importDirsEntry{}
	}
	m.importDirs[dir] = importDirsEntry{deps, known}
	m.mu.Unlock()
	return deps, known
}

// importDirsEntry is one memoized referenceImportDirs answer.
type importDirsEntry struct {
	deps  []string
	known bool
}

// referenceImportDirs returns the sorted module-local dirs dir's analysis
// depends on, and whether that set is complete. For a gsx package (gsxPaths
// non-empty) the edges are its .gsx files' inventory imports, its companion Go
// files' imports and its configured imports — what recordImports records once
// the package is analyzed. For a Go-only package they are its retained syntax
// imports. No .gsx is parsed; a package's Go syntax is parsed here if nothing
// used it before (project_syntax.go). Assumes a task's entry.
func (m *Module) referenceImportDirs(dir string, gsxPaths []string, factsIncomplete bool) ([]string, bool) {
	known := !factsIncomplete
	var paths []string
	if len(gsxPaths) != 0 {
		files := make(map[string]*gsxast.File, len(gsxPaths))
		m.mu.Lock()
		for _, path := range gsxPaths {
			files[path] = nil // companionGoSources pairs outputs by path alone
			paths = append(paths, m.sourceInventoryFacts[path].Imports()...)
		}
		m.mu.Unlock()
		_, goPaths, err := m.companionGoSources(dir, files)
		if err != nil {
			known = false
		}
		paths = append(paths, goPaths...)
		paths = append(paths, m.configuredImportPaths(dir)...)
	} else {
		m.mu.Lock()
		source, found := m.sourcePackages[dir]
		m.mu.Unlock()
		if found {
			for _, retained := range source.syntax.parsed().syntaxByFile {
				filePaths, ok := parsedImportPaths(retained.file)
				if !ok {
					known = false
					continue
				}
				paths = append(paths, filePaths...)
			}
		}
	}
	seen := map[string]bool{}
	var deps []string
	for _, path := range paths {
		dep, ok := m.sourcePackageDir(path)
		if !ok || dep == dir || seen[dep] {
			continue
		}
		seen[dep] = true
		deps = append(deps, dep)
	}
	sort.Strings(deps)
	return deps, known
}
