package sourceview

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeWitnessFixture lays out the module every witness test starts from.
func writeWitnessFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n")
	writeTestFile(t, root, "a/x.go", "package a\n\nimport \"strings\"\n\nfunc X() string { return strings.ToUpper(\"x\") }\n")
	writeTestFile(t, root, "a/embed.go", "package a\n\nimport \"embed\"\n\n//go:embed data.txt\nvar data string\n\n//go:embed assets/*\nvar assets embed.FS\n\n//go:embed static\nvar static embed.FS\n")
	writeTestFile(t, root, "a/data.txt", "data\n")
	writeTestFile(t, root, "a/static/one.txt", "one\n")
	writeTestFile(t, root, "a/static/sub/two.txt", "two\n")
	writeTestFile(t, root, "a/assets/sub/one.txt", "one\n")
	writeTestFile(t, root, "a/assets/.keep", "")
	writeTestFile(t, root, "a/static/.well-known/w.txt", "w\n")
	writeTestFile(t, root, "a/static/_hidden/h.txt", "h\n")
	writeTestFile(t, root, "a/mid.go", "package a\n\nimport _ \"embed\"\n\nvar mid string //go:embed data.txt\n")
	writeTestFile(t, root, "root.go", "package app\n\nimport \"embed\"\n\n//go:embed rootstatic\nvar root embed.FS\n")
	writeTestFile(t, root, "rootstatic/r.txt", "r\n")
	writeTestFile(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	writeTestFile(t, root, "f/f.go", "package f\n\nimport \"embed\"\n\n//go:embed all:static\nvar static embed.FS\n")
	writeTestFile(t, root, "f/static/s.txt", "s\n")
	writeTestFile(t, root, "f/static/_private/p.txt", "p\n")
	writeTestFile(t, root, "f/static/.vite/manifest.json", "{}\n")
	writeTestFile(t, root, "e/e.go", "package e\n\nimport \"embed\"\n\n//go:embed .well-known\nvar wk embed.FS\n")
	writeTestFile(t, root, "e/.well-known/x.txt", "x\n")
	if err := os.MkdirAll(filepath.Join(root, "a", "static", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "a/notes.txt", "notes\n")
	writeTestFile(t, root, "a/x_test.go", "package a\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n")
	writeTestFile(t, root, "a/page.gsx", "package a\ncomponent Page() { <p/> }\n")
	writeTestFile(t, root, "a/page.x.go", "package a\n\n// generated v1\n")
	writeTestFile(t, root, "b/b.go", "package b\n\nimport \"example.com/app/a\"\n\nvar _ = a.X\n")
	writeTestFile(t, root, "testdata/x/x.go", "package x\n")
	writeTestFile(t, root, "nested/go.mod", "module example.com/app/nested\n")
	writeTestFile(t, root, "nested/n/n.go", "package n\n")
	writeTestFile(t, root, ".hidden/h/h.go", "package h\n")
	return root
}

func buildWitnessManifest(t *testing.T, root string) *Manifest {
	t.Helper()
	manifest, err := Build(BuildOptions{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func graphWitness(t *testing.T, manifest *Manifest, input GraphWitnessInput) string {
	t.Helper()
	digest, err := manifest.GraphWitness(input)
	if err != nil {
		t.Fatalf("GraphWitness(%v): %v", input, err)
	}
	return digest
}

func TestGraphWitnessDetectsGraphInputs(t *testing.T) {
	ab := GraphWitnessInput{Dirs: []string{"a", "b"}}
	tests := []struct {
		name  string
		input GraphWitnessInput
		// setup, when set, runs before the base digest.
		setup func(t *testing.T, root string)
		edit  func(t *testing.T, root string)
		same  bool
	}{
		{name: "body edit", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x.go", "package a\n\nimport \"strings\"\n\nfunc X() string { return strings.ToLower(\"y\") }\n")
		}},
		{name: "import added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x.go", "package a\n\nimport (\n\t\"fmt\"\n\t\"strings\"\n)\n\nvar _ = fmt.Sprint\n\nfunc X() string { return strings.ToUpper(\"x\") }\n")
		}},
		{name: "build constraint added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x.go", "//go:build linux\n\npackage a\n\nimport \"strings\"\n\nfunc X() string { return strings.ToUpper(\"x\") }\n")
		}},
		{name: "header line ending changed", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x.go", "package a\r\n\nimport \"strings\"\n\nfunc X() string { return strings.ToUpper(\"x\") }\n")
		}},
		{name: "go file added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/y.go", "package a\n")
		}},
		{name: "go file removed", input: ab, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "b/b.go")
		}},
		{name: "syso file added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x_amd64.syso", "\x00")
		}},
		{name: "empty dir created under embedded glob", input: ab, edit: func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, "a", "assets", "empty"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "bad name added in walked embed subdir", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/empty/bad\"name.txt", "x\n")
		}},
		{name: "deep embed subtree file added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/sub/three.txt", "3\n")
		}},
		{name: "nested module created in embed subtree", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/sub/go.mod", "module example.com/app/a/static/sub\n")
		}},
		{name: "root embed beside .git", input: GraphWitnessInput{Dirs: []string{"."}}, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, ".git/index", "i\n")
		}},
		{name: "root embed dir file added", input: GraphWitnessInput{Dirs: []string{"."}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "rootstatic/s.txt", "s\n")
		}},
		{name: "dot dir under embedded dir is skipped", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.well-known/x.txt", "x\n")
		}},
		{name: "underscore dir under embedded dir is skipped", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/_hidden/i.txt", "i\n")
		}},
		{name: "dot file under embedded dir is skipped", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.DS_Store", "x")
		}},
		{name: "vcs dir created under embedded dir", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.git/HEAD", "ref\n")
		}},
		{name: "file added to existing vcs dir under embedded dir", input: ab, same: true, setup: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.git/HEAD", "ref\n")
		}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.git/index", "i\n")
		}},
		{name: "hidden dir renamed under embedded dir", input: ab, edit: func(t *testing.T, root string) {
			if err := os.Rename(filepath.Join(root, "a", "static", "_hidden"), filepath.Join(root, "a", "static", "_other")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "bad-name dir under embedded dir gains a file", input: ab, setup: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/bad\"dir/one.txt", "1\n")
		}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/bad\"dir/two.txt", "2\n")
		}},
		{name: "bad-name dir matched by embed glob gains a file", input: ab, setup: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/assets/bad\"dir/one.txt", "1\n")
		}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/assets/bad\"dir/two.txt", "2\n")
		}},
		{name: "hidden bad-name file added under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/static/.hg", "x\n")
		}},
		{name: "underscore dir under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/static/_private/q.txt", "q\n")
		}},
		{name: "file added to dot dir under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/static/.vite/chunk.json", "{}\n")
		}},
		{name: "file removed from dot dir under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "f/static/.vite/manifest.json")
		}},
		{name: "file renamed in dot dir under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			if err := os.Rename(filepath.Join(root, "f/static/.vite/manifest.json"), filepath.Join(root, "f/static/.vite/m.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "body edit beside all: embedded dot dir", input: GraphWitnessInput{Dirs: []string{"f"}}, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/f.go", "package f\n\nimport \"embed\"\n\n//go:embed all:static\nvar static embed.FS\n\nfunc F() {}\n")
		}},
		{name: "nested module in dot dir under all: embedded dir", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/static/.vite/mod/go.mod", "module example.com/m\n")
		}},
		{name: "sibling added beside embedded file in dot dir", input: GraphWitnessInput{Dirs: []string{"b"}, EmbedFiles: []string{"f/static/.vite/manifest.json"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "f/static/.vite/chunk.json", "{}\n")
		}},
		{name: "dot dir under all: embedded dir removed", input: GraphWitnessInput{Dirs: []string{"f"}}, edit: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "f", "static", ".vite")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "dot dir under non-all embedded dir is skipped", input: ab, same: true, setup: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.vite/x.json", "{}\n")
		}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/.vite/y.json", "{}\n")
		}},
		{name: "file added to dot dir named by pattern", input: GraphWitnessInput{Dirs: []string{"e"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "e/.well-known/y.txt", "y\n")
		}},
		{name: "nested dir added in dot dir named by pattern", input: GraphWitnessInput{Dirs: []string{"e"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "e/.well-known/sub/z.txt", "z\n")
		}},
		{name: "dot file matched by glob added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/assets/.other", "")
		}},
		{name: "dot file matched by glob removed", input: ab, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "a/assets/.keep")
		}},
		{name: "mid-line embed comment edited", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/mid.go", "package a\n\nimport _ \"embed\"\n\nvar mid string //go:embed missing.txt\n")
		}},
		{name: "unrelated sibling of embedded dir added", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/other/o.txt", "o\n")
		}},
		{name: "subdir created in non-embedding dir", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "b/sub/s.txt", "s\n")
		}},
		// A _test.go header can fail a live go list (a third package name, a
		// broken import block, import "C"), so test files are witnessed like
		// any other Go file; only their bodies are free.
		{name: "test file added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/y_test.go", "package zzz\n")
		}},
		{name: "test file header edited", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x_test.go", "package a\n\nimport \"C\"\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n")
		}},
		{name: "test file body edited", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/x_test.go", "package a\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"x\") }\n")
		}},
		{name: "embed line edited", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/embed.go", "package a\n\nimport _ \"embed\"\n\n//go:embed data.txt other.txt\nvar data string\n")
		}},
		{name: "embed target deleted", input: GraphWitnessInput{Dirs: ab.Dirs, EmbedFiles: []string{"a/data.txt"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "a/data.txt")
		}},
		{name: "file added to embedded subdirectory", input: GraphWitnessInput{Dirs: ab.Dirs, EmbedFiles: []string{"a/static/one.txt"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/two.txt", "two\n")
		}},
		{name: "file removed beside an embedded file", input: GraphWitnessInput{Dirs: []string{"b"}, EmbedFiles: []string{"a/data.txt"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "a/notes.txt")
		}},
		{name: "nested go.mod added", input: ab, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/go.mod", "module example.com/app/a\n")
		}},
		{name: "ancestor go.mod added", input: GraphWitnessInput{Dirs: []string{"a/sub"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/go.mod", "module example.com/app/a\n")
		}},
		{name: "shadow dir created", input: GraphWitnessInput{Dirs: []string{"a", "b", "c"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "c/c.go", "package c\n")
		}},
		{name: "shadow dir under nested module", input: GraphWitnessInput{Dirs: []string{"a", "nested/n"}}, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "nested/n/n.go", "package n\n\nimport \"fmt\"\n")
		}},
		{name: "nested module boundary removed", input: GraphWitnessInput{Dirs: []string{"a", "nested/n"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "nested/go.mod")
		}},
		{name: "testdata header edited", input: GraphWitnessInput{Dirs: []string{"testdata/x"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "testdata/x/x.go", "package x\n\nimport \"fmt\"\n")
		}},
		{name: "paired output regenerated", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/page.x.go", "package a\n\nimport \"fmt\"\n\n// generated v2\nvar _ = fmt.Sprint\n")
		}},
		{name: "paired output deleted", input: ab, same: true, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "a/page.x.go")
		}},
		{name: "unrelated dir edited", input: ab, same: true, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "testdata/x/y.go", "package x\n")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writeWitnessFixture(t)
			if test.setup != nil {
				test.setup(t, root)
			}
			base := graphWitness(t, buildWitnessManifest(t, root), test.input)
			test.edit(t, root)
			got := graphWitness(t, buildWitnessManifest(t, root), test.input)
			if (got == base) != test.same {
				t.Fatalf("digest same = %v, want %v", got == base, test.same)
			}
		})
	}
}

