package sourceview

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/mod/modfile"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

var ErrUncacheableCgo = errors.New("sourceview: mutable cgo package is not representable by persistent source projection")

// ModuleMetadata is the cmd/go module provenance attached to PackageMetadata.
// Its fields are exported because encoding/json fills the `go list -json`
// schema directly.
type ModuleMetadata struct {
	Path      string
	Version   string
	Dir       string
	GoMod     string
	GoVersion string
	Main      bool
	Replace   *ModuleMetadata
}

// PackageMetadata is the exact active package selection reported by cmd/go.
// Its fields are exported because encoding/json fills the `go list -json`
// schema directly.
type PackageMetadata struct {
	ImportPath string
	// Name is the package clause name. Empty in graphs listed without it
	// (the generate graph query does not need it).
	Name    string
	Dir     string
	Imports []string
	// ImportMap maps an import path as written in source to the package it
	// resolves to, where the two differ (a vendored standard-library
	// dependency). Empty in graphs listed without it.
	ImportMap       map[string]string `json:",omitempty"`
	Deps            []string
	GoFiles         []string
	CgoFiles        []string
	CompiledGoFiles []string
	// EmbedFiles are the files this package embeds, relative to Dir. The
	// projection ignores them; the persistent graph store witnesses them.
	EmbedFiles []string
	Standard   bool
	Module     *ModuleMetadata
	// Error and DepsErrors are cmd/go's per-package errors, present only in
	// graphs listed with -e (the Module metadata query).
	Error      *PackageError
	DepsErrors []*PackageError
	// ImporterErrors are errors cmd/go reported on a duplicate, erroneous
	// variant of a package this one imports, attributed to this importer as
	// go/packages attributes them (golang.org/issue/36188; see DecodeGraph).
	ImporterErrors []*PackageError `json:",omitempty"`
}

// PackageError is cmd/go's `go list -json` package error.
type PackageError struct {
	ImportStack []string
	Pos         string
	Err         string
}

// HasErrors reports whether any package of graph carries a cmd/go error.
func (graph Graph) HasErrors() bool {
	for _, metadata := range graph {
		if metadata.Error != nil || len(metadata.DepsErrors) > 0 || len(metadata.ImporterErrors) > 0 {
			return true
		}
	}
	return false
}

// Graph is an import-path-indexed cmd/go package selection.
type Graph map[string]PackageMetadata

// DecodeGraph decodes the concatenated JSON objects emitted by `go list
// -deps -json -compiled`.
//
// With -e, cmd/go can list one import path twice: an invalid import (of a
// main package, say) yields an erroneous variant beside the real package.
// DecodeGraph resolves it as go/packages does (golist.go, x/tools v0.52.0):
// the first error-free variant wins, and the error of an earlier erroneous
// variant is attributed to its importer when it is an import-site error. Without
// -e such a listing fails in cmd/go, so this only matters for -e queries.
func DecodeGraph(reader io.Reader) (Graph, error) {
	graph := make(Graph)
	importerErrors := map[string][]*PackageError{}
	decoder := json.NewDecoder(reader)
	for {
		var metadata PackageMetadata
		err := decoder.Decode(&metadata)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("sourceview: decode Go package graph: %w", err)
		}
		if metadata.ImportPath == "" {
			return nil, fmt.Errorf("sourceview: Go package graph contains an empty import path")
		}
		if old, found := graph[metadata.ImportPath]; found {
			if old.Error == nil && metadata.Error == nil {
				if !reflect.DeepEqual(old, metadata) {
					return nil, fmt.Errorf("sourceview: go list gives conflicting information for package %v", metadata.ImportPath)
				}
				continue
			}
			if old.Error != nil {
				importer, attributed, err := importSiteErrorImporter(old)
				if err != nil {
					return nil, err
				}
				if attributed {
					importerErrors[importer] = append(importerErrors[importer], old.Error)
				}
			}
			if old.Error == nil {
				continue
			}
		}
		graph[metadata.ImportPath] = metadata
	}
	for importer, errs := range importerErrors {
		if metadata, ok := graph[importer]; ok {
			metadata.ImporterErrors = append(metadata.ImporterErrors, errs...)
			graph[importer] = metadata
		}
	}
	return graph, nil
}

