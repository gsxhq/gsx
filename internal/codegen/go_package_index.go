package codegen

import (
	"fmt"
	goast "go/ast"
	"go/types"
	"path/filepath"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

// goPackageAnalysis is the retained type-check of one Go-only main-module
// package: the package, the exact companion sources it was built from, and
// whatever the check reported. Unlike the shipping type-only path, the analysis
// survives its own errors — navigation publishes whatever resolved.
type goPackageAnalysis struct {
	pkg *types.Package
	// info holds the identifier maps the symbol graph indexes (Defs and Uses),
	// recorded by every check when the Module indexes Go packages
	// (Options.IndexGoPackages): the package importers bind to is then the one
	// the graph indexes, checked once. info is DROPPED once index is built, since
	// the index holds every object it needs and Defs+Uses over a whole package
	// is the larger allocation by far.
	info  *types.Info
	files []companionGoFile
	// typeErrs and sourceErr are the check's own verdict, retained so a cached
	// analysis answers a soundness-demanding caller (shippingGoPackageWith)
	// exactly as the original check did instead of silently promoting a broken
	// package to an importable one on the second call.
	typeErrs  []types.Error
	sourceErr error
	index     *sourceintel.Index       // built lazily by GoPackageIndex
	shard     *sourceintel.SymbolGraph // built lazily by PackageShard; guarded by Module.shardMu
}

// goPackageAnalysisWith type-checks one Go-only main-module package inside the
// shipping declaration universe — retained cmd/go syntax + moduleImporter, no
// packages.Load — recording the maps the symbol graph indexes
// (goPackageAnalysis.info) when the Module indexes Go packages, and caches it
// for every later caller.
// Unlike shippingGoPackageWith's importer contract, the analysis is retained
// even when the package has type errors or an import failed (navigation wants
// whatever resolved); callers that need a sound *types.Package check typeErrs
// and sourceErr.
func (m *Module) goPackageAnalysisWith(dir string, mi *moduleImporter) (*goPackageAnalysis, error) {
	dir = filepath.Clean(dir)
	m.mu.Lock()
	cached := m.goPkgAnalyses[dir]
	gsxSource := m.sourceGsxDirs[dir]
	m.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	if gsxSource {
		// The exported entry point (GoPackageIndex) accepts any dir. A gsx package
		// must never be reconstructed from companionGoSources: with no gsxFiles to
		// pair against, its own generated .x.go output would enter as ordinary
		// companion source and be cached as this package's authoritative syntax.
		// Checked here, once, for every caller.
		return nil, fmt.Errorf("codegen: %s is a gsx package; use Package for its symbol index", dir)
	}
	mi.seen[dir] = true
	defer delete(mi.seen, dir)
	sourcePackage, found, ready := m.targetSourcePackage(dir)
	if !ready || !found {
		return nil, fmt.Errorf("codegen: shipping source inventory has no Go-only package for %s", dir)
	}
	files, importPaths, err := m.companionGoSources(dir, nil)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("codegen: shipping Go-only package %s has no retained compiled source", dir)
	}
	asts := make([]*goast.File, len(files))
	for i, f := range files {
		asts[i] = f.file
	}
	if err := m.rejectExternalBackedgeImports(asts); err != nil {
		return nil, err
	}
	typeEnvironment, err := m.typeCheckEnvironmentForDir(dir)
	if err != nil {
		return nil, err
	}

	// Publish the complete syntactic path before recursive checking. This keeps
	// invalidation correct even when an imported package currently has an error;
	// semantic package publication remains gated on the successful check in
	// shippingGoPackageWith.
	m.recordImports(dir, importPaths)
	// Exactly the two maps the symbol graph reads through sourceintel.BuildIndex:
	// Defs and Uses carry every identifier occurrence. Types would only add
	// Expression occurrences, which the graph drops and which exist for hover on
	// .go buffers — a spec non-goal, gopls owns it.
	a := &goPackageAnalysis{files: files}
	if m.opts.IndexGoPackages {
		a.info = &types.Info{
			Defs: map[*goast.Ident]types.Object{},
			Uses: map[*goast.Ident]types.Object{},
		}
	}
	config := types.Config{
		Importer:  mi,
		Sizes:     typeEnvironment.sizes,
		GoVersion: typeEnvironment.goVersion,
		Error: func(err error) {
			if typeErr, ok := err.(types.Error); ok {
				a.typeErrs = append(a.typeErrs, typeErr)
			}
		},
	}
	a.pkg = types.NewPackage(sourcePackage.pkgPath, sourcePackage.name)
	// mi is shared with everything else the current walk imports, and it LATCHES
	// the first source error it sees (moduleImporter.Import). So a non-nil
	// sourceErr on entry belongs to some earlier package, and this check cannot
	// have contributed to it; attributing it here would cache a poisoned
	// analysis that no invalidation edge of THIS package can ever clear. Only an
	// error that appears across this check is ours. (The errors are compared to
	// nil, never to each other: sourceDiagnosticsError is uncomparable.)
	//
	// The converse — our own import failing while the latch already holds someone
	// else's error, so sourceErr stays unattributed — is caught by typeErrs: a
	// failed import makes the checker report "could not import …" here, and
	// shippingGoPackageWith refuses to publish a package with type errors.
	sourceErrLatched := mi.sourceErr != nil
	_ = types.NewChecker(&config, m.fset, a.pkg, a.info).Files(asts)
	m.mu.Lock()
	m.goPackageAnalyses++
	m.mu.Unlock()
	if !sourceErrLatched {
		a.sourceErr = mi.sourceErr
	}
	if mi.cycleErr != nil {
		// A cycle is a property of the importer stack that discovered it, not of
		// this package's source, so it is reported without caching a partial
		// analysis the next (differently rooted) check would disagree with.
		return nil, mi.cycleErr
	}

	m.mu.Lock()
	if m.goPkgAnalyses == nil {
		m.goPkgAnalyses = map[string]*goPackageAnalysis{}
	}
	m.goPkgAnalyses[dir] = a
	m.mu.Unlock()
	return a, nil
}

