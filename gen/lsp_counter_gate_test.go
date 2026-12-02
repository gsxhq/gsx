package gen

import (
	"bytes"
	"encoding/json"
	"os"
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
//   - C1: opening a .go file in a Go-only package performs no packages.Load,
//     no type-check and no module walk.
//   - C3: definition after a .gsx edit re-analyzes exactly the edited package,
//     with no load and no module walk.
//   - C3 for .go: definition after a body edit to a Go-only package re-checks
//     that package alone, with no load; an import edit still reloads.
//
// Both scenarios must report equal counters at N and 2N packages: they may
// scale with the edited package, never with the module.
//
// Not parallel: the load, shared-world and walk counters are process-wide
// (the work counters are per Module), and Go runs every parallel test after
// the sequential ones finish. Each size opens one Module.
func TestLSPCounterGates(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping module-load test in -short mode")
	}
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	gated := []string{"ProjectLoadCalls", "SharedWorldLoads", "GSXPackagesAnalyzed", "GoPackagesChecked", "DeclarationPackagesChecked", "ModuleWalks"}
	type scenarioCounters map[string]map[string]int64
	measure := func(t *testing.T, preset string) scenarioCounters {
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
		stats := func(id int) string { return frame(map[string]any{"id": id, "method": "gsx/stats"}) }

		goURI, goText := read(probes.GoOnlyFile)
		gsxURI, gsxText := read(probes.DefGSXToGSX.File)
		edited := strings.Replace(gsxText, probes.Edit.Find, "edit-gate", 1)

		in := frame(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{}})
		in += stats(2)
		in += open(goURI, "go", goText) // C1
		in += stats(3)
		in += open(gsxURI, "gsx", gsxText)
		in += definition(4, gsxURI, gsxText, probes.DefGSXToGSX) // warms the package
		in += stats(5)
		in += frame(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
			"textDocument":   map[string]any{"uri": gsxURI, "version": 2},
			"contentChanges": []map[string]any{{"text": edited}}}})
		in += definition(6, gsxURI, edited, probes.DefGSXToGSX) // C3
		in += stats(7)
		// C3 for .go: a body edit swaps the file's syntax in place; an import
		// edit changes what cmd/go reads and must reload.
		defGoURI, defGoText := read(probes.DefGoToGSX.File)
		goBody := defGoText + "\n// edit-gate\n"
		goImport := strings.Replace(defGoText, "import (", "import (\n\t_ \"unicode/utf8\"", 1)
		if goImport == defGoText {
			t.Fatalf("%s: %s has no import block to edit", preset, probes.DefGoToGSX.File)
		}
		change := func(uri string, version int, text string) string {
			return frame(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
				"textDocument":   map[string]any{"uri": uri, "version": version},
				"contentChanges": []map[string]any{{"text": text}}}})
		}
		in += open(defGoURI, "go", defGoText)
		in += definition(8, defGoURI, defGoText, probes.DefGoToGSX) // warms the .go package
		in += stats(9)
		in += change(defGoURI, 2, goBody)
		in += definition(10, defGoURI, goBody, probes.DefGoToGSX)
		in += stats(11)
		in += change(defGoURI, 3, goImport)
		in += definition(12, defGoURI, goImport, probes.DefGoToGSX)
		in += stats(13)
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
		for _, id := range []int{4, 6} {
			if paths := lspLocationPaths(t, root, lspTestResponse(t, stream, id).Result); len(paths) != 1 || paths[0] != wantDecl {
				t.Fatalf("%s: definition #%d = %v, want %s; stderr: %s", preset, id, paths, wantDecl, errBuf.String())
			}
		}
		for _, id := range []int{8, 10, 12} {
			if paths := lspLocationPaths(t, root, lspTestResponse(t, stream, id).Result); len(paths) != 1 || !strings.HasSuffix(paths[0], ".gsx") {
				t.Fatalf("%s: definition #%d from .go = %v, want one .gsx declaration; stderr: %s", preset, id, paths, errBuf.String())
			}
		}
		// The warm-up between the windows must really load and analyze, or
		// the zero budgets above would hold vacuously.
		if loaded, analyzed := delta(2, 5)["ProjectLoadCalls"], delta(3, 5)["GSXPackagesAnalyzed"]; loaded == 0 || analyzed == 0 {
			t.Fatalf("%s: the warm-up loaded %d times and analyzed %d gsx packages; want both > 0", preset, loaded, analyzed)
		}
		// Work counters are monotonic across a Module's replacement (a go.mod,
		// go.work or config change): evicting the warm Module folds its work
		// into the totals instead of dropping it.
		final := analyzer.Stats()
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
		return scenarioCounters{
			"C1 open Go-only .go":              delta(2, 3),
			"C3 definition after .gsx edit":    delta(5, 7),
			"C3 definition after .go edit":     delta(9, 11),
			"definition after .go import edit": delta(11, 13),
		}
	}

	small := measure(t, "S")
	double := measure(t, "2S")

	want := scenarioCounters{
		"C1 open Go-only .go":           {"ProjectLoadCalls": 0, "SharedWorldLoads": 0, "GSXPackagesAnalyzed": 0, "GoPackagesChecked": 0, "DeclarationPackagesChecked": 0, "ModuleWalks": 0},
		"C3 definition after .gsx edit": {"ProjectLoadCalls": 0, "SharedWorldLoads": 0, "GSXPackagesAnalyzed": 1, "GoPackagesChecked": 0, "DeclarationPackagesChecked": 1, "ModuleWalks": 0},
		"C3 definition after .go edit":  {"ProjectLoadCalls": 0, "SharedWorldLoads": 0, "GSXPackagesAnalyzed": 0, "GoPackagesChecked": 1, "DeclarationPackagesChecked": 0, "ModuleWalks": 0},
		// Not a budget to meet but behavior to keep: the reload is the
		// authoritative answer to a changed import. What it re-analyzes is
		// the probe's import closure, which the generator draws differently
		// at S and 2S, so only the load is gated (-1: not gated).
		"definition after .go import edit": {"ProjectLoadCalls": 1, "SharedWorldLoads": 0, "GSXPackagesAnalyzed": -1, "GoPackagesChecked": -1, "DeclarationPackagesChecked": -1, "ModuleWalks": 0},
	}
	for scenario, budget := range want {
		for _, k := range gated {
			if budget[k] < 0 {
				continue
			}
			if small[scenario][k] != budget[k] {
				t.Errorf("%s at S: %s = %d, want %d", scenario, k, small[scenario][k], budget[k])
			}
			if double[scenario][k] != small[scenario][k] {
				t.Errorf("%s: %s = %d at 2S but %d at S; it must not scale with the module", scenario, k, double[scenario][k], small[scenario][k])
			}
		}
	}
}
