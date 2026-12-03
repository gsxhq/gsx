package lspbench

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestGenerateDeterministic pins that equal Params produce identical trees,
// and that S has the shape its parameters promise: package counts, a DAG of
// the full depth, hub fan-in, noise, and probes that resolve.
func TestGenerateDeterministic(t *testing.T) {
	params := Presets["S"]
	a, b := t.TempDir(), t.TempDir()
	probes, err := Generate(a, "/gsx", params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(b, "/gsx", params); err != nil {
		t.Fatal(err)
	}
	ta, tb := tree(t, a), tree(t, b)
	if !reflect.DeepEqual(ta, tb) {
		t.Fatal("two generations with equal params differ")
	}
	other := params
	other.Seed++
	c := t.TempDir()
	if _, err := Generate(c, "/gsx", other); err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(ta, tree(t, c)) {
		t.Fatal("a different seed produced the same tree")
	}

	gsxDirs, goDirs, noise := map[string]bool{}, map[string]bool{}, 0
	imports := map[string][]string{} // gsx package → imported ordinary gsx packages
	importRE := regexp.MustCompile(`"example\.com/synth/ui/(p\d+|large)"`)
	hubFanIn := map[string]int{}
	for rel, content := range ta {
		dir := filepath.Dir(rel)
		switch {
		case strings.HasPrefix(rel, "web/node_modules/"):
			noise++
		case strings.HasSuffix(rel, ".gsx"):
			gsxDirs[dir] = true
			name := filepath.Base(dir)
			for _, m := range importRE.FindAllStringSubmatch(content, -1) {
				imports[name] = append(imports[name], m[1])
			}
			for _, hub := range []string{"hub00", "hub01"} {
				if strings.Contains(content, `"example.com/synth/ui/`+hub+`"`) && strings.HasSuffix(rel, "view0.gsx") {
					hubFanIn[hub]++
				}
			}
		case strings.HasPrefix(rel, "svc/"):
			goDirs[dir] = true
		}
	}
	if len(gsxDirs) != params.GSXPackages || len(goDirs) != params.GoImporters {
		t.Errorf("packages: %d gsx, %d Go-only; want %d and %d", len(gsxDirs), len(goDirs), params.GSXPackages, params.GoImporters)
	}
	if noise != params.NoiseFiles {
		t.Errorf("noise files = %d, want %d", noise, params.NoiseFiles)
	}
	if hubFanIn["hub00"] <= hubFanIn["hub01"] {
		t.Errorf("hub fan-in = %v, want hub00 (rank 1) above hub01", hubFanIn)
	}
	var depth func(string) int
	depth = func(pkg string) int {
		d := 0
		for _, dep := range imports[pkg] {
			d = max(d, depth(dep))
		}
		return d + 1
	}
	longest := 0
	for pkg := range imports {
		longest = max(longest, depth(pkg))
	}
	// Ordinary packages span layers 1..Depth-1; hubs are layer 0.
	if longest != params.Depth-1 {
		t.Errorf("longest ordinary import chain = %d, want %d", longest, params.Depth-1)
	}

	for _, p := range []Position{probes.DefGoToGSX, probes.DefGSXToGSX, probes.Edit, probes.Hover, probes.Completion, probes.References, probes.Rename} {
		if _, _, err := Locate(ta[p.File], p); err != nil {
			t.Error(err)
		}
	}
	if _, ok := ta[probes.GoOnlyFile]; !ok || !strings.HasPrefix(probes.GoOnlyFile, "svc/") {
		t.Errorf("GoOnlyFile %q is not a generated Go-only file", probes.GoOnlyFile)
	}

	// Third-party modules: each a nested module replaced from go.mod, its
	// packages chained, imported by exactly one Go importer; only module 0
	// by the probes' Go importer, so the rest are outside its closure.
	if params.ThirdPartyModules < 2 {
		t.Fatalf("S has %d third-party modules; the lazy-world gate needs externals outside the probe's closure", params.ThirdPartyModules)
	}
	importers := map[string][]string{}
	for rel, content := range ta {
		if !strings.HasPrefix(rel, "svc/") && !strings.HasPrefix(rel, "ui/") {
			continue
		}
		for i := range params.ThirdPartyModules {
			if strings.Contains(content, `"`+thirdPartyPath(i)+`"`) {
				importers[thirdPartyName(i)] = append(importers[thirdPartyName(i)], rel)
			}
		}
	}
	for i := range params.ThirdPartyModules {
		name := thirdPartyName(i)
		if !strings.Contains(ta["go.mod"], "replace "+thirdPartyPath(i)+" => ./"+thirdPartyDir(i)) {
			t.Errorf("go.mod does not replace %s", thirdPartyPath(i))
		}
		if _, ok := ta[thirdPartyDir(i)+"/go.mod"]; !ok {
			t.Errorf("%s has no go.mod", thirdPartyDir(i))
		}
		for k := range params.ThirdPartyPackages - 1 {
			if _, ok := ta[fmt.Sprintf("%s/p%d/p%d.go", thirdPartyDir(i), k, k)]; !ok {
				t.Errorf("%s has no package p%d", name, k)
			}
		}
		want := fmt.Sprintf("svc/g%03d/g%03d.go", i, i)
		if got := importers[name]; len(got) != 1 || got[0] != want {
			t.Errorf("%s imported by %v, want only %s", name, got, want)
		}
	}
	if probes.GoOnlyFile != "svc/g000/g000.go" {
		t.Errorf("GoOnlyFile = %s; the third-party layout assumes g000", probes.GoOnlyFile)
	}
}
