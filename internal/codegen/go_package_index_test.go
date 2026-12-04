package codegen

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

const reverseDepMainSource = "package main\n\nimport (\n\t\"example.com/rd/app\"\n\t\"example.com/rd/components\"\n\t\"example.com/rd/util\"\n)\n\nfunc main() {\n\tvar h app.Home\n\t_ = h.Page\n\t_ = components.Input\n\tvar s components.Size\n\t_ = s\n\tutil.U()\n}\n"

const reverseDepInputSource = "package components\n\ntype Size int\n\ncomponent Input(name string, size Size) {\n\t<input name={ name }/>\n}\n"

// writeReverseDepModule: components/ (gsx) ← app/ (gsx, imports components)
// ← cmd/ (Go-only main, imports both, plus util) ; util/ (Go-only leaf that
// imports nothing, so it is a candidate the reachability walk must reject —
// and the sibling that must survive an unrelated import failure in cmd's walk).
func writeReverseDepModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "go.mod", "module example.com/rd\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	writeFile(t, root, "components/input.gsx", reverseDepInputSource)
	writeFile(t, root, "app/page.gsx", "package app\n\nimport \"example.com/rd/components\"\n\ntype Home struct{}\n\ncomponent (h Home) Page() {\n\t<main><components.Input name=\"a\" size={ components.Size(1) }/></main>\n}\n")
	writeFile(t, root, "cmd/main.go", reverseDepMainSource)
	writeFile(t, root, "util/util.go", "package util\n\nfunc U() {}\n")
	return root
}

