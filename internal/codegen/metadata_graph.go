package codegen

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/gsxhq/gsx/internal/sourceview"
	"golang.org/x/tools/go/packages"
)

// The metadata graph is step 1 of the lazy world
// (docs/superpowers/specs/2026-12-02-lazy-world-loading-design.md, 3.1 and 5):
// cmd/go's package selection for the Module's load patterns, with no syntax
// and no types. In this step it is built beside the typed load and read only
// to measure (ExternalClosureSize); nothing consults it for analysis yet.

// metadataGraphQuery is the go list invocation of the Module's metadata
// query, minus the overlay and the patterns. It is go/packages' own query for
// the typed load's Config (golistargs and jsonFlag, x/tools go/packages)
// without the fields only types or syntax need, so both select the same
// packages and files and report the same errors. It must not list a field
// the typed load does not: EmbedFiles, for one, makes cmd/go resolve embed
// patterns and report their errors, which the typed load never sees. Without
// it nothing in the graph depends on embedded files, so the graph cache's
// witness needs none.
var metadataGraphQuery = []string{
	"list",
	"-e",
	"-json=Name,ImportPath,Error,Dir,GoFiles,CgoFiles,CompiledGoFiles,Imports,DepsErrors,Module,Standard",
	"-compiled=true",
	"-test=false",
	"-export=false",
	"-deps=true",
	"-find=false",
	"-buildvcs=false",
	"-pgo=off",
}

// MetadataGraphQueryIdentity names metadataGraphQuery for a persistent key: a
// cached graph listed by a different query must not be served.
func MetadataGraphQueryIdentity() string { return strings.Join(metadataGraphQuery, " ") }

// MetadataGraphSource returns the metadata graph for patterns under
// manifest's overlay, run with context. cacheHit reports that the graph came
// from a persistent store and no go list ran. gen supplies one backed by the
// generate graph cache; nil means ListMetadataGraph.
type MetadataGraphSource func(context *GoCommandContext, manifest *sourceview.Manifest, patterns []string) (graph sourceview.Graph, cacheHit bool, err error)

// ListMetadataGraph runs the Module's metadata query for patterns under
// manifest's overlay. go list runs with -e, so package-level errors are in
// the graph (PackageMetadata.Error, DepsErrors), not in err. It runs as
// go/packages runs go list, PWD included, so main-module paths are spelled
// under the module root as given, never through resolved symlinks.
func ListMetadataGraph(context *GoCommandContext, manifest *sourceview.Manifest, patterns []string) (sourceview.Graph, error) {
	overlay, err := manifest.MaterializePackagesOverlay()
	if err != nil {
		return nil, fmt.Errorf("codegen: materialize source manifest: %w", err)
	}
	defer overlay.Close()
	args := append(append([]string(nil), metadataGraphQuery...), "-overlay="+overlay.Path(), "--")
	args = append(args, patterns...)
	out, err := context.runAsPackages(args...)
	if err != nil {
		return nil, fmt.Errorf("codegen: go list: %w", err)
	}
	graph, err := sourceview.DecodeGraph(strings.NewReader(string(out)))
	if err != nil {
		return nil, fmt.Errorf("codegen: decode go list: %w", err)
	}
	return graph, nil
}

// metadataLoads, metadataCacheHits: see AnalysisCounters.
var (
	metadataLoads     atomic.Int64
	metadataCacheHits atomic.Int64
)

// metadataGraph is one immutable metadata graph with the facts the typed load
// provides today, derived without types: the main-module packages
// (projectSourcePackages' selection rule), the rejected back-edge packages
// (externalBackedgePackages), and the target type sizes.
type metadataGraph struct {
	packages map[string]*sourceview.PackageMetadata // import path -> metadata
	sizes    types.Sizes
	// project maps a main-module import path to its logical dir.
	project   map[string]string
	backedges map[string][]string
	cacheHit  bool
}

func newMetadataGraph(graph sourceview.Graph, goArch, moduleRoot, physicalRoot, modulePath string, cacheHit bool) (*metadataGraph, error) {
	sizes := types.SizesFor("gc", goArch)
	if sizes == nil {
		return nil, fmt.Errorf("codegen: no gc type sizes for GOARCH %q", goArch)
	}
	g := &metadataGraph{
		packages: make(map[string]*sourceview.PackageMetadata, len(graph)),
		sizes:    sizes,
		project:  map[string]string{},
		cacheHit: cacheHit,
	}
	imports := make(map[string][]string, len(graph))
	for path, metadata := range graph {
		g.packages[path] = &metadata
		imports[path] = metadata.Imports
		if dir, ok := metadataProjectDir(&metadata, moduleRoot, physicalRoot, modulePath); ok {
			g.project[path] = dir
		}
	}
	g.backedges = backedgesFromImports(imports, g.project)
	return g, nil
}

