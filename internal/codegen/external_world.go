package codegen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gsxhq/gsx/internal/sourceview"
	"golang.org/x/tools/go/packages"
)

// The external world is step 2 of the lazy world
// (docs/superpowers/specs/2026-12-02-lazy-world-loading-design.md, 3.3 and
// 3.5): the types of every package outside the main module, built on demand
// from source and shared by every Module of one resolution context.
//
// An external package is typed the first time moduleImporter delegates its
// path: its dependencies first, from the metadata graph, then its own compiled
// files, parsed with comments and without object resolution and checked with
// IgnoreFuncBodies. go/types skips the unused-import check when bodies are
// ignored, so the declarations match a full check. A configured package
// (filters, aliases, renderers, class merger, LoadPkgs) is checked with
// bodies, because its errors gate the configuration (configuredExternal).
//
// Identity. One types.Package per package key per world, and every Module on
// the world shares it. A package key is gopls' shape (spec 3.6): the
// package's own metadata, its compiled file list and its Go version, plus the
// keys of its dependencies, so an entry can never be bound to dependencies of
// different content. Contents under the module cache, the build cache and a
// release GOROOT cannot change while the key holds; every other file a cached
// package was parsed from is stamped, and a stale stamp drops the whole
// world, because importers pin package identity.
//
// A package with errors, its own or a dependency's, is served but not cached
// in the world: a transient authoring state (a file read failure, a broken
// replace target) must not outlive its fix. The Module's view keeps it, so
// its importers within that view still see one identity.
//
// Positions. The world owns a FileSet that is never rebuilt and only grows,
// with every position above sharedWorldBase (positionResolver routes on it).
// A retained PackageResult captures the pointer, which never changes.

// immutableSources names the source trees whose file contents a package key
// fixes: the module cache (go.sum verifies it), the build cache (cgo output,
// addressed by its inputs) and the GOROOT of a release toolchain (the
// compiler identity in the world key). Empty roots match nothing.
type immutableSources struct {
	modCache      string
	buildCache    string
	goRoot        string
	releaseGoRoot bool
}

func (s immutableSources) immutable(file string) bool {
	within := func(root string) bool { return root != "" && sourceview.PathWithin(root, file) }
	return within(s.modCache) || within(s.buildCache) || (s.releaseGoRoot && within(s.goRoot))
}

// externalWorld is the process-wide store of external packages for one
// resolution context (externalWorldKey).
type externalWorld struct {
	fset   *token.FileSet
	mu     sync.Mutex
	slots  map[string]*externalSlot // package key -> slot
	stamps []fileStamp              // mutable files of cached packages
}

// externalSlot is one package key's typing, filled once by the view that
// created it.
type externalSlot struct {
	done   chan struct{}
	result externalPackage
}

// externalPackage is one typed external package.
type externalPackage struct {
	pkg  *types.Package
	errs []packages.Error // errors of the check that typed pkg, in go/packages order
	// healthy: no errors here or in any dependency.
	healthy bool
	// full holds the errors of a check with bodies, filled when pkg was typed
	// with bodies or on the first configured request after.
	full *fullCheck
}

type fullCheck struct {
	once sync.Once
	errs []packages.Error
}

func newExternalWorld() *externalWorld {
	fset := token.NewFileSet()
	// Reserve the high Pos range before anything is added, so every position
	// in this world sorts above every per-Module position.
	fset.AddFile("gsx:shared-world-base", sharedWorldBase, 0)
	return &externalWorld{fset: fset, slots: map[string]*externalSlot{}}
}

// fresh reports whether every stamped mutable file is unchanged.
func (w *externalWorld) fresh() bool {
	w.mu.Lock()
	stamps := w.stamps
	w.mu.Unlock()
	for _, s := range stamps {
		info, err := os.Stat(s.path)
		if err != nil || info.Size() != s.size || info.ModTime().UnixNano() != s.mtime {
			return false
		}
	}
	return true
}

// acquire returns key's slot and whether the caller created it and must
// fill it with fill.
func (w *externalWorld) acquire(key string) (*externalSlot, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if slot := w.slots[key]; slot != nil {
		return slot, false
	}
	slot := &externalSlot{done: make(chan struct{})}
	w.slots[key] = slot
	return slot, true
}

