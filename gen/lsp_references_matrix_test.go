package gen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gsxhq/gsx/internal/codegen"
	"github.com/gsxhq/gsx/internal/lsp"
)

// The navigation fixture: components/ (gsx) declares one symbol of every kind
// the matrix covers; app/ (gsx, with a hand-written .go sibling) and cmd/
// (Go-only) use them; extraN/ (gsx) and util/ (Go-only) are unrelated packages
// a scoped query must never analyze.
const (
	navKit = `package components

type Size int

type Box struct {
	W int
}

func (b Box) Area() int { return b.W }

type Wrap struct {
	Box
}

component Input(name string, size Size) {
	<input name={ name }/>
}
`
	navIconA = `//go:build !never

package components

component Icon(label string) { <a>{ label }</a> }
`
	navIconB = `//go:build never

package components

component Icon(label string) { <b>{ label }</b> }
`
	navPage = `package app

import "example.com/nav/components"

component Page(w components.Wrap) {
	<main>
		<components.Input name="a" size={ components.Size(1) }/>
		<components.Icon label="i"/>
		<p>{ w.Box.W } { w.Area() } { palette.Hue }</p>
	</main>
}
`
	// palette is an unexported variable of an anonymous struct type:
	// objectpath cannot address its field, so Hue gets a per-Keyer "#n" key.
	navHelper = `package app

import "example.com/nav/components"

var palette = struct{ Hue string }{Hue: "red"}

func helper() int {
	var b components.Box
	_ = components.Input
	return b.Area() + b.W
}
`
	navMain = `package main

import "example.com/nav/components"

func main() {
	_ = components.Input
	_ = components.Icon
	var w components.Wrap
	_ = w.Box.W
	_ = components.Size(2)
}
`
)

type navModule struct {
	root     string
	files    map[string]string // base name → source
	paths    map[string]string // base name → absolute path
	analyzer lspAnalyzer
}

// writeNavModule writes the fixture with extras unrelated gsx packages.
func writeNavModule(t *testing.T, extras int) *navModule {
	t.Helper()
	root := t.TempDir()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	nav := &navModule{root: root, files: map[string]string{}, paths: map[string]string{}, analyzer: newLSPAnalyzer(config{}, nil)}
	write := func(rel, source string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
		nav.files[filepath.Base(rel)] = source
		nav.paths[filepath.Base(rel)] = path
	}
	write("go.mod", "module example.com/nav\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	write("components/kit.gsx", navKit)
	write("components/icon_a.gsx", navIconA)
	write("components/icon_b.gsx", navIconB)
	write("app/page.gsx", navPage)
	write("app/helper.go", navHelper)
	write("cmd/main.go", navMain)
	write("util/util.go", "package util\n\nfunc U() {}\n")
	// deep/ is in components' reverse closure (it imports components) and has
	// its own gsx.toml: a request that resolved the Module per scope dir would
	// see a different config identity there and reopen it. No request ever
	// starts in deep/, so only the references scope walk reaches it.
	write("deep/deep.gsx", "package deep\n\nimport _ \"example.com/nav/components\"\n\ncomponent D() {\n\t<i>d</i>\n}\n")
	write("deep/gsx.toml", "[lint]\nduplicate-attribute = \"off\"\n")
	for i := range extras {
		write(fmt.Sprintf("extra%d/extra%d.gsx", i, i), fmt.Sprintf("package extra%d\n\ncomponent X() {\n\t<i>x</i>\n}\n", i))
	}
	return nav
}

// at names one occurrence: base file name and the byte offset of needle (plus
// delta) in it.
func (nav *navModule) at(t *testing.T, file, needle string, delta int) string {
	t.Helper()
	offset := strings.Index(nav.files[file], needle)
	if offset < 0 {
		t.Fatalf("needle %q not in %s", needle, file)
	}
	return file + "@" + strconv.Itoa(offset+delta)
}

// navSession is one server run over the shared analyzer: the warm Module
// outlives it, the way it outlives every request in a real session.
type navSession struct {
	nav    *navModule
	frames strings.Builder
	nextID int
	refs   map[int]string // request id → cursor file
	out    string
}

func (nav *navModule) session() *navSession {
	s := &navSession{nav: nav, nextID: 2, refs: map[int]string{}}
	s.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	return s
}

func (s *navSession) send(message map[string]any) {
	data, _ := json.Marshal(message)
	s.frames.WriteString("Content-Length: " + strconv.Itoa(len(data)) + "\r\n\r\n" + string(data))
}

func (s *navSession) open(file, text string) {
	s.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{
		"textDocument": map[string]any{"uri": "file://" + s.nav.paths[file], "version": 1, "text": text},
	}})
}