// importSiteErrorImporter returns the importer an erroneous duplicate
// variant's error belongs to, when the error is one go/packages moves to the
// importer: an import of a non-importable package, or a disallowed use of an
// internal package.
func importSiteErrorImporter(variant PackageMetadata) (string, bool, error) {
	var kind string
	switch {
	case strings.Contains(variant.Error.Err, "not an importable package"):
		kind = "not an importable package"
	case strings.Contains(variant.Error.Err, "use of internal package") && strings.Contains(variant.Error.Err, "not allowed"):
		kind = "use of internal package not allowed"
	default:
		return "", false, nil
	}
	stack := variant.Error.ImportStack
	if len(stack) < 1 {
		return "", false, fmt.Errorf("sourceview: go list gave a %q error with an empty import stack", kind)
	}
	importer := stack[len(stack)-1]
	if importer == variant.ImportPath {
		// Older go commands put the package itself on top of the stack.
		if len(stack) < 2 {
			return "", false, fmt.Errorf("sourceview: go list gave a %q error with an import stack without an importer", kind)
		}
		importer = stack[len(stack)-2]
	}
	return importer, true, nil
}

type cacheInput struct {
	label       string
	logicalPath string
	digest      [sha256.Size]byte
	present     bool
}

type moduleProjection struct {
	inputs []cacheInput
	err    error
}

// CacheProjection is an immutable source-identity projection of one Manifest
// enriched by cmd/go's active Go-file and dependency selection plus the
// build-oblivious Go inputs used for generated helper naming.
type CacheProjection struct {
	manifest          *Manifest
	graph             Graph
	byDir             map[string]string
	packageInputs     map[string][]cacheInput
	packageInputErrs  map[string]error
	mutableModules    map[string]moduleProjection
	packageModuleKeys map[string]string
	mainInputs        []cacheInput
}

// NewCacheProjection joins the shared GSX manifest to cmd/go's selected graph.
// It validates every selected graph package claiming manifest ownership before
// any cache key can be computed, preventing cache metadata from describing a
// different package view than packages.Load.
func NewCacheProjection(manifest *Manifest, graph Graph) (*CacheProjection, error) {
	if manifest == nil {
		return nil, fmt.Errorf("sourceview: nil manifest")
	}
	projection := &CacheProjection{
		manifest:          manifest,
		graph:             cloneGraph(graph),
		byDir:             make(map[string]string),
		packageInputs:     make(map[string][]cacheInput),
		packageInputErrs:  make(map[string]error),
		mutableModules:    make(map[string]moduleProjection),
		packageModuleKeys: make(map[string]string),
	}
	view := newProjectionView(manifest)
	for importPath, metadata := range projection.graph {
		if metadata.ImportPath == "" {
			metadata.ImportPath = importPath
			projection.graph[importPath] = metadata
		}
		if metadata.Dir != "" {
			projection.byDir[view.paths.dir(metadata.Dir)] = importPath
		}
	}
	for _, metadata := range projection.graph {
		dir, owned := manifest.packageDirs[metadata.ImportPath]
		if !owned {
			continue
		}
		importPath := metadata.ImportPath
		if view.paths.dir(metadata.Dir) != view.paths.dir(dir) {
			return nil, fmt.Errorf("sourceview: selected package %q has dir %q, want manifest dir %q", importPath, metadata.Dir, dir)
		}
		if !view.isMainModule(metadata.Module) {
			return nil, fmt.Errorf("sourceview: selected package %q is not owned by main module %q", importPath, manifest.modulePath)
		}
	}

	var err error
	projection.mainInputs, err = moduleProvenanceInputs("main:"+manifest.modulePath, manifest.moduleRoot, filepath.Join(manifest.moduleRoot, "go.mod"), true)
	if err != nil {
		return nil, err
	}
	for importPath, metadata := range projection.graph {
		inputs, inputErr := projection.inputsForPackage(metadata, view)
		if inputErr != nil {
			projection.packageInputErrs[importPath] = inputErr
		} else {
			projection.packageInputs[importPath] = inputs
		}
		module, mutable := mutableModule(metadata.Module)
		if !mutable {
			continue
		}
		moduleKey := moduleIdentityKey(metadata.Module, module)
		projection.packageModuleKeys[importPath] = moduleKey
		if _, done := projection.mutableModules[moduleKey]; done {
			continue
		}
		goMod := module.GoMod
		if goMod == "" {
			goMod = filepath.Join(module.Dir, "go.mod")
		}
		moduleInputs, moduleErr := moduleProvenanceInputs("replace:"+moduleKey, module.Dir, goMod, true)
		if moduleErr == nil {
			descriptor := strings.Join([]string{
				"path=" + metadata.Module.Path,
				"version=" + metadata.Module.Version,
				"replace-path=" + module.Path,
				"replace-version=" + module.Version,
			}, "\x00")
			moduleInputs = append(moduleInputs, inputFromBytes("replace:"+moduleKey+":descriptor", "", []byte(descriptor)))
		}
		projection.mutableModules[moduleKey] = moduleProjection{inputs: moduleInputs, err: moduleErr}
	}
	return projection, nil
}

