// Package lspbench measures the gsx language server against the criteria in
// docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md: a seeded
// synthetic module generator, probe positions for each scenario, and a
// subprocess JSON-RPC harness (cmd/gsx-lspbench, `make bench-lsp`).
package lspbench

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Params shape a synthetic module. Every field participates in the output;
// equal Params produce byte-identical trees.
type Params struct {
	Seed int64
	// GSXPackages is the number of packages authoring .gsx, hubs included.
	GSXPackages int
	// GoImporters is the number of Go-only packages; each imports one or more
	// gsx packages, and some import other Go-only packages.
	GoImporters int
	// FilesPerPackage is the mean number of .gsx files per ordinary package.
	FilesPerPackage float64
	// Hubs is how many gsx packages are hub component libraries. Package
	// imports pick hubs with Zipf-like weights, so hub 0 has the largest
	// fan-in and the rest form a long tail.
	Hubs int
	// MaxImports bounds the ordinary gsx imports a package takes from lower
	// layers (in addition to one or two hubs).
	MaxImports int
	// Depth is the number of layers in the gsx import DAG. A package in layer
	// L imports only from layers below L, so the longest chain is Depth.
	Depth int
	// LargeFiles, when positive, adds one gsx package with this many files:
	// gopls' weak spot is a very large single package.
	LargeFiles int
	// NoiseFiles is the number of non-source files under a node_modules
	// tree, which no module walk may descend into.
	NoiseFiles int
	// ThirdPartyModules is the number of third-party modules: nested modules
	// under third_party/, required through directory replacements. Module i
	// is imported by Go importer g(i) only, so module 0 is in the closure of
	// the probes' first Go importer (DefGoToGSX, GoOnlyFile) and every other
	// module is outside it: the externals a lazy world never checks for that
	// probe. At most GoImporters.
	ThirdPartyModules int
	// ThirdPartyPackages is the number of packages per third-party module: a
	// root package importing a chain of the rest, each of which also imports
	// one standard-library package from a fixed list, so a module pulls in a
	// realistic standard-library closure.
	ThirdPartyPackages int
}

// Presets are the generator sizes named by the spec. S and 2S differ only in
// package counts, noise and third-party modules outside the probe's closure,
// so a scenario's counters can be compared at N and 2N; M is eos-shaped; L is
// four times M to expose superlinear behaviour. M and L carry no third-party
// modules yet, which keeps them comparable with the recorded baselines.
var Presets = map[string]Params{
	"S":  {Seed: 1, GSXPackages: 20, GoImporters: 20, FilesPerPackage: 3.5, Hubs: 2, MaxImports: 2, Depth: 4, NoiseFiles: 200, ThirdPartyModules: 4, ThirdPartyPackages: 4},
	"2S": {Seed: 1, GSXPackages: 40, GoImporters: 40, FilesPerPackage: 3.5, Hubs: 2, MaxImports: 2, Depth: 4, NoiseFiles: 400, ThirdPartyModules: 8, ThirdPartyPackages: 4},
	"M":  {Seed: 1, GSXPackages: 231, GoImporters: 256, FilesPerPackage: 3.5, Hubs: 8, MaxImports: 3, Depth: 8, LargeFiles: 40, NoiseFiles: 37000},
	"L":  {Seed: 1, GSXPackages: 924, GoImporters: 1024, FilesPerPackage: 3.5, Hubs: 16, MaxImports: 3, Depth: 10, LargeFiles: 80, NoiseFiles: 148000},
}

// PresetNames lists the presets in size order.
var PresetNames = []string{"S", "2S", "M", "L"}

// ModulePath is the synthetic module's import path.
const ModulePath = "example.com/synth"

// GeneratorVersion changes whenever Generate's output for equal Params
// changes, so cached preset modules are never reused across it.
const GeneratorVersion = 3

// ProbesFile is the name of the probe manifest written at the module root.
const ProbesFile = "lspbench.json"

// Position names a cursor by file, a unique search string in it, and a byte
// offset into that string. It survives regeneration and works for any module,
// so an external module (eos) uses the same format.
type Position struct {
	File   string `json:"file"` // relative to the module root
	Find   string `json:"find"`
	Offset int    `json:"offset"`
}