// goPackageAnalysisCount returns the number of Go-only package analyses this
// Module actually performed (test hook; a cache hit does not count).
func (m *Module) goPackageAnalysisCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.goPackageAnalyses
}

// GoPackageIndex returns the identity-mapped symbol index of one Go-only
// package (see goPackageAnalysisWith) together with the package it was checked
// into. Type errors are not fatal: whatever resolved is indexed.
func (m *Module) GoPackageIndex(dir string) (*sourceintel.Index, *types.Package, error) {
	a, err := m.goPackageIndexAnalysis(dir)
	if err != nil {
		return nil, nil, err
	}
	return a.index, a.pkg, nil
}

// goPackageIndexAnalysis is GoPackageIndex returning the cached analysis that
// owns the index, so PackageShard can cache its shard beside it.
func (m *Module) goPackageIndexAnalysis(dir string) (*goPackageAnalysis, error) {
	if !m.opts.IndexGoPackages {
		return nil, fmt.Errorf("codegen: Go package index of %s: the Module was not opened with IndexGoPackages", dir)
	}
	m.analysisMu.Lock()
	defer m.analysisMu.Unlock()
	m.maybeRebuildFset()
	m.applyDirty()
	ext, err := m.externalImporter()
	if err != nil {
		return nil, err
	}
	a, err := m.goPackageAnalysisWith(dir, newModuleImporter(m, ext))
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	index := a.index
	m.mu.Unlock()
	if index != nil {
		return a, nil
	}
	var mapped []sourceintel.MappedFile
	for _, source := range a.files {
		mappedFile, ok, mapErr := m.identityMappedCompanionFile(source, m.fset)
		if mapErr != nil {
			return nil, mapErr
		}
		if !ok {
			continue // fail closed: bytes and retained syntax disagree
		}
		mapped = append(mapped, mappedFile)
	}
	index = sourceintel.BuildIndex(a.info, mapped)
	m.mu.Lock()
	a.index = index
	// The index is the graph's only consumer of these maps, and it holds direct
	// references to every object it needs: retaining Defs+Uses as well would
	// keep a second, larger copy of the package's identifier table alive for the
	// life of the Module.
	a.info = nil
	m.mu.Unlock()
	return a, nil
}

// PackageIndex returns the symbol index of the one package in dir and the
// package it was checked into: the retained analysis of a gsx package, or the
// Go-only index (GoPackageIndex) otherwise. A gsx package whose analysis has
// only diagnostics returns a nil index.
func (m *Module) PackageIndex(dir string) (*sourceintel.Index, *types.Package, error) {
	if !m.isGsxPackage(dir) {
		return m.GoPackageIndex(dir)
	}
	result, err := m.Package(dir)
	if err != nil || result == nil {
		return nil, nil, err
	}
	return result.SourceIndex, result.Types, nil
}

// GSXPackageDir resolves a module-local import path to its directory when that
// package authors .gsx source. Any other import path — a Go-only package, or
// one outside this module — reports false.
func (m *Module) GSXPackageDir(importPath string) (string, bool) {
	dir, found := m.sourcePackageDir(importPath)
	if !found || !m.isGsxPackage(dir) {
		return "", false
	}
	return dir, true
}