// Digest returns one deterministic source identity for dir plus every package
// reachable from its selected Go imports, authored GSX imports, and extraRoots.
func (projection *CacheProjection) Digest(dir string, extraRoots []string) (string, error) {
	inputs, err := projection.inputs(dir, extraRoots)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	hash.Write([]byte("gsx-sourceview-cache-v2\x00"))
	for _, input := range inputs {
		fmt.Fprintf(hash, "%d:%s\x00", len(input.label), input.label)
		if input.present {
			hash.Write([]byte{1})
			hash.Write(input.digest[:])
		} else {
			hash.Write([]byte{0})
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// LogicalFiles returns the sorted logical source/provenance files represented
// by Digest. Transport-only cmd/go overlay backing paths are never returned.
func (projection *CacheProjection) LogicalFiles(dir string, extraRoots []string) ([]string, error) {
	inputs, err := projection.inputs(dir, extraRoots)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool)
	for _, input := range inputs {
		if input.present && input.logicalPath != "" {
			set[input.logicalPath] = true
		}
	}
	paths := make([]string, 0, len(set))
	for path := range set {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths, nil
}

func (projection *CacheProjection) inputs(dir string, extraRoots []string) ([]cacheInput, error) {
	dir = canonicalPath(dir)
	rootPath, ok := projection.byDir[dir]
	if !ok {
		return nil, fmt.Errorf("sourceview: target directory %s is absent from selected package graph", dir)
	}
	roots := append([]string{rootPath}, extraRoots...)
	queue := dedupSortedStrings(roots)
	seen := make(map[string]bool)
	var packagePaths []string
	for len(queue) != 0 {
		path := queue[0]
		queue = queue[1:]
		if path == "" || path == "C" || seen[path] {
			continue
		}
		metadata, inGraph := projection.graph[path]
		if !inGraph {
			return nil, fmt.Errorf("sourceview: reachable package %q is absent from selected Go graph", path)
		}
		seen[path] = true
		packagePaths = append(packagePaths, path)
		queue = append(queue, metadata.Imports...)
		if sourceDir, exists := projection.manifest.packageDirs[path]; exists {
			queue = append(queue, projection.manifest.importsByDir[sourceDir]...)
		}
	}
	sort.Strings(packagePaths)
	inputsByLabel := make(map[string]cacheInput)
	add := func(input cacheInput) error {
		if old, exists := inputsByLabel[input.label]; exists && old != input {
			return fmt.Errorf("sourceview: conflicting cache inputs for %q", input.label)
		}
		inputsByLabel[input.label] = input
		return nil
	}
	for _, input := range projection.mainInputs {
		if err := add(input); err != nil {
			return nil, err
		}
	}
	seenModules := make(map[string]bool)
	for _, path := range packagePaths {
		if err := projection.packageInputErrs[path]; err != nil {
			return nil, err
		}
		for _, input := range projection.packageInputs[path] {
			if err := add(input); err != nil {
				return nil, err
			}
		}
		moduleKey := projection.packageModuleKeys[path]
		if moduleKey == "" || seenModules[moduleKey] {
			continue
		}
		seenModules[moduleKey] = true
		module := projection.mutableModules[moduleKey]
		if module.err != nil {
			return nil, module.err
		}
		for _, input := range module.inputs {
			if err := add(input); err != nil {
				return nil, err
			}
		}
	}
	labels := make([]string, 0, len(inputsByLabel))
	for label := range inputsByLabel {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	inputs := make([]cacheInput, 0, len(labels))
	for _, label := range labels {
		inputs = append(inputs, inputsByLabel[label])
	}
	return inputs, nil
}

// projectionView is the construction-local canonical view of the manifest
// that every inputsForPackage call shares. Each set is derived once per
// NewCacheProjection, never per package: rebuilding them per package made the
// projection O(packages x module GSX files) EvalSymlinks walks.
type projectionView struct {
	manifest *Manifest
	paths    *pathResolver
	root     string
	// paired and sentinels hold the canonical paths of the manifest's paired
	// generated outputs and package sentinels.
	paired    map[string]bool
	sentinels map[string]bool
	// sourcesByDir lists the manifest's GSX sources (sorted) by canonical
	// package directory.
	sourcesByDir map[string][]string
}

func newProjectionView(manifest *Manifest) *projectionView {
	view := &projectionView{
		manifest:     manifest,
		paths:        newPathResolver(),
		paired:       make(map[string]bool, len(manifest.pairedOutputs)),
		sentinels:    make(map[string]bool, len(manifest.sentinelFiles)),
		sourcesByDir: make(map[string][]string),
	}
	view.root = view.paths.dir(manifest.moduleRoot)
	for _, path := range manifest.pairedOutputs {
		view.paired[view.paths.file(path)] = true
	}
	for _, path := range manifest.sentinelFiles {
		view.sentinels[view.paths.file(path)] = true
	}
	for _, path := range manifest.sourcePaths {
		dir := view.paths.dir(filepath.Dir(path))
		view.sourcesByDir[dir] = append(view.sourcesByDir[dir], path)
	}
	return view
}

func (view *projectionView) isMainModule(module *ModuleMetadata) bool {
	return module != nil && module.Main && module.Path == view.manifest.modulePath && view.paths.dir(module.Dir) == view.root
}

func (projection *CacheProjection) inputsForPackage(metadata PackageMetadata, view *projectionView) ([]cacheInput, error) {
	mainOwned := view.isMainModule(metadata.Module)
	_, mutable := mutableModule(metadata.Module)
	if metadata.Standard || !mainOwned && !mutable {
		return nil, nil
	}
	if len(metadata.CgoFiles) != 0 {
		return nil, fmt.Errorf("%w: %q", ErrUncacheableCgo, metadata.ImportPath)
	}
	selected := metadata.CompiledGoFiles
	if len(selected) == 0 {
		selected = metadata.GoFiles
	}
	packageDir := view.paths.dir(metadata.Dir)
	paths := make(map[string]string)
	for _, path := range selected {
		if !filepath.IsAbs(path) {
			path = filepath.Join(metadata.Dir, path)
		}
		path = filepath.Clean(path)
		canonical := view.paths.file(path)
		if mainOwned && (view.paired[canonical] || view.sentinels[canonical]) {
			continue
		}
		if !PathWithin(packageDir, canonical) {
			return nil, fmt.Errorf("sourceview: selected Go file %s for %q is outside package dir %s", path, metadata.ImportPath, metadata.Dir)
		}
		paths[path] = canonical
	}
	var inputs []cacheInput
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	for _, path := range ordered {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("sourceview: read selected Go source %s: %w", path, err)
		}
		rel, err := filepath.Rel(metadata.Dir, path)
		if err != nil {
			return nil, err
		}
		logicalPath := path
		if mainOwned {
			physical := paths[path]
			moduleRel, relErr := filepath.Rel(projection.manifest.physicalRoot, physical)
			if relErr != nil || moduleRel == ".." || strings.HasPrefix(moduleRel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("sourceview: selected main-module Go file %s is outside physical module root %s", path, projection.manifest.physicalRoot)
			}
			logicalPath = filepath.Join(projection.manifest.moduleRoot, moduleRel)
		}
		inputs = append(inputs, inputFromBytes("package:"+metadata.ImportPath+":go:"+filepath.ToSlash(rel), logicalPath, data))
	}
	if mainOwned {
		if helperDir, ownsGSX := projection.manifest.packageDirs[metadata.ImportPath]; ownsGSX {
			for path, snapshot := range projection.manifest.HelperGoFiles(metadata.Dir) {
				if view.paired[view.paths.file(path)] {
					continue
				}
				rel, err := filepath.Rel(helperDir, path)
				if err != nil {
					return nil, err
				}
				if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					return nil, fmt.Errorf("sourceview: helper-name Go file %s is outside manifest package dir %s", path, helperDir)
				}
				label := "package:" + metadata.ImportPath + ":helper-go:" + filepath.ToSlash(rel)
				switch snapshot.State() {
				case FilePresent:
					source, _ := snapshot.Source()
					inputs = append(inputs, inputFromBytes(label, path, source))
				case FileAbsent:
					inputs = append(inputs, cacheInput{label: label})
				case FileUnreadable:
					return nil, fmt.Errorf("sourceview: read helper-name Go source %s: %w", path, snapshot.Err())
				default:
					return nil, fmt.Errorf("sourceview: invalid helper-name Go source state %d for %s", snapshot.State(), path)
				}
			}
		}
		for _, path := range view.sourcesByDir[packageDir] {
			source := projection.manifest.sources[path]
			rel, err := filepath.Rel(projection.manifest.moduleRoot, path)
			if err != nil {
				return nil, err
			}
			inputs = append(inputs, inputFromBytes("package:"+metadata.ImportPath+":gsx:"+filepath.ToSlash(rel), path, source))
		}
	}
	return inputs, nil
}

func moduleProvenanceInputs(labelPrefix, moduleDir, goMod string, requireGoMod bool) ([]cacheInput, error) {
	goModInput, err := fileInput(labelPrefix+":go.mod", goMod, requireGoMod)
	if err != nil {
		return nil, err
	}
	goSumInput, err := fileInput(labelPrefix+":go.sum", filepath.Join(moduleDir, "go.sum"), false)
	if err != nil {
		return nil, err
	}
	replaceInput, err := replaceDirsInput(labelPrefix, moduleDir, goMod)
	if err != nil {
		return nil, err
	}
	return []cacheInput{goModInput, goSumInput, replaceInput}, nil
}

// replaceDirsInput keys the RESOLVED absolute targets of go.mod directory
// replaces. The go.mod content input alone cannot distinguish two checkouts
// whose replace lines are byte-identical but relative (`=> ../gsx`), which
// resolve to different directories with different content — before the cache
// key stopped depending on the checkout path (the GOMOD env field), that
// aliasing was masked by accident. Version replaces (`=> path v1.2.3`) resolve
// through the module cache and are covered by go.mod/go.sum content already.
func replaceDirsInput(labelPrefix, moduleDir, goMod string) (cacheInput, error) {
	label := labelPrefix + ":replace-dirs"
	data, err := os.ReadFile(goMod)
	if err != nil {
		if os.IsNotExist(err) {
			return cacheInput{label: label}, nil
		}
		return cacheInput{}, err
	}
	parsed, err := modfile.Parse(goMod, data, nil)
	if err != nil {
		// A malformed go.mod already fails the load; the go.mod content input
		// covers its bytes. Nothing further to key here.
		return cacheInput{label: label}, nil
	}
	var lines []string
	for _, r := range parsed.Replace {
		if r.New.Version != "" {
			continue // module-version replace: content-addressed via go.sum
		}
		target := r.New.Path
		if !filepath.IsAbs(target) {
			target = filepath.Clean(filepath.Join(moduleDir, target))
		}
		lines = append(lines, r.Old.Path+" "+r.Old.Version+" => "+filepath.ToSlash(target))
	}
	sort.Strings(lines)
	return inputFromBytes(label, goMod, []byte(strings.Join(lines, "\n"))), nil
}

func fileInput(label, path string, required bool) (cacheInput, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return inputFromBytes(label, filepath.Clean(path), data), nil
	}
	if os.IsNotExist(err) && !required {
		return cacheInput{label: label}, nil
	}
	return cacheInput{}, fmt.Errorf("sourceview: read cache provenance %s: %w", path, err)
}

func inputFromBytes(label, logicalPath string, data []byte) cacheInput {
	return cacheInput{label: label, logicalPath: logicalPath, digest: sha256.Sum256(data), present: true}
}

func mutableModule(module *ModuleMetadata) (*ModuleMetadata, bool) {
	if module == nil || module.Main {
		return nil, false
	}
	effective := module
	if module.Replace != nil {
		effective = module.Replace
	}
	return effective, effective.Version == "" && effective.Dir != ""
}

func moduleIdentityKey(original, effective *ModuleMetadata) string {
	return strings.Join([]string{original.Path, original.Version, effective.Path, effective.Version}, "\x00")
}

func canonicalPath(path string) string {
	canonicalPathCalls.Add(1)
	path = filepath.Clean(path)
	if resolved, err := resolvePathAllowMissing(path); err == nil {
		return filepath.Clean(resolved)
	}
	return path
}

// pathResolver canonicalizes many paths against one filesystem snapshot.
// Each distinct directory is resolved once; a file costs one Lstat of its
// final element and is resolved in full only when that element is itself a
// symlink. The result is exactly canonicalPath's, whose full-path
// EvalSymlinks walk re-resolves every parent directory per file.
type pathResolver struct {
	dirs map[string]string
}

func newPathResolver() *pathResolver {
	return &pathResolver{dirs: make(map[string]string)}
}

func (resolver *pathResolver) dir(path string) string {
	path = filepath.Clean(path)
	if canonical, ok := resolver.dirs[path]; ok {
		return canonical
	}
	canonical := canonicalPath(path)
	resolver.dirs[path] = canonical
	return canonical
}

func (resolver *pathResolver) file(path string) string {
	path = filepath.Clean(path)
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSymlink == 0 || err != nil && pathAbsent(err) {
		return filepath.Join(resolver.dir(filepath.Dir(path)), filepath.Base(path))
	}
	return canonicalPath(path)
}

func cloneGraph(graph Graph) Graph {
	out := make(Graph, len(graph))
	for path, metadata := range graph {
		metadata.Imports = append([]string(nil), metadata.Imports...)
		metadata.Deps = append([]string(nil), metadata.Deps...)
		metadata.GoFiles = append([]string(nil), metadata.GoFiles...)
		metadata.CgoFiles = append([]string(nil), metadata.CgoFiles...)
		metadata.CompiledGoFiles = append([]string(nil), metadata.CompiledGoFiles...)
		metadata.EmbedFiles = append([]string(nil), metadata.EmbedFiles...)
		metadata.Module = cloneModule(metadata.Module)
		out[path] = metadata
	}
	return out
}

func cloneModule(module *ModuleMetadata) *ModuleMetadata {
	if module == nil {
		return nil
	}
	clone := *module
	clone.Replace = cloneModule(module.Replace)
	return &clone
}

func dedupSortedStrings(values []string) []string {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = true
		}
	}
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
