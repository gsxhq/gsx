package codegen

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/gsxhq/gsx/internal/diag"
)

// TestGoOverrideEditsMatchFreshAnalysis drives one warm Module through a
// sequence of unsaved authored-Go edits and, after each, compares every gsx
// package's generated output and diagnostics with a fresh Module given the
// same buffers. Edits whose load header is unchanged must stay warm (no
// packages.Load, unrelated packages keep their retained analysis); edits that
// change what cmd/go reads must reload.
//
// Each comparison opens a fresh Module, a packages.Load apiece: the fresh
// analysis is the oracle, so it cannot be shared.
func TestGoOverrideEditsMatchFreshAnalysis(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot(t)+"\n")
	writeFile(t, root, "model/model.go", "package model\n\ntype Label string\n\nfunc Format(l Label) string { return string(l) }\n")
	writeFile(t, root, "model/tagged.go", "//go:build gsxoff\n\npackage model\n\nfunc Tagged() string { return \"off\" }\n")
	writeFile(t, root, "model/model_test.go", "package model\n\nimport \"testing\"\n\nfunc TestFormat(t *testing.T) {}\n")
	writeFile(t, root, "page/helper.go", "package page\n\nfunc helperText() string { return \"h\" }\n")
	writeFile(t, root, "page/page.gsx", "package page\n\nimport \"example.com/app/model\"\n\ncomponent Page(label model.Label) { <p>{model.Format(label)}{helperText()}</p> }\n")
	writeFile(t, root, "site/site.gsx", "package site\n\nimport \"example.com/app/page\"\n\ncomponent Home() { <page.Page label=\"x\"/> }\n")
	writeFile(t, root, "unrelated/aside.gsx", "package unrelated\n\ncomponent Aside() { <aside>unrelated</aside> }\n")

	modelGo := filepath.Join(root, "model", "model.go")
	taggedGo := filepath.Join(root, "model", "tagged.go")
	modelTest := filepath.Join(root, "model", "model_test.go")
	extraGo := filepath.Join(root, "model", "extra.go")
	helperGo := filepath.Join(root, "page", "helper.go")
	pageDir := filepath.Join(root, "page")
	unrelatedDir := filepath.Join(root, "unrelated")
	gsxDirs := []string{pageDir, filepath.Join(root, "site"), unrelatedDir}

	open := func(t *testing.T) *Module {
		t.Helper()
		m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// observe renders everything a consumer reads for each gsx package: the
	// generated files and diagnostics of Generate, and Package's diagnostics.
	observe := func(t *testing.T, m *Module) (string, bool) {
		t.Helper()
		var b strings.Builder
		failing := false
		for _, dir := range gsxDirs {
			rel, _ := filepath.Rel(root, dir)
			files, diags, err := m.Generate(dir)
			fmt.Fprintf(&b, "== generate %s err=%v\n", rel, err)
			failing = failing || err != nil || len(diags) != 0
			names := make([]string, 0, len(files))
			for name := range files {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				fmt.Fprintf(&b, "-- %s\n%s\n", name, files[name])
			}
			writeDiags(&b, root, diags)
			result, err := m.Package(dir)
			fmt.Fprintf(&b, "== package %s err=%v\n", rel, err)
			failing = failing || err != nil
			if result != nil {
				writeDiags(&b, root, result.Diags)
				failing = failing || len(result.Diags) != 0
			}
		}
		return b.String(), failing
	}

	warm := open(t)
	overrides := map[string][]byte{}
	baseline, failing := observe(t, warm)
	if failing {
		t.Fatalf("baseline is not clean:\n%s", baseline)
	}

	type step struct {
		name  string
		path  string
		src   string // "" clears the override
		warm  bool
		fails bool // the edit must surface diagnostics somewhere
	}
	steps := []step{
		{name: "body edit", path: modelGo, src: "package model\n\ntype Label string\n\nfunc Format(l Label) string { return \"[\" + string(l) + \"]\" }\n", warm: true},
		{name: "type change breaks dependants", path: modelGo, src: "package model\n\ntype Label int\n\nfunc Format(l Label) string { return \"\" }\n", warm: true, fails: true},
		{name: "clear back to saved", path: modelGo, warm: true},
		{name: "companion body edit", path: helperGo, src: "package page\n\nfunc helperText() string { return \"h2\" }\n", warm: true},
		{name: "companion signature change", path: helperGo, src: "package page\n\nfunc helperText(n int) string { return \"h2\" }\n", warm: true, fails: true},
		{name: "companion restored", path: helperGo, src: "package page\n\nfunc helperText() string { return \"h3\" }\n", warm: true},
		{name: "excluded file body edit", path: taggedGo, src: "//go:build gsxoff\n\npackage model\n\nfunc Tagged() string { return \"still off\" }\n", warm: true},
		{name: "test file body edit", path: modelTest, src: "package model\n\nimport \"testing\"\n\nfunc TestFormat(t *testing.T) { t.Log(\"x\") }\n", warm: true},
		{name: "import edit", path: modelGo, src: "package model\n\nimport \"strings\"\n\ntype Label string\n\nfunc Format(l Label) string { return strings.ToUpper(string(l)) }\n"},
		{name: "build-tag edit", path: taggedGo, src: "//go:build !gsxoff\n\npackage model\n\nfunc Tagged() string { return \"on\" }\n"},
		{name: "add file", path: extraGo, src: "package model\n\nfunc Extra() Label { return \"extra\" }\n"},
		{name: "add file that breaks dependants", path: extraGo, src: "package model\n\nfunc Extra() Label { return \"extra\" }\n\nfunc Format() {}\n", warm: true, fails: true},
		{name: "remove file", path: extraGo},
		{name: "parse error", path: modelGo, src: "package model\n\nimport \"strings\"\n\ntype Label string\n\nfunc Format(l Label) string { return strings.ToUpper(\n", fails: true},
		{name: "repair parse error", path: modelGo, src: "package model\n\nimport \"strings\"\n\ntype Label string\n\nfunc Format(l Label) string { return strings.ToLower(string(l)) }\n"},
	}
	for _, s := range steps {
		loads := warm.externalLoads()
		unrelated, err := warm.Package(unrelatedDir)
		if err != nil {
			t.Fatalf("%s: Package(unrelated): %v", s.name, err)
		}
		if s.src == "" {
			delete(overrides, s.path)
			if _, err := warm.ClearOverride(s.path); err != nil {
				t.Fatalf("%s: ClearOverride: %v", s.name, err)
			}
		} else {
			overrides[s.path] = []byte(s.src)
			warm.SetOverride(s.path, []byte(s.src))
		}
		// The first analysis after the edit settles it.
		if _, err := warm.Package(pageDir); err != nil {
			t.Fatalf("%s: Package(page): %v", s.name, err)
		}
		reloads := warm.externalLoads() - loads
		after, err := warm.Package(unrelatedDir)
		if err != nil {
			t.Fatalf("%s: Package(unrelated) after edit: %v", s.name, err)
		}
		if s.warm {
			if reloads != 0 {
				t.Errorf("%s: %d packages.Load calls, want 0 (the load header is unchanged)", s.name, reloads)
			}
			if after != unrelated {
				t.Errorf("%s: the unrelated package lost its retained analysis", s.name)
			}
		} else if reloads != 1 {
			t.Errorf("%s: %d packages.Load calls, want 1 (cmd/go's view changed)", s.name, reloads)
		}

		got, failing := observe(t, warm)
		fresh := open(t)
		for path, src := range overrides {
			fresh.SetOverride(path, src)
		}
		want, _ := observe(t, fresh)
		if got != want {
			t.Fatalf("%s: warm Module disagrees with a fresh analysis\n--- warm\n%s\n--- fresh\n%s", s.name, got, want)
		}
		if failing != s.fails {
			t.Fatalf("%s: diagnostics present = %v, want %v:\n%s", s.name, failing, s.fails, got)
		}
	}
}