// fill publishes slot's typing. An unhealthy package leaves the world (see
// the identity note above); its waiters still receive it.
// stamps are the mutable files result was read from, stamped before reading.
func (w *externalWorld) fill(key string, slot *externalSlot, result externalPackage, stamps []fileStamp) {
	w.mu.Lock()
	slot.result = result
	if result.healthy {
		w.stamps = append(w.stamps, stamps...)
	} else if w.slots[key] == slot {
		delete(w.slots, key)
	}
	w.mu.Unlock()
	close(slot.done)
}

// The external worlds of this process, one per resolution context. Unbounded
// and never evicted but replaced: a world follows configuration and go.mod
// resolution, which a CLI or test process holds a few of and a language
// server one per open root.
var (
	externalWorldsMu sync.Mutex
	externalWorlds   = map[string]*externalWorld{}
	// externalWorldLoads counts worlds created (a new resolution context, or
	// a stale world dropped); externalWorldHits counts worlds reused.
	externalWorldLoads atomic.Int64
	externalWorldHits  atomic.Int64
)

// ExternalWorldLoads returns the process-wide count of external worlds
// created: a resolution context seen for the first time, or a world dropped
// because a mutable file it typed changed. No main-module edit creates one.
func ExternalWorldLoads() int64 { return externalWorldLoads.Load() }

// ExternalWorldHits returns the process-wide count of metadata loads that
// reused a fresh external world.
func ExternalWorldHits() int64 { return externalWorldHits.Load() }

// acquireExternalWorld returns the fresh world for key, replacing a stale one.
func acquireExternalWorld(key string) *externalWorld {
	externalWorldsMu.Lock()
	defer externalWorldsMu.Unlock()
	if w := externalWorlds[key]; w != nil && w.fresh() {
		externalWorldHits.Add(1)
		return w
	}
	w := newExternalWorld()
	externalWorlds[key] = w
	externalWorldLoads.Add(1)
	return w
}

// externalWorldKey is a world's resolution context: where go.mod resolves
// dependencies from (sharedWorldOrigin), the frozen build environment and
// the toolchain identity. The main module's path is not in it: no main-module
// package ever enters a world (back-edging externals are rejected first).
func (m *Module) externalWorldKey() string {
	toolchain := ""
	if m.goContext != nil && m.goContext.goLauncher != nil {
		toolchain = m.goContext.goLauncher.CompilerIdentity()
	}
	h := sha256.New()
	fmt.Fprintf(h, "origin\x00%s\x00", sharedWorldOrigin(m.opts.ModuleRoot, m.buildEnv, m.moduleIsVendored()))
	env := append([]string(nil), m.buildEnv...)
	sort.Strings(env)
	fmt.Fprintf(h, "env\x00%d\x00", len(env))
	for _, v := range env {
		fmt.Fprintf(h, "%s\x00", v)
	}
	fmt.Fprintf(h, "toolchain\x00%s\x00", toolchain)
	return hex.EncodeToString(h.Sum(nil))
}

// externalView is one Module's importer over one metadata graph: the
// external packages it has typed, from its world or, when unhealthy, its own.
// Import is safe for concurrent use.
type externalView struct {
	world   *externalWorld
	graph   *metadataGraph
	loadDir string // the directory the metadata query ran in
	sources immutableSources
	mu      sync.Mutex
	keys    map[string]string // import path -> package key; "" when not cacheable
	entries map[string]*viewEntry
}

// viewEntry is one external package's typing within a view.
type viewEntry struct {
	done   chan struct{}
	result externalPackage
	// imports maps each import as written to the package it resolves to,
	// as go/packages builds Package.Imports.
	imports map[string]string
	// importErrors are go/packages' per-import refinement errors: a package
	// the graph does not hold, or an edge closing an import cycle.
	importErrors map[string]error
}

func newExternalView(world *externalWorld, graph *metadataGraph, loadDir string, sources immutableSources) *externalView {
	return &externalView{
		world:   world,
		graph:   graph,
		loadDir: loadDir,
		sources: sources,
		keys:    map[string]string{},
		entries: map[string]*viewEntry{},
	}
}

// typed reports how many external packages the view holds.
func (v *externalView) typed() int {
	if v == nil {
		return 0
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.entries)
}

// Import types path on first use. Main-module packages, rejected back-edges
// and paths outside the graph are not loaded, as before the world was lazy.
func (v *externalView) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	if v.graph.packages[path] == nil || !v.graph.isExternalChecked(path) {
		return nil, fmt.Errorf("cached importer: %q not loaded", path)
	}
	return v.ensure(path, false).result.pkg, nil
}

