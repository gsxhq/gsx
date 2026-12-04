package codegen

import (
	"fmt"
	goast "go/ast"
	"go/types"
	"path/filepath"
	"sync"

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
	// is the larger allocation by far. Guarded by indexMu once published.
	info  *types.Info
	files []companionGoFile
	// typeErrs and sourceErr are the check's own verdict, retained so a cached
	// analysis answers a soundness-demanding caller (shippingGoPackageWith)
	// exactly as the original check did instead of silently promoting a broken
	// package to an importable one on the second call.
	typeErrs  []types.Error
	sourceErr error
	// index is built lazily by GoPackageIndex, under indexMu so concurrent
	// callers build it once; a failed build is retried by the next caller.
	indexMu sync.Mutex
	index   *sourceintel.Index
	shard   slotTable[*sourceintel.SymbolGraph] // once-cell: built lazily by PackageShard; guarded by Module.mu
}

// goPackageAnalysisWith type-checks one Go-only main-module package inside the
// shipping declaration universe — retained cmd/go syntax + moduleImporter, no
// packages.Load — recording the maps the symbol graph indexes
// (goPackageAnalysis.info) when the Module indexes Go packages, and caches it
// for every later caller in dir's goPkgAnalyses slot.
// Unlike shippingGoPackageWith's importer contract, the analysis is retained
// even when the package has type errors or an import failed (navigation wants
// whatever resolved); callers that need a sound *types.Package check typeErrs
// and sourceErr. A cycle or a hard error is not retained.
func (m *Module) goPackageAnalysisWith(dir string, mi *moduleImporter) (a *goPackageAnalysis, err error) {
	dir = filepath.Clean(dir)
	m.mu.Lock()
	if cached, ok := m.goPkgAnalyses.filled(dir); ok {
		m.mu.Unlock()
		return cached, nil
	}
	if m.sourceGsxDirs[dir] {
		m.mu.Unlock()
		// The exported entry point (GoPackageIndex) accepts any dir. A gsx package
		// must never be reconstructed from companionGoSources: with no gsxFiles to
		// pair against, its own generated .x.go output would enter as ordinary
		// companion source and be cached as this package's authoritative syntax.
		// Checked here, once, for every caller.
		return nil, fmt.Errorf("codegen: %s is a gsx package; use Package for its symbol index", dir)
	}
	claim, joined := joinLocked(&m.mu, &m.goPkgAnalyses, dir, mi.walk)
	m.mu.Unlock()
	switch joined {
	case joinFilled, joinWaited:
		return claim.value, claim.err
	case joinCycle:
		return nil, &importCycleError{dir: dir}
	}
	defer func() {
		panicked := recover()
		finishErr, keep := claimOutcome(err, panicked, true)
		m.mu.Lock()
		finishLocked(&m.goPkgAnalyses, dir, claim, a, finishErr, keep)
		m.mu.Unlock()
		if panicked != nil {
			panic(panicked)
		}
	}()
	m.noteAnalysis(mi.walk, dir)
	mi = mi.child() // this check's own error frame
	defer m.enterAnalysis(mi.walk)()
	mi.walk.shipStack[dir] = true
	defer delete(mi.walk.shipStack, dir)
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
	a = &goPackageAnalysis{files: files}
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
	_ = types.NewChecker(&config, m.fset, a.pkg, a.info).Files(asts)
	m.mu.Lock()
	m.goPackageAnalyses++
	m.mu.Unlock()
	// mi is this check's own frame: its source error is this package's imports'.
	a.sourceErr = mi.sourceErr
	if mi.cycleErr != nil {
		// A cycle is a property of the importer stack that discovered it, not of
		// this package's source, so it is reported without caching a partial
		// analysis the next (differently rooted) check would disagree with.
		return nil, mi.cycleErr
	}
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
	if err := m.requireGoPackageIndex(dir); err != nil {
		return nil, err
	}
	exit, err := m.enterTask(steps(prologueRefresh | prologueExternal))
	if err != nil {
		return nil, err
	}
	defer exit()
	w := newWalk()
	defer w.done()
	return m.goPackageIndexAnalysisOn(dir, w)
}

// requireGoPackageIndex refuses a Go package index on a Module that does not
// record one.
func (m *Module) requireGoPackageIndex(dir string) error {
	if !m.opts.IndexGoPackages {
		return fmt.Errorf("codegen: Go package index of %s: the Module was not opened with IndexGoPackages", dir)
	}
	return nil
}

// goPackageIndexAnalysisOn is goPackageIndexAnalysis on walk w, inside the
// gate.
func (m *Module) goPackageIndexAnalysisOn(dir string, w *walk) (*goPackageAnalysis, error) {
	ext, err := m.externalImporter()
	if err != nil {
		return nil, err
	}
	mi := newModuleImporterOn(m, ext, w)
	a, err := m.goPackageAnalysisWith(dir, mi)
	if err != nil {
		return nil, err
	}
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	if a.index != nil {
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
	a.index = sourceintel.BuildIndex(a.info, mapped)
	// The index is the graph's only consumer of these maps, and it holds direct
	// references to every object it needs: retaining Defs+Uses as well would
	// keep a second, larger copy of the package's identifier table alive for the
	// life of the Module.
	a.info = nil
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
