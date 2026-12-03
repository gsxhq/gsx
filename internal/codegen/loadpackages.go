package codegen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sync/atomic"

	"golang.org/x/tools/go/packages"
)

// loadPackages is this package's ONLY entry to golang.org/x/tools/go/packages.
// Every go-list load — loadExternalGraph's project half and its
// ineligible/fallback full loads, loadSharedWorld's closure load, filters.go's
// harvestFilters, resolver.go's cached-resolver bootstrap,
// unused_imports_syntactic.go's resolvePackageNames — runs through it so
// projectLoads counts them all.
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
	if cfg.Mode&(packages.NeedSyntax|packages.NeedTypes|packages.NeedTypesInfo) != 0 {
		counted := *cfg
		counted.ParseFile = countingParseFile(cfg.ParseFile)
		cfg = &counted
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if typed {
		externalPackagesChecked.Add(int64(countExternalChecked(pkgs)))
	}
	return pkgs, err
}

// typedLoads, externalPackagesChecked, goFilesParsed: see AnalysisCounters.
var (
	typedLoads              atomic.Int64
	externalPackagesChecked atomic.Int64
	goFilesParsed           atomic.Int64
)

// countingParseFile wraps a Config.ParseFile so every parse counts in
// goFilesParsed. A nil parse is go/packages' default (packages.go, x/tools
// v0.52.0), reproduced exactly so the load is unchanged.
func countingParseFile(parse func(*token.FileSet, string, []byte) (*ast.File, error)) func(*token.FileSet, string, []byte) (*ast.File, error) {
	if parse == nil {
		parse = func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
			return parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments)
		}
	}
	return func(fset *token.FileSet, filename string, src []byte) (*ast.File, error) {
		goFilesParsed.Add(1)
		return parse(fset, filename, src)
	}
}

// countExternalChecked counts the packages of a typed load that go/packages
// type-checked and that are not main-module packages: the standard library
// and third-party code the load paid for. unsafe has no source to check.
func countExternalChecked(pkgs []*packages.Package) int {
	n := 0
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if p.Types == nil || p.PkgPath == "unsafe" {
			return
		}
		if p.Module != nil && p.Module.Main {
			return
		}
		n++
	})
	return n
}