// references queues a request from the cursor at needle+delta in file and
// returns its id.
func (s *navSession) references(t *testing.T, file, needle string, delta int) int {
	t.Helper()
	source := s.nav.files[file]
	offset := strings.Index(source, needle)
	if offset < 0 {
		t.Fatalf("needle %q not in %s", needle, file)
	}
	position := lspPositionAt(source, offset+delta)
	id := s.nextID
	s.nextID++
	s.refs[id] = file
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "textDocument/references", "params": map[string]any{
		"textDocument": map[string]any{"uri": "file://" + s.nav.paths[file]},
		"position":     map[string]any{"line": position.Line, "character": position.Character},
		"context":      map[string]any{"includeDeclaration": true},
	}})
	return id
}

func (s *navSession) run(t *testing.T) {
	t.Helper()
	s.send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	var out bytes.Buffer
	if err := lsp.NewServer(strings.NewReader(s.frames.String()), &out, s.nav.analyzer).Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.out = out.String()
}

// locations decodes a references reply as sorted "file@offset" names.
func (s *navSession) locations(t *testing.T, id int) []string {
	t.Helper()
	for _, chunk := range strings.Split(s.out, "Content-Length: ") {
		start := strings.Index(chunk, "{")
		if start < 0 {
			continue
		}
		var message struct {
			ID     *int           `json:"id"`
			Result []lsp.Location `json:"result"`
		}
		if json.Unmarshal([]byte(chunk[start:]), &message) != nil || message.ID == nil || *message.ID != id {
			continue
		}
		names := make([]string, 0, len(message.Result))
		for _, location := range message.Result {
			path := strings.TrimPrefix(location.URI, "file://")
			source := s.nav.files[filepath.Base(path)]
			offset := byteOffsetAt(source, location.Range.Start)
			names = append(names, filepath.Base(path)+"@"+strconv.Itoa(offset))
		}
		slices.Sort(names)
		return names
	}
	t.Fatalf("no references reply for id %d:\n%s", id, s.out)
	return nil
}

func byteOffsetAt(source string, position lsp.Position) int {
	offset := 0
	for range position.Line {
		offset += strings.IndexByte(source[offset:], '\n') + 1
	}
	return offset + position.Character // the fixture is ASCII
}

func (nav *navModule) module(t *testing.T) *codegen.Module {
	t.Helper()
	nav.analyzer.mods.mu.Lock()
	defer nav.analyzer.mods.mu.Unlock()
	if len(nav.analyzer.mods.byRoot) != 1 {
		t.Fatalf("warm modules = %d, want 1", len(nav.analyzer.mods.byRoot))
	}
	for _, m := range nav.analyzer.mods.byRoot {
		return m
	}
	return nil
}

// counters reads the warm Module's counters; before the first request there
// is no Module and nothing has been counted.
func (nav *navModule) counters(t *testing.T) codegen.IndexCounters {
	t.Helper()
	nav.analyzer.mods.mu.Lock()
	empty := len(nav.analyzer.mods.byRoot) == 0
	nav.analyzer.mods.mu.Unlock()
	if empty {
		return codegen.IndexCounters{}
	}
	return nav.module(t).IndexCounters()
}

