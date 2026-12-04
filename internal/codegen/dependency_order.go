package codegen

import (
	"path/filepath"
	"sort"
)

// DependencyOrder returns dirs reordered so that each dir follows every other
// dir in dirs that it imports, directly or through module-local packages
// outside dirs. Generate and Package cache the package they analyze, so
// visiting a package before its importers lets them reuse it; in the reverse
// order the importer type-checks it on import and the later visit checks it
// again.
//
// The order changes only how much work is done, never any result. Edges
// come from the same source analyze reads, through the shared parse cache, so
// the pass does no work analysis would not repeat. A dir whose imports cannot
// be read contributes no edges; its analysis reports the error, as does the
// first analysis when the module cannot load, in which case dirs come back in
// input order. The walk stops at cached packages, so a warm call costs only
// the uncached part of the closure. Import cycles
// are cut where the walk meets them. Ties keep the input order, and every
// input spelling of a dir is returned as given.
//
// The same walk collects the external packages the uncached closure imports
// and starts typing them all in the background (prefetchExternal), so the
// analyses that follow find their imports typed or in flight instead of
// typing one import's closure at a time.
func (m *Module) DependencyOrder(dirs []string) []string {
	// Callers key results by the spelling they passed, so each clean dir maps
	// back to every input spelling of it.
	spellings := make(map[string][]string, len(dirs))
	for _, dir := range dirs {
		clean := filepath.Clean(dir)
		spellings[clean] = append(spellings[clean], dir)
	}
	if len(spellings) <= 1 {
		return append([]string(nil), dirs...)
	}

	m.analysisMu.Lock()
	defer m.analysisMu.Unlock()
	m.maybeRebuildFset()
	m.applyDirty()
	if m.opts.Bundle == nil && !m.opts.SourceOnly {
		// Companion imports need the source inventory. If it cannot load, the
		// first analysis reports that; one failed load here is enough.
		if _, err := m.externalImporter(); err != nil {
			return append([]string(nil), dirs...)
		}
	}

	order := make([]string, 0, len(dirs))
	visited := map[string]bool{}
	external := map[string]bool{} // external roots of the uncached closure; true: checked with bodies
	var visit func(string)
	visit = func(dir string) {
		if visited[dir] {
			return
		}
		visited[dir] = true
		// A cached package needs no import-time check, and neither do its
		// dependencies: invalidating a dependency drops its importers too, so
		// they are all cached.
		m.mu.Lock()
		cached := m.pkgTypes.has(dir)
		m.mu.Unlock()
		if !cached {
			deps := m.shippingImports(dir, external)
			for _, dep := range deps {
				visit(dep)
			}
		}
		order = append(order, spellings[dir]...)
	}
	for _, dir := range dirs {
		visit(filepath.Clean(dir))
	}
	m.prefetchExternal(external)
	return order
}

// prefetchExternal starts typing roots' external closure in the background
// (externalView.prefetch): the analyses that follow in dependency order then
// find their imports typed or in flight. When the walk analyzes every dir, it
// checks the same packages the walk would; a walk that stops early (a failed
// configuration or analysis) leaves the rest of the plan typed, once per view.
// A configured package is checked with bodies on its first check even when
// another root reaches it first, which configured() would do next anyway.
func (m *Module) prefetchExternal(roots map[string]bool) {
	m.mu.Lock()
	view := m.extView
	m.mu.Unlock()
	if view == nil || len(roots) == 0 {
		return
	}
	paths := make([]string, 0, len(roots))
	for path := range roots {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	view.prefetch(paths, roots)
}

// shippingImports returns the sorted module-local dirs dir imports in the
// shipping universe, choosing the GSX or Go-only source exactly as
// typesPackageWith does, and adds the external packages its analysis imports to
// external: its own non-local imports and, for a GSX package, the runtime and
// the configured packages, which are checked with bodies (configured). A
// main-module path among them is skipped by externalView.prefetch. Assumes
// analysisMu.
func (m *Module) shippingImports(dir string, external map[string]bool) []string {
	m.mu.Lock()
	ready := m.sourceInventoryReady
	source, found := m.sourcePackages[dir]
	gsxSource := m.sourceGsxDirs[dir]
	m.mu.Unlock()

	var paths []string
	switch {
	case ready && !found:
		return nil
	case ready && !gsxSource:
		for _, retained := range source.syntax.parsed().syntaxByFile {
			filePaths, ok := parsedImportPaths(retained.file)
			if ok {
				paths = append(paths, filePaths...)
			}
		}
	default:
		parsed, err := m.parsePackageWithFset(dir, m.fset)
		if err != nil {
			return nil
		}
		for _, f := range parsed.files {
			for _, spec := range fileImportSpecs(f, nil) {
				paths = append(paths, spec.path)
			}
		}
		_, goImportPaths, err := m.companionGoSources(dir, parsed.files)
		if err == nil {
			paths = append(paths, goImportPaths...)
		}
	}

	addExternal := func(path string, bodies bool) {
		external[path] = external[path] || bodies
	}
	if gsxSource {
		addExternal(gsxRuntimePath, false)
		for _, path := range m.configuredImportPaths(dir) {
			addExternal(path, true)
		}
	}
	seen := map[string]bool{}
	var deps []string
	for _, path := range paths {
		dep, ok := m.sourcePackageDir(path)
		if !ok {
			addExternal(path, false)
			continue
		}
		if dep == dir || seen[dep] {
			continue
		}
		seen[dep] = true
		deps = append(deps, dep)
	}
	sort.Strings(deps)
	return deps
}