func TestGraphWitnessIsOrderAndCheckoutIndependent(t *testing.T) {
	input := GraphWitnessInput{Dirs: []string{"b", "a", "c"}, EmbedFiles: []string{"a/data.txt"}}
	first := graphWitness(t, buildWitnessManifest(t, writeWitnessFixture(t)), input)
	reordered := GraphWitnessInput{Dirs: []string{"c", "a", "b"}, EmbedFiles: input.EmbedFiles}
	if second := graphWitness(t, buildWitnessManifest(t, writeWitnessFixture(t)), reordered); second != first {
		t.Fatalf("digest differs across checkouts or Dirs order: %s vs %s", first, second)
	}
}

func TestDiskGraphWitnessMatchesManifest(t *testing.T) {
	input := GraphWitnessInput{Dirs: []string{"a", "b", "c", "e", "f", "nested/n", "testdata/x"}, EmbedFiles: []string{"a/data.txt", "a/missing.txt", "a/static/one.txt", "e/.well-known/x.txt", "f/static/.vite/manifest.json"}}
	root := writeWitnessFixture(t)
	// Walked bad-name and skipped hidden directories agree on both sides.
	writeTestFile(t, root, "a/static/bad\"dir/one.txt", "1\n")
	writeTestFile(t, root, "a/assets/bad\"dir/one.txt", "1\n")
	writeTestFile(t, root, "f/static/.git/HEAD", "ref\n")
	manifest := buildWitnessManifest(t, root)
	want := graphWitness(t, manifest, input)
	got, err := manifest.DiskGraphWitness(input)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("DiskGraphWitness = %s, want GraphWitness %s on an unchanged tree", got, want)
	}

	// A regenerated paired output is witnessed by its overlay bytes on both sides.
	writeTestFile(t, root, "a/page.x.go", "package a\n\nimport \"fmt\"\n")
	writeTestFile(t, root, "a/x.go", "package a\n\nimport \"strings\"\n\nfunc X() string { return strings.Repeat(\"x\", 2) }\n")
	if got, err := manifest.DiskGraphWitness(input); err != nil || got != want {
		t.Fatalf("after overlay/body edits DiskGraphWitness = %s, %v; want %s", got, err, want)
	}

	writeTestFile(t, root, "b/b.go", "package b\n\nimport (\n\t\"fmt\"\n\t\"example.com/app/a\"\n)\n\nvar _ = a.X\nvar _ = fmt.Sprint\n")
	got, err = manifest.DiskGraphWitness(input)
	if err != nil {
		t.Fatal(err)
	}
	if got == want {
		t.Fatal("DiskGraphWitness unchanged after a header edit on disk")
	}
	if again := graphWitness(t, manifest, input); again != want {
		t.Fatal("GraphWitness read disk: it changed after a disk edit")
	}
}