// TestGoOverrideSurvivesWithdrawnGSXReload replays an interleaving the LSP
// can produce, since it calls SetOverride outside the analysis gate: a .go edit is
// pending while a .gsx import edit has already scheduled a reload; the next
// analysis settles the .go edit into that reload; then, before the reload
// runs, a concurrent .gsx edit withdraws its reason. The .go edit must still
// reach the world. It shares no fixture with the test above because it needs
// a Module whose only pending work is this interleaving.
func TestGoOverrideSurvivesWithdrawnGSXReload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	root := t.TempDir()
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot(t)+"\n")
	writeFile(t, root, "model/model.go", "package model\n\ntype Label string\n\nfunc Format(l Label) string { return string(l) }\n")
	pageSrc := "package page\n\nimport \"example.com/app/model\"\n\ncomponent Page(label model.Label) { <p>{model.Format(label)}</p> }\n"
	writeFile(t, root, "page/page.gsx", pageSrc)
	pageDir := filepath.Join(root, "page")
	pageGsx := filepath.Join(pageDir, "page.gsx")
	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := m.Package(pageDir); err != nil || len(r.Diags) != 0 {
		t.Fatalf("baseline: err=%v diags=%v", err, r.Diags)
	}
	// An import outside the loaded world schedules a reload for a .gsx reason.
	m.SetOverride(pageGsx, []byte("package page\n\nimport (\n\t\"encoding/xml\"\n\t\"example.com/app/model\"\n)\n\nvar _ = xml.Header\n\ncomponent Page(label model.Label) { <p>{model.Format(label)}</p> }\n"))
	m.SetOverride(filepath.Join(root, "model", "model.go"), []byte("package model\n\ntype Label string\n\nfunc Format(l Label, n int) string { return string(l) }\n"))
	m.gate.enterMutation()
	m.settleGoOverrides() // the first half of maybeRebuildFset
	m.gate.exitMutation()
	m.SetOverride(pageGsx, []byte(pageSrc)) // withdraws the .gsx reason
	r, err := m.Package(pageDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Diags) == 0 {
		t.Fatal("the pending .go edit was lost: page still type-checks against the old model.Format")
	}
}

func writeDiags(b *strings.Builder, root string, diags []diag.Diagnostic) {
	for _, d := range diags {
		file, _ := filepath.Rel(root, d.Start.Filename)
		fmt.Fprintf(b, "%s:%d:%d-%d:%d %v %s %s\n", file, d.Start.Line, d.Start.Column, d.End.Line, d.End.Column, d.Severity, d.Code, d.Message)
	}
}
