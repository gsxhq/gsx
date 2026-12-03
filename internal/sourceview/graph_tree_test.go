package sourceview

import (
	"strings"
	"testing"
)

// TestGraphWitnessTree pins the ./... witness: it covers every directory the
// walk can reach, so a new package directory or a directory's first Go file
// changes it while the Dirs-only witness of the same graph stays put; the
// manifest and disk sides agree on an unchanged tree; and a hidden, testdata
// or nested-module subtree does not reach it.
func TestGraphWitnessTree(t *testing.T) {
	dirs := GraphWitnessInput{Dirs: []string{"a", "b"}}
	tree := GraphWitnessInput{Dirs: dirs.Dirs, Tree: true}
	root := writeWitnessFixture(t)
	manifest := buildWitnessManifest(t, root)
	wantDirs, wantTree := graphWitness(t, manifest, dirs), graphWitness(t, manifest, tree)
	if wantDirs == wantTree {
		t.Fatal("Tree does not change the witness")
	}
	if disk, err := manifest.DiskGraphWitness(tree); err != nil || disk != wantTree {
		t.Fatalf("DiskGraphWitness(tree) = %s, %v; want GraphWitness %s on an unchanged tree", disk, err, wantTree)
	}

	for _, change := range []struct {
		name, pre, rel, contents string
		changes                  bool
	}{
		{"new package dir", "", "g/g.go", "package g\n", true},
		{"first Go file in a data dir", "docs/readme.txt", "docs/d.go", "package docs\n", true},
		{"hidden dir", "", ".hidden/new/n.go", "package n\n", false},
		{"nested module", "", "nested/m/m.go", "package m\n", false},
	} {
		t.Run(change.name, func(t *testing.T) {
			root := writeWitnessFixture(t)
			if change.pre != "" {
				writeTestFile(t, root, change.pre, "data\n")
			}
			before := buildWitnessManifest(t, root)
			beforeDirs, beforeTree := graphWitness(t, before, dirs), graphWitness(t, before, tree)
			writeTestFile(t, root, change.rel, change.contents)
			after := buildWitnessManifest(t, root)
			if got := graphWitness(t, after, dirs); got != beforeDirs {
				t.Fatal("the Dirs-only witness changed")
			}
			if got := graphWitness(t, after, tree); (got != beforeTree) != change.changes {
				t.Fatalf("tree witness changed = %v, want %v", got != beforeTree, change.changes)
			}
			// The store-time disk read sees what a later manifest sees.
			if disk, err := before.DiskGraphWitness(tree); err != nil || (disk != beforeTree) != change.changes {
				t.Fatalf("DiskGraphWitness over the old manifest changed = %v (%v), want %v", disk != beforeTree, err, change.changes)
			}
		})
	}

	// A package directory holding non-Go source cannot be witnessed without
	// reading its build constraints, so a tree containing one is
	// unavailable; non-Go source where no Go file is (installed C headers,
	// say) is not a package, and witnessed as such.
	writeTestFile(t, root, "include/x.h", "int x;\n")
	if _, err := buildWitnessManifest(t, root).GraphWitness(tree); err != nil {
		t.Fatalf("tree with headers in a Go-less dir: %v", err)
	}
	writeTestFile(t, root, "c/c.go", "package c\n")
	writeTestFile(t, root, "c/c.s", "TEXT ·f(SB),0,$0\n")
	if _, err := buildWitnessManifest(t, root).GraphWitness(tree); err == nil || !strings.Contains(err.Error(), "non-Go source") {
		t.Fatalf("tree with assembly in a package: err %v, want witness unavailable", err)
	}
}

// TestDecodeGraphDuplicateVariants pins DecodeGraph's resolution of the
// duplicate entries go list -e prints for an invalid import, as go/packages
// resolves them.
func TestDecodeGraphDuplicateVariants(t *testing.T) {
	const listing = `{"ImportPath": "example.com/app/cmd", "Name": "main", "Error": {"ImportStack": ["example.com/app/a", "example.com/app/cmd"], "Pos": "a/a.go:3:8", "Err": "import \"example.com/app/cmd\" is a program, not an importable package"}}
{"ImportPath": "example.com/app/cmd", "Name": "main", "Dir": "/m/cmd"}
{"ImportPath": "example.com/app/a", "Name": "a", "Dir": "/m/a", "Imports": ["example.com/app/cmd"]}
{"ImportPath": "example.com/app/b", "Name": "b", "Dir": "/m/b"}
{"ImportPath": "example.com/app/b", "Name": "b", "Dir": "/m/b", "Error": {"Err": "later variant"}}
`
	graph, err := DecodeGraph(strings.NewReader(listing))
	if err != nil {
		t.Fatal(err)
	}
	if cmd := graph["example.com/app/cmd"]; cmd.Error != nil || cmd.Dir != "/m/cmd" {
		t.Fatalf("cmd = %+v, want the error-free variant", cmd)
	}
	a := graph["example.com/app/a"]
	if len(a.ImporterErrors) != 1 || !strings.Contains(a.ImporterErrors[0].Err, "not an importable package") {
		t.Fatalf("a.ImporterErrors = %+v, want the program-import error attributed to its importer", a.ImporterErrors)
	}
	if b := graph["example.com/app/b"]; b.Error != nil {
		t.Fatalf("b = %+v, want the first, error-free variant", b)
	}
	if !graph.HasErrors() {
		t.Fatal("HasErrors = false with an importer error")
	}
	if _, err := DecodeGraph(strings.NewReader(`{"ImportPath": "x", "Dir": "/1"}
{"ImportPath": "x", "Dir": "/2"}
`)); err == nil {
		t.Fatal("two conflicting error-free variants decoded without error")
	}
}