// Probes are the cursor positions each benchmark scenario uses.
type Probes struct {
	// GoOnlyFile is a .go file in a package with no .gsx (C1).
	GoOnlyFile string `json:"goOnlyFile"`
	// DefGoToGSX is a cursor in a .go file on a .gsx-declared component.
	DefGoToGSX Position `json:"defGoToGsx"`
	// DefGSXToGSX is a cursor in a .gsx file on a component from another
	// gsx package.
	DefGSXToGSX Position `json:"defGsxToGsx"`
	// Edit is a .gsx file and a text marker the harness replaces with a
	// unique value on each edit; Hover and Completion are in the same file.
	Edit       Position `json:"edit"`
	Hover      Position `json:"hover"`
	Completion Position `json:"completion"`
	// References sits on a hub component declaration; Rename on one of its
	// parameters (gsx renames component parameters).
	References Position `json:"references"`
	Rename     Position `json:"rename"`
	RenameTo   string   `json:"renameTo"`
	// WorkspaceSymbol is a workspace/symbol query.
	WorkspaceSymbol string `json:"workspaceSymbol"`
}

type gsxPkg struct {
	name    string // package name and directory base
	dir     string // relative directory
	layer   int
	hub     bool
	files   int
	imports []int // indexes of imported gsx packages
	helper  bool  // has a companion .go file
}

// Generate writes the synthetic module for p under root, which must not
// exist or be empty. gsxRoot is the gsx repository the module's go.mod
// replaces github.com/gsxhq/gsx with. It returns the probes it also writes to
// root/lspbench.json. Generated .x.go files are not written: run
// `gsx generate` in root afterwards, as a real project would have.
func Generate(root, gsxRoot string, p Params) (Probes, error) {
	if p.GSXPackages <= p.Hubs || p.Hubs < 1 || p.Depth < 2 || p.GoImporters < 1 || p.FilesPerPackage < 1 ||
		p.ThirdPartyModules < 0 || p.ThirdPartyModules > p.GoImporters || (p.ThirdPartyModules > 0 && p.ThirdPartyPackages < 1) {
		return Probes{}, fmt.Errorf("lspbench: invalid params %+v", p)
	}
	if entries, err := os.ReadDir(root); err == nil && len(entries) > 0 {
		return Probes{}, fmt.Errorf("lspbench: %s is not empty", root)
	}
	rng := rand.New(rand.NewPCG(uint64(p.Seed), 0x5eed))
	w := &writer{root: root}

	var goMod strings.Builder
	fmt.Fprintf(&goMod, "module %s\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n", ModulePath)
	for i := range p.ThirdPartyModules {
		fmt.Fprintf(&goMod, "\nrequire %s v0.0.0\n", thirdPartyPath(i))
	}
	fmt.Fprintf(&goMod, "\nreplace github.com/gsxhq/gsx => %s\n", gsxRoot)
	for i := range p.ThirdPartyModules {
		fmt.Fprintf(&goMod, "\nreplace %s => ./%s\n", thirdPartyPath(i), thirdPartyDir(i))
	}
	w.file("go.mod", goMod.String())
	writeThirdParty(w, p)

	pkgs := planGSX(rng, p)
	for i := range pkgs {
		writeGSXPackage(w, pkgs, i)
	}
	goPkgs := writeGoImporters(w, rng, p, pkgs)
	writeNoise(w, rng, p.NoiseFiles)
	if w.err != nil {
		return Probes{}, w.err
	}

	probes := chooseProbes(pkgs, goPkgs)
	var data strings.Builder
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(probes); err != nil {
		return Probes{}, err
	}
	w.file(ProbesFile, data.String())
	return probes, w.err
}

