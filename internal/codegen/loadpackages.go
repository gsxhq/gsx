package codegen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sync"
	"sync/atomic"

	"golang.org/x/tools/go/packages"
)

// loadPackages is this package's ONLY entry to golang.org/x/tools/go/packages.
// Every packages.Load — filters.go's harvestFilters, resolver.go's
// cached-resolver bootstrap, unused_imports_syntactic.go's resolvePackageNames
// — runs through it so projectLoads counts them all. The Module's own load is
// the metadata graph (metadata_graph.go), which is not a packages.Load.
//
// The counter is what pins the warm edit cycle's load budget
// (TestWatchSession_EditLoadBudget), and an uninstrumented call site would
// silently lower the measured number rather than fail the gate. Owning the
// increment here makes that structurally impossible;
// TestProjectLoadsHasOneLoadSite keeps the wrapper the sole caller. The same
// holds for the typed-load, parse and external-check counters below.
func loadPackages(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
	projectLoads.Add(1)
	typed := cfg.Mode&packages.NeedTypes != 0
	if typed {
		typedLoads.Add(1)
	}
	var parsed *sync.Map
	if cfg.Mode&(packages.NeedSyntax|packages.NeedTypes|packages.NeedTypesInfo) != 0 {
		parsed = new(sync.Map)
		counted := *cfg
		counted.ParseFile = countingParseFile(cfg.ParseFile, parsed)
		cfg = &counted
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if typed {
		externalPackagesChecked.Add(int64(countExternalChecked(pkgs, parsed)))
	}
	return pkgs, err
}

// typedLoads, externalPackagesChecked, goFilesParsed, projectGoFilesParsed:
// see AnalysisCounters.
var (
	typedLoads              atomic.Int64
	externalPackagesChecked atomic.Int64
	goFilesParsed           atomic.Int64
	projectGoFilesParsed    atomic.Int64
)

// countingParseFile wraps a Config.ParseFile so every parse counts in
// goFilesParsed and is recorded in parsed. A nil parse is go/packages'
// default (packages.go, x/tools v0.52.0), reproduced exactly so the load is
// unchanged.
func countingParseFile(parse func(*token.FileSet, string, []byte) (*ast.File, error), parsed *sync.Map) func(*token.FileSet, string, []byte) (*ast.File, error) {
	if parse == nil {
		parse = func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
			return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
		}
	}
	return func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
		goFilesParsed.Add(1)
		parsed.Store(filename, true)
		return parse(fset, filename, src)
	}
}

// countExternalChecked counts the packages of a typed load that go/packages
// type-checked from source and that are not main-module packages: the
// standard library and third-party code the load paid to check. A package
// typed from export data has no file in parsed; go/packages decides that per
// package (needsrc), so the parse record is the exact witness.
func countExternalChecked(pkgs []*packages.Package, parsed *sync.Map) int {
	if parsed == nil {
		return 0
	}
	n := 0
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if p.Types == nil || (p.Module != nil && p.Module.Main) {
			return
		}
		for _, file := range p.CompiledGoFiles {
			if _, ok := parsed.Load(file); ok {
				n++
				return
			}
		}
	})
	return n
}
