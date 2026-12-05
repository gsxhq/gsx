package lsp

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

type moduleSymbolCache struct {
	symbols []Symbol
	valid   bool
	// epoch and gen are the moduleIndexes generations the symbols were built
	// at; only a request whose snapshot saw the same ones may read them.
	epoch, gen uint64
}

type workspaceSymbolResult struct {
	info       SymbolInformation
	name       string
	sourcePath string
	start      int
	kind       int
	module     string
	packageID  string
}

// handleWorkspaceSymbol returns symbols from every initialized Go module whose
// name contains the query (case-insensitive substring; empty returns all).
// Each module is cached independently and every location is encoded from one
// immutable authoritative-source snapshot for this request.
func (s *snapshot) handleWorkspaceSymbol(f frame) error {
	sources := s.sourceSnapshot()
	var p workspaceSymbolParams
	if err := json.Unmarshal(f.Params, &p); err != nil {
		return s.reply(f.ID, []SymbolInformation{})
	}
	if !s.diskViewValid || !s.workspaceViewValid {
		return s.reply(f.ID, []SymbolInformation{})
	}

	all := make([]workspaceSymbolResult, 0)
	ambiguousPackages := make(map[string]map[string]struct{})
	q := strings.ToLower(p.Query)
	report := s.progress()
	for i, module := range s.workspaceModules {
		if s.failedModules[module] {
			continue // its load failed: answer without it, never retry it here (U6)
		}
		cached, _ := s.indexes.cachedSymbols(s.indexGen, module)
		if !cached.valid {
			syms, err := s.analyzer.ModuleSymbols(s.ctx(), moduleProgress(report, i, len(s.workspaceModules)), module, sources.openGSXOverridesForModule(module, s.workspaceModules))
			if err != nil {
				return s.reply(f.ID, []SymbolInformation{})
			}
			cached = moduleSymbolCache{symbols: slices.Clone(syms), valid: true}
			s.indexes.storeSymbols(s.indexGen, module, cached)
		}
		for _, sym := range cached.symbols {
			span, ok := authoredSpanForPosition(sym.NamePos, len(sym.Name))
			if !ok || workspaceModuleForPath(s.workspaceModules, span.Path) != module || !sources.spanTextEquals(span, sym.Name) {
				continue
			}
			if sym.Kind != symKindMethod {
				modules := ambiguousPackages[sym.Container]
				if modules == nil {
					modules = make(map[string]struct{})
					ambiguousPackages[sym.Container] = modules
				}
				modules[module] = struct{}{}
			}
			if q != "" && !strings.Contains(strings.ToLower(sym.Name), q) {
				continue
			}
			location, ok := sources.locationForSpan(span)
			if !ok {
				continue
			}
			all = append(all, workspaceSymbolResult{
				info: SymbolInformation{
					Name: sym.Name, Kind: sym.Kind, ContainerName: sym.Container, Location: location,
				},
				name:       sym.Name,
				sourcePath: s.workspaceRelativeSourcePath(module, span.Path),
				start:      span.Start,
				kind:       sym.Kind,
				module:     module,
				packageID:  sym.Container,
			})
		}
	}

	for i := range all {
		if all[i].kind != symKindMethod && len(ambiguousPackages[all[i].packageID]) > 1 {
			all[i].info.ContainerName = s.modulePackagePath(all[i].module, uriToPath(all[i].info.Location.URI))
		}
	}

	slices.SortStableFunc(all, func(a, b workspaceSymbolResult) int {
		if n := cmp.Compare(a.name, b.name); n != 0 {
			return n
		}
		if n := cmp.Compare(a.sourcePath, b.sourcePath); n != 0 {
			return n
		}
		if n := cmp.Compare(a.start, b.start); n != 0 {
			return n
		}
		if n := cmp.Compare(a.kind, b.kind); n != 0 {
			return n
		}
		if n := cmp.Compare(a.module, b.module); n != 0 {
			return n
		}
		if n := cmp.Compare(a.info.Location.URI, b.info.Location.URI); n != 0 {
			return n
		}
		return cmp.Compare(a.info.ContainerName, b.info.ContainerName)
	})
	out := make([]SymbolInformation, len(all))
	for i := range all {
		out[i] = all[i].info
	}
	return s.reply(f.ID, out)
}

func (snapshot *requestSourceSnapshot) openGSXOverridesForModule(module string, modules []string) map[string][]byte {
	overrides := make(map[string][]byte)
	for path, source := range snapshot.sources {
		if !source.open || !strings.HasSuffix(path, ".gsx") || workspaceModuleForPath(modules, path) != module {
			continue
		}
		if text, ok := snapshot.sourceText(path); ok {
			overrides[path] = text
		}
	}
	return overrides
}

// workspaceModuleForPath uses filesystem path boundaries, then chooses the
// deepest containing initialized module. This makes nested go.work use modules
// authoritative without admitting prefix siblings such as module-other.
func workspaceModuleForPath(modules []string, path string) string {
	path = sourcePath(path)
	best := ""
	for _, module := range modules {
		module = sourcePath(module)
		if !pathWithin(module, path) {
			continue
		}
		if best == "" || pathWithin(best, module) {
			best = module
		}
	}
	return best
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *snapshot) workspaceRelativeSourcePath(module, path string) string {
	owner := s.workspaceModuleOwners[module]
	if owner == "" {
		owner = module
	}
	rel, err := filepath.Rel(owner, sourcePath(path))
	if err != nil {
		return filepath.ToSlash(sourcePath(path))
	}
	return filepath.ToSlash(rel)
}

func (s *snapshot) modulePackagePath(module, sourcePath string) string {
	modulePath := s.workspaceModulePaths[module]
	dir := filepath.Dir(sourcePath)
	rel, err := filepath.Rel(module, dir)
	if modulePath == "" || err != nil || !pathWithin(module, dir) {
		return filepath.ToSlash(rel)
	}
	if rel == "." {
		return modulePath
	}
	return strings.TrimSuffix(modulePath, "/") + "/" + filepath.ToSlash(rel)
}

// moduleProgress scales module i of n's walk progress into the request's: each
// module is an equal share, so the request's percentage only grows as the
// modules are walked in turn.
func moduleProgress(report Progress, i, n int) Progress {
	if report == nil {
		return nil
	}
	return func(done, planned int) {
		report(i*planned+done, n*planned)
	}
}