func counterDelta(before, after codegen.IndexCounters) codegen.IndexCounters {
	return codegen.IndexCounters{
		PackageAnalyses:   after.PackageAnalyses - before.PackageAnalyses,
		GoPackageAnalyses: after.GoPackageAnalyses - before.GoPackageAnalyses,
		ShardBuilds:       after.ShardBuilds - before.ShardBuilds,
	}
}

// TestReferencesNavigationMatrix asserts the exact location set of
// find-references (includeDeclaration) for every symbol kind of the
// performance spec's navigation matrix (section 7), from a .gsx cursor and from
// a .go cursor, across the declaring package, a gsx importer and a Go-only
// importer. A .go cursor answers .gsx locations only: gopls owns .go->.go.
func TestReferencesNavigationMatrix(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping module-resolution test in -short mode")
	}
	nav := writeNavModule(t, 2)
	at := func(file, needle string, delta int) string { return nav.at(t, file, needle, delta) }

	// Every occurrence of each symbol, .gsx and .go.
	input := []string{
		at("kit.gsx", "Input(", 0), at("page.gsx", "components.Input", len("components.")),
		at("helper.go", "components.Input", len("components.")), at("main.go", "components.Input", len("components.")),
	}
	nameParam := []string{at("kit.gsx", "name string", 0), at("kit.gsx", "{ name }", 2), at("page.gsx", `name="a"`, 0)}
	size := []string{
		at("kit.gsx", "Size int", 0), at("kit.gsx", "size Size", len("size ")),
		at("page.gsx", "components.Size", len("components.")), at("main.go", "components.Size", len("components.")),
	}
	area := []string{at("kit.gsx", "Area()", 0), at("page.gsx", "w.Area", 2), at("helper.go", "b.Area", 2)}
	fieldW := []string{
		at("kit.gsx", "W int", 0), at("kit.gsx", "b.W", 2), at("page.gsx", "w.Box.W", len("w.Box.")),
		at("helper.go", "b.W", 2), at("main.go", "w.Box.W", len("w.Box.")),
	}
	embeddedBox := []string{at("kit.gsx", "\tBox\n}", 1), at("page.gsx", "w.Box", 2), at("main.go", "w.Box", 2)}
	typeBox := []string{
		at("kit.gsx", "Box struct", 0), at("kit.gsx", "b Box", 2), at("kit.gsx", "\tBox\n}", 1),
		at("helper.go", "components.Box", len("components.")),
	}
	hue := []string{at("helper.go", "Hue string", 0), at("helper.go", "Hue:", 0), at("page.gsx", "palette.Hue", len("palette."))}
	icon := []string{
		at("icon_a.gsx", "Icon(", 0), at("icon_b.gsx", "Icon(", 0),
		at("page.gsx", "components.Icon", len("components.")), at("main.go", "components.Icon", len("components.")),
	}
	gsxOnly := func(names []string) []string {
		var kept []string
		for _, name := range names {
			if strings.Contains(name, ".gsx@") {
				kept = append(kept, name)
			}
		}
		return kept
	}

	type cell struct {
		name   string
		file   string
		needle string
		delta  int
		want   []string
	}
	cells := []cell{
		{"component from its declaration (.gsx)", "kit.gsx", "Input(", 0, input},
		{"component from a tag in a gsx importer (.gsx)", "page.gsx", "components.Input", len("components."), input},
		{"component from a gsx package's .go (.go)", "helper.go", "components.Input", len("components."), gsxOnly(input)},
		{"component from a Go-only importer (.go)", "main.go", "components.Input", len("components."), gsxOnly(input)},
		{"component parameter from an attr (.gsx)", "page.gsx", `name="a"`, 0, nameParam},
		{"component parameter from its declaration (.gsx)", "kit.gsx", "name string", 0, nameParam},
		{"type from its declaration (.gsx)", "kit.gsx", "Size int", 0, size},
		{"type from a Go-only importer (.go)", "main.go", "components.Size", len("components."), gsxOnly(size)},
		{"method from a gsx importer (.gsx)", "page.gsx", "w.Area", 2, area},
		{"method from a gsx package's .go (.go)", "helper.go", "b.Area", 2, gsxOnly(area)},
		{"field from its declaration (.gsx)", "kit.gsx", "W int", 0, fieldW},
		{"field from a Go-only importer (.go)", "main.go", "w.Box.W", len("w.Box."), gsxOnly(fieldW)},
		{"embedded field from a gsx importer (.gsx)", "page.gsx", "w.Box", 2, embeddedBox},
		{"embedded field from a Go-only importer (.go)", "main.go", "w.Box", 2, gsxOnly(embeddedBox)},
		{"embedded field's type from its declaration (.gsx)", "kit.gsx", "Box struct", 0, typeBox},
		{"embedded field's type from a gsx package's .go (.go)", "helper.go", "components.Box", len("components."), gsxOnly(typeBox)},
		{"anonymous-struct field (#n) from a use (.gsx)", "page.gsx", "palette.Hue", len("palette."), hue},
		{"anonymous-struct field (#n) from its declaration (.go)", "helper.go", "Hue string", 0, gsxOnly(hue)},
		{"variant family from a tag (.gsx)", "page.gsx", "components.Icon", len("components."), icon},
		{"variant family from the second variant (.gsx)", "icon_b.gsx", "Icon(", 0, icon},
		{"variant family from a Go-only importer (.go)", "main.go", "components.Icon", len("components."), gsxOnly(icon)},
	}

	// Rename's parameter families, asked for first on the cold Module: from
	// app/ they are the families app declares (Page) or references
	// (components' Input and Icon), joined over those declaring packages'
	// reverse closures — components, app and deep (which imports components,
	// so it could invoke them). No extraN package is analyzed.
	t.Run("rename families are scoped to the declaring packages", func(t *testing.T) {
		facts, err := nav.analyzer.AnalyzeModuleParams(filepath.Dir(nav.paths["page.gsx"]), nil)
		if err != nil {
			t.Fatal(err)
		}
		var families []string
		refs := map[string][]string{}
		for _, fact := range facts {
			family := strings.TrimPrefix(fact.Key.ComponentKey, ".") + "." + fact.Name
			families = append(families, family)
			for _, ref := range fact.Refs {
				refs[family] = append(refs[family], filepath.Base(ref.Filename)+"@"+strconv.Itoa(ref.Offset))
			}
		}
		slices.Sort(families)
		if want := []string{"Icon.label", "Input.name", "Input.size", "Page.w"}; !slices.Equal(families, want) {
			t.Fatalf("families = %v, want %v", families, want)
		}
		if got, want := slices.Sorted(slices.Values(refs["Input.name"])), []string{at("kit.gsx", "{ name }", 2), at("page.gsx", `name="a"`, 0)}; !slices.Equal(got, want) {
			t.Fatalf("Input.name refs = %v, want %v", got, want)
		}
		if got := nav.counters(t); got.PackageAnalyses != 3 {
			t.Fatalf("rename analyzed %d gsx packages, want 3 (components, app, deep)", got.PackageAnalyses)
		}
	})

	session := nav.session()
	ids := make([]int, len(cells))
	for i, c := range cells {
		ids[i] = session.references(t, c.file, c.needle, c.delta)
	}
	session.run(t)
	for i, c := range cells {
		t.Run(c.name, func(t *testing.T) {
			want := slices.Sorted(slices.Values(c.want))
			if got := session.locations(t, ids[i]); !slices.Equal(got, want) {
				t.Fatalf("references = %v\nwant           %v", got, want)
			}
		})
	}

	// The #n row must really be the per-Keyer case it claims to cover.
	t.Run("anonymous-struct field key is package-local", func(t *testing.T) {
		shard, err := nav.analyzer.PackageSymbolGraph(filepath.Dir(nav.paths["page.gsx"]))
		if err != nil {
			t.Fatal(err)
		}
		offset := strings.Index(navPage, "palette.Hue") + len("palette.")
		key, _, ok := shard.At(nav.paths["page.gsx"], offset)
		if !ok || !key.IsPackageLocal() {
			t.Fatalf("Hue key = %q (%v), want a package-local #n key", key, ok)
		}
	})
}