// metadataProjectDir applies projectSourcePackages' selection rule to one
// listed package: a main-module package of modulePath, rooted at moduleRoot,
// whose import path is the one its dir implies.
func metadataProjectDir(pkg *sourceview.PackageMetadata, moduleRoot, physicalRoot, modulePath string) (string, bool) {
	if pkg.Dir == "" || pkg.Module == nil || !pkg.Module.Main || pkg.Module.Path != modulePath {
		return "", false
	}
	moduleDir, ok := logicalProjectPath(pkg.Module.Dir, moduleRoot, physicalRoot)
	if !ok || moduleDir != filepath.Clean(moduleRoot) {
		return "", false
	}
	dir, ok := logicalProjectPath(pkg.Dir, moduleRoot, physicalRoot)
	if !ok {
		return "", false
	}
	expectedPath, ok := importPathForDir(moduleRoot, modulePath, dir)
	if !ok || expectedPath != pkg.ImportPath {
		return "", false
	}
	return dir, true
}

// metadataSourcePackage is what retainedSourcePackage takes from the typed
// load that metadata alone provides: everything but syntax and parse errors.
type metadataSourcePackage struct {
	pkgPath         string
	name            string
	compiledGoFiles []string
	listErrors      []packages.Error
	goVersion       string
}

// sourcePackages derives, per logical dir, the metadata half of
// projectSourcePackages' result, with excludedFiles (the manifest's sentinel
// files) left out as retainedSourcePackage leaves them out.
func (g *metadataGraph) sourcePackages(excludedFiles map[string]bool, moduleRoot, physicalRoot, loadDir string) map[string]metadataSourcePackage {
	out := make(map[string]metadataSourcePackage, len(g.project))
	for path, dir := range g.project {
		pkg := g.packages[path]
		compiled := compiledGoFiles(pkg, loadDir)
		files := make([]string, 0, len(compiled))
		for _, file := range compiled {
			if logical, ok := logicalProjectPath(file, moduleRoot, physicalRoot); ok {
				file = logical
			} else {
				file = filepath.Clean(file)
			}
			if !excludedFiles[file] {
				files = append(files, file)
			}
		}
		sort.Strings(files)
		goVersion := ""
		if pkg.Module != nil {
			goVersion = goDirectiveLanguageVersion(pkg.Module.GoVersion)
		}
		out[dir] = metadataSourcePackage{
			pkgPath:         path,
			name:            pkg.Name,
			compiledGoFiles: files,
			listErrors:      listErrors(pkg),
			goVersion:       goVersion,
		}
	}
	return out
}

// compiledGoFiles is go/packages' Package.CompiledGoFiles for pkg (golist.go,
// x/tools v0.52.0, without the typecheckCgo mode no gsx load sets): joined
// onto Dir, with the non-Go files cmd/go reports there removed
// (golang.org/issue/28749; an extensionless name is a cgo-processed file from
// the build cache), GoFiles when cmd/go compiled none, and for a package whose
// files cmd/go could not read, the file its error names (golang/go#39986).
// loadDir is the directory the load ran in, which a relative error position
// is relative to.
func compiledGoFiles(pkg *sourceview.PackageMetadata, loadDir string) []string {
	absJoin := func(lists ...[]string) []string {
		var out []string
		for _, list := range lists {
			for _, file := range list {
				if !filepath.IsAbs(file) {
					file = filepath.Join(pkg.Dir, file)
				}
				out = append(out, file)
			}
		}
		return out
	}
	var out []string
	for _, file := range absJoin(pkg.CompiledGoFiles) {
		if ext := filepath.Ext(file); ext != ".go" && ext != "" {
			continue
		}
		out = append(out, file)
	}
	if pkg.ImportPath == "unsafe" {
		out = nil // go list's fake unsafe.go (golang.org/issue/59929)
	} else if len(out) == 0 {
		out = absJoin(pkg.GoFiles, pkg.CgoFiles)
	}
	if file, ok := fileFromError(pkg, loadDir); ok {
		out = append(out, file)
	}
	return out
}

// fileFromError is go/packages' recovery of an unreadable package's file from
// its error (golist.go, shouldAddFilenameFromError and addFilenameFromPos).
func fileFromError(pkg *sourceview.PackageMetadata, loadDir string) (string, bool) {
	if pkg.Error == nil || len(pkg.GoFiles) > 0 || len(pkg.CompiledGoFiles) > 0 {
		return "", false
	}
	if stack := pkg.Error.ImportStack; len(stack) != 0 && stack[len(stack)-1] != pkg.ImportPath {
		return "", false
	}
	fromPos := func(pos string) (string, bool) {
		filename := strings.TrimSpace(strings.Split(pos, ":")[0])
		if filename == "" {
			return "", false
		}
		if !filepath.IsAbs(filename) {
			filename = filepath.Join(loadDir, filename)
		}
		if info, _ := os.Stat(filename); info == nil {
			return "", false
		}
		return filename, true
	}
	if file, ok := fromPos(pkg.Error.Pos); ok {
		return file, true
	}
	// The position can be only in the text, as when the package name is a
	// keyword (golang.org/issue/39763).
	return fromPos(pkg.Error.Err)
}

