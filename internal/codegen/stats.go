package codegen

import "sync/atomic"

// AnalysisCounters are the process-wide codegen counters for the language
// server's gsx/stats request (docs/superpowers/specs/
// 2026-12-02-lsp-performance-criteria.md, section 3): work that belongs to no
// one Module, because the shared world is shared across them. Per-Module work
// is in IndexCounters. Tests that read these must not run in parallel with
// other Module-backed tests in the same process.
type AnalysisCounters struct {
	ProjectLoadCalls int64 // packages.Load calls (see ProjectLoadCalls)
	// ExternalWorldLoads counts external worlds created; ExternalWorldHits
	// counts metadata loads that reused a fresh one (external_world.go).
	ExternalWorldLoads int64
	ExternalWorldHits  int64
	// MetadataLoads counts metadata-only package graph acquisitions (the
	// lazy-world graph, ListMetadataGraph or a MetadataGraphSource), cache
	// hits included; MetadataCacheHits counts those served without go list.
	MetadataLoads     int64
	MetadataCacheHits int64
	// TypedLoads counts packages.Load calls that type-check (NeedTypes).
	TypedLoads int64
	// ExternalPackagesChecked counts the non-main-module packages
	// type-checked from source (not from export data): by typed loads, and
	// by the external world, once per package it types (an errors-only
	// re-check of a configured package with bodies is not a new package).
	ExternalPackagesChecked int64
	// GoFilesParsed counts whole .go files parsed from disk or a buffer: by
	// loads, the external world, the main-module syntax store, in-place syntax
	// swaps, and direct declaration reads. Skeletons, snippets and
	// import-only or package-clause-only scans are not counted.
	GoFilesParsed int64
	// ProjectGoFilesParsed is the part of GoFilesParsed that parsed
	// main-module syntax for a Module's lazy store: a package's compiled
	// files on its first use (project_syntax.go), and in-place swaps.
	ProjectGoFilesParsed int64
	// ExternalChecksInFlightMax is the most external-world package checks
	// that have run at once in this process: a high-water mark, not a count.
	ExternalChecksInFlightMax int64
}

// Counters returns the current process-wide analysis counters.
func Counters() AnalysisCounters {
	return AnalysisCounters{
		ProjectLoadCalls:          int64(ProjectLoadCalls()),
		ExternalWorldLoads:        ExternalWorldLoads(),
		ExternalWorldHits:         ExternalWorldHits(),
		MetadataLoads:             metadataLoads.Load(),
		MetadataCacheHits:         metadataCacheHits.Load(),
		TypedLoads:                typedLoads.Load(),
		ExternalPackagesChecked:   externalPackagesChecked.Load(),
		GoFilesParsed:             goFilesParsed.Load(),
		ProjectGoFilesParsed:      projectGoFilesParsed.Load(),
		ExternalChecksInFlightMax: externalChecksInFlightMax.Load(),
	}
}

// moduleWorkCounters are the IndexCounters incremented at choke points that
// may or may not hold m.mu, so they are atomics rather than mu-guarded ints.
type moduleWorkCounters struct {
	gsxAnalyses          atomic.Int64 // analyze() runs, any purpose
	declarationChecks    atomic.Int64 // component-target and renderer declaration checks
	invalidations        atomic.Int64 // evictions of at least one retained package
	packagesInvalidated  atomic.Int64 // retained packages evicted, summed
	maxInvalidated       atomic.Int64 // largest single eviction
	ephemeralDeclines    atomic.Int64 // TryAnalyzeEphemeral calls that found the analysis gate held
	analysesInFlight     atomic.Int64 // walks running an analysis now
	analysesInFlightMax  atomic.Int64 // high-water mark of analysesInFlight
	plannedAnalyses      atomic.Int64 // scheduler tasks planned (shippingPlan.tasks)
	unplannedImports     atomic.Int64 // analyses a scheduler task ran that its plan did not schedule there
	schedulerYields      atomic.Int64 // task starts a scheduler held back for a pending mutation
	declarationJoinWaits atomic.Int64 // declaration-universe joins that waited on another walk's claim
	analysesNotStarted   atomic.Int64 // planned tasks cancelled walks dropped
}

