package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	gsxast "github.com/gsxhq/gsx/ast"
	"github.com/gsxhq/gsx/internal/gsxfmt"
	"github.com/gsxhq/gsx/internal/pretty"
	"github.com/gsxhq/gsx/internal/sourceintel"
	gsxparser "github.com/gsxhq/gsx/parser"
)

// errFake is a sentinel error returned by moduleRefsAnalyzer to exercise the
// fallback path in handleReferences.
var errFake = errors.New("module error")

// moduleRefsAnalyzer is a test double serving per-package shards and a
// configurable reference scope, and recording every shard it is asked for —
// the counter the scoping gates assert on. Analyze returns pkg when set, else
// an empty Package so s.pkgs[dir] is populated after didOpen.
type moduleRefsAnalyzer struct {
	mu sync.Mutex // requests call the analyzer concurrently
	// declarationKeys records every DeclarationSymbolGraph request;
	// withoutDeclarations answers each as a package that authors no .gsx.
	declarationKeys     []sourceintel.ObjectKey
	withoutDeclarations bool
	// moduleGraph answers PackageSymbolGraph for any directory graphsByDir has
	// no entry for; graphsByDir is one shard per package directory.
	moduleGraph *sourceintel.SymbolGraph
	graphsByDir map[string]*sourceintel.SymbolGraph
	// scope is the reference scope ReferenceShards serves for every key;
	// scopeErr fails it.
	scope    []string
	scopeErr error
	shardErr error
	pkg      *Package

	shardDirs  []string // every PackageSymbolGraph request, in order
	scopeCalls []referenceScopeCall
}

type referenceScopeCall struct {
	dir     string
	key     sourceintel.ObjectKey
	gsxOnly bool
}

func (a *moduleRefsAnalyzer) ClearOverride(string) ([]string, error)       { return nil, nil }
func (a *moduleRefsAnalyzer) SetOverride(string, []byte) ([]string, error) { return nil, nil }

func (a *moduleRefsAnalyzer) Analyze(string, map[string][]byte) (*Package, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pkg != nil {
		return a.pkg, nil
	}
	return &Package{}, nil
}
func (a *moduleRefsAnalyzer) AnalyzeEphemeral(string, string, []byte) (*Package, error) {
	return nil, errFake
}

// ReferenceShards answers from scope, recording each shard it serves in
// shardDirs exactly as PackageSymbolGraph does.
func (a *moduleRefsAnalyzer) ReferenceShards(_ context.Context, _ Progress, dir string, key sourceintel.ObjectKey, gsxOnly bool) ([]*sourceintel.SymbolGraph, error) {
	a.mu.Lock()
	a.scopeCalls = append(a.scopeCalls, referenceScopeCall{dir, key, gsxOnly})
	scope, scopeErr := a.scope, a.scopeErr
	a.mu.Unlock()
	if scopeErr != nil {
		return nil, scopeErr
	}
	var shards []*sourceintel.SymbolGraph
	for _, scopeDir := range scope {
		if scopeDir == dir {
			continue
		}
		if graph, err := a.PackageSymbolGraph(scopeDir); err == nil && graph != nil {
			shards = append(shards, graph)
		}
	}
	return shards, nil
}
func (a *moduleRefsAnalyzer) PackageSymbolGraph(dir string) (*sourceintel.SymbolGraph, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.shardDirs = append(a.shardDirs, dir)
	if graph, ok := a.graphsByDir[dir]; ok {
		return graph, a.shardErr
	}
	return a.moduleGraph, a.shardErr
}
func (a *moduleRefsAnalyzer) DeclarationSymbolGraph(dir string, key sourceintel.ObjectKey) (*sourceintel.SymbolGraph, error) {
	a.mu.Lock()
	a.declarationKeys = append(a.declarationKeys, key)
	without := a.withoutDeclarations
	a.mu.Unlock()
	if without {
		return nil, nil
	}
	return a.PackageSymbolGraph(dir)
}
func (a *moduleRefsAnalyzer) ComponentParamFamilies(context.Context, Progress, string, int) ([]ComponentParamRenameFact, error) {
	return nil, nil
}
func (a *moduleRefsAnalyzer) ModuleSymbols(context.Context, Progress, string, map[string][]byte) ([]Symbol, error) {
	return nil, nil
}
func (a *moduleRefsAnalyzer) FormatSettings(string) gsxfmt.FormatSettings {
	return gsxfmt.FormatSettings{Width: 80, TabWidth: pretty.DefaultTabWidth}
}
func (a *moduleRefsAnalyzer) ImportsMode(string) gsxfmt.ImportsMode {
	return gsxfmt.ImportsGoimports
}
func (a *moduleRefsAnalyzer) ResolveImport(string, string, string) []string { return nil }
func (a *moduleRefsAnalyzer) ExportedSymbols(string, string) []ImportSymbol { return nil }
func (a *moduleRefsAnalyzer) ImportablePackages(string) []ImportablePackage { return nil }