// configured types path as a configured package and returns its types with
// the errors of a check with bodies, in go/packages order.
func (v *externalView) configured(path string) (*types.Package, []packages.Error, error) {
	if v == nil {
		return nil, nil, fmt.Errorf("cached importer: %q not loaded", path)
	}
	if v.graph.packages[path] == nil || !v.graph.isExternalChecked(path) {
		return nil, nil, fmt.Errorf("cached importer: %q not loaded", path)
	}
	e := v.ensure(path, true)
	full := e.result.full
	full.once.Do(func() {
		deps := v.depResults(e)
		full.errs = v.check(v.graph.packages[path], e, deps, true).errs
	})
	return e.result.pkg, full.errs, nil
}

// ensure returns root's entry, typing root and every untyped package of its
// closure, dependencies first and concurrently. bodies checks root with
// bodies when this call types it.
func (v *externalView) ensure(root string, bodies bool) *viewEntry {
	v.mu.Lock()
	if e := v.entries[root]; e != nil {
		v.mu.Unlock()
		<-e.done
		return e
	}
	order := v.planLocked(root)
	for _, path := range order {
		v.keyLocked(path)
	}
	planned := make([]*viewEntry, len(order))
	for i, path := range order {
		planned[i] = v.entries[path]
	}
	v.mu.Unlock()
	for i, path := range order {
		go v.fill(path, planned[i], bodies && path == root)
	}
	e := planned[len(planned)-1]
	<-e.done
	return e
}

// prefetch plans the closure of every root the view has not planned and
// starts typing it, dependencies first and concurrently, without waiting: a
// scope walk names its whole external closure up front so the serial checker
// finds it typed or in flight instead of planning one import at a time. A root
// in bodies is checked with bodies, as configured would check it. Roots that
// Import would refuse are skipped. Planning is exactly ensure's, so a later
// Import or configured of a prefetched path waits on the same entry.
func (v *externalView) prefetch(roots []string, bodies map[string]bool) {
	if v == nil {
		return
	}
	v.mu.Lock()
	var order []string
	for _, root := range roots {
		if v.entries[root] != nil || v.graph.packages[root] == nil || !v.graph.isExternalChecked(root) {
			continue
		}
		order = append(order, v.planLocked(root)...)
	}
	for _, path := range order {
		v.keyLocked(path)
	}
	planned := make([]*viewEntry, len(order))
	for i, path := range order {
		planned[i] = v.entries[path]
	}
	v.mu.Unlock()
	for i, path := range order {
		go v.fill(path, planned[i], bodies[path])
	}
}

// planLocked creates an entry for root and every package of its closure the
// view has not planned, and returns them in post-order (root last). Plans are
// made whole under v.mu, so a planned package's dependencies are all planned
// by then and no two plans wait on each other. Edges are resolved and import
// cycles broken as go/packages' refine does (packages.go, x/tools v0.52.0).
func (v *externalView) planLocked(root string) []string {
	var order []string
	var stack []string
	onStack := map[string]bool{}
	var visit func(path string)
	visit = func(path string) {
		meta := v.graph.packages[path]
		e := &viewEntry{done: make(chan struct{}), imports: packageImports(meta)}
		v.entries[path] = e
		onStack[path] = true
		stack = append(stack, path)
		written := make([]string, 0, len(e.imports))
		for importPath := range e.imports {
			written = append(written, importPath)
		}
		sort.Strings(written)
		for _, importPath := range written {
			resolved := e.imports[importPath]
			var importErr error
			switch {
			case resolved == "unsafe":
				continue
			case v.graph.packages[resolved] == nil:
				importErr = fmt.Errorf("missing package: %q", resolved)
			case onStack[resolved]:
				importErr = fmt.Errorf("import cycle: %v", stack)
			}
			if importErr != nil {
				if e.importErrors == nil {
					e.importErrors = map[string]error{}
				}
				e.importErrors[importPath] = importErr
				continue
			}
			if v.entries[resolved] == nil {
				visit(resolved)
			}
		}
		stack = stack[:len(stack)-1]
		onStack[path] = false
		order = append(order, path)
	}
	visit(root)
	return order
}

// packageImports is go/packages' Package.Imports for meta (golist.go, x/tools
// v0.52.0): each import as written mapped to the package it resolves to, the
// pseudo-package C left out.
func packageImports(meta *sourceview.PackageMetadata) map[string]string {
	ids := make(map[string]bool, len(meta.Imports))
	for _, id := range meta.Imports {
		ids[id] = true
	}
	imports := make(map[string]string, len(meta.Imports))
	for path, id := range meta.ImportMap {
		imports[path] = id
		delete(ids, id)
	}
	for id := range ids {
		if id == "C" {
			continue
		}
		imports[id] = id
	}
	return imports
}