func TestDiskGraphWitnessSeesDiskStructure(t *testing.T) {
	tests := []struct {
		name  string
		input GraphWitnessInput
		edit  func(t *testing.T, root string)
	}{
		{name: "file added", input: GraphWitnessInput{Dirs: []string{"a"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/notes2.txt", "\n")
		}},
		{name: "embed subtree dir added", input: GraphWitnessInput{Dirs: []string{"a"}}, edit: func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, "a", "static", "empty2"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "dir removed", input: GraphWitnessInput{Dirs: []string{"b"}}, edit: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "go.mod added", input: GraphWitnessInput{Dirs: []string{"a"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/go.mod", "module example.com/app/a\n")
		}},
		{name: "nested boundary removed", input: GraphWitnessInput{Dirs: []string{"nested/n"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "nested/go.mod")
		}},
		{name: "embed target deleted", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"a/data.txt"}}, edit: func(t *testing.T, root string) {
			removeTestFile(t, root, "a/data.txt")
		}},
		{name: "file added to embedded subdirectory", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"a/static/one.txt"}}, edit: func(t *testing.T, root string) {
			writeTestFile(t, root, "a/static/two.txt", "two\n")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writeWitnessFixture(t)
			manifest := buildWitnessManifest(t, root)
			want := graphWitness(t, manifest, test.input)
			test.edit(t, root)
			got, err := manifest.DiskGraphWitness(test.input)
			if err == nil && got == want {
				t.Fatal("DiskGraphWitness equals the manifest digest after a disk edit")
			}
		})
	}
}