// planGSX assigns layers, file counts and imports. Hubs are layer 0 and
// import nothing local; ordinary packages spread over layers 1..Depth-1.
func planGSX(rng *rand.Rand, p Params) []gsxPkg {
	pkgs := make([]gsxPkg, 0, p.GSXPackages+1)
	for h := range p.Hubs {
		pkgs = append(pkgs, gsxPkg{name: fmt.Sprintf("hub%02d", h), layer: 0, hub: true, files: 2})
	}
	ordinary := p.GSXPackages - p.Hubs
	byLayer := make([][]int, p.Depth)
	for h := range p.Hubs {
		byLayer[0] = append(byLayer[0], h)
	}
	whole := int(p.FilesPerPackage)
	frac := p.FilesPerPackage - float64(whole)
	for i := range ordinary {
		layer := 1 + i*(p.Depth-1)/ordinary
		files := whole
		if rng.Float64() < frac {
			files++
		}
		pkgs = append(pkgs, gsxPkg{name: fmt.Sprintf("p%03d", i), layer: layer, files: files, helper: i%3 == 0})
		byLayer[layer] = append(byLayer[layer], len(pkgs)-1)
	}
	if p.LargeFiles > 0 {
		pkgs = append(pkgs, gsxPkg{name: "large", layer: p.Depth - 1, files: p.LargeFiles})
		byLayer[p.Depth-1] = append(byLayer[p.Depth-1], len(pkgs)-1)
	}
	hubWeights := zipf(p.Hubs)
	for i := range pkgs {
		pkg := &pkgs[i]
		pkg.dir = "ui/" + pkg.name
		if pkg.hub {
			continue
		}
		chosen := map[int]bool{pickWeighted(rng, hubWeights): true}
		if rng.IntN(2) == 0 {
			chosen[pickWeighted(rng, hubWeights)] = true
		}
		// The layer directly below guarantees the DAG reaches full depth.
		if pkg.layer > 1 {
			below := byLayer[pkg.layer-1]
			chosen[below[rng.IntN(len(below))]] = true
		}
		for range rng.IntN(p.MaxImports) {
			lower := 1 + rng.IntN(pkg.layer)
			if lower >= pkg.layer {
				continue
			}
			candidates := byLayer[lower]
			chosen[candidates[rng.IntN(len(candidates))]] = true
		}
		for idx := range chosen {
			pkg.imports = append(pkg.imports, idx)
		}
		sort.Ints(pkg.imports)
	}
	return pkgs
}

// zipf returns weights proportional to 1/(rank+1).
func zipf(n int) []float64 {
	weights := make([]float64, n)
	for i := range weights {
		weights[i] = 1 / float64(i+1)
	}
	return weights
}