func TestReverseDependencyGoPackageIndex(t *testing.T) {
	root := writeReverseDepModule(t)
	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/rd", FilterPkgs: []string{StdImportPath}, IndexGoPackages: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Package(filepath.Join(root, "app")); err != nil { // warms the inventory
		t.Fatal(err)
	}
	utilDir := filepath.Join(root, "util")
	m.mu.Lock()
	_, utilIsCandidate := m.sourcePackages[utilDir]
	m.mu.Unlock()
	if !utilIsCandidate {
		t.Fatal("util is not in the source inventory, so excluding it below proves nothing")
	}
	// The Go-only packages an outside-the-module key is scoped to are the ones
	// that reach a gsx package.
	scope, err := m.ReferenceScope("fmt", false)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, dir := range scope {
		if !m.isGsxPackage(dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) != 1 || filepath.Base(dirs[0]) != "cmd" {
		t.Fatalf("Go-only dirs in the fmt scope = %v, want [cmd] (util is Go-only but reaches no gsx package)", dirs)
	}
	index, pkg, err := m.GoPackageIndex(dirs[0])
	if err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(root, "cmd", "main.go")
	src := reverseDepMainSource
	occ, ok := index.At(mainPath, strings.Index(src, "app.Home")+4)
	if !ok || occ.Object == nil || occ.Object.Name() != "Home" {
		t.Fatalf("main.go Home occurrence: %+v %v", occ, ok)
	}
	k := sourceintel.NewKeyer(pkg)
	key, _ := k.Key(occ.Object)
	if string(key) != "example.com/rd/app Home" {
		t.Fatalf("Home key from main.go = %q", key)
	}
	// second call is cached (no re-check)
	before := m.goPackageAnalysisCount()
	if _, _, err := m.GoPackageIndex(dirs[0]); err != nil {
		t.Fatal(err)
	}
	if m.goPackageAnalysisCount() != before {
		t.Fatal("GoPackageIndex must reuse the cached analysis")
	}
	// editing app/page.gsx invalidates cmd's analysis (reverse closure)
	m.Invalidate(filepath.Join(root, "app"))
	if _, _, err := m.GoPackageIndex(dirs[0]); err != nil {
		t.Fatal(err)
	}
	if m.goPackageAnalysisCount() != before+1 {
		t.Fatalf("expected re-analysis after dependency invalidation, count %d → %d", before, m.goPackageAnalysisCount())
	}

	t.Run("reference scope", func(t *testing.T) {
		base := func(dirs []string) []string {
			out := make([]string, len(dirs))
			for i, dir := range dirs {
				out[i] = filepath.Base(dir)
			}
			return out
		}
		for _, tc := range []struct {
			importPath string
			gsxOnly    bool
			want       string
		}{
			// The declaring package and every transitive importer; util imports
			// nothing and is never in a closure it does not belong to.
			{"example.com/rd/components", false, "app cmd components"},
			{"example.com/rd/components", true, "app components"},
			{"example.com/rd/app", false, "app cmd"},
			{"example.com/rd/util", false, "cmd util"},
			{"example.com/rd/util", true, ""},
			// Not a main-module package: every gsx package plus the Go-only
			// packages that reach one — the old whole-module coverage.
			{"fmt", false, "app cmd components"},
			{"fmt", true, "app components"},
		} {
			dirs, err := m.ReferenceScope(tc.importPath, tc.gsxOnly)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(base(dirs), " "); got != tc.want {
				t.Errorf("ReferenceScope(%s, gsxOnly=%v) = %q, want %q", tc.importPath, tc.gsxOnly, got, tc.want)
			}
		}

		// A package whose .gsx does not parse has unknown imports: it joins
		// every closure (with its importers) rather than silently dropping out.
		pagePath := filepath.Join(root, "app", "page.gsx")
		m.SetOverride(pagePath, []byte("package app\n\nimport \"example.com/rd/components\"\n\ncomponent Page( {\n"))
		dirs, err := m.ReferenceScope("example.com/rd/util", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(base(dirs), " "); got != "app cmd util" {
			t.Errorf("ReferenceScope(util) with app unparseable = %q, want %q", got, "app cmd util")
		}
		if _, err := m.ClearOverride(pagePath); err != nil {
			t.Fatal(err)
		}
		if dirs, _ := m.ReferenceScope("example.com/rd/util", false); strings.Join(base(dirs), " ") != "cmd util" {
			t.Errorf("ReferenceScope(util) after repair = %v, want cmd util", base(dirs))
		}

		// The union of the scope's shards is the reference set.
		inputGSX := filepath.Join(root, "components", "input.gsx")
		components, err := m.PackageShard(filepath.Join(root, "components"))
		if err != nil {
			t.Fatal(err)
		}
		key, _, ok := components.At(inputGSX, strings.Index(reverseDepInputSource, "Input"))
		if !ok || string(key) != "example.com/rd/components Input" {
			t.Fatalf("Input key = %q %v", key, ok)
		}
		dirs, err = m.ReferenceScope(key.PackagePath(), false)
		if err != nil {
			t.Fatal(err)
		}
		byFile := map[string]int{}
		for _, dir := range dirs {
			shard, err := m.PackageShard(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range shard.References(key) {
				byFile[filepath.Base(s.Path)]++
			}
		}
		if byFile["page.gsx"] != 1 || byFile["main.go"] != 1 {
			t.Fatalf("Input refs = %v; want page.gsx tag + main.go value", byFile)
		}
		// main.go cursor → definitions in .gsx, through the declaring shard.
		cmd, err := m.PackageShard(dirs[1])
		if err != nil {
			t.Fatal(err)
		}
		sizeKey, _, ok := cmd.At(mainPath, strings.Index(src, "components.Size")+11)
		if !ok {
			t.Fatal("main.go Size cursor missed")
		}
		if defs := components.Definitions(sizeKey); len(defs) != 1 || filepath.Base(defs[0].Path) != "input.gsx" {
			t.Fatalf("Size defs = %+v", defs)
		}

		// A shard is cached with its analysis: a second request is the same
		// instance and builds nothing.
		before := m.IndexCounters()
		again, err := m.PackageShard(filepath.Join(root, "components"))
		if err != nil || again != components {
			t.Fatalf("PackageShard rebuilt a cached shard: %p vs %p, %v", again, components, err)
		}
		if after := m.IndexCounters(); after != before {
			t.Fatalf("cached shard read moved counters %+v → %+v", before, after)
		}
	})

	t.Run("gsx dir rejected", func(t *testing.T) {
		// A gsx dir has no companion-only source surface: reconstructing it here
		// would admit its own generated .x.go as authoritative syntax.
		// The message matters: without the invariant this fixture would still fail,
		// but only by accident (app/ has no .x.go on disk yet, so its companion set
		// is empty). A generated project would hand its own output to the checker.
		_, _, err := m.GoPackageIndex(filepath.Join(root, "app"))
		if err == nil || !strings.Contains(err.Error(), "is a gsx package") {
			t.Fatalf("GoPackageIndex on a gsx dir = %v, want the gsx-package invariant", err)
		}
	})

	t.Run("go edit invalidates its own analysis", func(t *testing.T) {
		before := m.goPackageAnalysisCount()
		m.mu.Lock()
		previous := m.goPkgAnalyses[dirs[0]]
		m.mu.Unlock()
		if previous == nil {
			t.Fatal("cmd has no cached analysis to invalidate")
		}
		m.SetOverride(mainPath, []byte(src+"\nfunc unused() {}\n"))
		if _, _, err := m.GoPackageIndex(dirs[0]); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		current := m.goPkgAnalyses[dirs[0]]
		m.mu.Unlock()
		// A .go override also reloads the cold source inventory, which resets every
		// analysis, so the counter can advance by more than one; what this pins is
		// that cmd's OWN analysis was redone rather than served from the cache.
		if current == nil || current == previous {
			t.Fatal("a .go edit in cmd/ reused the stale analysis")
		}
		if m.goPackageAnalysisCount() <= before {
			t.Fatalf("no re-analysis after a .go edit, count %d → %d", before, m.goPackageAnalysisCount())
		}
		if _, err := m.ClearOverride(mainPath); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unrelated import failure does not poison a sibling", func(t *testing.T) {
		// cmd's walk imports app first (which fails through the broken components)
		// and util last. The importer latches only the FIRST source error, so util
		// — which imports nothing — must not inherit it.
		m.Invalidate(utilDir) // drop util's analysis so this walk really checks it
		m.SetOverride(filepath.Join(root, "components", "input.gsx"), []byte("package components\n\ncomponent Input( {\n"))
		if _, _, err := m.GoPackageIndex(dirs[0]); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		utilAnalysis := m.goPkgAnalyses[utilDir]
		m.mu.Unlock()
		if utilAnalysis == nil {
			t.Fatal("util was not analyzed during cmd's walk")
		}
		if utilAnalysis.sourceErr != nil {
			t.Fatalf("util inherited an unrelated package's import failure: %v", utilAnalysis.sourceErr)
		}
		if utilAnalysis.info == nil {
			t.Fatal("the importer path checked util without the identifier maps the graph indexes")
		}
		if _, err := m.typesPackage(utilDir); err != nil {
			t.Fatalf("util is not importable after an unrelated failure: %v", err)
		}
		// …and the real failure clears once its source is repaired.
		if _, err := m.ClearOverride(filepath.Join(root, "components", "input.gsx")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := m.GoPackageIndex(dirs[0]); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		cmdAnalysis := m.goPkgAnalyses[dirs[0]]
		m.mu.Unlock()
		if cmdAnalysis == nil || cmdAnalysis.sourceErr != nil || len(cmdAnalysis.typeErrs) != 0 {
			t.Fatalf("cmd did not recover: %+v", cmdAnalysis)
		}
		// The maps are released as soon as the index that consumes them exists, so
		// what must survive is that this analysis is graph-ready
		// (info != nil || index != nil).
		if cmdAnalysis.info != nil && cmdAnalysis.index != nil {
			t.Fatal("the types.Info was retained after its index was built")
		}
		if cmdAnalysis.info == nil && cmdAnalysis.index == nil {
			t.Fatal("a graph-ready analysis has neither a types.Info nor an index")
		}
	})

	t.Run("the graph indexes the package importers bind to", func(t *testing.T) {
		// util was last checked through the importer path. Its index must reuse
		// that analysis rather than check util a second time into a second
		// *types.Package: one package per import path is what importers bound to.
		m.mu.Lock()
		cached := m.goPkgAnalyses[utilDir]
		m.mu.Unlock()
		if cached == nil || cached.index != nil {
			t.Fatalf("precondition: util should hold an unindexed importer-path analysis, got %+v", cached)
		}
		imported, err := m.typesPackage(utilDir)
		if err != nil {
			t.Fatal(err)
		}
		before := m.goPackageAnalysisCount()
		index, pkg, err := m.GoPackageIndex(utilDir)
		if err != nil {
			t.Fatal(err)
		}
		if m.goPackageAnalysisCount() != before {
			t.Fatalf("indexing util re-checked it, count %d → %d", before, m.goPackageAnalysisCount())
		}
		if pkg != imported || pkg != cached.pkg {
			t.Fatal("the graph indexed a different *types.Package than importers bind to")
		}
		utilSrc := "package util\n\nfunc U() {}\n"
		occurrence, ok := index.At(filepath.Join(utilDir, "util.go"), strings.Index(utilSrc, "U()"))
		if !ok || occurrence.Object == nil || occurrence.Object.Name() != "U" {
			t.Fatalf("util.U occurrence: %+v %v", occurrence, ok)
		}
		key, _ := sourceintel.NewKeyer(pkg).Key(occurrence.Object)
		if string(key) != "example.com/rd/util U" {
			t.Fatalf("U key = %q", key)
		}
		// …and a second call is a cache hit on the index.
		after := m.goPackageAnalysisCount()
		again, _, err := m.GoPackageIndex(utilDir)
		if err != nil {
			t.Fatal(err)
		}
		if m.goPackageAnalysisCount() != after || again != index {
			t.Fatalf("index-backed analysis was re-checked, count %d → %d", after, m.goPackageAnalysisCount())
		}
	})
}

// TestDefinitionTargetedPackages pins the two-package definition contract the
// LSP's .go go-to-definition relies on, on a cold Module so the load count is
// meaningful: Package on a Go-only dir loads nothing; PackageIndex resolves a
// cursor in either kind of package; GSXPackageDir admits only packages that
// author .gsx; and the declaring package's index alone holds the .gsx span.
func TestDefinitionTargetedPackages(t *testing.T) {
	root := writeReverseDepModule(t)
	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/rd", FilterPkgs: []string{StdImportPath}, IndexGoPackages: true})
	if err != nil {
		t.Fatal(err)
	}
	cmdDir, utilDir := filepath.Join(root, "cmd"), filepath.Join(root, "util")
	for _, dir := range []string{cmdDir, utilDir} {
		result, err := m.Package(dir)
		if err != nil || result != nil {
			t.Fatalf("Package(%s) = %v, %v; want nil, nil for a Go-only dir", filepath.Base(dir), result, err)
		}
	}
	if loads := m.externalLoads(); loads != 0 {
		t.Fatalf("Package on Go-only dirs ran %d external loads, want 0", loads)
	}

	mainPath := filepath.Join(root, "cmd", "main.go")
	index, pkg, err := m.PackageIndex(cmdDir)
	if err != nil || index == nil {
		t.Fatalf("PackageIndex(cmd) = %v, %v", index, err)
	}
	cursor := sourceintel.NewSymbolGraph()
	cursor.AddIndex(index, sourceintel.NewKeyer(pkg))
	declaredIn := func(t *testing.T, selector string) []sourceintel.Span {
		t.Helper()
		key, _, ok := cursor.UseAt(mainPath, strings.Index(reverseDepMainSource, selector)+strings.Index(selector, ".")+1)
		if !ok {
			t.Fatalf("%s: cursor resolved nothing", selector)
		}
		dir, ok := m.GSXPackageDir(key.PackagePath())
		if !ok {
			return nil
		}
		index, pkg, err := m.PackageIndex(dir)
		if err != nil || index == nil {
			t.Fatalf("PackageIndex(%s) = %v, %v", dir, index, err)
		}
		declarations := sourceintel.NewSymbolGraph()
		declarations.AddIndex(index, sourceintel.NewKeyer(pkg))
		return declarations.Definitions(key)
	}
	for _, tc := range []struct{ selector, file string }{
		{"components.Input", "input.gsx"}, // component
		{"components.Size", "input.gsx"},  // Go type declared in .gsx
		{"app.Home", "page.gsx"},          // through a different gsx package
	} {
		defs := declaredIn(t, tc.selector)
		if len(defs) != 1 || filepath.Base(defs[0].Path) != tc.file {
			t.Errorf("%s definitions = %+v, want one in %s", tc.selector, defs, tc.file)
		}
	}
	if defs := declaredIn(t, "util.U"); defs != nil {
		t.Errorf("util.U resolved a gsx declaring package: %+v", defs)
	}
	for _, importPath := range []string{"example.com/rd/util", "example.com/rd/cmd", "fmt", "example.com/elsewhere"} {
		if dir, ok := m.GSXPackageDir(importPath); ok {
			t.Errorf("GSXPackageDir(%q) = %s, want false", importPath, dir)
		}
	}

	t.Run("new gsx buffer makes a Go-only dir a gsx package", func(t *testing.T) {
		m.SetOverride(filepath.Join(utilDir, "badge.gsx"), []byte("package util\n\ncomponent Badge() {\n\t<b>x</b>\n}\n"))
		if dir, ok := m.GSXPackageDir("example.com/rd/util"); !ok || dir != utilDir {
			t.Fatalf("GSXPackageDir(util) = %q, %v after a .gsx override", dir, ok)
		}
		result, err := m.Package(utilDir)
		if err != nil || result == nil || result.SourceIndex == nil {
			t.Fatalf("Package(util) = %v, %v; want an analyzed gsx package", result, err)
		}
	})
}