func TestGraphWitnessUnavailable(t *testing.T) {
	tests := []struct {
		name     string
		input    GraphWitnessInput
		manifest func(t *testing.T, root string) *Manifest
		// diskReadable rows change the disk after the manifest: a fresh disk
		// read sees a consistent tree, and only the manifest is unavailable.
		diskReadable bool
	}{
		{name: "unimportable dir", input: GraphWitnessInput{Dirs: []string{".hidden/h"}}},
		{name: "vendor dir", input: GraphWitnessInput{Dirs: []string{"vendor/example.com/v"}}, manifest: func(t *testing.T, root string) *Manifest {
			writeTestFile(t, root, "vendor/example.com/v/v.go", "package v\n")
			return buildWitnessManifest(t, root)
		}},
		{name: "dir created after build", input: GraphWitnessInput{Dirs: []string{"c"}}, diskReadable: true, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			writeTestFile(t, root, "c/c.go", "package c\n")
			return manifest
		}},
		{name: "subdir created after refresh", input: GraphWitnessInput{Dirs: []string{"a/sub"}}, diskReadable: true, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			writeTestFile(t, root, "a/sub/s.go", "package sub\n")
			refreshed, err := manifest.RefreshDirs([]string{filepath.Join(root, "a")})
			if err != nil {
				t.Fatal(err)
			}
			return refreshed
		}},
		{name: "override in unlisted dir", input: GraphWitnessInput{Dirs: []string{"a"}}, manifest: func(t *testing.T, root string) *Manifest {
			manifest, err := buildWitnessManifest(t, root).WithOverrides(map[string][]byte{
				filepath.Join(root, "fresh", "f.go"): []byte("package fresh\n"),
			})
			if err != nil {
				t.Fatal(err)
			}
			return manifest
		}},
		{name: "unreadable go file", input: GraphWitnessInput{Dirs: []string{"a"}}, manifest: func(t *testing.T, root string) *Manifest {
			path := filepath.Join(root, "a", "x.go")
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
			return buildWitnessManifest(t, root)
		}},
		{name: "escaping dir", input: GraphWitnessInput{Dirs: []string{"../a"}}},
		{name: "unclean dir", input: GraphWitnessInput{Dirs: []string{"a/../b"}}},
		{name: "absolute dir", input: GraphWitnessInput{Dirs: []string{"/a"}}},
		{name: "embed file under nested module", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"nested/n/n.go"}}},
		{name: "embed file in dir created after build", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"a/later/l.txt"}}, diskReadable: true, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			writeTestFile(t, root, "a/later/l.txt", "l\n")
			return manifest
		}},
		{name: "embed file in absent dir", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"a/gone/g.txt"}}},
		{name: "c source present", input: GraphWitnessInput{Dirs: []string{"b"}}, manifest: func(t *testing.T, root string) *Manifest {
			writeTestFile(t, root, "b/x.c", "//go:build ignore\n\nint x;\n")
			return buildWitnessManifest(t, root)
		}},
		{name: "assembly source present", input: GraphWitnessInput{Dirs: []string{"b"}}, manifest: func(t *testing.T, root string) *Manifest {
			writeTestFile(t, root, "b/x.S", "\n")
			return buildWitnessManifest(t, root)
		}},
		{name: "embed subtree subdir unlisted after refresh", input: GraphWitnessInput{Dirs: []string{"a"}}, diskReadable: true, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			writeTestFile(t, root, "a/static/new/n.txt", "n\n")
			refreshed, err := manifest.RefreshDirs([]string{filepath.Join(root, "a", "static")})
			if err != nil {
				t.Fatal(err)
			}
			return refreshed
		}},
		{name: "glob matches a symlink", input: GraphWitnessInput{Dirs: []string{"a"}}, manifest: func(t *testing.T, root string) *Manifest {
			if err := os.Symlink("../data.txt", filepath.Join(root, "a", "assets", "link")); err != nil {
				t.Fatal(err)
			}
			return buildWitnessManifest(t, root)
		}},
		{name: "pattern enters a nested module", input: GraphWitnessInput{Dirs: []string{"e"}}, manifest: func(t *testing.T, root string) *Manifest {
			writeTestFile(t, root, "e/e.go", "package e\n\nimport \"embed\"\n\n//go:embed mod/x.txt\nvar x embed.FS\n")
			writeTestFile(t, root, "e/mod/go.mod", "module example.com/app/e/mod\n")
			writeTestFile(t, root, "e/mod/x.txt", "x\n")
			return buildWitnessManifest(t, root)
		}},
		{name: "escaping embed file", input: GraphWitnessInput{Dirs: []string{"a"}, EmbedFiles: []string{"../data.txt"}}},
		{name: "refreshed listing of skipped dir", input: GraphWitnessInput{Dirs: []string{"a"}}, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			manifest.dirListings["nested"] = freezeListing("nested", []string{"go.mod"}, nil, nil)
			return manifest
		}},
		{name: "listing outside the root", input: GraphWitnessInput{Dirs: []string{"a"}}, manifest: func(t *testing.T, root string) *Manifest {
			manifest := buildWitnessManifest(t, root)
			manifest.dirListings["../elsewhere/a"] = freezeListing("../elsewhere/a", []string{"x.go"}, nil, nil)
			return manifest
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writeWitnessFixture(t)
			var manifest *Manifest
			if test.manifest != nil {
				manifest = test.manifest(t, root)
			} else {
				manifest = buildWitnessManifest(t, root)
			}
			if _, err := manifest.GraphWitness(test.input); !errors.Is(err, ErrWitnessUnavailable) {
				t.Fatalf("GraphWitness err = %v, want ErrWitnessUnavailable", err)
			}
			if test.diskReadable {
				return
			}
			if _, err := manifest.DiskGraphWitness(test.input); !errors.Is(err, ErrWitnessUnavailable) {
				t.Fatalf("DiskGraphWitness err = %v, want ErrWitnessUnavailable", err)
			}
		})
	}
}

