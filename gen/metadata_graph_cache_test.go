package gen

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gsxhq/gsx/internal/codegen"
	"github.com/gsxhq/gsx/internal/sourceview"
)

// TestMetadataGraphCache pins the graph cache serving the Module's
// metadata-only query (lazy-world step 1): it is stored and hit like the
// generate query but under its own key; its ./... pattern is witnessed over
// the whole module tree, so a new package directory no graph package imports
// is a miss; and a listing with package errors is served but never stored.
func TestMetadataGraphCache(t *testing.T) {
	t.Setenv("GSXCACHE", t.TempDir())
	root := t.TempDir()
	writeGraphDiffModule(t, root)
	patterns := []string{"./..."}
	query := func(t *testing.T, label string) (graphCacheOutcome, int) {
		t.Helper()
		prep := graphPrep(t, root)
		graph, outcome, err := cachedGraph(prep.cacheDir, prep.goContext, prep.manifest, patterns, metadataGraphQuery)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		live, err := codegen.ListMetadataGraph(prep.goContext, prep.manifest, patterns)
		if err != nil {
			t.Fatal(err)
		}
		if diff, ok := graphReadFieldsEqual(graph, live); !ok {
			t.Fatalf("%s: cached graph differs from a live listing (outcome %+v): %s", label, outcome, diff)
		}
		return outcome, len(graph)
	}

	if outcome, _ := query(t, "cold"); outcome.Reason != graphEntryMissing || !outcome.Stored {
		t.Fatalf("cold: outcome %+v, want %s and stored", outcome, graphEntryMissing)
	}
	if outcome, _ := query(t, "warm"); !outcome.Hit() {
		t.Fatalf("warm: outcome %+v, want a hit", outcome)
	}
	prep := graphPrep(t, root)
	if _, outcome, err := cachedGraph(prep.cacheDir, prep.goContext, prep.manifest, patterns, generateGraphQuery); err != nil || outcome.Hit() {
		t.Fatalf("generate query with the same patterns: outcome %+v, err %v; want a miss on its own key", outcome, err)
	}

	// A new package nothing imports changes what ./... matches.
	writeTestFile(t, filepath.Join(root, "f", "f.go"), "package f\n")
	outcome, size := query(t, "new package dir")
	if outcome.Hit() || !outcome.Stored {
		t.Fatalf("new package dir: outcome %+v, want a stored miss", outcome)
	}
	if outcome, again := query(t, "new package dir, warm"); !outcome.Hit() || again != size {
		t.Fatalf("new package dir, warm: outcome %+v with %d packages, want a hit with %d", outcome, again, size)
	}

	// A package error is cmd/go's verdict on state no witness covers.
	writeTestFile(t, filepath.Join(root, "g", "g.go"), "package g\n\nimport _ \"example.com/app/missing\"\n")
	for _, label := range []string{"package error", "package error, again"} {
		if outcome, _ := query(t, label); outcome.Reason != graphUncacheable || outcome.Stored {
			t.Fatalf("%s: outcome %+v, want %s and not stored", label, outcome, graphUncacheable)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "g")); err != nil {
		t.Fatal(err)
	}
	if outcome, _ := query(t, "error removed"); !outcome.Hit() {
		t.Fatalf("error removed: outcome %+v, want the earlier entry's hit", outcome)
	}
}

// TestModuleMetadataGraphSource pins the Module side of the metadata graph:
// one acquisition per world load, through the Options source with the typed
// load's patterns, a cache hit counted as one, and the closure gauge fed from
// the graph. A test module requires gsx through a directory replacement,
// which no graph witness covers, so a real cache hit is pinned by
// TestMetadataGraphCache instead; here the source reports one. Not parallel:
// the counters are process-wide.
func TestModuleMetadataGraphSource(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeGraphDiffModule(t, root)
	writeTestFile(t, filepath.Join(root, "go.mod"), "module "+graphTestModule+"\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	var calls [][]string
	source := func(context *codegen.GoCommandContext, manifest *sourceview.Manifest, patterns []string) (sourceview.Graph, bool, error) {
		calls = append(calls, patterns)
		graph, err := codegen.ListMetadataGraph(context, manifest, patterns)
		return graph, true, err
	}
	before := codegen.Counters()
	m, err := codegen.Open(codegen.Options{ModuleRoot: root, ModulePath: graphTestModule, MetadataGraph: source})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Package(filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	after := codegen.Counters()
	if len(calls) != 1 || !slices.Contains(calls[0], "./...") {
		t.Fatalf("source calls %v, want one with the typed load's ./... pattern", calls)
	}
	if loads, hits := after.MetadataLoads-before.MetadataLoads, after.MetadataCacheHits-before.MetadataCacheHits; loads != 1 || hits != 1 {
		t.Fatalf("%d metadata loads, %d cache hits; want 1 and 1", loads, hits)
	}
	if typed := after.TypedLoads - before.TypedLoads; typed < 1 {
		t.Fatalf("%d typed loads; the metadata graph replaces none yet", typed)
	}
	// The gsx runtime and a's closure (b's strings and unicode/utf8, e's
	// embed) are external.
	if got := m.ExternalClosureSize(); got == 0 {
		t.Fatal("ExternalClosureSize is 0 after analyzing a")
	}
}
