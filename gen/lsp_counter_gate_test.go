package gen

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gsxhq/gsx/internal/lsp"
	"github.com/gsxhq/gsx/internal/lspbench"
)

// TestLSPCounterGates is the CI hard gate for the LSP criteria already met
// (docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md, section 3,
// "Failing CI without flakiness"). It drives the real server and analyzer
// in-process over the synthetic modules S and 2S and reads gsx/stats counter
// deltas, never wall-clock time:
//
//   - U3 / lazy world steps 2 and 3: the first open in a module, a .go file
//     in a Go-only package, starts the module load in the background: one
//     metadata load, no packages.Load and no typed load. It type-checks
//     exactly the external import closure of what it analyzes and parses
//     exactly the Go files of its main-module closure, both of which the test
//     computes from its own go list of the probe package.
//   - C1: opening another .go file in a Go-only package performs no
//     packages.Load, no type-check, no Go parse and no module walk.
//   - C3: definition after a .gsx edit re-analyzes exactly the edited package,
//     with no load and no module walk.
//   - C3 for .go: definition after a body edit to a Go-only package re-checks
//     that package alone, with no load; an import edit still reloads.
//
// Every scenario must report equal counters at N and 2N packages: they may
// scale with the opened or edited package, never with the module. Requests and
// the warm-up run concurrently, so each window ends with a settling gsx/stats
// barrier that waits for the work its messages started.
//
// Each size runs in a fresh process: the load, external-world and walk
// counters are process-wide (the work counters are per Module), and the
// external world is too, so a second size in one process would inherit the
// first one's typed packages.
func TestLSPCounterGates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	if preset := os.Getenv(lspGatePresetEnv); preset != "" {
		measured := measureLSPCounterGates(t, preset)
		data, err := json.Marshal(measured)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(os.Getenv(lspGateOutEnv), data, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	measureFresh := func(preset string) lspGateMeasure {
		out := filepath.Join(t.TempDir(), "counters.json")
		cmd := exec.Command(os.Args[0], "-test.run=^TestLSPCounterGates$", "-test.count=1")
		cmd.Env = append(os.Environ(), lspGatePresetEnv+"="+preset, lspGateOutEnv+"="+out)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: measuring in a fresh process: %v\n%s", preset, err, output)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var measured lspGateMeasure
		if err := json.Unmarshal(data, &measured); err != nil {
			t.Fatal(err)
		}
		return measured
	}
	small := measureFresh("S")
	double := measureFresh("2S")

	want := map[string]map[string]int64{
		// ExternalPackagesChecked and GoFilesParsed: the closures, checked
		// below.
		"U3 first open warms the module": {"ProjectLoadCalls": 0, "ExternalWorldLoads": 1, "MetadataLoads": 1, "TypedLoads": 0, "ExternalPackagesChecked": -1, "ProjectGoFilesParsed": -1, "GSXPackagesAnalyzed": -1, "GoPackagesChecked": -1, "DeclarationPackagesChecked": -1, "ModuleWalks": 2},
		"C1 open Go-only .go":            {"ProjectLoadCalls": 0, "ExternalWorldLoads": 0, "MetadataLoads": 0, "TypedLoads": 0, "ExternalPackagesChecked": 0, "ProjectGoFilesParsed": 0, "GSXPackagesAnalyzed": 0, "GoPackagesChecked": 0, "DeclarationPackagesChecked": 0, "ModuleWalks": 0},
		"C3 definition after .gsx edit":  {"ProjectLoadCalls": 0, "ExternalWorldLoads": 0, "MetadataLoads": 0, "TypedLoads": 0, "ExternalPackagesChecked": 0, "ProjectGoFilesParsed": 0, "GSXPackagesAnalyzed": 1, "GoPackagesChecked": 0, "DeclarationPackagesChecked": 1, "ModuleWalks": 0},
		// The swap re-parses the one edited file.
		"C3 definition after .go edit": {"ProjectLoadCalls": 0, "ExternalWorldLoads": 0, "MetadataLoads": 0, "TypedLoads": 0, "ExternalPackagesChecked": 0, "ProjectGoFilesParsed": 1, "GSXPackagesAnalyzed": 0, "GoPackagesChecked": 1, "DeclarationPackagesChecked": 0, "ModuleWalks": 0},
		// Not a budget to meet but behavior to keep: the reload is the
		// authoritative answer to a changed import. What it re-analyzes is
		// the probe's import closure, which the generator draws differently
		// at S and 2S, so only the load is gated (-1: not gated). The world
		// survives it; only the newly imported package can need typing.
		"definition after .go import edit": {"ProjectLoadCalls": 0, "ExternalWorldLoads": 0, "MetadataLoads": 1, "TypedLoads": 0, "ExternalPackagesChecked": -1, "ProjectGoFilesParsed": -1, "GSXPackagesAnalyzed": -1, "GoPackagesChecked": -1, "DeclarationPackagesChecked": -1, "ModuleWalks": 0},
	}
	// Lazy world step 2: the cold load checks exactly the external closure
	// of what it analyzed, as the Module counts it and as go list of the
	// probe package does, and that closure does not grow with the module.
	for preset, measured := range map[string]lspGateMeasure{"S": small, "2S": double} {
		checked := measured.Scenarios["U3 first open warms the module"]["ExternalPackagesChecked"]
		if checked == 0 || checked != measured.ListedClosure || checked != measured.Closure {
			t.Errorf("%s: the cold load checked %d external packages; want the probe's listed closure %d (the Module counts %d)", preset, checked, measured.ListedClosure, measured.Closure)
		}
		parsed := measured.Scenarios["U3 first open warms the module"]["ProjectGoFilesParsed"]
		if parsed == 0 || parsed != measured.ListedLocalFiles {
			t.Errorf("%s: the cold load parsed %d main-module Go files; want the files of the probe's listed main-module closure, %d", preset, parsed, measured.ListedLocalFiles)
		}
		if measured.ModuleFiles <= measured.ListedLocalFiles {
			t.Errorf("%s: the module lists %d Go files, the closure %d; want files outside the closure", preset, measured.ModuleFiles, measured.ListedLocalFiles)
		}
		if measured.World <= measured.ListedClosure {
			t.Errorf("%s: the metadata graph holds %d external packages, the closure %d; want externals outside the closure", preset, measured.World, measured.ListedClosure)
		}
	}
	t.Logf("cold-definition external closure / external packages listed: S %d/%d, 2S %d/%d", small.ListedClosure, small.World, double.ListedClosure, double.World)
	t.Logf("cold-definition main-module Go files parsed / listed: S %d/%d, 2S %d/%d", small.ListedLocalFiles, small.ModuleFiles, double.ListedLocalFiles, double.ModuleFiles)
	if small.ListedClosure != double.ListedClosure {
		t.Errorf("cold-definition external closure = %d at S, %d at 2S; want equal", small.ListedClosure, double.ListedClosure)
	}
	if double.World-double.ListedClosure <= small.World-small.ListedClosure {
		t.Errorf("externals outside the closure: %d at S, %d at 2S; want more at 2S", small.World-small.ListedClosure, double.World-double.ListedClosure)
	}
	for scenario, budget := range want {
		for k, b := range budget {
			got, other := small.Scenarios[scenario][k], double.Scenarios[scenario][k]
			if b >= 0 && got != b {
				t.Errorf("%s at S: %s = %d, want %d", scenario, k, got, b)
			}
			if b >= 0 || k == "ExternalPackagesChecked" && scenario == "U3 first open warms the module" {
				if other != got {
					t.Errorf("%s: %s = %d at 2S but %d at S; it must not scale with the module", scenario, k, other, got)
				}
			}
		}
	}
}

const (
	lspGatePresetEnv = "GSX_LSP_GATE_PRESET"
	lspGateOutEnv    = "GSX_LSP_GATE_OUT"
)

// lspGateMeasure is one size's measurement, made in its own process.
type lspGateMeasure struct {
	Scenarios map[string]map[string]int64
	// Closure is the Module's ExternalClosureSize after the cold load;
	// ListedClosure the external closure of the probe package as go list
	// reports it; World the external packages in the metadata graph.
	Closure, ListedClosure, World int64
	// ListedLocalFiles is the Go files the load parses for the probe's
	// main-module closure as go list reports it; ModuleFiles the same for
	// the whole module.
	ListedLocalFiles, ModuleFiles int64
}

// lspGateCounters are the counters the gate reads per window.
var lspGateCounters = []string{"ProjectLoadCalls", "ExternalWorldLoads", "MetadataLoads", "TypedLoads", "ExternalPackagesChecked", "ProjectGoFilesParsed", "GSXPackagesAnalyzed", "GoPackagesChecked", "DeclarationPackagesChecked", "ModuleWalks"}

func measureLSPCounterGates(t *testing.T, preset string) lspGateMeasure {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	gated := lspGateCounters
	type scenarioCounters = map[string]map[string]int64
	{
		root := t.TempDir()
		probes, err := lspbench.Generate(root, repoRoot, lspbench.Presets[preset])
		if err != nil {
			t.Fatal(err)
		}
		read := func(rel string) (string, string) {
			path := filepath.Join(root, filepath.FromSlash(rel))
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return "file://" + path, string(data)
		}
		frame := func(v map[string]any) string {
			v["jsonrpc"] = "2.0"
			b, _ := json.Marshal(v)
			return "Content-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + string(b)
		}
		open := func(uri, lang, text string) string {
			return frame(map[string]any{"method": "textDocument/didOpen", "params": map[string]any{
				"textDocument": map[string]any{"uri": uri, "languageId": lang, "version": 1, "text": text}}})
		}
		definition := func(id int, uri, text string, p lspbench.Position) string {
			line, col, err := lspbench.Locate(text, p)
			if err != nil {
				t.Fatal(err)
			}
			return frame(map[string]any{"id": id, "method": "textDocument/definition", "params": map[string]any{
				"textDocument": map[string]any{"uri": uri}, "position": map[string]any{"line": line, "character": col}}})
		}
		stats := func(id int) string {
			return frame(map[string]any{"id": id, "method": "gsx/stats", "params": map[string]any{"settle": true}})
		}

		goURI, goText := read(probes.GoOnlyFile)
		otherGoURI, otherGoText := read(otherGoOnlyFile(t, root, probes.GoOnlyFile))
		gsxURI, gsxText := read(probes.DefGSXToGSX.File)
		edited := strings.Replace(gsxText, probes.Edit.Find, "edit-gate", 1)

		in := frame(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"rootUri": "file://" + root}})
		in += stats(2)
		in += open(goURI, "go", goText) // U3: first open, background warm-up
		in += stats(3)
		in += open(otherGoURI, "go", otherGoText) // C1
		in += stats(4)
		in += open(gsxURI, "gsx", gsxText)
		in += definition(5, gsxURI, gsxText, probes.DefGSXToGSX) // warms the package
		in += stats(6)
		in += frame(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
			"textDocument":   map[string]any{"uri": gsxURI, "version": 2},
			"contentChanges": []map[string]any{{"text": edited}}}})
		in += definition(7, gsxURI, edited, probes.DefGSXToGSX) // C3
		in += stats(8)
		// C3 for .go: a body edit swaps the file's syntax in place; an import
		// edit changes what cmd/go reads and must reload. The .go probe file is
		// the first one opened (U3), so it is already open.
		if probes.DefGoToGSX.File != probes.GoOnlyFile {
			t.Fatalf("%s: the .go definition probe %s is not the first-opened file %s", preset, probes.DefGoToGSX.File, probes.GoOnlyFile)
		}
		goBody := goText + "\n// edit-gate\n"
		goImport := strings.Replace(goText, "import (", "import (\n\t_ \"unicode/utf8\"", 1)
		if goImport == goText {
			t.Fatalf("%s: %s has no import block to edit", preset, probes.DefGoToGSX.File)
		}
		change := func(uri string, version int, text string) string {
			return frame(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
				"textDocument":   map[string]any{"uri": uri, "version": version},
				"contentChanges": []map[string]any{{"text": text}}}})
		}
		in += definition(9, goURI, goText, probes.DefGoToGSX) // warms the .go package
		in += stats(10)
		in += change(goURI, 2, goBody)
		in += definition(11, goURI, goBody, probes.DefGoToGSX)
		in += stats(12)
		in += change(goURI, 3, goImport)
		in += definition(13, goURI, goImport, probes.DefGoToGSX)
		in += stats(14)
		in += frame(map[string]any{"method": "exit"})

		var out, errBuf bytes.Buffer
		analyzer := newLSPAnalyzer(config{}, &errBuf)
		srv := lsp.NewServer(strings.NewReader(in), &out, analyzer)
		// No background analysis may land inside a measured window.
		srv.SetDebounce(time.Hour)
		if err := srv.Run(); err != nil {
			t.Fatalf("Run: %v\nstderr: %s", err, errBuf.String())
		}
		stream := out.String()
		counters := func(id int) map[string]int64 {
			var report lsp.StatsReport
			if err := json.Unmarshal(lspTestResponse(t, stream, id).Result, &report); err != nil {
				t.Fatal(err)
			}
			return report.Counters
		}
		delta := func(from, to int) map[string]int64 {
			before, after := counters(from), counters(to)
			out := map[string]int64{}
			for _, k := range gated {
				out[k] = after[k] - before[k]
			}
			return out
		}
		hub, _, _ := strings.Cut(strings.TrimPrefix(probes.DefGSXToGSX.Find, "<"), ".")
		wantDecl := "ui/" + hub + "/button.gsx"
		for _, id := range []int{5, 7} {
			if paths := lspLocationPaths(t, root, lspTestResponse(t, stream, id).Result); len(paths) != 1 || paths[0] != wantDecl {
				t.Fatalf("%s: definition #%d = %v, want %s; stderr: %s", preset, id, paths, wantDecl, errBuf.String())
			}
		}
		for _, id := range []int{9, 11, 13} {
			if paths := lspLocationPaths(t, root, lspTestResponse(t, stream, id).Result); len(paths) != 1 || !strings.HasSuffix(paths[0], ".gsx") {
				t.Fatalf("%s: definition #%d from .go = %v, want one .gsx declaration; stderr: %s", preset, id, paths, errBuf.String())
			}
		}
		// The warm-up between the windows must really load and analyze, or
		// the zero budgets above would hold vacuously.
		if loaded, analyzed := delta(2, 6)["MetadataLoads"], delta(4, 6)["GSXPackagesAnalyzed"]; loaded == 0 || analyzed == 0 {
			t.Fatalf("%s: the warm-up loaded %d times and analyzed %d gsx packages; want both > 0", preset, loaded, analyzed)
		}
		// Work counters are monotonic across a Module's replacement (a go.mod,
		// go.work or config change): evicting the warm Module folds its work
		// into the totals instead of dropping it.
		final := analyzer.Stats()
		// Independent requests may analyze side by side under the analysis
		// gate (parallel analysis, step 3); the gauge is reported, and its
		// timing-dependent value is not pinned here.
		if got := final["AnalysesInFlightMax"]; got < 1 {
			t.Fatalf("AnalysesInFlightMax = %d, want at least 1", got)
		}
		_, live := analyzer.mods.snapshot()
		roots := map[string]bool{}
		for root := range live {
			roots[root] = true
		}
		analyzer.mods.evictRoots(roots)
		evicted := analyzer.Stats()
		if evicted["ModulesRetained"] != 0 {
			t.Fatalf("%s: %d Modules retained after evicting every root", preset, evicted["ModulesRetained"])
		}
		for _, k := range []string{"GSXPackagesAnalyzed", "IndexedPackageAnalyses", "DeclarationPackagesChecked", "GSXParses", "Invalidations", "PackagesInvalidatedMax"} {
			if evicted[k] != final[k] || final[k] == 0 {
				t.Errorf("%s: %s = %d before evicting the Module, %d after; want equal and non-zero", preset, k, final[k], evicted[k])
			}
		}
		// The warm-up checked the .go probe's package, so the closure at
		// #3 is the cold-definition closure of that probe.
		probeDir := filepath.Dir(filepath.Join(root, filepath.FromSlash(probes.GoOnlyFile)))
		listed, world := listedExternalClosure(t, root, probeDir)
		localFiles, moduleFiles := listedLocalFiles(t, root, probeDir)
		return lspGateMeasure{
			Scenarios: scenarioCounters{
				"U3 first open warms the module":   delta(2, 3),
				"C1 open Go-only .go":              delta(3, 4),
				"C3 definition after .gsx edit":    delta(6, 8),
				"C3 definition after .go edit":     delta(10, 12),
				"definition after .go import edit": delta(12, 14),
			},
			Closure:          counters(3)["ExternalClosureSize"],
			ListedClosure:    listed,
			World:            world,
			ListedLocalFiles: localFiles,
			ModuleFiles:      moduleFiles,
		}
	}
}