func removeTestFile(t *testing.T, root, rel string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}

func TestGraphStatPaths(t *testing.T) {
	root := writeWitnessFixture(t)
	manifest := buildWitnessManifest(t, root)
	physical := manifest.PhysicalRoot()
	got := manifest.GraphStatPaths()
	if !slices.IsSorted(got) {
		t.Fatalf("GraphStatPaths not sorted: %v", got)
	}
	for _, rel := range []string{".", "a", "a/static", "testdata/x", "a/x.go", "a/page.x.go", "b/b.go", "go.mod", "go.sum"} {
		if p := filepath.Join(physical, filepath.FromSlash(rel)); !slices.Contains(got, p) {
			t.Errorf("GraphStatPaths lacks %s", p)
		}
	}
	for _, rel := range []string{"a/data.txt", "a/page.gsx", ".hidden/h", ".hidden/h/h.go", "nested/n/n.go"} {
		if p := filepath.Join(physical, filepath.FromSlash(rel)); slices.Contains(got, p) {
			t.Errorf("GraphStatPaths has %s", p)
		}
	}
}

func TestUnwalkedListingsReplayWhatWasCaptured(t *testing.T) {
	input := GraphWitnessInput{Dirs: []string{"a", "e", "f"}, EmbedFiles: []string{"e/.well-known/x.txt", "f/static/.vite/manifest.json"}}
	root := writeWitnessFixture(t)
	manifest := buildWitnessManifest(t, root)
	physical := manifest.PhysicalRoot()
	captured := manifest.CaptureUnwalkedListings()
	paths := captured.Paths()
	if !slices.IsSorted(paths) {
		t.Fatalf("Paths not sorted: %v", paths)
	}
	for _, rel := range []string{"f/static/.vite", "e/.well-known"} {
		if p := filepath.Join(physical, filepath.FromSlash(rel)); !slices.Contains(paths, p) {
			t.Errorf("capture lacks embedded unwalked dir %s: %v", rel, paths)
		}
	}
	for _, rel := range []string{".hidden", ".hidden/h", ".git", "a/static/.well-known"} {
		if p := filepath.Join(physical, filepath.FromSlash(rel)); slices.Contains(paths, p) {
			t.Errorf("capture holds %s, which no embed walk enters", rel)
		}
	}

	want := graphWitness(t, manifest, input)
	if got, _, err := manifest.GraphWitnessFrom(input, captured); err != nil || got != want {
		t.Fatalf("GraphWitnessFrom = %s, %v; want GraphWitness %s on an unchanged tree", got, err, want)
	}
	if key, differ := captured.FirstDifference(manifest.CaptureUnwalkedListings()); differ {
		t.Fatalf("recapture of an unchanged tree differs at %s", key)
	}

	// After an edit the capture still witnesses the tree it read.
	writeTestFile(t, root, "f/static/.vite/chunk.json", "{}\n")
	if got, _, err := manifest.GraphWitnessFrom(input, captured); err != nil || got != want {
		t.Fatalf("GraphWitnessFrom after a dot-dir edit = %s, %v; want the captured %s", got, err, want)
	}
	if graphWitness(t, manifest, input) == want {
		t.Fatal("GraphWitness did not see the dot-dir edit")
	}
	if key, differ := captured.FirstDifference(manifest.CaptureUnwalkedListings()); !differ || key != "f/static/.vite" {
		t.Fatalf("recapture after the edit: FirstDifference = %q, %v; want f/static/.vite", key, differ)
	}

	empty := &UnwalkedListings{physicalRoot: physical, nodes: map[string]capturedNode{}}
	if _, _, err := manifest.GraphWitnessFrom(input, empty); !errors.Is(err, ErrListingNotCaptured) {
		t.Fatalf("GraphWitnessFrom without the dot dirs: err %v, want ErrListingNotCaptured", err)
	}
	if key, differ := empty.FirstDifference(captured); !differ {
		t.Fatal("an empty capture equals a non-empty one")
	} else if key != "e/.well-known" {
		t.Fatalf("FirstDifference = %q, want the first key e/.well-known", key)
	}
}

