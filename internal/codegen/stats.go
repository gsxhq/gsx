package codegen

import "sync/atomic"

// Process-wide analysis counters for the language server's gsx/stats request
// (docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md, section 3).
// They follow the ProjectLoadCalls idiom: monotonic, process-wide, incremented
// at the single choke point that does the work, so a counter-gate test reads a
// delta around a scenario. Tests that read them must not run in parallel with
// other Module-backed tests in the same process.
var (
	gsxPackagesAnalyzed        atomic.Int64 // analyze() runs: one gsx package parsed, skeleton built, type-checked
	goPackagesChecked          atomic.Int64 // Go-only packages type-checked from retained source
	declarationPackagesChecked atomic.Int64 // declaration-universe checks: component targets and renderer declarations
	invalidationEvents         atomic.Int64 // invalidations that evicted at least one retained package
	packagesInvalidated        atomic.Int64 // retained packages evicted, summed over events
	maxInvalidated             atomic.Int64 // largest single eviction
	ephemeralLockDeclines      atomic.Int64 // TryAnalyzeEphemeral calls that found analysisMu held
)

// AnalysisCounters is a snapshot of the process-wide codegen counters.
type AnalysisCounters struct {
	ProjectLoadCalls             int64 // packages.Load calls (see ProjectLoadCalls)
	SharedWorldLoads             int64
	SharedWorldHits              int64
	SharedWorldCoverageFallbacks int64
	GSXPackagesAnalyzed          int64 // gsx packages analyzed: skeleton built and type-checked from source
	GoPackagesChecked            int64 // Go-only packages type-checked from source
	DeclarationPackagesChecked   int64 // packages type-checked for component-target or renderer declarations
	Invalidations                int64 // mutations that evicted retained packages
	PackagesInvalidated          int64 // retained packages evicted, summed
	MaxPackagesInvalidated       int64 // largest eviction caused by one mutation
	EphemeralLockDeclines        int64 // non-blocking analyses declined because analysis was busy
}

// Counters returns the current process-wide analysis counters.
func Counters() AnalysisCounters {
	return AnalysisCounters{
		ProjectLoadCalls:             int64(ProjectLoadCalls()),
		SharedWorldLoads:             SharedWorldLoads(),
		SharedWorldHits:              SharedWorldHits(),
		SharedWorldCoverageFallbacks: SharedWorldCoverageFallbacks(),
		GSXPackagesAnalyzed:          gsxPackagesAnalyzed.Load(),
		GoPackagesChecked:            goPackagesChecked.Load(),
		DeclarationPackagesChecked:   declarationPackagesChecked.Load(),
		Invalidations:                invalidationEvents.Load(),
		PackagesInvalidated:          packagesInvalidated.Load(),
		MaxPackagesInvalidated:       maxInvalidated.Load(),
		EphemeralLockDeclines:        ephemeralLockDeclines.Load(),
	}
}

// recordInvalidation accounts one eviction of n retained packages.
func recordInvalidation(n int) {
	if n == 0 {
		return
	}
	invalidationEvents.Add(1)
	packagesInvalidated.Add(int64(n))
	for {
		cur := maxInvalidated.Load()
		if int64(n) <= cur || maxInvalidated.CompareAndSwap(cur, int64(n)) {
			return
		}
	}
}

// RetainedCounts is what one Module holds in memory right now.
type RetainedCounts struct {
	PackageResults   int // full gsx analyses (Package)
	GoAnalyses       int // Go-only package analyses
	TypesPackages    int // shipping-universe *types.Package entries, gsx and Go-only
	ExternalPackages int // packages in the external importer (stdlib, third-party, shared world)
}

// Retained reports the Module's retained package counts. It takes only m.mu,
// so it is safe to call while an analysis runs.
func (m *Module) Retained() RetainedCounts {
	m.mu.Lock()
	defer m.mu.Unlock()
	return RetainedCounts{
		PackageResults:   len(m.pkgResults),
		GoAnalyses:       len(m.goPkgAnalyses),
		TypesPackages:    len(m.pkgTypes),
		ExternalPackages: len(m.extPkgs),
	}
}

// retainedDirsLocked counts the distinct dirs holding any retained analysis
// (shipping types, declaration-universe types, results, Go analyses), within
// only when it is non-nil. Assumes m.mu.
func (m *Module) retainedDirsLocked(only map[string]bool) int {
	seen := map[string]bool{}
	note := func(dir string) {
		if only == nil || only[dir] {
			seen[dir] = true
		}
	}
	for dir := range m.pkgTypes {
		note(dir)
	}
	for dir := range m.pkgResults {
		note(dir)
	}
	for dir := range m.goPkgAnalyses {
		note(dir)
	}
	for dir := range m.targetDeclTypes {
		note(dir)
	}
	for dir := range m.targetDeclProvenance {
		note(dir)
	}
	for dir := range m.configuredDeclTypes {
		note(dir)
	}
	return len(seen)
}
