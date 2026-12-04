package gen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
// one acquisition per world load, through the Options source with the load's
// patterns, no typed load beside it, a cache hit counted as one, and the closure gauge fed from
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
		t.Fatalf("source calls %v, want one with the ./... pattern", calls)
	}
	if loads, hits := after.MetadataLoads-before.MetadataLoads, after.MetadataCacheHits-before.MetadataCacheHits; loads != 1 || hits != 1 {
		t.Fatalf("%d metadata loads, %d cache hits; want 1 and 1", loads, hits)
	}
	if typed := after.TypedLoads - before.TypedLoads; typed != 0 {
		t.Fatalf("%d typed loads; the metadata graph is the only load", typed)
	}
	// The gsx runtime and a's closure (b's strings and unicode/utf8, e's
	// embed) are external.
	if got := m.ExternalClosureSize(); got == 0 {
		t.Fatal("ExternalClosureSize is 0 after analyzing a")
	}
}

// TestMetadataGraphCacheServesOpenBuffers pins decision 2 of the lazy world
// design: the editor reuses generate's graph cache. A language server's source
// view carries every open buffer in its overlay. go list reads only a Go
// file's header and embed lines, which the witness covers, so a buffer that
// changes a body hits the graph its saved state stored, and one that changes
// an import misses.
func TestMetadataGraphCacheServesOpenBuffers(t *testing.T) {
	t.Setenv("GSXCACHE", t.TempDir())
	root := t.TempDir()
	writeGraphDiffModule(t, root)
	patterns := []string{"./..."}
	prep := graphPrep(t, root)
	if _, outcome, err := cachedGraph(prep.cacheDir, prep.goContext, prep.manifest, patterns, metadataGraphQuery); err != nil || !outcome.Stored {
		t.Fatalf("saved state: outcome %+v, err %v; want stored", outcome, err)
	}
	withBuffer := func(t *testing.T, src string) graphCacheOutcome {
		t.Helper()
		prep := graphPrep(t, root)
		manifest, err := prep.manifest.WithOverrides(map[string][]byte{filepath.Join(root, "a", "a.go"): []byte(src)})
		if err != nil {
			t.Fatal(err)
		}
		graph, outcome, err := cachedGraph(prep.cacheDir, prep.goContext, manifest, patterns, metadataGraphQuery)
		if err != nil {
			t.Fatal(err)
		}
		live, err := codegen.ListMetadataGraph(prep.goContext, manifest, patterns)
		if err != nil {
			t.Fatal(err)
		}
		if diff, ok := graphReadFieldsEqual(graph, live); !ok {
			t.Fatalf("cached graph differs from a live listing under the buffer (outcome %+v): %s", outcome, diff)
		}
		return outcome
	}
	saved := graphDiffModule["a/a.go"]
	if outcome := withBuffer(t, saved); !outcome.Hit() {
		t.Fatalf("unchanged buffer: outcome %+v, want a hit", outcome)
	}
	if outcome := withBuffer(t, strings.Replace(saved, "return 1", "return 2", 1)); !outcome.Hit() {
		t.Fatalf("body edit: outcome %+v, want a hit", outcome)
	}
	if outcome := withBuffer(t, strings.Replace(saved, "import (", "import (\n\t_ \"fmt\"", 1)); outcome.Hit() {
		t.Fatalf("import edit: outcome %+v, want a miss", outcome)
	}
}

// TestMetadataGraphCacheExcludedCgo pins that a main-module file importing
// "C" only blocks the graph cache when go list runs cgo on it. A file its
// build constraint leaves out (an opt-in cgo backend behind a tag), or any
// cgo file under CGO_ENABLED=0, is stored and hit, for the metadata and the
// generate query; the same tree listed with the tag, and a cgo file that is
// built, stay uncacheable, because cgo reads headers no witness covers.
func TestMetadataGraphCacheExcludedCgo(t *testing.T) {
	cgoEnabled, err := exec.Command("go", "env", "CGO_ENABLED").Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GSXCACHE", t.TempDir())
	root := t.TempDir()
	writeGraphDiffModule(t, root)
	const optin = "//go:build gsxoptin\n\npackage h\n\n/*\nstatic int one(void) { return 1; }\n*/\nimport \"C\"\n\nvar One = C.one()\n"
	const built = "package h\n\n/*\nstatic int one(void) { return 1; }\n*/\nimport \"C\"\n\nvar One = C.one()\n"
	writeTestFile(t, filepath.Join(root, "h", "h.go"), "package h\n")
	writeTestFile(t, filepath.Join(root, "h", "optin.go"), optin)
	patterns := []string{"./..."}
	queries := []struct {
		name  string
		query graphQuery
	}{{"metadata", metadataGraphQuery}, {"generate", generateGraphQuery}}
	// query runs both queries and checks each cached graph against a live
	// listing; want is the outcome both must report.
	query := func(t *testing.T, label string, want func(graphCacheOutcome) bool) {
		t.Helper()
		for _, q := range queries {
			prep := graphPrep(t, root)
			graph, outcome, err := cachedGraph(prep.cacheDir, prep.goContext, prep.manifest, patterns, q.query)
			if err != nil {
				t.Fatalf("%s, %s query: %v", label, q.name, err)
			}
			live, err := q.query.list(prep.goContext, prep.manifest, patterns)
			if err != nil {
				t.Fatal(err)
			}
			if diff, ok := graphReadFieldsEqual(graph, live); !ok {
				t.Fatalf("%s, %s query: cached graph differs from a live listing (outcome %+v): %s", label, q.name, outcome, diff)
			}
			if !want(outcome) {
				t.Fatalf("%s, %s query: unexpected outcome %+v", label, q.name, outcome)
			}
		}
	}
	storedMiss := func(o graphCacheOutcome) bool { return o.Reason == graphEntryMissing && o.Stored }
	hit := func(o graphCacheOutcome) bool { return o.Hit() }
	refused := func(o graphCacheOutcome) bool {
		return o.Reason == graphUncacheable && !o.Stored && strings.Contains(o.Detail, "built h/optin.go with cgo")
	}

	query(t, "excluded cgo, cold", storedMiss)
	query(t, "excluded cgo, warm", hit)

	// CGO_ENABLED is part of the build context, which keys the graph: with
	// cgo off go list leaves every cgo file out, constraint or not.
	t.Run("cgo disabled", func(t *testing.T) {
		t.Setenv("CGO_ENABLED", "0")
		writeTestFile(t, filepath.Join(root, "h", "optin.go"), built)
		t.Cleanup(func() { writeTestFile(t, filepath.Join(root, "h", "optin.go"), optin) })
		query(t, "cgo disabled, cold", storedMiss)
		query(t, "cgo disabled, warm", hit)
	})

	if strings.TrimSpace(string(cgoEnabled)) != "1" {
		t.Skip("selected Go environment has cgo disabled; the built-cgo cases need it")
	}
	// The tag selects the file: a separate entry, and go list now runs cgo.
	t.Run("tag selects the cgo file", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-tags=gsxoptin")
		query(t, "tagged", refused)
		query(t, "tagged, again", refused)
	})
	query(t, "untagged after tagged", hit)

	// Without the constraint the file is built: never stored.
	writeTestFile(t, filepath.Join(root, "h", "optin.go"), built)
	query(t, "built cgo", refused)
	query(t, "built cgo, again", refused)
}