// TestGraphWitnessReportsCgoSources pins that a Go file importing "C" no
// longer makes the witness unavailable. Its header is witnessed like any
// other, and GraphWitnessFrom reports it so the store can refuse a graph that
// ran cgo on it; whether go list did is the graph's verdict, not the
// witness's, since it depends on build constraints and the build context.
// Test files are not reported: the queries never list tests.
func TestGraphWitnessReportsCgoSources(t *testing.T) {
	root := writeWitnessFixture(t)
	writeTestFile(t, root, "b/built.go", "package b\n\n// static int one(void) { return 1; }\nimport \"C\"\n")
	writeTestFile(t, root, "b/optin.go", "//go:build gsxoptin\n\npackage b\n\n// #include <optin.h>\nimport \"C\"\n")
	writeTestFile(t, root, "b/c_test.go", "package b\n\nimport \"C\"\n")
	manifest := buildWitnessManifest(t, root)
	input := GraphWitnessInput{Dirs: []string{"a", "b"}}
	want := graphWitness(t, manifest, input)
	digest, cgoSources, err := manifest.GraphWitnessFrom(input, manifest.CaptureUnwalkedListings())
	if err != nil || digest != want {
		t.Fatalf("GraphWitnessFrom = %s, %v; want GraphWitness %s", digest, err, want)
	}
	if !slices.Equal(cgoSources, []string{"b/built.go", "b/optin.go"}) {
		t.Fatalf("cgoSources = %v, want [b/built.go b/optin.go]", cgoSources)
	}
	if _, other, _ := manifest.GraphWitnessFrom(GraphWitnessInput{Dirs: []string{"a"}}, manifest.CaptureUnwalkedListings()); len(other) != 0 {
		t.Fatalf("cgoSources outside the witnessed dirs = %v, want none", other)
	}

	// The constraint and the preamble are header bytes: editing either is a
	// different witness, so a stored "left out" verdict is never reused for
	// a header go list has not seen.
	for _, edit := range []string{
		"//go:build gsxoptin || darwin || linux || windows\n\npackage b\n\n// #include <optin.h>\nimport \"C\"\n",
		"//go:build gsxoptin\n\npackage b\n\n// #include <other.h>\nimport \"C\"\n",
	} {
		writeTestFile(t, root, "b/optin.go", edit)
		if got := graphWitness(t, buildWitnessManifest(t, root), input); got == want {
			t.Fatalf("witness unchanged after editing optin.go's header to %q", edit)
		}
	}
}