// enterAnalysis records that w runs an analysis until the returned func is
// called. Only a walk's outermost analysis counts: one walk is one analysis in
// flight however deep its inline dependency analyses nest.
func (m *Module) enterAnalysis(w *walk) func() {
	w.depth++
	if w.depth == 1 {
		raiseHighWater(&m.work.analysesInFlightMax, m.work.analysesInFlight.Add(1))
	}
	return func() {
		w.depth--
		if w.depth == 0 {
			m.work.analysesInFlight.Add(-1)
		}
	}
}

// recordInvalidation accounts one eviction of n retained packages.
func (m *Module) recordInvalidation(n int) {
	if n == 0 {
		return
	}
	w := &m.work
	w.invalidations.Add(1)
	w.packagesInvalidated.Add(int64(n))
	raiseHighWater(&w.maxInvalidated, int64(n))
}

// RetainedCounts is what one Module holds in memory right now.
type RetainedCounts struct {
	PackageResults   int // full gsx analyses (Package)
	GoAnalyses       int // Go-only package analyses
	TypesPackages    int // shipping-universe *types.Package entries, gsx and Go-only
	ExternalPackages int // external packages the Module's importer has typed (stdlib, third-party)
}

// Retained reports the Module's retained package counts. It takes only m.mu,
// so it is safe to call while an analysis runs.
func (m *Module) Retained() RetainedCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RetainedCounts{
		PackageResults:   m.pkgResults.filledLen(),
		GoAnalyses:       m.goPkgAnalyses.filledLen(),
		TypesPackages:    m.pkgTypes.filledLen(),
		ExternalPackages: m.extView.typed(),
	}
}

// retainedLocked reports whether dir holds any retained analysis (shipping
// types, declaration-universe types, results, Go analyses). Assumes m.mu.
func (m *Module) retainedLocked(dir string) bool {
	if m.retainedShippingLocked(dir) {
		return true
	}
	if m.targetDeclTypes.has(dir) {
		return true
	}
	if _, ok := m.targetDeclProvenance[dir]; ok {
		return true
	}
	return m.configuredDeclTypes.has(dir)
}

// retainedInScopeLocked counts the dirs of scope that hold a retained
// analysis. It reads only the scope and the caches, allocating nothing, so
// counting stays off the invalidation hot path. Assumes m.mu.
func (m *Module) retainedInScopeLocked(scope map[string]bool) int {
	n := 0
	for dir := range scope {
		if m.retainedLocked(dir) {
			n++
		}
	}
	return n
}

// retainedDirsLocked counts the distinct dirs holding any retained analysis
// across the whole Module, without allocating: each cache counts the dirs no
// earlier cache holds. Assumes m.mu.
func (m *Module) retainedDirsLocked() int {
	n := m.pkgTypes.filledLen()
	for dir := range m.pkgResults {
		if m.pkgResults.has(dir) && !m.pkgTypes.has(dir) {
			n++
		}
	}
	for dir := range m.goPkgAnalyses {
		if !m.goPkgAnalyses.has(dir) || m.pkgTypes.has(dir) {
			continue
		}
		if !m.pkgResults.has(dir) {
			n++
		}
	}
	for dir := range m.targetDeclTypes {
		if m.targetDeclTypes.has(dir) && !m.retainedShippingLocked(dir) {
			n++
		}
	}
	for dir := range m.targetDeclProvenance {
		if m.targetDeclTypes.has(dir) {
			continue
		}
		if !m.retainedShippingLocked(dir) {
			n++
		}
	}
	for dir := range m.configuredDeclTypes {
		if !m.configuredDeclTypes.has(dir) || m.targetDeclTypes.has(dir) {
			continue
		}
		if _, ok := m.targetDeclProvenance[dir]; ok {
			continue
		}
		if !m.retainedShippingLocked(dir) {
			n++
		}
	}
	return n
}

// retainedShippingLocked reports whether dir is in the shipping caches
// (types, results, Go analyses). Assumes m.mu.
func (m *Module) retainedShippingLocked(dir string) bool {
	if m.pkgTypes.has(dir) {
		return true
	}
	if m.pkgResults.has(dir) {
		return true
	}
	return m.goPkgAnalyses.has(dir)
}