// listedExternalClosure lists, with go list, the external packages (outside
// the main module, unsafe excluded) of dir's import closure, and of the
// whole module, with the configured packages: the closure computed
// independently of the Module. It
// generates the module's .x.go first, so go list sees what each gsx package
// imports.
func listedExternalClosure(t *testing.T, root, dir string) (closure, world int64) {
	t.Helper()
	if _, err := Generate([]string{root}); err != nil {
		t.Fatalf("generate %s: %v", root, err)
	}
	count := func(patterns ...string) int64 {
		args := append([]string{"list", "-deps", "-f", "{{if eq .ImportPath \"unsafe\"}}{{else if not .Module}}x{{else if not .Module.Main}}x{{end}}"}, patterns...)
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %v: %v", patterns, err)
		}
		return int64(strings.Count(string(out), "x\n"))
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	// The probe's gsx dependencies resolve the configured filter package,
	// gsx/std, the default configuration's only one.
	return count("./"+filepath.ToSlash(rel), "github.com/gsxhq/gsx/std"), count("./...", "github.com/gsxhq/gsx", "github.com/gsxhq/gsx/std")
}

// listedLocalFiles counts, with go list, the Go files a load parses for the
// main-module packages of dir's import closure, and of the whole module: the
// count computed independently of the Module. It reads the module after
// listedExternalClosure generated it, so go list sees each gsx package's
// imports through its .x.go files. The load never sees those: the manifest
// overlays every paired .x.go with a build-ignored file and gives each gsx
// package one sentinel file instead, so a gsx package counts its authored Go
// files plus one.
func listedLocalFiles(t *testing.T, root, dir string) (closure, module int64) {
	t.Helper()
	count := func(pattern string) int64 {
		cmd := exec.Command("go", "list", "-deps", "-compiled", "-f", "{{if .Module}}{{if .Module.Main}}{{range .CompiledGoFiles}}{{.}} {{end}}\n{{end}}{{end}}", pattern)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %s: %v", pattern, err)
		}
		var files int64
		for line := range strings.Lines(string(out)) {
			gsx := false
			for file := range strings.FieldsSeq(line) {
				if strings.HasSuffix(file, ".x.go") {
					gsx = true
				} else {
					files++
				}
			}
			if gsx {
				files++
			}
		}
		return files
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	return count("./" + filepath.ToSlash(rel)), count("./...")
}

// otherGoOnlyFile returns a .go file, other than skip, in a directory of the
// module at root that holds no .gsx: the first in walk order.
func otherGoOnlyFile(t *testing.T, root, skip string) string {
	t.Helper()
	skipDir := filepath.Dir(filepath.Join(root, filepath.FromSlash(skip)))
	var found string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		dir := filepath.Dir(path)
		if dir == skipDir || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".x.go") {
			return nil
		}
		if gsx, _ := filepath.Glob(filepath.Join(dir, "*.gsx")); len(gsx) != 0 {
			return nil
		}
		found = path
		return nil
	})
	if err != nil || found == "" {
		t.Fatalf("no second Go-only file in %s: %v", root, err)
	}
	rel, err := filepath.Rel(root, found)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(rel)
}
