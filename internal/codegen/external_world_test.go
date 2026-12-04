package codegen

import (
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gsxhq/gsx/internal/diag"
)

// copyTree stages a buildable copy of the gsx module: every Go source file plus
// go.mod/go.sum, minus the directories that are large and irrelevant to a build.
// The root package imports internal/ packages, so a partial copy would not
// resolve — the filter is by directory, not by package.
func copyTree(src, dst string) error {
	skip := map[string]bool{
		".git": true, "node_modules": true, ".claude": true,
		"docs": true, "examples": true, "testdata": true, "dist": true,
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		if d.IsDir() {
			if rel != "." && (skip[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return fs.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		switch {
		case strings.HasSuffix(path, ".go"), d.Name() == "go.mod", d.Name() == "go.sum":
		default:
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
}

// newTinyModule writes a one-package module that replaces the gsx runtime with
// this checkout, so its external closure is byte-identical to every other test
// module's.
func newTinyModule(t *testing.T, pkg string) string {
	t.Helper()
	root := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/"+pkg+"\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	write("views/c.gsx", "package views\n\ncomponent C(name string) {\n\t<p>{name}</p>\n}\n")
	return root
}

func openTiny(t *testing.T, root, modPath string) *Module {
	t.Helper()
	m, err := Open(Options{ModuleRoot: root, ModulePath: modPath, FilterPkgs: []string{StdImportPath}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return m
}

// The configured-module fixture stages BOTH config-package shapes at once,
// because they resolve through different universes:
//
//   - a class merger in the MAIN module (gsxui's `merge/`), whose types come
//     from the retained project source and which therefore never enters a
//     world at all — its dir must stay a retained source package, since that
//     retention IS the type authority for it;
//   - a whole-package filter in a SEPARATE module (the structpages shape),
//     whose types can only come from the external world.
const configuredWorldMerge = `package merge

import "strings"

func Merge(classes []string) string { return strings.Join(classes, " ") }
`

const configuredWorldFilter = `package filters

import "strings"

func Shout(s string) string { return strings.ToUpper(s) + "!" }
`

// configuredWorldFixture parameterizes that fixture. The zero merge/filter
// source means the plain shape; a caller overrides one of them to stage a
// back-edge — an OUT-OF-MODULE config package reaching back into the main
// module, the only remaining boundary crossing — and sets filterRequiresMain
// so the filters module can import it.
type configuredWorldFixture struct {
	name                string
	merge               string
	filter              string
	filterRequiresMain  bool
	extraMainModuleFile [2]string // relative dir, source; empty to skip
}

func (f configuredWorldFixture) write(t *testing.T) (root, modPath, filterPath string) {
	t.Helper()
	root = t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	modPath = "example.com/" + f.name
	filterPath = "example.com/" + f.name + "filters"
	merge, filter := f.merge, f.filter
	if merge == "" {
		merge = configuredWorldMerge
	}
	if filter == "" {
		filter = configuredWorldFilter
	}
	filterMod := "module " + filterPath + "\n\ngo 1.26.1\n"
	if f.filterRequiresMain {
		// No replace needed: the main module always resolves to itself, which is
		// exactly how a real external package importing back into the project
		// under development resolves (see externalBackedgeTestModule).
		filterMod += "\nrequire " + modPath + " v0.0.0\n"
	}
	writeFile(t, root, "go.mod", "module "+modPath+"\n\ngo 1.26.1\n\nrequire (\n\tgithub.com/gsxhq/gsx v0.0.0\n\t"+filterPath+" v0.0.0\n)\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n\nreplace "+filterPath+" => ./filters\n")
	writeFile(t, filepath.Join(root, "filters"), "go.mod", filterMod)
	writeFile(t, filepath.Join(root, "filters"), "filters.go", filter)
	writeFile(t, filepath.Join(root, "merge"), "merge.go", merge)
	if dir := f.extraMainModuleFile[0]; dir != "" {
		writeFile(t, filepath.Join(root, dir), filepath.Base(dir)+".go", f.extraMainModuleFile[1])
	}
	writeFile(t, filepath.Join(root, "views"), "card.gsx", "package views\n\nimport \"github.com/gsxhq/gsx\"\n\ncomponent Card(attrs gsx.Attrs, children gsx.Node, label string) {\n\t<section class=\"card\" { attrs... }>{label |> shout}{children}</section>\n}\n")
	return root, modPath, filterPath
}

func configuredWorldOptions(root, modPath, filterPath string) Options {
	return Options{
		ModuleRoot:  root,
		ModulePath:  modPath,
		FilterPkgs:  []string{StdImportPath, filterPath},
		ClassMerger: &ClassMergerRef{PkgPath: modPath + "/merge", FuncName: "Merge"},
	}
}

func generateConfiguredWorld(t *testing.T, opts Options, dir string) (*Module, map[string][]byte) {
	t.Helper()
	m, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	out, diags, err := m.Generate(dir)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, d := range diags {
		if d.Severity == diag.Error {
			t.Fatalf("Generate diagnostics: %v", diags)
		}
	}
	if len(out) == 0 {
		t.Fatal("Generate produced no output")
	}
	return m, out
}

// uniqueOrigin returns a go.mod directive no other test's go.mod carries, so
// the module resolves in its own external world: counters then see only this
// test's typing.
func uniqueOrigin(t *testing.T) string {
	return "\nexclude example.com/world-" + strings.ReplaceAll(t.Name(), "/", "-") + " v1.0.0\n"
}

// TestExternalWorldSharedAcrossModules is the point of the external world: two
// Modules over different roots share one typing of the gsx runtime, so its
// closure is parsed and checked once per process.
func TestExternalWorldSharedAcrossModules(t *testing.T) {
	mA := openTiny(t, newTinyModule(t, "a"), "example.com/a")
	impA, err := mA.externalImporter()
	if err != nil {
		t.Fatalf("module A externalImporter: %v", err)
	}
	pkgA, err := impA.Import(gsxRuntimeImportPath)
	if err != nil {
		t.Fatal(err)
	}
	before := ExternalWorldLoads()
	mB := openTiny(t, newTinyModule(t, "b"), "example.com/b")
	impB, err := mB.externalImporter()
	if err != nil {
		t.Fatalf("module B externalImporter: %v", err)
	}
	pkgB, err := impB.Import(gsxRuntimeImportPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := ExternalWorldLoads() - before; got != 0 {
		t.Fatalf("a second Module of the same resolution context created %d worlds, want 0", got)
	}
	if pkgA != pkgB {
		t.Fatal("two Modules of one world hold different *types.Package values for the runtime")
	}
	if pos := pkgA.Scope().Lookup("Node").Pos(); pos < sharedWorldBase {
		t.Fatalf("runtime declaration Pos %d is below sharedWorldBase: external positions must live in the world FileSet", pos)
	}
}

// TestExternalWorldTypesLazily pins step 2's contract: a world load types
// nothing, and importing one package types exactly its external import
// closure, each package once.
func TestExternalWorldTypesLazily(t *testing.T) {
	root := newTinyModule(t, "lazy")
	appendFile(t, filepath.Join(root, "go.mod"), uniqueOrigin(t))
	m := openTiny(t, root, "example.com/lazy")
	imp, err := m.externalImporter()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Retained().ExternalPackages; got != 0 {
		t.Fatalf("a world load typed %d external packages, want 0", got)
	}
	before := Counters().ExternalPackagesChecked
	if _, err := imp.Import(gsxRuntimeImportPath); err != nil {
		t.Fatal(err)
	}
	closure := newMetadataClosure(m.metadata)
	closure.add(gsxRuntimeImportPath)
	if got := Counters().ExternalPackagesChecked - before; got != int64(closure.size()) || got == 0 {
		t.Fatalf("importing the runtime checked %d external packages, want its closure %d", got, closure.size())
	}
	if got := m.Retained().ExternalPackages; got != closure.size() {
		t.Fatalf("the view holds %d external packages, want %d", got, closure.size())
	}
	again := Counters().ExternalPackagesChecked
	if _, err := imp.Import(gsxRuntimeImportPath); err != nil {
		t.Fatal(err)
	}
	if got := Counters().ExternalPackagesChecked - again; got != 0 {
		t.Fatalf("a second import checked %d packages, want 0", got)
	}
}

// TestExternalWorldDropsWhenMutableSourceChanges is the invalidation guard.
// `gsx dev` edits the gsx runtime itself, reached through a filesystem
// replace: its files are not under the module cache, so the world stamps
// them, and a changed stamp drops the world rather than serve stale types.
// An added file changes the metadata, hence the package key, on its own.
func TestExternalWorldDropsWhenMutableSourceChanges(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	runtimeCopy := t.TempDir()
	if err := copyTree(repoRoot, runtimeCopy); err != nil {
		t.Skipf("could not stage a runtime copy: %v", err)
	}
	newModuleAgainst := func(pkg string) string {
		root := t.TempDir()
		writeFile(t, root, "go.mod", "module example.com/"+pkg+"\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+runtimeCopy+"\n")
		writeFile(t, filepath.Join(root, "views"), "c.gsx", "package views\n\ncomponent C(name string) {\n\t<p>{name}</p>\n}\n")
		return root
	}
	runtimeOf := func(pkg string) *types.Package {
		t.Helper()
		m := openTiny(t, newModuleAgainst(pkg), "example.com/"+pkg)
		imp, err := m.externalImporter()
		if err != nil {
			t.Fatalf("externalImporter: %v", err)
		}
		p, err := imp.Import(gsxRuntimeImportPath)
		if err != nil {
			t.Fatalf("import runtime: %v", err)
		}
		return p
	}
	if runtimeOf("ra").Scope().Lookup("WorldProbe") != nil {
		t.Fatal("probe symbol already present before the runtime was edited")
	}

	// An edit to an existing file: same metadata, same key; only the stamp moves.
	node := filepath.Join(runtimeCopy, "node.go")
	src, err := os.ReadFile(node)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(node, append(src, []byte("\n// WorldProbe exists only for TestExternalWorldDropsWhenMutableSourceChanges.\nconst WorldProbe = 1\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	before := ExternalWorldLoads()
	if runtimeOf("rb").Scope().Lookup("WorldProbe") == nil {
		t.Fatal("edited gsx runtime was not observed: the world served stale types")
	}
	if got := ExternalWorldLoads() - before; got != 1 {
		t.Fatalf("a stale stamp created %d worlds, want 1", got)
	}

	// An added file: the metadata names it, so the key moves.
	if err := os.WriteFile(filepath.Join(runtimeCopy, "zzprobe.go"), []byte("package gsx\n\nconst WorldProbeAdded = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtimeOf("rc").Scope().Lookup("WorldProbeAdded") == nil {
		t.Fatal("a file added to the runtime was not observed")
	}
}

// TestExternalWorldSurfacesBrokenRuntimeErrors pins that a runtime that fails
// to type-check is reported loudly to its configured consumer, not served as
// silently partial types, and that the broken typing is not cached in the
// world. `gsx dev` edits the runtime; this is its most common failure mode.
func TestExternalWorldSurfacesBrokenRuntimeErrors(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	runtimeCopy := t.TempDir()
	if err := copyTree(repoRoot, runtimeCopy); err != nil {
		t.Skipf("could not stage a runtime copy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(runtimeCopy, "zzbroken.go"), []byte("package gsx\n\nvar _ = zzUndefinedIdentifier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/broke\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+runtimeCopy+"\n")
	writeFile(t, filepath.Join(root, "views"), "c.gsx", "package views\n\ncomponent C(name string) {\n\t<p>{name}</p>\n}\n")

	m := openTiny(t, root, "example.com/broke")
	imp, err := m.externalImporter()
	if err != nil {
		t.Fatalf("externalImporter itself should not fail (errors surface per package): %v", err)
	}
	view := externalViewOf(imp)
	_, errs, err := view.configured(gsxRuntimeImportPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) == 0 || !strings.Contains(errs[0].Msg, "zzUndefinedIdentifier") {
		t.Fatalf("broken runtime errors = %v, want the undefined identifier", errs)
	}
	view.world.mu.Lock()
	defer view.world.mu.Unlock()
	for _, slot := range view.world.slots {
		select {
		case <-slot.done:
			if slot.result.pkg.Path() == gsxRuntimeImportPath {
				t.Fatal("the broken runtime was cached in the world")
			}
		default:
		}
	}
}

// TestExternalWorldServesConfiguredModule: a module configured with a
// main-module class merger AND an out-of-module filter package generates, its
// filter types come from the world, and the configuration costs no typed load.
func TestExternalWorldServesConfiguredModule(t *testing.T) {
	root, modPath, filterPath := configuredWorldFixture{name: "cfgworld"}.write(t)
	views := filepath.Join(root, "views")
	opts := configuredWorldOptions(root, modPath, filterPath)

	before := Counters()
	m, out := generateConfiguredWorld(t, opts, views)
	after := Counters()
	if got := after.MetadataLoads - before.MetadataLoads; got != 1 {
		t.Fatalf("configured generation listed %d metadata graphs, want 1", got)
	}
	if got := after.TypedLoads - before.TypedLoads; got != 0 {
		t.Fatalf("configured generation issued %d typed loads, want 0", got)
	}
	imp, err := m.externalImporter()
	if err != nil {
		t.Fatal(err)
	}
	filterPkg, ok := externalViewOf(imp).typedPackage(filterPath)
	if !ok {
		t.Fatalf("filter package %q was not typed by the generation", filterPath)
	}
	shout := filterPkg.Scope().Lookup("Shout")
	if shout == nil || shout.Pos() < sharedWorldBase {
		t.Fatalf("filter Shout = %v: the config types must come from the world", shout)
	}
	var emitted string
	for _, src := range out {
		emitted = string(src)
	}
	if !strings.Contains(emitted, "_gsxcm.Merge") {
		t.Fatalf("generation lost the configured merger:\n%s", emitted)
	}
}

// TestExternalWorldRetainsMainModuleConfigDir pins retention for a config
// package that lives in the MAIN module: retained source is the only source
// of types for it, and of LSP go-to-definition and hover into it.
func TestExternalWorldRetainsMainModuleConfigDir(t *testing.T) {
	root, modPath, filterPath := configuredWorldFixture{name: "cfgretain"}.write(t)
	views := filepath.Join(root, "views")
	mergeDir := filepath.Join(root, "merge")
	m, _ := generateConfiguredWorld(t, configuredWorldOptions(root, modPath, filterPath), views)

	pkg, found, ready := m.targetSourcePackage(mergeDir)
	if !ready {
		t.Fatal("source inventory is not ready after generation")
	}
	if !found {
		t.Fatalf("merger dir %s is not a retained source package", mergeDir)
	}
	mergeFile := filepath.Join(mergeDir, "merge.go")
	if len(pkg.compiledGoFiles) != 1 || pkg.compiledGoFiles[0] != mergeFile {
		t.Fatalf("retained compiled files = %v, want [%s]", pkg.compiledGoFiles, mergeFile)
	}
	syntax := pkg.syntax.parsed()
	if syntax.syntaxByFile[mergeFile].file == nil {
		t.Fatalf("retained syntax for %s is missing: LSP nav into the merger would fail", mergeFile)
	}
	if len(syntax.invariantErrors) != 0 {
		t.Fatalf("retained merger package is incomplete: %v", syntax.invariantErrors)
	}
	if _, err := m.typeCheckEnvironmentForDir(mergeDir); err != nil {
		t.Fatalf("type-check environment for the merger dir: %v", err)
	}
	if dir, ok := m.sourcePackageDir(modPath + "/merge"); !ok || dir != mergeDir {
		t.Fatalf("sourcePackageDir(%q) = %q, %v; want %q, true", modPath+"/merge", dir, ok, mergeDir)
	}
}

// TestExternalWorldMainModuleMergerEdit: editing a main-module class merger
// is a main-module .go edit like any other. It never reaches the world: no
// world is created and no external package is re-checked.
func TestExternalWorldMainModuleMergerEdit(t *testing.T) {
	mergeSrc := `package merge

import (
	"strings"

	"example.com/cfgbackedge/style"
)

func Merge(classes []string) string { return strings.Join(append(classes, style.Extra), " ") }
`
	root, modPath, filterPath := configuredWorldFixture{
		name:                "cfgbackedge",
		merge:               mergeSrc,
		extraMainModuleFile: [2]string{"style", "package style\n\nconst Extra = \"extra\"\n"},
	}.write(t)
	views := filepath.Join(root, "views")
	opts := configuredWorldOptions(root, modPath, filterPath)
	generateConfiguredWorld(t, opts, views)

	if err := os.WriteFile(filepath.Join(root, "merge", "merge.go"), []byte(strings.Replace(mergeSrc, `" ")`, `",")`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	before := Counters()
	_, out := generateConfiguredWorld(t, opts, views)
	after := Counters()
	if got := after.ExternalWorldLoads - before.ExternalWorldLoads; got != 0 {
		t.Fatalf("editing the class merger created %d worlds, want 0", got)
	}
	if got := after.ExternalPackagesChecked - before.ExternalPackagesChecked; got != 0 {
		t.Fatalf("editing the class merger re-checked %d external packages, want 0", got)
	}
	if got := after.MetadataLoads - before.MetadataLoads; got != 1 {
		t.Fatalf("a merger edit listed %d metadata graphs, want 1", got)
	}
	var emitted string
	for _, src := range out {
		emitted = string(src)
	}
	if !strings.Contains(emitted, "_gsxcm.Merge") {
		t.Fatalf("generation lost the configured merger:\n%s", emitted)
	}
}

// TestExternalWorldConfigBackedgeIsRejected: an OUT-OF-MODULE config package
// whose closure re-enters the main module is the one boundary crossing. It is
// rejected from the metadata graph before any typing, as the configured-package
// boundary error.
func TestExternalWorldConfigBackedgeIsRejected(t *testing.T) {
	root, modPath, filterPath := configuredWorldFixture{
		name: "cfghole",
		filter: `package filters

import "example.com/cfghole/merge"

func Shout(s string) string { return merge.Merge([]string{s, "!"}) }
`,
		filterRequiresMain: true,
	}.write(t)
	m, err := Open(configuredWorldOptions(root, modPath, filterPath))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	out, _, err := m.Generate(filepath.Join(root, "views"))
	if err == nil || !strings.Contains(err.Error(), "crosses the external-to-main-module semantic boundary") {
		t.Fatalf("Generate error = %v (%d files emitted), want the configured-package boundary error", err, len(out))
	}
	if _, ok := externalViewOf(m.ext).typedPackage(filterPath); ok {
		t.Fatal("the back-edging filter package was typed")
	}
}

// TestExternalWorldDoesNotCacheUnhealthyPackages pins the admission rule. A
// config package broken in a FILELESS way (build constraints excluding every
// file) contributes no file to stamp, so a cached typing of it could never go
// stale: every later analysis in the process would be served the failure. It
// is served, loudly, and not cached; the cycle after the fix is healthy.
func TestExternalWorldDoesNotCacheUnhealthyPackages(t *testing.T) {
	root, modPath, filterPath := configuredWorldFixture{
		name:   "cfgunhealthy",
		filter: "//go:build ignore\n\n" + configuredWorldFilter,
	}.write(t)
	views := filepath.Join(root, "views")
	opts := configuredWorldOptions(root, modPath, filterPath)

	m, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, _, genErr := m.Generate(views)
	if genErr == nil {
		t.Fatal("a constraint-excluded filter package generated cleanly: its errors did not surface")
	}
	if !strings.Contains(genErr.Error(), "build constraints exclude all Go files") {
		t.Fatalf("Generate error = %v, want the go list error", genErr)
	}
	if err := os.WriteFile(filepath.Join(root, "filters", "filters.go"), []byte(configuredWorldFilter), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out := generateConfiguredWorld(t, opts, views)
	if len(out) == 0 {
		t.Fatal("no output after the fix")
	}
}

// TestExternalWorldRendererTypeIdentity: a registered renderer whose TYPE is
// matched in a .gsx expression fires. Matching is by type identity, and the
// renderer package's types come from the world while the consuming package
// is checked in the Module's own universe: the cross-universe shape the
// world keeps singular.
func TestExternalWorldRendererTypeIdentity(t *testing.T) {
	root := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	const modPath = "example.com/rndhost"
	const rndPath = "example.com/rndpkg"
	writeFile(t, root, "go.mod", "module "+modPath+"\n\ngo 1.26.1\n\nrequire (\n\tgithub.com/gsxhq/gsx v0.0.0\n\t"+rndPath+" v0.0.0\n)\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n\nreplace "+rndPath+" => ./rnd\n")
	writeFile(t, filepath.Join(root, "rnd"), "go.mod", "module "+rndPath+"\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	writeFile(t, filepath.Join(root, "rnd"), "rnd.go", `package rnd

import "github.com/gsxhq/gsx"

type Widget struct{ Label string }

func Render(w Widget) gsx.Node { return gsx.Raw("<b>" + w.Label + "</b>") }
`)
	writeFile(t, filepath.Join(root, "views"), "card.gsx", "package views\n\nimport \""+rndPath+"\"\n\ncomponent Card(w rnd.Widget) {\n\t<div>{w}</div>\n}\n")
	opts := Options{
		ModuleRoot: root,
		ModulePath: modPath,
		FilterPkgs: []string{StdImportPath},
		Renderers: []RendererAlias{{
			TypeKey:  rndPath + ".Widget",
			PkgPath:  rndPath,
			FuncName: "Render",
		}},
	}
	_, out := generateConfiguredWorld(t, opts, filepath.Join(root, "views"))
	var emitted string
	for _, src := range out {
		emitted = string(src)
	}
	if !strings.Contains(emitted, "Render(") {
		t.Fatalf("the registered renderer did not fire — type identity was lost:\n%s", emitted)
	}
}

// TestPositionResolverSurvivesFsetRebuild pins the snapshot contract the LSP
// depends on: a retained PackageResult keeps resolving positions against the
// FileSets it was built from, even after the Module rebuilds its fset. The live
// -read version of this raced rebuildFset and returned plausible wrong FILES
// (demonstrated in the adversarial review, both Pos ranges).
func TestPositionResolverSurvivesFsetRebuild(t *testing.T) {
	root := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, content string) {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/x\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	// helper.go exists in the manifest from the start; an override that changes
	// its load header (here, an added import) is what dirties the source
	// inventory and forces the rebuild. A body-only edit would stay warm.
	write("components/helper.go", "package components\n\nconst helperTag = \"one\"\n")
	write("components/card.gsx", "package components\n\ncomponent X(title string) {\n\t<div>{title}{helperTag}</div>\n}\n")
	write("pages/page.gsx", "package pages\n\nimport \"example.com/x/components\"\n\ncomponent Page() {\n\t<main><components.X title=\"hello\"/></main>\n}\n")
	m := openTiny(t, root, "example.com/x")
	comp := filepath.Join(root, "components")
	pr1, err := m.Package(comp)
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	obj := pr1.Types.Scope().Lookup("X")
	if obj == nil || !obj.Pos().IsValid() {
		t.Fatal("component X not found in analysis result")
	}
	before := pr1.PositionFor(obj.Pos())
	if before.Filename == "" {
		t.Fatalf("component position did not resolve: %+v", before)
	}

	// Force a rebuild: dirty the inventory and re-analyze another dir. Guard
	// against vacuity — the test only means something if the Module really did
	// replace its FileSet underneath the retained result.
	m.mu.Lock()
	oldFset := m.fset
	m.mu.Unlock()
	m.SetOverride(filepath.Join(root, "components", "helper.go"), []byte("package components\n\nimport _ \"strings\"\n\nconst helperTag = \"two\"\n"))
	if _, err := m.Package(filepath.Join(root, "pages")); err != nil {
		t.Fatalf("second Package: %v", err)
	}
	m.mu.Lock()
	rebuilt := m.fset != oldFset
	m.mu.Unlock()
	if !rebuilt {
		t.Fatal("fset did not rebuild — the scenario this test exists for never happened")
	}

	after := pr1.PositionFor(obj.Pos())
	if after != before {
		t.Fatalf("retained resolver drifted after fset rebuild: %v -> %v", before, after)
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

// typedPackage (test hook) returns path's types if the view has typed it, without typing.
func (v *externalView) typedPackage(path string) (*types.Package, bool) {
	v.mu.Lock()
	e := v.entries[path]
	v.mu.Unlock()
	if e == nil {
		return nil, false
	}
	<-e.done
	return e.result.pkg, true
}

// TestDependencyOrderPrefetchesExternalClosure is parallel analysis step 1's
// gate (docs/superpowers/specs/2026-12-04-parallel-analysis-design.md,
// section 7). Two Go-only packages import one independent external leaf each.
// Analyzed serially, each analysis types its own import and waits for it, so
// the two leaves never check at once. DependencyOrder plans the scope's whole
// external closure before the walk, so both leaves are in flight together: a
// rendezvous at check entry reaches 2. The walk still types exactly the
// external closure of what it analyzes.
func TestDependencyOrderPrefetchesExternalClosure(t *testing.T) {
	root := newTinyModule(t, "prefetch")
	deps := t.TempDir()
	write := func(dir, rel, content string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(deps, "go.mod", "module example.com/deps\n\ngo 1.26.1\n")
	write(deps, "a/a.go", "package a\n\nconst A = 1\n")
	write(deps, "b/b.go", "package b\n\nconst B = 2\n")
	appendFile(t, filepath.Join(root, "go.mod"), "\nrequire example.com/deps v0.0.0\n\nreplace example.com/deps => "+deps+"\n"+uniqueOrigin(t))
	write(root, "p1/p1.go", "package p1\n\nimport \"example.com/deps/a\"\n\nconst X = a.A\n")
	write(root, "p2/p2.go", "package p2\n\nimport \"example.com/deps/b\"\n\nconst Y = b.B\n")
	m := openTiny(t, root, "example.com/prefetch")

	// A leaf's check waits until the other leaf is in flight too. A serial
	// walk's lone check gives up and leaves, so the two never meet.
	const want = 2
	var mu sync.Mutex
	entered, waiting := 0, 0
	all := make(chan struct{})
	reached := false
	hook := func(path string) {
		if !strings.HasPrefix(path, "example.com/deps/") {
			return
		}
		mu.Lock()
		entered++
		waiting++
		if waiting == want {
			reached = true
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(2 * time.Second):
			mu.Lock()
			waiting--
			mu.Unlock()
		}
	}
	beforeExternalCheck.Store(&hook)
	defer beforeExternalCheck.Store(nil)

	if _, err := m.externalImporter(); err != nil {
		t.Fatal(err)
	}
	dirs := []string{filepath.Join(root, "p1"), filepath.Join(root, "p2")}
	for _, dir := range m.DependencyOrder(dirs) {
		if _, err := m.typesPackage(dir); err != nil {
			t.Fatalf("typesPackage(%s): %v", dir, err)
		}
	}
	// openTiny does not set IndexGoPackages, as generate and watch do not: the
	// Go-only checks record no identifier maps, and the graph refuses rather
	// than index a package without them.
	m.mu.Lock()
	for _, dir := range dirs {
		if a, _ := m.goPkgAnalyses.filled(dir); a == nil || a.info != nil {
			m.mu.Unlock()
			t.Fatalf("%s: analysis %+v, want one with no identifier maps", dir, a)
		}
	}
	m.mu.Unlock()
	if _, _, err := m.GoPackageIndex(dirs[0]); err == nil {
		t.Fatal("GoPackageIndex indexed a Module opened without IndexGoPackages")
	}
	mu.Lock()
	defer mu.Unlock()
	if !reached {
		t.Fatalf("the scope's %d independent external packages were never in flight at once (%d checks entered)", want, entered)
	}
	// Per Module, not the process-wide ExternalPackagesChecked: another test's
	// prefetch may still be filling.
	if got, closure := m.Retained().ExternalPackages, m.ExternalClosureSize(); got != closure || entered != want {
		t.Fatalf("the walk typed %d external packages (%d of the leaves checked), want its closure %d (%d)", got, entered, closure, want)
	}
}