// TestReferencesCounterGates is the C5 counter gate on a real Module: a
// references request analyzes only the declaring package's reverse closure; a
// repeat analyzes nothing; an edit rebuilds only the shards of its affected
// set; a byte-identical transition rebuilds nothing; and the whole scenario
// reports the same counters at N and 2N unrelated packages.
func TestReferencesCounterGates(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping module-resolution test in -short mode")
	}
	type step struct {
		name  string
		delta codegen.IndexCounters
	}
	scenario := func(t *testing.T, extras int) []step {
		nav := writeNavModule(t, extras)
		var steps []step
		measure := func(name string, run func(*navSession)) {
			t.Helper()
			before := nav.counters(t)
			session := nav.session()
			run(session)
			session.run(t)
			steps = append(steps, step{name, counterDelta(before, nav.counters(t))})
		}
		fromGo := func(s *navSession) {
			s.open("main.go", navMain) // a Go-only buffer: opening it analyzes nothing
			s.references(t, "main.go", "components.Input", len("components."))
		}
		measure("cold references from a Go-only package", fromGo)
		warm := nav.module(t)
		measure("warm repeat", fromGo)
		if nav.module(t) != warm {
			t.Fatal("a warm references request reopened the Module")
		}
		measure("edit in an unrelated gsx package", func(s *navSession) {
			s.open("extra0.gsx", nav.files["extra0.gsx"]+"\n")
			fromGo(s)
		})
		measure("byte-identical open of an in-scope package", func(s *navSession) {
			s.open("page.gsx", navPage)
			fromGo(s)
		})
		measure("edit in an in-scope importer", func(s *navSession) {
			s.open("page.gsx", navPage+"\n")
			fromGo(s)
		})
		measure("edit in the declaring package", func(s *navSession) {
			s.open("kit.gsx", navKit+"\n")
			fromGo(s)
		})
		return steps
	}

	small := scenario(t, 2)
	// Exact budgets at N. components, app and deep are the gsx packages in
	// components' closure; cmd is the cursor's Go-only package. No extraN, and
	// not util, is ever analyzed.
	want := []step{
		{"cold references from a Go-only package", codegen.IndexCounters{PackageAnalyses: 3, GoPackageAnalyses: 1, ShardBuilds: 4}},
		{"warm repeat", codegen.IndexCounters{}},
		// didOpen analyzes the edited package itself for diagnostics; no shard
		// the query reads is rebuilt.
		{"edit in an unrelated gsx package", codegen.IndexCounters{PackageAnalyses: 1}},
		{"byte-identical open of an in-scope package", codegen.IndexCounters{}},
		// page.gsx's affected set is app alone (nothing imports it): app is
		// re-analyzed by didOpen and re-keyed; components' and cmd's shards
		// survive.
		{"edit in an in-scope importer", codegen.IndexCounters{PackageAnalyses: 1, ShardBuilds: 1}},
		// kit.gsx's affected set is components plus its importers app, deep and
		// cmd: all four are re-analyzed (components by didOpen) and re-keyed.
		{"edit in the declaring package", codegen.IndexCounters{PackageAnalyses: 3, GoPackageAnalyses: 1, ShardBuilds: 4}},
	}
	if !slices.Equal(small, want) {
		t.Fatalf("counters at N:\n got %+v\nwant %+v", small, want)
	}
	if large := scenario(t, 4); !slices.Equal(large, small) {
		t.Fatalf("counters differ between N and 2N unrelated packages:\n N: %+v\n2N: %+v", small, large)
	}
}