// listErrors is go/packages' Package.Errors for pkg before type checking
// (golist.go, x/tools v0.52.0): its own cmd/go error, then the import-site
// errors DecodeGraph attributed to it.
func listErrors(pkg *sourceview.PackageMetadata) []packages.Error {
	var out []packages.Error
	if pkg.Error != nil {
		msg := strings.TrimSpace(pkg.Error.Err) // golang.org/issue/32363
		if (msg == "import cycle not allowed" || msg == "import cycle not allowed in test") && len(pkg.Error.ImportStack) != 0 {
			stack := make([]string, len(pkg.Error.ImportStack))
			for i, s := range pkg.Error.ImportStack {
				stack[i] = strings.TrimSuffix(s, " (test)")
			}
			msg += fmt.Sprintf(": import stack: %v", stack)
		}
		out = append(out, packages.Error{Pos: pkg.Error.Pos, Msg: msg, Kind: packages.ListError})
	}
	for _, err := range pkg.ImporterErrors {
		out = append(out, packages.Error{Pos: err.Pos, Msg: err.Err, Kind: packages.ListError})
	}
	return out
}

// isExternalChecked reports whether path is an external package a typed load
// checks from source: not a main-module package, not a rejected back-edge,
// and not unsafe (go/types supplies it) or the cgo pseudo-package C.
func (g *metadataGraph) isExternalChecked(path string) bool {
	if path == "unsafe" || path == "C" {
		return false
	}
	if _, local := g.project[path]; local {
		return false
	}
	_, backedge := g.backedges[path]
	return !backedge
}

// metadataClosure accumulates the external import closure of a set of roots
// over one metadataGraph: every external package a typed load would have to
// check to serve the roots, through main-module packages too. Not safe for
// concurrent use; the Module guards it with m.mu.
type metadataClosure struct {
	graph    *metadataGraph
	visited  map[string]bool
	external int
}

func newMetadataClosure(graph *metadataGraph) *metadataClosure {
	return &metadataClosure{graph: graph, visited: map[string]bool{}}
}

// add extends the closure with root's import closure. Paths outside the graph
// count as nothing: the typed load could not have checked them either.
func (c *metadataClosure) add(root string) {
	if c == nil || c.visited[root] {
		return
	}
	stack := []string{root}
	c.visited[root] = true
	for len(stack) > 0 {
		path := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		pkg := c.graph.packages[path]
		if pkg == nil {
			continue
		}
		if c.graph.isExternalChecked(path) {
			c.external++
		}
		for _, imported := range pkg.Imports {
			if !c.visited[imported] {
				c.visited[imported] = true
				stack = append(stack, imported)
			}
		}
	}
}

// size is the number of external packages in the closure.
func (c *metadataClosure) size() int {
	if c == nil {
		return 0
	}
	return c.external
}

// loadMetadataGraph acquires the metadata graph for patterns under manifest
// through opts.MetadataGraph, or by listing it.
func (m *Module) loadMetadataGraph(manifest *sourceview.Manifest, patterns []string) (*metadataGraph, error) {
	metadataLoads.Add(1)
	var graph sourceview.Graph
	var cacheHit bool
	var err error
	if m.opts.MetadataGraph != nil {
		graph, cacheHit, err = m.opts.MetadataGraph(m.goContext, manifest, patterns)
	} else {
		graph, err = ListMetadataGraph(m.goContext, manifest, patterns)
	}
	if err != nil {
		return nil, err
	}
	if cacheHit {
		metadataCacheHits.Add(1)
	}
	return newMetadataGraph(graph, m.goContext.goArch, manifest.ModuleRoot(), manifest.PhysicalRoot(), m.opts.ModulePath, cacheHit)
}

// noteTypeChecked extends the external closure with the main-module package
// pkgPath, which an analysis is about to type-check.
func (m *Module) noteTypeChecked(pkgPath string) {
	m.mu.Lock()
	m.extClosure.add(pkgPath)
	m.mu.Unlock()
}

// ExternalClosureSize is the number of external packages (standard library
// and third-party, unsafe excluded) in the import closure of the configured
// packages plus every main-module package this Module has type-checked since
// it last loaded its world: what a lazy world would have to check to serve the
// same requests. 0 before the first load, in Bundle mode, or when the
// metadata graph failed to load.
func (m *Module) ExternalClosureSize() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.extClosure.size()
}

// worldPublished, when set by a test, runs after externalImporter publishes a
// world, with the manifest it was loaded under. The metadata parity check
// (metadata_parity_test.go) uses it to compare every Module's metadata graph
// with its typed load.
var worldPublished func(m *Module, manifest *sourceview.Manifest)
