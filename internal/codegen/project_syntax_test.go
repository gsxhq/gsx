package codegen

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestLazyProjectSyntax pins the lazy main-module syntax store
// (project_syntax.go) on one Module:
//
//   - analysis parses exactly the packages it reaches, each once;
//   - a package's read, parse and cmd/go errors, parsed late, are
//     go/packages' errors for that package, in its order;
//   - a file never parsed reads the bytes the load saw, not a later disk
//     write nothing refreshed;
//   - an in-place swap on a package nothing parsed records the new bytes:
//     no reload, no parse, and the first parse reads and hashes them, a parse
//     error included, as a fresh Module does.
func TestLazyProjectSyntax(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot(t)+"\n")
	writeFile(t, root, "model/model.go", "package model\n\ntype Label string\n\nfunc Format(l Label) string { return string(l) }\n")
	writeFile(t, root, "model/more.go", "package model\n\nfunc More() string { return \"more\" }\n")
	writeFile(t, root, "page/page.gsx", "package page\n\nimport \"example.com/app/model\"\n\ncomponent Page(label model.Label) { <p>{model.Format(label)}</p> }\n")
	writeFile(t, root, "cold/cold.go", "package cold\n\nfunc Cold() string { return \"cold\" }\n")
	writeFile(t, root, "edited/edited.go", "package edited\n\nfunc Edited() string { return \"saved\" }\n")
	writeFile(t, root, "broken/a.go", "package broken\n\nfunc A( {\n")
	writeFile(t, root, "broken/b.go", "package broken\n\nimport \"example.com/app/missing\"\n\nvar _ = missing.X\n\nfunc B() int { return 1 }}\n")
	writeFile(t, root, "broken/c.go", "package other\n\nfunc C() {}\n")
	dir := func(name string) string { return filepath.Join(root, name) }

	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	store := func(name string) *projectSyntaxStore {
		t.Helper()
		pkg, found, ready := m.targetSourcePackage(dir(name))
		if !found || !ready || pkg.syntax == nil {
			t.Fatalf("%s: no source package (found %v, ready %v)", name, found, ready)
		}
		return pkg.syntax
	}
	parsed := func(name string) bool {
		s := store(name)
		s.lock()
		defer s.unlock()
		_, done := s.stateLocked()
		return done
	}

	// Analysis parses what it reaches: page's sentinel and model's two files.
	before := Counters().ProjectGoFilesParsed
	if _, err := m.Package(dir("page")); err != nil {
		t.Fatal(err)
	}
	if got := Counters().ProjectGoFilesParsed - before; got != 3 {
		t.Errorf("Package(page) parsed %d main-module files; want 3 (page's sentinel, model's two)", got)
	}
	// The fset growth budget (maybeRebuildFset) does not count first parses:
	// exactly the FileSet space of those three files is credited.
	modelBytes := len("package model\n\ntype Label string\n\nfunc Format(l Label) string { return string(l) }\n") + len("package model\n\nfunc More() string { return \"more\" }\n")
	if got, want := m.projectSyntax.firstParsed(), modelBytes+len("package page\n")+3; got != want {
		t.Errorf("first parses credited %d bytes of FileSet growth; want %d", got, want)
	}
	for _, name := range []string{"cold", "edited", "broken"} {
		if parsed(name) {
			t.Errorf("%s was parsed though nothing reached it", name)
		}
	}
	before = Counters().ProjectGoFilesParsed
	if _, err := m.Package(dir("page")); err != nil {
		t.Fatal(err)
	}
	store("model").parsed()
	if got := Counters().ProjectGoFilesParsed - before; got != 0 {
		t.Errorf("reusing parsed packages parsed %d files; want 0", got)
	}

	// Errors parsed late are go/packages' errors for the package, in order.
	lazyErrors := store("broken").parsed().metadataErrors
	loaded, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports | packages.NeedSyntax,
		Dir:  root,
	}, "./broken")
	if err != nil || len(loaded) != 1 {
		t.Fatalf("packages.Load ./broken: %v (%d packages)", err, len(loaded))
	}
	if !reflect.DeepEqual(lazyErrors, loaded[0].Errors) {
		t.Errorf("lazily parsed errors differ from go/packages'\nlazy: %s\ngo/packages: %s", formatErrors(lazyErrors), formatErrors(loaded[0].Errors))
	}
	if len(lazyErrors) < 3 {
		t.Errorf("broken reports %d errors; want cmd/go's and both files' parse errors: %s", len(lazyErrors), formatErrors(lazyErrors))
	}

	// A disk write nothing refreshed does not reach a file never parsed.
	coldGo := filepath.Join(dir("cold"), "cold.go")
	saved, err := os.ReadFile(coldGo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(coldGo, []byte("package cold\n\nfunc Cold() string { return \"unrefreshed\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base, credited := m.fset.Base(), m.projectSyntax.firstParsed()
	if got := store("cold").parsed().syntaxByFile[coldGo].hash; got != sha256.Sum256(saved) {
		t.Errorf("cold.go was parsed from bytes other than the load's")
	}
	if grew, credit := m.fset.Base()-base, m.projectSyntax.firstParsed()-credited; grew != credit || grew == 0 {
		t.Errorf("a first parse grew the FileSet by %d and was credited %d; want equal", grew, credit)
	}

	// A swap on a package nothing parsed records the bytes and parses
	// nothing; the first parse reads them.
	editedGo := filepath.Join(dir("edited"), "edited.go")
	loads := m.externalLoads()
	for i, src := range []string{
		"package edited\n\nfunc Edited() string { return \"buffer\" }\n",
		"package edited\n\nfunc Edited() string { return \n",
	} {
		before = Counters().ProjectGoFilesParsed
		m.SetOverride(editedGo, []byte(src))
		if _, err := m.Package(dir("page")); err != nil { // settles the override
			t.Fatal(err)
		}
		if got := Counters().ProjectGoFilesParsed - before; got != 0 {
			t.Errorf("edit %d: the swap of a file never parsed parsed %d files; want 0", i, got)
		}
		if got := m.externalLoads() - loads; got != 0 {
			t.Fatalf("edit %d: the swap reloaded %d times; want 0", i, got)
		}
		if parsed("edited") {
			t.Fatalf("edit %d: the swap parsed the package", i)
		}
		s := store("edited")
		s.lock()
		pending, ok := s.pending[editedGo]
		s.unlock()
		if !ok || string(pending) != src {
			t.Fatalf("edit %d: the swap recorded %q; want the buffer", i, pending)
		}
	}
	warmSyntax := store("edited").parsed()

	fresh, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	fresh.SetOverride(editedGo, []byte("package edited\n\nfunc Edited() string { return \n"))
	if _, err := fresh.externalImporter(); err != nil {
		t.Fatal(err)
	}
	freshPkg, found, _ := fresh.targetSourcePackage(dir("edited"))
	if !found {
		t.Fatal("fresh Module has no edited package")
	}
	freshSyntax := freshPkg.syntax.parsed()
	if !reflect.DeepEqual(warmSyntax.metadataErrors, freshSyntax.metadataErrors) || len(warmSyntax.metadataErrors) == 0 {
		t.Errorf("errors after the swap differ from a fresh Module's\nwarm: %s\nfresh: %s", formatErrors(warmSyntax.metadataErrors), formatErrors(freshSyntax.metadataErrors))
	}
	if warm, fresh := warmSyntax.syntaxByFile[editedGo].hash, freshSyntax.syntaxByFile[editedGo].hash; warm != fresh || warm != sha256.Sum256([]byte("package edited\n\nfunc Edited() string { return \n")) {
		t.Errorf("hash after the swap = %x, fresh %x; want the buffer's", warm, fresh)
	}
}

func formatErrors(errs []packages.Error) string {
	out := ""
	for _, err := range errs {
		out += fmt.Sprintf("\n  %d %s: %s", err.Kind, err.Pos, err.Msg)
	}
	return out
}

// TestLazyProjectSyntaxReadsCgoOutputsAtLoad pins that a main-module cgo
// package's compiled files, which cmd/go writes to the build cache, are read
// at load as the eager load read them: a cache trim before the package is
// first parsed must not turn into read errors.
func TestLazyProjectSyntaxReadsCgoOutputsAtLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no C compiler")
	}
	cache := t.TempDir()
	t.Setenv("GOCACHE", cache)
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot(t)+"\n")
	writeFile(t, root, "cg/cg.go", "package cg\n\n// static int one(void) { return 1; }\nimport \"C\"\n\nfunc One() int { return int(C.one()) }\n")
	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.externalImporter(); err != nil {
		t.Fatal(err)
	}
	pkg, found, _ := m.targetSourcePackage(filepath.Join(root, "cg"))
	if !found {
		t.Fatal("no cg package")
	}
	if len(pkg.syntax.outside) == 0 {
		t.Fatalf("cg's compiled files %v include no cgo output from the build cache", pkg.syntax.filenames)
	}
	if err := os.RemoveAll(cache); err != nil {
		t.Fatal(err)
	}
	syntax := pkg.syntax.parsed()
	if len(syntax.metadataErrors) != 0 || len(syntax.invariantErrors) != 0 {
		t.Fatalf("cg parsed after a cache trim: %s %v", formatErrors(syntax.metadataErrors), syntax.invariantErrors)
	}
	if len(syntax.syntaxByFile) != len(pkg.syntax.filenames) {
		t.Fatalf("cg retained %d files of %d", len(syntax.syntaxByFile), len(pkg.syntax.filenames))
	}
}
