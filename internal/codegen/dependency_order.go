package codegen

import (
	"sort"
)

// prefetchExternal starts typing roots' external closure in the background
// (externalView.prefetch): the walk's tasks then find their imports typed or
// in flight. When the walk analyzes every dir, it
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
// main-module path among them is skipped by externalView.prefetch. Assumes a
// task's entry.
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
