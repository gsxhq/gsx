package codegen

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gsxhq/gsx/internal/sourceview"
	"golang.org/x/tools/go/packages"
)

// The metadata parity check runs on every world any test in this package
// publishes: the metadata graph listed beside the typed load must carry
// exactly the facts the typed load gives typeCheckEnvironment,
// projectSourcePackages and externalBackedgePackages, and its closure must be
// the typed load's external world. It costs no extra load: the graph is built
// on every cold load anyway (lazy-world step 1).

var metadataParity struct {
	mu       sync.Mutex
	checked  int
	failures []string
}

func TestMain(m *testing.M) {
	worldPublished = recordMetadataParity
	code := m.Run()
	metadataParity.mu.Lock()
	failures, checked := metadataParity.failures, metadataParity.checked
	metadataParity.mu.Unlock()
	if len(failures) > 0 {
		fmt.Fprintf(os.Stderr, "metadata graph parity: %d of %d published worlds disagree with their typed load:\n%s\n", len(failures), checked, strings.Join(failures, "\n"))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func recordMetadataParity(m *Module, manifest *sourceview.Manifest) {
	diffs := metadataParityDiffs(m, manifest)
	metadataParity.mu.Lock()
	defer metadataParity.mu.Unlock()
	metadataParity.checked++
	if len(diffs) > 0 {
		metadataParity.failures = append(metadataParity.failures, fmt.Sprintf("  module %s:\n    %s", m.opts.ModuleRoot, strings.Join(diffs, "\n    ")))
	}
}

// metadataParityDiffs compares m's published typed facts with its metadata
// graph. It reads only fields published together under m.mu.
func metadataParityDiffs(m *Module, manifest *sourceview.Manifest) []string {
	m.mu.Lock()
	graph, graphErr := m.metadata, m.metadataErr
	typed := m.sourcePackages
	backedges := m.externalBackedges
	extPkgs := m.extPkgs
	m.mu.Unlock()
	if graph == nil {
		return []string{fmt.Sprintf("metadata graph did not load: %v", graphErr)}
	}
	var diffs []string
	diff := func(format string, args ...any) { diffs = append(diffs, fmt.Sprintf(format, args...)) }

	sentinels := map[string]bool{}
	for _, path := range manifest.SentinelFiles() {
		sentinels[path] = true
	}
	meta := graph.sourcePackages(sentinels, manifest.ModuleRoot(), manifest.PhysicalRoot(), m.opts.ModuleRoot)
	for dir, want := range typed {
		got, ok := meta[dir]
		if !ok {
			diff("%s: typed load has package %s, metadata graph does not", dir, want.pkgPath)
			continue
		}
		if got.pkgPath != want.pkgPath || got.name != want.name || got.goVersion != want.goVersion {
			diff("%s: metadata (%s, %s, %s), typed (%s, %s, %s)", dir, got.pkgPath, got.name, got.goVersion, want.pkgPath, want.name, want.goVersion)
		}
		if !reflect.DeepEqual(got.compiledGoFiles, want.compiledGoFiles) {
			diff("%s: compiled files: metadata %v, typed %v", dir, got.compiledGoFiles, want.compiledGoFiles)
		}
		var wantList []packages.Error
		for _, err := range want.metadataErrors {
			if err.Kind == packages.ListError {
				wantList = append(wantList, err)
			}
		}
		if !reflect.DeepEqual(got.listErrors, wantList) {
			diff("%s: list errors: metadata %v, typed %v", dir, got.listErrors, wantList)
		}
		if want.sizes != nil && !reflect.DeepEqual(graph.sizes, want.sizes) {
			diff("%s: sizes: metadata %v, typed %v", dir, graph.sizes, want.sizes)
		}
	}
	for dir, got := range meta {
		if _, ok := typed[dir]; !ok {
			diff("%s: metadata graph has package %s, typed load does not", dir, got.pkgPath)
		}
	}
	if !reflect.DeepEqual(nonNil(graph.backedges), nonNil(backedges)) {
		diff("back-edges: metadata %v, typed %v", graph.backedges, backedges)
	}

	// The closure of every main-module package and every load root is the
	// typed load's whole external world.
	closure := newMetadataClosure(graph)
	for path := range graph.project {
		closure.add(path)
	}
	for path := range graph.packages {
		if graph.packages[path].Module == nil || !graph.packages[path].Module.Main {
			continue
		}
		closure.add(path)
	}
	for _, root := range typedLoadRoots(m, manifest) {
		closure.add(root)
	}
	var gotExt, wantExt []string
	for path := range closure.visited {
		if graph.packages[path] != nil && graph.isExternalChecked(path) {
			gotExt = append(gotExt, path)
		}
	}
	for path := range extPkgs {
		if path != "unsafe" {
			wantExt = append(wantExt, path)
		}
	}
	sort.Strings(gotExt)
	sort.Strings(wantExt)
	if !reflect.DeepEqual(gotExt, wantExt) {
		diff("external world: metadata closure %d packages, typed load %d: %s", len(gotExt), len(wantExt), setDifference(gotExt, wantExt))
	}
	return diffs
}

// typedLoadRoots are externalImporter's non-pattern load paths.
func typedLoadRoots(m *Module, manifest *sourceview.Manifest) []string {
	roots := append([]string{gsxRuntimeImportPath, stdImportPath}, m.opts.FilterPkgs...)
	roots = append(roots, m.opts.LoadPkgs...)
	for _, a := range m.opts.Aliases {
		roots = append(roots, a.PkgPath)
	}
	for _, r := range finalRendererAliases(m.opts.Renderers) {
		roots = append(roots, r.PkgPath)
	}
	if m.opts.ClassMerger != nil {
		roots = append(roots, m.opts.ClassMerger.PkgPath)
	}
	for _, options := range m.opts.PerDir {
		roots = append(roots, options.FilterPkgs...)
		if options.ClassMerger != nil {
			roots = append(roots, options.ClassMerger.PkgPath)
		}
	}
	return append(roots, manifest.LoadRoots()...)
}

// sourceManifestForTest is the manifest the Module's world was loaded under.
func (m *Module) sourceManifestForTest() *sourceview.Manifest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sourceManifest
}

func nonNil(m map[string][]string) map[string][]string {
	if m == nil {
		return map[string][]string{}
	}
	return m
}

func setDifference(got, want []string) string {
	in := func(list []string) map[string]bool {
		set := map[string]bool{}
		for _, s := range list {
			set[s] = true
		}
		return set
	}
	g, w := in(got), in(want)
	var onlyGot, onlyWant []string
	for _, s := range got {
		if !w[s] {
			onlyGot = append(onlyGot, s)
		}
	}
	for _, s := range want {
		if !g[s] {
			onlyWant = append(onlyWant, s)
		}
	}
	return fmt.Sprintf("only metadata %v; only typed %v", onlyGot, onlyWant)
}

// TestMetadataParityUnresolvedEmbed pins that the metadata query lists only
// fields the typed load lists: an EmbedFiles request makes cmd/go resolve
// embed patterns, so a pattern matching nothing (a //go:embed all:dist before
// the first front-end build) would be an error only the metadata graph saw.
// The parity hook in TestMain is the assertion; this test publishes the world.
func TestMetadataParityUnresolvedEmbed(t *testing.T) {
	root := t.TempDir()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "go.mod", "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	writeFile(t, filepath.Join(root, "assets"), "assets.go", "package assets\n\nimport \"embed\"\n\n//go:embed all:dist\nvar Dist embed.FS\n")
	writeFile(t, filepath.Join(root, "page"), "page.gsx", "package page\n\ncomponent Page() { <p>page</p> }\n")
	m, err := Open(Options{ModuleRoot: root, ModulePath: "example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Package(filepath.Join(root, "page")); err != nil {
		t.Fatal(err)
	}
	if diffs := metadataParityDiffs(m, m.sourceManifestForTest()); len(diffs) > 0 {
		t.Fatalf("metadata graph disagrees with the typed load:\n%s", strings.Join(diffs, "\n"))
	}
}