// keyLocked computes path's package key, its dependencies' first (plan
// order guarantees they are computed). A package with metadata errors, or an
// import the graph cannot serve, has none: it is unhealthy before typing.
func (v *externalView) keyLocked(path string) string {
	if key, ok := v.keys[path]; ok {
		return key
	}
	e := v.entries[path]
	meta := v.graph.packages[path]
	key := ""
	if len(listErrors(meta)) == 0 && len(e.importErrors) == 0 {
		h := sha256.New()
		field := func(s string) { fmt.Fprintf(h, "%d\x00%s\x00", len(s), s) }
		field("gsx-external-package-v1")
		field(meta.ImportPath)
		field(meta.Name)
		field(meta.Dir)
		if meta.Module != nil {
			field("module")
			field(meta.Module.Path)
			field(meta.Module.Version)
			field(meta.Module.GoVersion)
		}
		files := compiledGoFiles(meta, v.loadDir)
		field(fmt.Sprint(len(files)))
		for _, file := range files {
			field(file)
		}
		written := make([]string, 0, len(e.imports))
		for importPath := range e.imports {
			written = append(written, importPath)
		}
		sort.Strings(written)
		field(fmt.Sprint(len(written)))
		cacheable := true
		for _, importPath := range written {
			resolved := e.imports[importPath]
			depKey := "unsafe"
			if resolved != "unsafe" {
				depKey = v.keyLocked(resolved)
			}
			if depKey == "" {
				cacheable = false
				break
			}
			field(importPath)
			field(depKey)
		}
		if cacheable {
			key = hex.EncodeToString(h.Sum(nil))
		}
	}
	v.keys[path] = key
	return key
}

// depResults waits for e's dependencies and returns them by resolved path.
func (v *externalView) depResults(e *viewEntry) map[string]externalPackage {
	deps := make(map[string]externalPackage, len(e.imports))
	for importPath, resolved := range e.imports {
		if resolved == "unsafe" || e.importErrors[importPath] != nil {
			continue
		}
		v.mu.Lock()
		dep := v.entries[resolved]
		v.mu.Unlock()
		<-dep.done
		deps[resolved] = dep.result
	}
	return deps
}

// fill types path into e: from the world when its key is cacheable and its
// dependencies are healthy (they are then world entries too), else locally.
func (v *externalView) fill(path string, e *viewEntry, bodies bool) {
	defer close(e.done)
	deps := v.depResults(e)
	healthyDeps := true
	for _, dep := range deps {
		healthyDeps = healthyDeps && dep.healthy
	}
	v.mu.Lock()
	key := v.keys[path]
	v.mu.Unlock()
	meta := v.graph.packages[path]
	if key == "" || !healthyDeps {
		externalPackagesChecked.Add(1)
		e.result = v.check(meta, e, deps, bodies)
		return
	}
	slot, mine := v.world.acquire(key)
	if !mine {
		<-slot.done
		e.result = slot.result
		return
	}
	externalPackagesChecked.Add(1)
	// Stamped before the files are read: an edit while they are read then
	// leaves a stamp that no longer matches, and the world goes stale.
	stamps := v.stamps(meta)
	result := v.check(meta, e, deps, bodies)
	v.world.fill(key, slot, result, stamps)
	e.result = result
}

// stamps returns the size and mtime of meta's compiled files that the
// package key does not fix.
func (v *externalView) stamps(meta *sourceview.PackageMetadata) []fileStamp {
	var out []fileStamp
	for _, file := range compiledGoFiles(meta, v.loadDir) {
		if v.sources.immutable(file) {
			continue
		}
		stamp := fileStamp{path: file, size: -1}
		if info, err := os.Stat(file); err == nil {
			stamp.size, stamp.mtime = info.Size(), info.ModTime().UnixNano()
		}
		out = append(out, stamp)
	}
	return out
}

// externalCheckLimit bounds concurrent parse-and-check work, as go/packages'
// cpuLimit does.
var externalCheckLimit = make(chan struct{}, runtime.GOMAXPROCS(0))

// externalChecksInFlight is the number of check calls running now, and
// externalChecksInFlightMax its high-water mark (ExternalChecksInFlightMax).
var externalChecksInFlight, externalChecksInFlightMax atomic.Int64

