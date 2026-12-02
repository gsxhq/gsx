package codegen

import (
	"go/types"
	"path/filepath"
	"sort"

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
}

// IndexCounters returns the Module's index-work counters.
func (m *Module) IndexCounters() IndexCounters {
	m.mu.Lock()
	defer m.mu.Unlock()
	return IndexCounters{
		PackageAnalyses:   m.sourceIndexBuildCount,
		GoPackageAnalyses: m.goPackageAnalyses,
		ShardBuilds:       m.shardBuilds,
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
		if err != nil || result == nil || result.SourceIndex == nil || result.Types == nil {
			return nil, err
		}
		return m.cachedShard(&result.shard, result.SourceIndex, result.Types)
	}
	analysis, err := m.goPackageIndexAnalysis(dir)
	if err != nil {
		return nil, err
	}
	return m.cachedShard(&analysis.shard, analysis.index, analysis.pkg)
}

// cachedShard returns *slot, keying index into it on first use. slot is a
// field of the analysis index and pkg come from, which is what ties the
// shard's lifetime to that analysis.
func (m *Module) cachedShard(slot **sourceintel.SymbolGraph, index *sourceintel.Index, pkg *types.Package) (*sourceintel.SymbolGraph, error) {
	m.shardMu.Lock()
	defer m.shardMu.Unlock()
	if *slot != nil {
		return *slot, nil
	}
	*slot = sourceintel.NewPackageShard(index, sourceintel.NewKeyer(pkg))
	m.mu.Lock()
	m.shardBuilds++
	m.mu.Unlock()
	return *slot, nil
}

// ReferenceScope returns the sorted dirs whose shards can hold an occurrence of
// an object declared in importPath: importPath's own main-module package and
// every main-module package that transitively imports it. An object can only
// be named by a package whose type-check reached its declaring package, and
// module-local packages are reachable only through module-local import edges
// (external back-edges are rejected), so nothing outside this closure can
// reference it.
//
// When importPath is not a main-module package (the standard library, a
// dependency), every gsx package and every Go-only package that reaches one is
// returned instead: an object of another module can be named from anywhere.
//
// gsxOnly keeps only packages that author .gsx: the caller answering a .go
// cursor wants .gsx locations alone, and only gsx packages index .gsx files.
func (m *Module) ReferenceScope(importPath string, gsxOnly bool) ([]string, error) {
	m.analysisMu.Lock()
	defer m.analysisMu.Unlock()
	m.maybeRebuildFset()
	m.applyDirty()
	if _, err := m.externalImporter(); err != nil {
		return nil, err
	}
	gsxDirs := m.gsxPackageDirs()
	declDir, local := m.sourcePackageDir(importPath)
	var scope []string
	if !local {
		scope = append(scope, gsxDirs...)
		if !gsxOnly {
			goDirs, err := m.reverseDependencyGoDirs()
			if err != nil {
				return nil, err
			}
			scope = append(scope, goDirs...)
		}
	} else {
		scope = m.reverseClosureOf(declDir, gsxDirs)
	}
	if gsxOnly {
		gsx := make(map[string]bool, len(gsxDirs))
		for _, dir := range gsxDirs {
			gsx[dir] = true
		}
		kept := scope[:0]
		for _, dir := range scope {
			if gsx[dir] {
				kept = append(kept, dir)
			}
		}
		scope = kept
	}
	sort.Strings(scope)
	return scope, nil
}

// ReferenceShards returns the shards of every ReferenceScope dir except
// exclude (the caller's cursor package, whose shard it already holds). A dir
// that cannot be analyzed contributes nothing: references tolerate a partial
// answer.
func (m *Module) ReferenceShards(exclude, importPath string, gsxOnly bool) ([]*sourceintel.SymbolGraph, error) {
	dirs, err := m.ReferenceScope(importPath, gsxOnly)
	if err != nil {
		return nil, err
	}
	exclude = filepath.Clean(exclude)
	shards := make([]*sourceintel.SymbolGraph, 0, len(dirs))
	for _, dir := range dirs {
		if dir == exclude {
			continue
		}
		if shard, err := m.PackageShard(dir); err == nil && shard != nil {
			shards = append(shards, shard)
		}
	}
	return shards, nil
}

// gsxPackageDirs lists every dir that currently authors .gsx (saved or open),
// the same facts isGsxPackage answers from.
func (m *Module) gsxPackageDirs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	var dirs []string
	for path, fact := range m.sourceInventoryFacts {
		dir := filepath.Dir(path)
		if fact.Present() && !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs
}

// reverseClosureOf walks module-local import edges backwards from declDir over
// every inventoried package plus the gsx dirs. Assumes analysisMu.
func (m *Module) reverseClosureOf(declDir string, gsxDirs []string) []string {
	m.mu.Lock()
	candidates := make(map[string]bool, len(m.sourcePackages)+len(gsxDirs))
	for dir := range m.sourcePackages {
		candidates[dir] = true
	}
	m.mu.Unlock()
	for _, dir := range gsxDirs {
		candidates[dir] = true
	}
	// A package whose imports cannot be read (a .gsx that does not parse)
	// might import anything, so it is in every closure, and so are its
	// importers. Dropping it would let a caller that must be complete — rename
	// — skip a package that may invoke the declaration without even seeing
	// that package's errors.
	importers := map[string][]string{}
	seen := map[string]bool{declDir: true}
	queue := []string{declDir}
	for dir := range candidates {
		deps, known := m.cachedImportDirs(dir)
		for _, dep := range deps {
			importers[dep] = append(importers[dep], dir)
		}
		if !known && !seen[dir] {
			seen[dir] = true
			queue = append(queue, dir)
		}
	}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		for _, importer := range importers[dir] {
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
	return out
}

// cachedImportDirs is shippingImportDirsKnown memoized per dir. An entry is evicted
// with the dir's analysis (invalidateScopeLocked): only an edit to dir's own
// sources changes its import specs, and an edit's affected set always contains
// the edited dir. A world reload (rebuildFset) or a whole-scope invalidation
// drops every entry. Assumes analysisMu.
func (m *Module) cachedImportDirs(dir string) ([]string, bool) {
	m.mu.Lock()
	entry, ok := m.importDirs[dir]
	m.mu.Unlock()
	if ok {
		return entry.deps, entry.known
	}
	deps, known := m.shippingImportDirsKnown(dir)
	m.mu.Lock()
	if m.importDirs == nil {
		m.importDirs = map[string]importDirsEntry{}
	}
	m.importDirs[dir] = importDirsEntry{deps, known}
	m.mu.Unlock()
	return deps, known
}

// importDirsEntry is one memoized shippingImportDirsKnown answer.
type importDirsEntry struct {
	deps  []string
	known bool
}