// synthIndex type-checks files (whose contents are Go, whatever their
// extension) as one package and returns an identity-mapped sourceintel.Index
// over them: every authored byte maps to itself, so a cursor offset in the
// on-disk/open text addresses the index directly. It builds the index the LSP
// consumes without a codegen.Module open (~0.3s — see CLAUDE.md), which is
// what the handler-level tests here need: any keyable symbol will do.
func synthIndex(t *testing.T, pkgName string, files map[string]string) (*sourceintel.Index, *types.Package) {
	t.Helper()
	fset := token.NewFileSet()
	paths := slices.Sorted(maps.Keys(files))
	parsed := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, files[path], 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		parsed = append(parsed, file)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Implicits:  map[ast.Node]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Scopes:     map[ast.Node]*types.Scope{},
	}
	typed, err := new(types.Config).Check(pkgName, fset, parsed, info)
	if err != nil {
		t.Fatalf("type-check %s: %v", pkgName, err)
	}
	mapped := make([]sourceintel.MappedFile, 0, len(parsed))
	for i, file := range parsed {
		source := files[paths[i]]
		sourceMap, err := sourceintel.IdentitySourceMap(paths[i], len(source))
		if err != nil {
			t.Fatalf("identity map %s: %v", paths[i], err)
		}
		mapped = append(mapped, sourceintel.MappedFile{
			AST:           file,
			TokenFile:     fset.File(file.Pos()),
			SourceMap:     sourceMap,
			SourceVersion: sourceintel.SourceVersion{Size: len(source), SHA256: sha256.Sum256([]byte(source))},
		})
	}
	return sourceintel.BuildIndex(info, mapped), typed
}

// synthPackage is synthIndex adapted to what the server retains per directory:
// the index plus the parsed .gsx files that mark the package as gsx-authored
// (what packageSymbolGraph gates the degraded answer on).
func synthPackage(t *testing.T, pkgName string, files map[string]string) *Package {
	t.Helper()
	index, typed := synthIndex(t, pkgName, files)
	gsxFset := token.NewFileSet()
	parsed := map[string]*gsxast.File{}
	for path, source := range files {
		if !strings.HasSuffix(path, ".gsx") {
			continue
		}
		file, err := gsxparser.ParseFile(gsxFset, path, []byte(source), 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		parsed[path] = file
	}
	return &Package{SourceIndex: index, Types: typed, GSXFset: gsxFset, Files: parsed}
}

// synthGraph is synthIndex keyed into a module-wide graph.
func synthGraph(t *testing.T, pkgName string, files map[string]string) *sourceintel.SymbolGraph {
	t.Helper()
	index, typed := synthIndex(t, pkgName, files)
	graph := sourceintel.NewSymbolGraph()
	graph.AddIndex(index, sourceintel.NewKeyer(typed))
	return graph
}

// drive runs the given pre-framed messages through a fresh server over the
// analyzer and returns the raw output. Helper mirrors the existing
// server_*_test harness.
func drive(t *testing.T, a Analyzer, frames string) string {
	t.Helper()
	var out bytes.Buffer
	srv := NewServer(strings.NewReader(frames), &out, a)
	if err := srv.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return out.String()
}

// jsonFrame serialises v as a Content-Length-framed JSON-RPC message.
func jsonFrame(v any) string {
	b, _ := json.Marshal(v)
	return "Content-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + string(b)
}

func initFrame() string {
	return jsonFrame(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{},
	})
}

func didOpenFrame(uri, text string) string {
	return jsonFrame(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": uri, "version": 1, "text": text},
		},
	})
}

func didChangeFrame(uri, text string) string {
	return jsonFrame(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": 2},
			"contentChanges": []map[string]any{{"text": text}},
		},
	})
}

func refsFrame(id int, uri string, line, char int) string {
	return refsFrameDecl(id, uri, line, char, false)
}