func pickWeighted(rng *rand.Rand, weights []float64) int {
	total := 0.0
	for _, w := range weights {
		total += w
	}
	x := rng.Float64() * total
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

func importPath(dir string) string { return ModulePath + "/" + dir }

// writeGSXPackage writes one gsx package. Hubs declare Button and Card.
// Ordinary file f declares type ItemF and component ViewF, which renders a
// hub Button and the first view of each imported ordinary package.
func writeGSXPackage(w *writer, pkgs []gsxPkg, i int) {
	pkg := pkgs[i]
	if pkg.hub {
		w.file(pkg.dir+"/button.gsx", fmt.Sprintf(`package %s

// Button is a hub component with fan-in across the module.
component Button(label string) {
	<button class="btn">{label}</button>
}
`, pkg.name))
		w.file(pkg.dir+"/card.gsx", fmt.Sprintf(`package %s

import "github.com/gsxhq/gsx"

component Card(title string, children gsx.Node) {
	<section class="card"><h2>{title}</h2>{children}</section>
}
`, pkg.name))
		return
	}
	var hubs, deps []gsxPkg
	for _, idx := range pkg.imports {
		if pkgs[idx].hub {
			hubs = append(hubs, pkgs[idx])
		} else {
			deps = append(deps, pkgs[idx])
		}
	}
	for f := range pkg.files {
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\nimport (\n", pkg.name)
		for _, imp := range append(append([]gsxPkg(nil), hubs...), deps...) {
			fmt.Fprintf(&b, "\t%q\n", importPath(imp.dir))
		}
		b.WriteString(")\n\n")
		fmt.Fprintf(&b, "// Item%d is the model rendered by View%d.\ntype Item%d struct {\n\tTitle string\n\tCount int\n}\n\n", f, f, f)
		fmt.Fprintf(&b, "component View%d(item Item%d, label string) {\n", f, f)
		fmt.Fprintf(&b, "\t<%s.Card title={item.Title}>\n", hubs[0].name)
		for _, hub := range hubs {
			fmt.Fprintf(&b, "\t\t<%s.Button label={label}/>\n", hub.name)
		}
		for _, dep := range deps {
			fmt.Fprintf(&b, "\t\t<%s.View0 item={%s.Item0{Title: item.Title}} label=\"%s\"/>\n", dep.name, dep.name, pkg.name)
		}
		if pkg.helper {
			fmt.Fprintf(&b, "\t\t<p>{Format(item.Title)}</p>\n")
		}
		fmt.Fprintf(&b, "\t\t<p>edit-%d {item.Title} {item.Count}</p>\n", f)
		fmt.Fprintf(&b, "\t</%s.Card>\n}\n", hubs[0].name)
		w.file(fmt.Sprintf("%s/view%d.gsx", pkg.dir, f), b.String())
	}
	if pkg.helper {
		w.file(pkg.dir+"/helpers.go", fmt.Sprintf("package %s\n\nimport \"strings\"\n\n// Format is a hand-written companion helper.\nfunc Format(s string) string { return strings.TrimSpace(s) }\n", pkg.name))
	}
}

type goPkg struct {
	name string
	dir  string
	view gsxPkg // the gsx package whose View0 Render returns
}

// writeGoImporters writes the Go-only packages. Each renders View0 of one
// ordinary gsx package (biased toward low layers, like services rendering
// shared pages); every fourth also calls an earlier Go-only package.
func writeGoImporters(w *writer, rng *rand.Rand, p Params, pkgs []gsxPkg) []goPkg {
	var ordinary []gsxPkg
	for _, pkg := range pkgs {
		if !pkg.hub {
			ordinary = append(ordinary, pkg)
		}
	}
	out := make([]goPkg, 0, p.GoImporters)
	for i := range p.GoImporters {
		// Square a uniform draw to bias toward the front of the list.
		u := rng.Float64()
		view := ordinary[int(math.Floor(u*u*float64(len(ordinary))))]
		g := goPkg{name: fmt.Sprintf("g%03d", i), view: view}
		g.dir = "svc/" + g.name
		var b strings.Builder
		fmt.Fprintf(&b, "package %s\n\nimport (\n\t\"github.com/gsxhq/gsx\"\n\n\t%q\n", g.name, importPath(view.dir))
		if i < p.ThirdPartyModules {
			fmt.Fprintf(&b, "\t%q\n", thirdPartyPath(i))
		}
		var prev *goPkg
		if i%4 == 3 {
			prev = &out[rng.IntN(len(out))]
			fmt.Fprintf(&b, "\t%q\n", importPath(prev.dir))
		}
		b.WriteString(")\n\n")
		fmt.Fprintf(&b, "// Render renders %s.View0 for service %s.\nfunc Render(title string) gsx.Node {\n", view.name, g.name)
		if prev != nil {
			fmt.Fprintf(&b, "\t_ = %s.Render(title)\n", prev.name)
		}
		if i < p.ThirdPartyModules {
			fmt.Fprintf(&b, "\t_ = %s.Version()\n", thirdPartyName(i))
		}
		fmt.Fprintf(&b, "\treturn %s.View0(%s.Item0{Title: title}, %q)\n}\n", view.name, view.name, g.name)
		w.file(g.dir+"/"+g.name+".go", b.String())
		out = append(out, g)
	}
	return out
}

func thirdPartyName(i int) string { return fmt.Sprintf("sdk%02d", i) }
func thirdPartyPath(i int) string { return "example.com/thirdparty/" + thirdPartyName(i) }
func thirdPartyDir(i int) string  { return "third_party/" + thirdPartyName(i) }

// thirdPartyStd is the standard library the third-party packages import,
// one each in turn, with a declaration each refers to.
var thirdPartyStd = [...]struct{ path, use string }{
	{"encoding/json", "json.Marshal"},
	{"net/http", "http.StatusText"},
	{"text/template", "template.HTMLEscapeString"},
	{"crypto/tls", "tls.VersionName"},
	{"database/sql", "sql.Drivers"},
	{"encoding/xml", "xml.EscapeText"},
	{"net/smtp", "smtp.PlainAuth"},
	{"archive/zip", "zip.OpenReader"},
	{"image/png", "png.Decode"},
	{"compress/gzip", "gzip.NewReader"},
	{"regexp", "regexp.MustCompile"},
	{"go/parser", "parser.ParseExpr"},
}

// writeThirdParty writes the third-party modules. Module i's root package
// imports its packages p0..pN-2; pK imports pK-1 and one standard-library
// package.
func writeThirdParty(w *writer, p Params) {
	for i := range p.ThirdPartyModules {
		name, dir := thirdPartyName(i), thirdPartyDir(i)
		w.file(dir+"/go.mod", fmt.Sprintf("module %s\n\ngo 1.26.1\n", thirdPartyPath(i)))
		var root strings.Builder
		fmt.Fprintf(&root, "// Package %s is synthetic third-party code.\npackage %s\n\nimport (\n", name, name)
		for k := range p.ThirdPartyPackages - 1 {
			fmt.Fprintf(&root, "\t%q\n", fmt.Sprintf("%s/p%d", thirdPartyPath(i), k))
		}
		root.WriteString(")\n\n// Version names the module.\nfunc Version() string {\n")
		for k := range p.ThirdPartyPackages - 1 {
			fmt.Fprintf(&root, "\t_ = p%d.Name()\n", k)
		}
		fmt.Fprintf(&root, "\treturn %q\n}\n", name)
		w.file(dir+"/"+name+".go", root.String())
		for k := range p.ThirdPartyPackages - 1 {
			std := thirdPartyStd[(i*p.ThirdPartyPackages+k)%len(thirdPartyStd)]
			var b strings.Builder
			fmt.Fprintf(&b, "package p%d\n\nimport (\n\t%q\n", k, std.path)
			if k > 0 {
				fmt.Fprintf(&b, "\n\t%q\n", fmt.Sprintf("%s/p%d", thirdPartyPath(i), k-1))
			}
			fmt.Fprintf(&b, ")\n\nvar _ = %s\n\n// Name names the package.\nfunc Name() string {\n", std.use)
			if k > 0 {
				fmt.Fprintf(&b, "\t_ = p%d.Name()\n", k-1)
			}
			fmt.Fprintf(&b, "\treturn %q\n}\n", fmt.Sprintf("p%d", k))
			w.file(fmt.Sprintf("%s/p%d/p%d.go", dir, k, k), b.String())
		}
	}
}

// writeNoise writes a node_modules-style tree of n non-source files in
// packages of up to 50 files, like a front-end build's dependencies.
func writeNoise(w *writer, rng *rand.Rand, n int) {
	if n == 0 {
		return
	}
	w.file("web/package.json", "{\"name\": \"synth-web\", \"private\": true}\n")
	for i := 0; i < n; {
		pkg := fmt.Sprintf("web/node_modules/dep%05d", i/50)
		w.file(pkg+"/package.json", fmt.Sprintf("{\"name\": \"dep%05d\"}\n", i/50))
		i++
		for j := 0; j < 49 && i < n; j++ {
			ext := [...]string{".js", ".d.ts", ".map", ".json"}[rng.IntN(4)]
			w.file(fmt.Sprintf("%s/dist/f%02d%s", pkg, j, ext), "export const x = 1;\n")
			i++
		}
	}
}

// chooseProbes picks deterministic scenario positions: the first Go importer,
// a mid-depth ordinary package with importers for the edit, and hub00's
// Button (the largest fan-in) for references and rename.
func chooseProbes(pkgs []gsxPkg, goPkgs []goPkg) Probes {
	first := goPkgs[0]
	goFile := first.dir + "/" + first.name + ".go"
	importedBy := map[string]int{}
	for _, pkg := range pkgs {
		for _, idx := range pkg.imports {
			importedBy[pkgs[idx].name]++
		}
	}
	// The edit target: the most-imported ordinary package at mid depth or
	// deeper, ties to the lowest index, so it has both a real import closure
	// to type-check and reverse dependencies to invalidate.
	mid := 0
	for _, pkg := range pkgs {
		mid = max(mid, pkg.layer)
	}
	mid = (mid + 1) / 2
	edit := -1
	for i, pkg := range pkgs {
		if pkg.hub || pkg.name == "large" || pkg.layer < mid {
			continue
		}
		if edit < 0 || importedBy[pkg.name] > importedBy[pkgs[edit].name] {
			edit = i
		}
	}
	target := pkgs[edit]
	hub := target.imports[0] // planGSX sorts imports and hubs come first
	editFile := target.dir + "/view0.gsx"
	return Probes{
		GoOnlyFile:      goFile,
		DefGoToGSX:      Position{File: goFile, Find: first.view.name + ".View0(", Offset: len(first.view.name) + 1},
		DefGSXToGSX:     Position{File: editFile, Find: "<" + pkgs[hub].name + ".Button", Offset: len(pkgs[hub].name) + 2},
		Edit:            Position{File: editFile, Find: "edit-0"},
		Hover:           Position{File: editFile, Find: "{item.Count}", Offset: len("{item.")},
		Completion:      Position{File: editFile, Find: "{item.Count}", Offset: len("{item.")},
		References:      Position{File: "ui/hub00/button.gsx", Find: "component Button", Offset: len("component ")},
		Rename:          Position{File: "ui/hub00/button.gsx", Find: "Button(label", Offset: len("Button(")},
		RenameTo:        "text",
		WorkspaceSymbol: "View",
	}
}

// writer creates files under root, keeping the first error.
type writer struct {
	root string
	err  error
}

func (w *writer) file(rel, content string) {
	if w.err != nil {
		return
	}
	path := filepath.Join(w.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.err = err
		return
	}
	w.err = os.WriteFile(path, []byte(content), 0o644)
}