// beforeExternalCheck, when set by a test, runs inside every check once it
// counts as in flight, with the checked package's path. Atomic: a prefetch's
// fills may still be checking when the test that set it returns.
var beforeExternalCheck atomic.Pointer[func(path string)]

// raiseHighWater raises mark to n if n is higher.
func raiseHighWater(mark *atomic.Int64, n int64) {
	for {
		cur := mark.Load()
		if n <= cur || mark.CompareAndSwap(cur, n) {
			return
		}
	}
}

// check parses and type-checks one external package into the world FileSet,
// as go/packages' loadPackage does for a source package (packages.go, x/tools
// v0.52.0), with comments kept, object resolution skipped and, unless bodies,
// function bodies ignored. deps holds e's resolved dependencies.
func (v *externalView) check(meta *sourceview.PackageMetadata, e *viewEntry, deps map[string]externalPackage, bodies bool) externalPackage {
	externalCheckLimit <- struct{}{}
	defer func() { <-externalCheckLimit }()
	defer externalChecksInFlight.Add(-1)
	raiseHighWater(&externalChecksInFlightMax, externalChecksInFlight.Add(1))
	if hook := beforeExternalCheck.Load(); hook != nil {
		(*hook)(meta.ImportPath)
	}
	fset := v.world.fset
	errs := listErrors(meta)
	appendError := func(err error) {
		switch err := err.(type) {
		case *os.PathError:
			errs = append(errs, packages.Error{Pos: err.Path + ":1", Msg: err.Err.Error(), Kind: packages.ParseError})
		case scanner.ErrorList:
			for _, err := range err {
				errs = append(errs, packages.Error{Pos: err.Pos.String(), Msg: err.Msg, Kind: packages.ParseError})
			}
		case types.Error:
			errs = append(errs, packages.Error{Pos: err.Fset.Position(err.Pos).String(), Msg: err.Msg, Kind: packages.TypeError})
		default:
			errs = append(errs, packages.Error{Pos: "-", Msg: err.Error(), Kind: packages.UnknownError})
		}
	}
	files := compiledGoFiles(meta, v.loadDir)
	syntax := make([]*ast.File, 0, len(files))
	for _, filename := range files {
		goFilesParsed.Add(1)
		src, err := os.ReadFile(filename)
		if err != nil {
			appendError(err)
			continue
		}
		file, err := parser.ParseFile(fset, filename, src, parser.AllErrors|parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			appendError(err)
		}
		if file != nil {
			syntax = append(syntax, file)
		}
	}
	healthy := true
	pkg := types.NewPackage(meta.ImportPath, meta.Name)
	tc := &types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == "unsafe" {
				return types.Unsafe, nil
			}
			resolved, ok := e.imports[path]
			if !ok {
				return nil, fmt.Errorf("no metadata for %s", path)
			}
			if err := e.importErrors[path]; err != nil {
				return nil, err
			}
			return deps[resolved].pkg, nil
		}),
		IgnoreFuncBodies: !bodies,
		Error:            appendError,
		Sizes:            v.graph.sizes,
	}
	if meta.Module != nil && meta.Module.GoVersion != "" {
		tc.GoVersion = "go" + meta.Module.GoVersion
	}
	typErr := types.NewChecker(tc, fset, pkg, nil).Files(syntax)
	// go/types 1.21 and 1.22 failed fast on a too-new package without
	// calling Error (golang/go#66525); go/packages reports it explicitly.
	if typErr != nil && len(errs) == 0 && len(syntax) > 0 {
		if msg := typErr.Error(); strings.HasPrefix(msg, "package requires newer Go version") {
			appendError(types.Error{Fset: fset, Pos: syntax[0].Package, Msg: msg})
		}
	}
	if typErr != nil && len(errs) == 0 {
		appendError(typErr)
	}
	if len(errs) > 0 {
		healthy = false
	}
	for _, dep := range deps {
		healthy = healthy && dep.healthy
	}
	full := &fullCheck{}
	if bodies {
		full.once.Do(func() { full.errs = errs })
	}
	return externalPackage{pkg: pkg, errs: errs, healthy: healthy, full: full}
}

// externalViewOf returns the view behind a Module's external importer; nil
// for a Bundle's prebuilt importer.
func externalViewOf(imp types.Importer) *externalView {
	guarded, ok := imp.(externalBackedgeImporter)
	if !ok {
		return nil
	}
	view, _ := guarded.packages.(*externalView)
	return view
}

// importerFunc adapts a function to types.Importer.
type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