func refsFrameDecl(id int, uri string, line, char int, includeDeclaration bool) string {
	return jsonFrame(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": "textDocument/references",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"position":     map[string]any{"line": line, "character": char},
			"context":      map[string]any{"includeDeclaration": includeDeclaration},
		},
	})
}

func exitFrame() string {
	return jsonFrame(map[string]any{"jsonrpc": "2.0", "method": "exit"})
}

// TestReferencesFallbackOnModuleError verifies that when the cursor package's
// shard cannot be built, handleReferences falls back to the retained single-package index:
// the same-package reference in the sibling file is still reported.
func TestReferencesFallbackOnModuleError(t *testing.T) {
	dir := t.TempDir()
	declPath := filepath.Join(dir, "a.gsx")
	refPath := filepath.Join(dir, "other.go")
	declSource := "package x\n\nfunc Card() {}\n"
	refSource := "package x\n\nfunc use() { _ = Card }\n"
	for path, source := range map[string]string{declPath: declSource, refPath: refSource} {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a := &moduleRefsAnalyzer{
		shardErr: errFake,
		pkg:      synthPackage(t, "x", map[string]string{declPath: declSource, refPath: refSource}),
	}
	uri := pathToURI(declPath)
	declOffset := strings.Index(declSource, "Card")
	position := positionForByteOffset(declSource, declOffset, encUTF16)

	out := drive(t, a, initFrame()+didOpenFrame(uri, declSource)+
		refsFrame(2, uri, position.Line, position.Character)+exitFrame())

	locations := referenceLocations(t, out, 2)
	refOffset := strings.Index(refSource, "_ = Card") + len("_ = ")
	want := Location{URI: pathToURI(refPath), Range: rangeForSpan(refSource, refOffset, refOffset+len("Card"), encUTF16)}
	if len(locations) != 1 || locations[0] != want {
		t.Fatalf("fallback references = %+v, want [%+v]\n%s", locations, want, out)
	}
	if len(a.shardDirs) == 0 {
		t.Fatal("the cursor package's shard was never requested before the fallback")
	}
}

// TestReferencesModuleGraphIsKeyedByModule pins that a request in a second
// go.work module is answered from that module's own package shard, never from
// the first module's (whose MatchesSource guard would fail and silently
// degrade the answer to the per-package index).
func TestReferencesModuleGraphIsKeyedByModule(t *testing.T) {
	root := t.TempDir()
	first := writeWorkspaceSymbolModule(t, filepath.Join(root, "first"))
	second := writeWorkspaceSymbolModule(t, filepath.Join(root, "second"))
	firstPath := filepath.Join(first, "page.gsx")
	secondPath := filepath.Join(second, "page.gsx")
	firstSource := "package first\n\nfunc Card() {}\n\nfunc useCard() { _ = Card }\n"
	secondSource := "package second\n\nfunc Panel() {}\n\nfunc usePanel() { _ = Panel }\n"
	a := &moduleRefsAnalyzer{graphsByDir: map[string]*sourceintel.SymbolGraph{
		first:  synthGraph(t, "first", map[string]string{firstPath: firstSource}),
		second: synthGraph(t, "second", map[string]string{secondPath: secondSource}),
	}}

	// Both buffers are opened BEFORE either request, so no mutation sits between
	// them: only the module key can make the second request a cache miss.
	firstCursor := positionForByteOffset(firstSource, strings.Index(firstSource, "Card"), encUTF16)
	secondCursor := positionForByteOffset(secondSource, strings.Index(secondSource, "Panel"), encUTF16)
	out := drive(t, a, workspaceSymbolInitializeFrame(first, second)+
		didOpenFrame(pathToURI(firstPath), firstSource)+
		didOpenFrame(pathToURI(secondPath), secondSource)+
		refsFrame(2, pathToURI(firstPath), firstCursor.Line, firstCursor.Character)+
		settleFrame(900)+
		refsFrame(3, pathToURI(secondPath), secondCursor.Line, secondCursor.Character)+
		exitFrame())

	if want := []string{first, second}; !slices.Equal(a.shardDirs, want) {
		t.Fatalf("shard requests = %v, want each module's own package %v", a.shardDirs, want)
	}
	firstUse := strings.Index(firstSource, "_ = Card") + len("_ = ")
	wantFirst := Location{URI: pathToURI(firstPath), Range: rangeForSpan(firstSource, firstUse, firstUse+len("Card"), encUTF16)}
	if locations := referenceLocations(t, out, 2); len(locations) != 1 || locations[0] != wantFirst {
		t.Fatalf("first-module references = %+v, want [%+v]\n%s", locations, wantFirst, out)
	}
	secondUse := strings.Index(secondSource, "_ = Panel") + len("_ = ")
	wantSecond := Location{URI: pathToURI(secondPath), Range: rangeForSpan(secondSource, secondUse, secondUse+len("Panel"), encUTF16)}
	if locations := referenceLocations(t, out, 3); len(locations) != 1 || locations[0] != wantSecond {
		t.Fatalf("second-module references = %+v, want [%+v]\n%s", locations, wantSecond, out)
	}
}

// writeSources writes each path's source to disk (locations are encoded from
// the authoritative source a request reads, open or saved).
func writeSources(t *testing.T, files map[string]string) {
	t.Helper()
	for path, source := range files {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func locationFiles(locations []Location) []string {
	files := make([]string, 0, len(locations))
	for _, location := range locations {
		files = append(files, filepath.Base(uriToPath(location.URI)))
	}
	slices.Sort(files)
	return files
}

// TestReferencesReadOnlyTheReferenceScope is the C5 counter gate at the
// handler: a references request reads the cursor package's shard, asks for the
// key's reference scope once, and reads exactly the scope's shards — a package
// outside the scope is never asked for, however many the module has.
func TestReferencesReadOnlyTheReferenceScope(t *testing.T) {
	root := t.TempDir()
	declDir, userDir, otherDir := filepath.Join(root, "decl"), filepath.Join(root, "user"), filepath.Join(root, "other")
	for _, dir := range []string{declDir, userDir, otherDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	declPath := filepath.Join(declDir, "card.gsx")
	declSource := "package x\n\nfunc Card() {}\n\nfunc self() { _ = Card }\n"
	// The importer's shard is a second check of the same package path, so its
	// occurrences carry the declaring package's (Keyer-independent) key.
	userPath := filepath.Join(userDir, "page.gsx")
	userSource := "package x\n\nfunc Card() {}\n\nfunc page() { _ = Card; _ = Card }\n"
	otherPath := filepath.Join(otherDir, "other.gsx")
	otherSource := "package x\n\nfunc Card() {}\n\nfunc other() { _ = Card }\n"
	userGoPath := filepath.Join(declDir, "use.go")
	userGoSource := "package x\n\nfunc use() { _ = Card }\n"
	writeSources(t, map[string]string{declPath: declSource, userPath: userSource, otherPath: otherSource, userGoPath: userGoSource})

	newAnalyzer := func() *moduleRefsAnalyzer {
		return &moduleRefsAnalyzer{
			graphsByDir: map[string]*sourceintel.SymbolGraph{
				declDir:  synthGraph(t, "x", map[string]string{declPath: declSource, userGoPath: userGoSource}),
				userDir:  synthGraph(t, "x", map[string]string{userPath: userSource}),
				otherDir: synthGraph(t, "x", map[string]string{otherPath: otherSource}),
			},
			scope: []string{declDir, userDir},
		}
	}

	t.Run("gsx cursor", func(t *testing.T) {
		a := newAnalyzer()
		cursor := positionForByteOffset(declSource, strings.Index(declSource, "Card"), encUTF16)
		out := drive(t, a, initFrame()+didOpenFrame(pathToURI(declPath), declSource)+
			refsFrameDecl(2, pathToURI(declPath), cursor.Line, cursor.Character, true)+exitFrame())
		if want := []string{declDir, userDir}; !slices.Equal(a.shardDirs, want) {
			t.Fatalf("shard requests = %v, want the cursor package then the scope %v", a.shardDirs, want)
		}
		if len(a.scopeCalls) != 1 || a.scopeCalls[0].key != "x Card" || a.scopeCalls[0].gsxOnly {
			t.Fatalf("scope calls = %+v, want one for x Card covering Go packages too", a.scopeCalls)
		}
		// Declaration + same-package use + .go use in the declaring package, then
		// the importer's two uses (and its own decl of the same key, as a second
		// check of the package would report).
		want := []string{"card.gsx", "card.gsx", "page.gsx", "page.gsx", "page.gsx", "use.go"}
		if got := locationFiles(referenceLocations(t, out, 2)); !slices.Equal(got, want) {
			t.Fatalf("references = %v, want %v\n%s", got, want, out)
		}
	})

	t.Run("go cursor asks for gsx packages only", func(t *testing.T) {
		a := newAnalyzer()
		cursor := positionForByteOffset(userGoSource, strings.Index(userGoSource, "Card"), encUTF16)
		out := drive(t, a, initFrame()+didOpenFrame(pathToURI(userGoPath), userGoSource)+
			refsFrame(2, pathToURI(userGoPath), cursor.Line, cursor.Character)+exitFrame())
		if len(a.scopeCalls) != 1 || !a.scopeCalls[0].gsxOnly {
			t.Fatalf("scope calls = %+v, want one gsxOnly request from a .go cursor", a.scopeCalls)
		}
		if slices.Contains(a.shardDirs, otherDir) {
			t.Fatalf("shard requests %v reached a package outside the scope", a.shardDirs)
		}
		want := []string{"card.gsx", "page.gsx", "page.gsx"}
		if got := locationFiles(referenceLocations(t, out, 2)); !slices.Equal(got, want) {
			t.Fatalf("references = %v, want %v (.gsx only)\n%s", got, want, out)
		}
	})

	t.Run("scope failure answers from the cursor package", func(t *testing.T) {
		a := newAnalyzer()
		a.scopeErr = errFake
		cursor := positionForByteOffset(declSource, strings.Index(declSource, "Card"), encUTF16)
		out := drive(t, a, initFrame()+didOpenFrame(pathToURI(declPath), declSource)+
			refsFrame(2, pathToURI(declPath), cursor.Line, cursor.Character)+exitFrame())
		if want := []string{declDir}; !slices.Equal(a.shardDirs, want) {
			t.Fatalf("shard requests = %v, want %v", a.shardDirs, want)
		}
		want := []string{"card.gsx", "use.go"}
		if got := locationFiles(referenceLocations(t, out, 2)); !slices.Equal(got, want) {
			t.Fatalf("references = %v, want %v\n%s", got, want, out)
		}
	})
}

// TestReferencesPackageLocalKeyStaysInItsShard pins the "#n" rule: a key the
// cursor's shard minted for an object objectpath cannot address (here a local
// and a field of an anonymous struct) is numbered by that shard's Keyer. It is
// answered from that one shard — no reference scope is requested and no other
// shard is read, even one of the same package path whose own Keyer gave "#0"
// and "#1" to different objects.
func TestReferencesPackageLocalKeyStaysInItsShard(t *testing.T) {
	dir, otherDir := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "page.gsx")
	source := "package x\n\nfunc f() {\n\tv := struct{ Hue string }{}\n\t_ = v.Hue\n\t_ = v\n}\n"
	otherPath := filepath.Join(otherDir, "page.gsx")
	otherSource := "package x\n\nfunc g() {\n\tw := struct{ Tone string }{}\n\t_ = w.Tone\n\t_ = w\n}\n"
	writeSources(t, map[string]string{path: source, otherPath: otherSource})
	a := &moduleRefsAnalyzer{
		graphsByDir: map[string]*sourceintel.SymbolGraph{
			dir:      synthGraph(t, "x", map[string]string{path: source}),
			otherDir: synthGraph(t, "x", map[string]string{otherPath: otherSource}),
		},
		scope: []string{dir, otherDir},
	}
	for id, needle := range map[int]string{2: "v.Hue", 3: "Hue string"} {
		offset := strings.Index(source, needle)
		if needle == "v.Hue" {
			offset += len("v.")
		}
		cursor := positionForByteOffset(source, offset, encUTF16)
		out := drive(t, a, initFrame()+didOpenFrame(pathToURI(path), source)+
			refsFrameDecl(id, pathToURI(path), cursor.Line, cursor.Character, true)+exitFrame())
		locations := referenceLocations(t, out, id)
		if len(locations) != 2 {
			t.Fatalf("%s: references = %+v, want the field's declaration and its one use\n%s", needle, locations, out)
		}
		for _, location := range locations {
			if uriToPath(location.URI) != path {
				t.Fatalf("%s: a package-local key leaked into another shard: %+v", needle, location)
			}
		}
	}
	if len(a.scopeCalls) != 0 {
		t.Fatalf("a package-local key asked for a reference scope: %+v", a.scopeCalls)
	}
	for _, requested := range a.shardDirs {
		if requested != dir {
			t.Fatalf("a package-local key read another package's shard: %v", a.shardDirs)
		}
	}
}
