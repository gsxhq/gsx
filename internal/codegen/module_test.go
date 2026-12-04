package codegen

import (
	"fmt"
	goast "go/ast"
	"go/importer"
	goparser "go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

func TestImportPathDirRoundTrip(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mod := "example.com/app"
	nested := filepath.Join(root, "ui", "admin")
	// dir under root → import path
	if got, ok := importPathForDir(root, mod, nested); !ok || got != "example.com/app/ui/admin" {
		t.Fatalf("importPathForDir = %q,%v; want example.com/app/ui/admin,true", got, ok)
	}
	// module root dir → bare module path
	if got, ok := importPathForDir(root, mod, root); !ok || got != "example.com/app" {
		t.Fatalf("root dir: got %q,%v", got, ok)
	}
	// dir outside the module → not ok
	if _, ok := importPathForDir(root, mod, t.TempDir()); ok {
		t.Fatalf("outside dir should be !ok")
	}
	// inverse
	if got, ok := dirForImportPath(root, mod, "example.com/app/ui/admin"); !ok || got != nested {
		t.Fatalf("dirForImportPath = %q,%v; want %s,true", got, ok, nested)
	}
	if _, ok := dirForImportPath(root, mod, "fmt"); ok {
		t.Fatalf("stdlib path should be !ok")
	}
}

func TestDirForImportPathCanonicalMapping(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	nested := filepath.Join(root, "ui", "admin")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "future", "renderers")
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		modulePath string
		importPath string
		want       string
		wantOK     bool
	}{
		{name: "module root", modulePath: "example.com/app", importPath: "example.com/app", want: root, wantOK: true},
		{name: "nested", modulePath: "example.com/app", importPath: "example.com/app/ui/admin", want: nested, wantOK: true},
		{name: "missing canonical nested path", modulePath: "example.com/app", importPath: "example.com/app/future/renderers", want: missing, wantOK: true},
		{name: "external", modulePath: "example.com/app", importPath: "example.net/renderers"},
		{name: "invalid module path", modulePath: "example.com/bad module", importPath: "example.com/bad module"},
		{name: "invalid import path", modulePath: "example.com/app", importPath: "example.com/app/bad name"},
		{name: "dotdot import segment", modulePath: "example.com/app", importPath: "example.com/app/../renderers"},
		{name: "existing file", modulePath: "example.com/app", importPath: "example.com/app/not-a-directory"},
		{name: "child below file", modulePath: "example.com/app", importPath: "example.com/app/not-a-directory/child"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := dirForImportPath(root, tt.modulePath, tt.importPath)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("dirForImportPath(%q, %q, %q) = (%q, %v), want (%q, %v)", root, tt.modulePath, tt.importPath, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestDirForImportPathResolvedContainment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	inside := filepath.Join(root, "actual-renderers")
	insideFile := filepath.Join(root, "renderer-file")
	outside := t.TempDir()
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(insideFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	insideAlias := filepath.Join(root, "inside-alias")
	outsideAlias := filepath.Join(root, "outside-alias")
	fileAlias := filepath.Join(root, "file-alias")
	brokenAlias := filepath.Join(root, "broken-alias")
	if err := os.Symlink(inside, insideAlias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(outside, outsideAlias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(insideFile, fileAlias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-target"), brokenAlias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/inside-alias"); !ok || got != insideAlias {
		t.Fatalf("in-module alias = (%q, %v), want (%q, true)", got, ok, insideAlias)
	}
	insideMissing := filepath.Join(insideAlias, "future", "nested", "renderers")
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/inside-alias/future/nested/renderers"); !ok || got != insideMissing {
		t.Fatalf("missing path under in-module alias = (%q, %v), want (%q, true)", got, ok, insideMissing)
	}
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/outside-alias"); ok || got != "" {
		t.Fatalf("outside alias = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/outside-alias/future"); ok || got != "" {
		t.Fatalf("missing path under outside alias = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/file-alias"); ok || got != "" {
		t.Fatalf("file alias = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/file-alias/child"); ok || got != "" {
		t.Fatalf("child below file alias = (%q, %v), want (\"\", false)", got, ok)
	}
	if got, ok := dirForImportPath(root, "example.com/app", "example.com/app/broken-alias"); ok || got != "" {
		t.Fatalf("broken alias = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestCheckSkeletonPackageReturnsPkg(t *testing.T) {
	t.Parallel()
	src := "package p\n\nfunc F() int { return 1 }\n"
	fset := token.NewFileSet()
	f, err := goparser.ParseFile(fset, "/m/p/p.go", src, goparser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	pkg, info, errs := checkSkeletonPackage("/m/p", "p", []*goast.File{f}, fset, importer.Default(), testTypeCheckEnvironment())
	if len(errs) != 0 {
		t.Fatalf("unexpected type errors: %v", errs)
	}
	if pkg == nil || pkg.Scope().Lookup("F") == nil {
		t.Fatalf("pkg missing F")
	}
	if info == nil || info.Defs == nil {
		t.Fatalf("info not populated")
	}
}

func TestModuleSourceOverrideThenDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	onDisk := filepath.Join(dir, "a.gsx")
	if err := os.WriteFile(onDisk, []byte("DISK"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Open(Options{ModuleRoot: dir, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := m.source(onDisk); !ok || string(b) != "DISK" {
		t.Fatalf("disk read: %q,%v", b, ok)
	}
	m.SetOverride(onDisk, []byte("BUF"))
	if b, ok := m.source(onDisk); !ok || string(b) != "BUF" {
		t.Fatalf("override read: %q,%v", b, ok)
	}
	// in-memory-only path (no disk file) resolves from override
	mem := filepath.Join(dir, "mem.gsx")
	m.SetOverride(mem, []byte("MEM"))
	if b, ok := m.source(mem); !ok || string(b) != "MEM" {
		t.Fatalf("in-memory read: %q,%v", b, ok)
	}
}

func TestModuleImporterCrossPackageNoXGo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	compDir := filepath.Join(root, "comp")
	if err := os.MkdirAll(compDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, compDir, "comp.gsx", "package comp\n\ncomponent Button(label string) {\n\t<button>{label}</button>\n}\n")
	pageDir := filepath.Join(root, "page")
	if err := os.MkdirAll(pageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, pageDir, "page.gsx",
		"package page\n\nimport \"example.com/app/comp\"\n\ncomponent Home() {\n\t<div>{ comp.Button(\"hi\") }</div>\n}\n")

	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app", FilterPkgs: []string{StdImportPath}})
	if err != nil {
		t.Fatal(err)
	}
	// NOTE: no .x.go exists anywhere on disk.
	pkg, err := m.typesPackage(filepath.Join(root, "comp"))
	if err != nil {
		t.Fatalf("typesPackage(comp): %v", err)
	}
	if pkg.Scope().Lookup("Button") == nil {
		t.Fatalf("comp package missing Button (skeleton import failed)")
	}
	// page must type-check against comp's in-memory skeleton (the importer payoff)
	pagePkg, err := m.typesPackage(filepath.Join(root, "page"))
	if err != nil {
		t.Fatalf("typesPackage(page): %v", err)
	}
	// Verify the importer actually ran by checking that pagePkg imported comp and
	// that comp's skeleton exposed Button as a function.
	var compFromPage *types.Package
	for _, imp := range pagePkg.Imports() {
		if strings.HasSuffix(imp.Path(), "/comp") || imp.Path() == "example.com/app/comp" {
			compFromPage = imp
			break
		}
	}
	if compFromPage == nil {
		t.Fatalf("page did not import comp: pagePkg.Imports() = %v", pagePkg.Imports())
	}
	buttonObj := compFromPage.Scope().Lookup("Button")
	if _, ok := buttonObj.(*types.Func); !ok {
		t.Fatalf("comp.Button is %T, want *types.Func", buttonObj)
	}
}

func TestModulePackageRetainsAnalysis(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	pageDir := filepath.Join(root, "page")
	if err := os.MkdirAll(pageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, pageDir, "page.gsx",
		"package page\n\ncomponent Home(name string) {\n\t<h1>Hi {name}</h1>\n}\n")

	m, _ := Open(Options{ModuleRoot: root, ModulePath: "example.com/app", FilterPkgs: []string{StdImportPath}})
	pr, err := m.Package(pageDir)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Info == nil || pr.Types == nil || pr.ExprMap == nil || pr.GSXFset == nil || pr.Fset == nil {
		t.Fatalf("retained analysis not populated: %+v", pr)
	}
	pagePath := filepath.Join(pageDir, "page.gsx")
	if pr.SourceIndex == nil {
		t.Fatal("PackageResult.SourceIndex is nil")
	}
	// Home's body is markup, not literal Go syntax, so it never forms a
	// contiguous Go declaration span (SourceIndex.Declarations only covers
	// plain funcs/types) — its identifier is still a keyable definition
	// occurrence, resolved through the graph exactly like the deleted
	// CrossIndex[".Home"] entry was.
	g := sourceintel.NewSymbolGraph()
	g.AddIndex(pr.SourceIndex, sourceintel.NewKeyer(pr.Types))
	homeOffset := strings.Index("package page\n\ncomponent Home(name string) {\n\t<h1>Hi {name}</h1>\n}\n", "Home")
	key, _, ok := g.At(pagePath, homeOffset)
	if !ok {
		t.Fatal("SourceIndex/graph has no key at Home's declaration")
	}
	if defs := g.Definitions(key); len(defs) != 1 || filepath.Base(defs[0].Path) != "page.gsx" {
		t.Fatalf("Home definitions = %+v, want one in page.gsx", defs)
	}
}

func TestModulePackageResultRetainsSourceIndex(t *testing.T) {
	t.Parallel()
	const source = `package page

type Label string

func helper(value Label) Label { return value }

component Box[T string | int](value T) {
	<span>{value}</span>
}

component Page(label Label) {
	<Box[string] value={string(helper(label))} />
}
`
	dir, module := openTestModule(t, map[string]string{"page.gsx": source})
	path := filepath.Join(dir, "page.gsx")
	generatedPath := filepath.Join(dir, "page.x.go")

	result, err := module.Package(dir)
	if err != nil {
		t.Fatal(err)
	}
	if result.SourceIndex == nil {
		t.Fatal("PackageResult.SourceIndex is nil")
	}
	if !result.SourceIndex.MatchesSource(path, []byte(source)) {
		t.Fatal("SourceIndex does not retain the analyzed source version")
	}
	for _, target := range []string{"helper(value", "label Label", "string] value"} {
		offset := strings.Index(source, target)
		if offset < 0 {
			t.Fatalf("source does not contain %q", target)
		}
		if _, ok := result.SourceIndex.At(path, offset); !ok {
			t.Errorf("SourceIndex.At(%q) returned no occurrence", target)
		}
	}
	if _, err := os.Stat(generatedPath); !os.IsNotExist(err) {
		t.Fatalf("Package created physical generated output %q: %v", generatedPath, err)
	}
}

func TestModuleSourceIndexInvalidatesWithEditedPackage(t *testing.T) {
	t.Parallel()
	const before = `package page

func helper() string { return "before" }

component Page() {
	<p>{helper()}</p>
}
`
	const after = `package page

func helper() int { return 42 }

component Page() {
	<p>{helper()}</p>
}
`
	dir, module := openTestModule(t, map[string]string{"page.gsx": before})
	path := filepath.Join(dir, "page.gsx")
	generatedPath := filepath.Join(dir, "page.x.go")

	first, err := module.Package(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.SourceIndex == nil {
		t.Fatal("first PackageResult.SourceIndex is nil")
	}
	assertSourceIndexExpressionType(t, first.SourceIndex, path, before, "string")

	affected := module.SetOverride(path, []byte(after))
	if !slices.Contains(affected, dir) {
		t.Fatalf("SetOverride affected = %v, want %q", affected, dir)
	}
	second, err := module.Package(dir)
	if err != nil {
		t.Fatal(err)
	}
	if second.SourceIndex == nil {
		t.Fatal("second PackageResult.SourceIndex is nil")
	}
	if second.SourceIndex == first.SourceIndex {
		t.Fatal("edited package retained the superseded SourceIndex pointer")
	}
	assertSourceIndexExpressionType(t, second.SourceIndex, path, after, "int")

	if !first.SourceIndex.MatchesSource(path, []byte(before)) || first.SourceIndex.MatchesSource(path, []byte(after)) {
		t.Fatal("superseded SourceIndex source version was mutated")
	}
	assertSourceIndexExpressionType(t, first.SourceIndex, path, before, "string")
	if _, err := os.Stat(generatedPath); !os.IsNotExist(err) {
		t.Fatalf("warm Package lifecycle created physical generated output %q: %v", generatedPath, err)
	}
}

func TestModuleBuildsSourceIndexOnlyForRetainedPackage(t *testing.T) {
	t.Parallel()
	dir, module := openTestModule(t, map[string]string{
		"generated/generated.gsx": `package generated

component Page() { <p>generated</p> }
`,
		"dependency/dependency.gsx": `package dependency

component Value() { <span>dependency</span> }
`,
		"importer/importer.gsx": `package importer

import "testmod/dependency"

component Page() { <div>{dependency.Value()}</div> }
`,
		"retaineddependency/dependency.gsx": `package retaineddependency

component Value() { <span>retained dependency</span> }
`,
		"retained/retained.gsx": `package retained

import "testmod/retaineddependency"

component Page() { <div>{retaineddependency.Value()}</div> }
`,
	})

	if _, diags, err := module.Generate(filepath.Join(dir, "generated")); err != nil {
		t.Fatal(err)
	} else if len(diags) != 0 {
		t.Fatalf("Generate diagnostics: %+v", diags)
	}
	if got := module.sourceIndexBuilds(); got != 0 {
		t.Fatalf("source index builds after Generate = %d, want 0", got)
	}

	importerPackage, err := module.typesPackage(filepath.Join(dir, "importer"))
	if err != nil {
		t.Fatal(err)
	}
	if importerPackage.Scope().Lookup("Page") == nil {
		t.Fatal("importer-only analysis did not type-check Page")
	}
	if got := module.sourceIndexBuilds(); got != 0 {
		t.Fatalf("source index builds after importer-only analysis = %d, want 0", got)
	}

	result, err := module.Package(filepath.Join(dir, "retained"))
	if err != nil {
		t.Fatal(err)
	}
	if result.SourceIndex == nil {
		t.Fatal("retained Package result has no SourceIndex")
	}
	if got := module.sourceIndexBuilds(); got != 1 {
		t.Fatalf("source index builds after Package = %d, want 1", got)
	}
}

func assertSourceIndexExpressionType(t *testing.T, index *sourceintel.Index, path, source, want string) {
	t.Helper()
	start := strings.LastIndex(source, "helper()")
	if start < 0 {
		t.Fatal("source does not contain helper()")
	}
	occurrence, ok := index.At(path, start+len("helper"))
	if !ok {
		t.Fatal("SourceIndex has no occurrence at helper call parentheses")
	}
	if !occurrence.HasTypeValue || occurrence.TypeAndValue.Type == nil {
		t.Fatalf("helper call occurrence has no type: %#v", occurrence)
	}
	if got := occurrence.TypeAndValue.Type.String(); got != want {
		t.Fatalf("helper call type = %q, want %q", got, want)
	}
}

// TestModuleGenerateProducesXGo verifies that Generate returns generated .x.go
// bytes (keyed by gsx path) containing the expected package declaration and
// function signature.
func TestModuleGenerateProducesXGo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	pageDir := filepath.Join(root, "page")
	if err := os.MkdirAll(pageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gsxPath := filepath.Join(pageDir, "page.gsx")
	writeFile(t, pageDir, "page.gsx", "package page\n\ncomponent Home() {\n\t<h1>hello</h1>\n}\n")

	m, _ := Open(Options{ModuleRoot: root, ModulePath: "example.com/app", FilterPkgs: []string{StdImportPath}})
	out, diags, err := m.Generate(pageDir)
	if err != nil {
		t.Fatalf("Generate: %v (diags=%v)", err, diags)
	}
	got := string(out[gsxPath])
	if !strings.Contains(got, "package page") || !strings.Contains(got, "func Home(") {
		t.Fatalf("unexpected generated output:\n%s", got)
	}
}

func TestPackageMainTag(t *testing.T) {
	const source = `package main

import (
	"context"
	"io"
	"github.com/gsxhq/gsx"
)

type concreteNode struct{}
func (concreteNode) Render(context.Context, io.Writer) error { return nil }
var _ gsx.Node = concreteNode{}
func main() {}
func concrete() concreteNode { return concreteNode{} }

component Page() {
	<main><concrete/></main>
}
`
	dir, module := openTestModule(t, map[string]string{"page.gsx": source})
	output, diagnostics, err := module.Generate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("Generate diagnostics: %+v", diagnostics)
	}
	generated := string(output[filepath.Join(dir, "page.gsx")])
	if !strings.Contains(generated, `_gsxgw.S("<main>")`) || !strings.Contains(generated, `_gsxgw.S("</main>")`) {
		t.Fatalf("generated output does not retain literal <main>:\n%s", generated)
	}
	if !strings.Contains(generated, `_gsxgw.Node(ctx, concrete())`) {
		t.Fatalf("generated output does not call concrete component:\n%s", generated)
	}

	result, err := module.Package(dir)
	if err != nil {
		t.Fatal(err)
	}
	stamps := map[string]bool{}
	for _, parsed := range result.GSXFiles {
		maps.Copy(stamps, collectStamps(parsed))
	}
	if stamps["main"] || !stamps["concrete"] {
		t.Fatalf("semantic stamps=%v, want main=false concrete=true", stamps)
	}
}

func TestSemanticComponentIdentity(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		code    string
		message string
	}{
		{name: "missing explicit", files: map[string]string{"page.gsx": "package page\ncomponent Page() { <Missing/> }\n"}, message: "undefined: Missing"},
		{name: "zero result explicit", files: map[string]string{"page.gsx": "package page\nfunc Zero() {}\ncomponent Page() { <Zero/> }\n"}, code: "component-result-count"},
		{name: "zero result imported", files: map[string]string{
			"dep/dep.go": "package dep\nfunc Zero() {}\n",
			"page.gsx":   "package page\nimport \"testmod/dep\"\ncomponent Page() { <dep.Zero/> }\n",
		}, code: "component-result-count"},
		{name: "parameter validation after identity", files: map[string]string{"page.gsx": "package page\nimport \"github.com/gsxhq/gsx\"\nfunc broken(attrs string) gsx.Node { return nil }\ncomponent Page() { <broken/> }\n"}, code: "component-attrs-type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, module := openTestModule(t, tt.files)
			output, diagnostics, err := module.Generate(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(output) != 0 {
				t.Fatalf("generated output escaped semantic rejection: %v", output)
			}
			var found bool
			for _, diagnostic := range diagnostics {
				if (tt.code != "" && diagnostic.Code == tt.code) || (tt.message != "" && diagnostic.Message == tt.message) {
					found = true
					if diagnostic.Start.Filename == "" || diagnostic.Start.Line == 0 {
						t.Errorf("diagnostic is unpositioned: %+v", diagnostic)
					}
				}
			}
			if !found {
				t.Fatalf("diagnostics=%+v, want code %q or message %q", diagnostics, tt.code, tt.message)
			}
		})
	}
}

func TestRejectedLocalSelectorDoesNotKeepShadowedImportUsed(t *testing.T) {
	dir, module := openTestModule(t, map[string]string{
		"ui/ui.go": "package ui\n",
		"page.gsx": `package page

import "testmod/ui"

type holder struct { Icon func() string }

component Page(ui holder) { <ui.Icon/> }
`,
	})
	result, err := module.Package(dir)
	if err != nil {
		t.Fatal(err)
	}
	var rejectedTarget, unusedImport bool
	for _, diagnostic := range result.Diags {
		rejectedTarget = rejectedTarget || diagnostic.Code == "invalid-component-target"
		unusedImport = unusedImport || strings.Contains(diagnostic.Message, `"testmod/ui" imported and not used`)
	}
	if !rejectedTarget || !unusedImport {
		t.Fatalf("diagnostics=%+v, want rejected local selector and unused shadowed import", result.Diags)
	}
	unused := result.UnusedImports[filepath.Join(dir, "page.gsx")]
	if len(unused) != 1 || unused[0].Path != "testmod/ui" {
		t.Fatalf("unused imports=%+v, want shadowed testmod/ui", result.UnusedImports)
	}
}

// TestModuleImporterRejectsImportCycle proves that the cycle guard in
// moduleImporter.Import returns an error (not an infinite recursion/hang) when
// two gsx packages mutually import each other.
func TestModuleImporterRejectsImportCycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/cycle\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	aDir := filepath.Join(root, "a")
	if err := os.MkdirAll(aDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bDir := filepath.Join(root, "b")
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, aDir, "a.gsx", "package a\n\nimport \"example.com/cycle/b\"\n\ncomponent A() {\n\t<div>{ b.B() }</div>\n}\n")
	writeFile(t, bDir, "b.gsx", "package b\n\nimport \"example.com/cycle/a\"\n\ncomponent B() {\n\t<div>{ a.A() }</div>\n}\n")
	// Per-package error frames (parallel analysis, spec section 4.6): a root
	// that imports a failing package and then a clean one reports the failure,
	// and the clean sibling is analyzed and cached on its own merits instead of
	// inheriting the walk's first error.
	writeFile(t, root, "c/c.gsx", "package c\n\ncomponent C() {\n\t<p>c</p>\n}\n")
	writeFile(t, root, "d/d.gsx", "package d\n\ncomponent D() {\n\t<p>d</p>\n}\n")
	writeFile(t, root, "bad/bad.gsx", "package bad\n\ncomponent Bad( {\n")
	writeFile(t, root, "r/r.gsx", "package r\n\nimport (\n\t\"example.com/cycle/a\"\n\t\"example.com/cycle/c\"\n)\n\ncomponent R() {\n\t<div>{ a.A() }{ c.C() }</div>\n}\n")
	writeFile(t, root, "s/s.gsx", "package s\n\nimport (\n\t\"example.com/cycle/bad\"\n\t\"example.com/cycle/d\"\n)\n\ncomponent S() {\n\t<div>{ bad.Bad() }{ d.D() }</div>\n}\n")
	// A target-only failure: tbad's shipping check passes (its top-level var is
	// not part of the shipping skeleton) but its exact declaration check fails.
	// Its clean sibling tclean, imported after it, is resolved and cached in
	// the target universe instead of inheriting tbad's error: one "could not
	// import" line and one unresolved target per clean sibling are gone.
	writeFile(t, root, "tbad/tbad.gsx", "package tbad\n\ncomponent Card(title string) {\n\t<p>{ title }</p>\n}\n\nvar _ int = \"s\"\n")
	writeFile(t, root, "tclean/tclean.gsx", "package tclean\n\ncomponent Clean() {\n\t<p>clean</p>\n}\n")
	writeFile(t, root, "tr/tr.gsx", "package tr\n\nimport (\n\t\"example.com/cycle/tbad\"\n\t\"example.com/cycle/tclean\"\n)\n\ncomponent TR() {\n\t<div><tbad.Card title=\"x\"/><tclean.Clean/></div>\n}\n")
	// A Go-only package checked after a failing sibling carries its OWN
	// import's error: g's cached analysis records bad's diagnostics, not a
	// "could not import" type error.
	writeFile(t, root, "g/g.go", "package g\n\nimport \"example.com/cycle/bad\"\n\nvar _ = bad.Bad\n\nfunc G() string { return \"g\" }\n")
	writeFile(t, root, "u/u.gsx", "package u\n\nimport (\n\t\"example.com/cycle/bad\"\n\t\"example.com/cycle/g\"\n)\n\ncomponent U() {\n\t<div>{ bad.Bad() }{ g.G() }</div>\n}\n")
	// A Go-only package whose check panics (its external import does, below)
	// must leave no slot behind: a panicked claim is abandoned, never kept.
	writeFile(t, root, "gp/gp.go", "package gp\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n")

	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/cycle", FilterPkgs: []string{StdImportPath}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.typesPackage(aDir)
	if err == nil {
		t.Fatal("typesPackage(a) expected import cycle error, got nil")
	}
	if want := "import cycle through " + aDir; err.Error() != want {
		t.Fatalf("typesPackage(a) error = %q, want %q", err, want)
	}

	cached := func(dir string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		_, ok := m.pkgTypes[dir]
		return ok
	}
	if _, err := m.typesPackage(filepath.Join(root, "r")); err == nil || err.Error() != "import cycle through "+aDir {
		t.Fatalf("typesPackage(r) error = %v, want the cycle through a", err)
	}
	if !cached(filepath.Join(root, "c")) || cached(filepath.Join(root, "r")) || cached(aDir) {
		t.Fatal("after r's walk: want c cached, and neither r nor a")
	}
	_, err = m.typesPackage(filepath.Join(root, "s"))
	if diags, ok := diagnosticsFromSourceError(err); !ok || len(diags) == 0 || !strings.Contains(diags[0].Start.Filename, "bad.gsx") {
		t.Fatalf("typesPackage(s) error = %v, want bad's source diagnostics", err)
	}
	if !cached(filepath.Join(root, "d")) || cached(filepath.Join(root, "s")) {
		t.Fatal("after s's walk: want d cached and s not")
	}

	tbadDir, tcleanDir := filepath.Join(root, "tbad"), filepath.Join(root, "tclean")
	if _, err := m.typesPackage(tbadDir); err != nil {
		t.Fatalf("typesPackage(tbad) = %v; the fixture needs a shipping check that passes", err)
	}
	res, err := m.Package(filepath.Join(root, "tr"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range res.Diags {
		got = append(got, fmt.Sprintf("%s:%d:%d: %s", filepath.Base(d.Start.Filename), d.Start.Line, d.Start.Column, strings.ReplaceAll(d.Message, root, "$ROOT")))
	}
	want := []string{
		`tr.gsx:4:2: could not import example.com/cycle/tbad (types error in $ROOT/tbad/tbad.gsx:7:13: cannot use "s" (untyped string constant) as int value in variable declaration)`,
		`tr.gsx:9:8: component target could not be resolved`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Package(tr) diagnostics:\n got %q\nwant %q", got, want)
	}
	if m.targetTypes(tcleanDir) == nil || m.targetTypes(tbadDir) != nil {
		t.Fatal("after tr's walk: want tclean's exact declarations cached and tbad's not")
	}

	if _, err := m.typesPackage(filepath.Join(root, "u")); err == nil {
		t.Fatal("typesPackage(u) succeeded; want bad's source error")
	}
	_, err = m.typesPackage(filepath.Join(root, "g"))
	if diags, ok := diagnosticsFromSourceError(err); !ok || len(diags) != 1 || filepath.Base(diags[0].Start.Filename) != "bad.gsx" || diags[0].Message != "unterminated params" {
		t.Fatalf("typesPackage(g) error = %v, want bad's own parse diagnostic carried by g's cached analysis", err)
	}

	gpDir := filepath.Join(root, "gp")
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panicking import did not panic")
			}
		}()
		_, _ = m.typesPackageWith(gpDir, newModuleImporter(m, panickingImporter{}))
	}()
	m.mu.Lock()
	_, shipping := m.pkgTypes[gpDir]
	_, analysis := m.goPkgAnalyses[gpDir]
	m.mu.Unlock()
	if shipping || analysis {
		t.Fatalf("a panicked check left slots behind: pkgTypes %v, goPkgAnalyses %v", shipping, analysis)
	}
	if _, err := m.typesPackage(gpDir); err != nil {
		t.Fatalf("typesPackage(gp) after the panic = %v; want a fresh, clean check", err)
	}
}

// panickingImporter panics on every import.
type panickingImporter struct{}

func (panickingImporter) Import(path string) (*types.Package, error) {
	panic("import " + path)
}

// TestModuleGenerateSkipsPackageOnScriptResolutionFailure verifies that when a
// .gsx file contains a <script> interpolation that fails jsx.ResolveScripts
// (e.g. an interpolation in a binding position), Generate returns NO generated
// output (empty map) while still returning a non-empty diagnostics slice —
// matching Module's package-level-skip semantics.
func TestModuleGenerateSkipsPackageOnScriptResolutionFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	pageDir := filepath.Join(root, "page")
	if err := os.MkdirAll(pageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// "let @{ x } = 1" puts the interpolation in a JS binding position, which
	// jsx.ResolveScripts rejects — exactly matching the failing case in
	// internal/jsx/jsx_test.go TestResolveScriptsErrors / "binding position".
	writeFile(t, pageDir, "page.gsx",
		"package page\n\ncomponent Broken() {\n\t<script>let @{ x } = 1</script>\n}\n")

	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app", FilterPkgs: []string{StdImportPath}})
	if err != nil {
		t.Fatal(err)
	}
	out, diags, err := m.Generate(pageDir)
	if err != nil {
		t.Fatalf("Generate: unexpected hard error: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Generate: expected empty output map (package-level skip), got %d entries: %v", len(out), out)
	}
	if len(diags) == 0 {
		t.Fatalf("Generate: expected non-empty diagnostics for script-resolution failure, got none")
	}
}

// TestModuleConcurrentPackage verifies that concurrent calls to m.Package with
// different dirs do not race. Since parallel analysis step 3 the calls run as
// concurrent tasks under the analysis gate, publishing through slots, so this
// is a race probe of analysis itself (m.fset, m.pkgTypes, interpTemp via
// generateFile). Multiple goroutines call m.Package concurrently on different
// project packages within a single Module.
func TestModuleConcurrentPackage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repoRoot, _ := filepath.Abs("../..")
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")

	// Create three packages: comp, page (imports comp), and widget (independent).
	compDir := filepath.Join(root, "comp")
	if err := os.MkdirAll(compDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, compDir, "comp.gsx", "package comp\n\ncomponent Button(label string) {\n\t<button>{label}</button>\n}\n")

	pageDir := filepath.Join(root, "page")
	if err := os.MkdirAll(pageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, pageDir, "page.gsx",
		"package page\n\nimport \"example.com/app/comp\"\n\ncomponent Home() {\n\t<div>{ comp.Button(\"hi\") }</div>\n}\n")

	widgetDir := filepath.Join(root, "widget")
	if err := os.MkdirAll(widgetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, widgetDir, "widget.gsx", "package widget\n\ncomponent Card(title string) {\n\t<div class=\"card\"><h3>{title}</h3></div>\n}\n")

	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app", FilterPkgs: []string{StdImportPath}})
	if err != nil {
		t.Fatal(err)
	}

	// Launch 8 goroutines that each call m.Package concurrently on different dirs
	// in a loop, to exercise concurrent access to the shared fset and pkgTypes.
	const numGoroutines = 8
	const loopsPerGoroutine = 5
	dirs := []string{compDir, pageDir, widgetDir}

	var wg sync.WaitGroup
	errChan := make(chan error, numGoroutines*loopsPerGoroutine)

	for i := range numGoroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for loop := range loopsPerGoroutine {
				// Mix which dir is accessed by rotating through the list.
				dir := dirs[(id+loop)%len(dirs)]
				_, err := m.Package(dir)
				if err != nil {
					errChan <- err
				}
			}
		}(i)
	}

	wg.Wait()
	close(errChan)

	// Collect and report any errors.
	for err := range errChan {
		t.Errorf("m.Package failed: %v", err)
	}
}
