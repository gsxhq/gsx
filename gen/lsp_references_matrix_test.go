package gen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/token"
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
// the matrix covers; app/ (gsx, with a hand-written .go sibling), card/ (gsx)
// and cmd/ (Go-only) use them. filters/ and filters2/ (Go-only) are reached
// only through gsx.toml — a filter package and an explicit filter alias — never
// through an import spec. extraN/ (gsx) use a filter but nothing else, and
// util/ (Go-only) imports nothing: a scoped query on a component must never
// analyze them.
const (
	navConfig = `filter_packages = ["example.com/nav/filters"]

[filters]
shout = "example.com/nav/filters2.Shout"
`
	navFilters  = "package filters\n\nimport \"strings\"\n\nfunc Upper(s string) string { return strings.ToUpper(s) }\n"
	navFilters2 = "package filters2\n\nimport \"strings\"\n\nfunc Shout(s string) string { return strings.ToUpper(s) + \"!\" }\n"
	navKit      = `package components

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
		<b>{ "x" |> upper }{ "y" |> shout }</b>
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
	// card/ declares its own component and invokes a components one: renaming
	// Card's parameter must join card's closure alone, not components'.
	navCard = `package card

import "example.com/nav/components"

component Card(tone string) {
	<components.Icon label={ tone }/>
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
	write("gsx.toml", navConfig)
	write("filters/filters.go", navFilters)
	write("filters2/filters2.go", navFilters2)
	write("card/card.gsx", navCard)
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
		write(fmt.Sprintf("extra%d/extra%d.gsx", i, i), fmt.Sprintf("package extra%d\n\ncomponent X() {\n\t<i>{ \"x\" |> upper }</i>\n}\n", i))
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
	out    string
}

func (nav *navModule) session() *navSession {
	s := &navSession{nav: nav, nextID: 2}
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

// request queues method at the cursor needle+delta in file and returns its id.
func (s *navSession) request(t *testing.T, method, file, needle string, delta int) int {
	t.Helper()
	source := s.nav.files[file]
	offset := strings.Index(source, needle)
	if offset < 0 {
		t.Fatalf("needle %q not in %s", needle, file)
	}
	position := lspPositionAt(source, offset+delta)
	id := s.nextID
	s.nextID++
	params := map[string]any{
		"textDocument": map[string]any{"uri": "file://" + s.nav.paths[file]},
		"position":     map[string]any{"line": position.Line, "character": position.Character},
	}
	if method == "textDocument/references" {
		params["context"] = map[string]any{"includeDeclaration": true}
	}
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	return id
}

// references queues a references request (includeDeclaration) and returns its
// id.
func (s *navSession) references(t *testing.T, file, needle string, delta int) int {
	t.Helper()
	return s.request(t, "textDocument/references", file, needle, delta)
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

// result returns the raw result of reply id.
func (s *navSession) result(t *testing.T, id int) json.RawMessage {
	t.Helper()
	for chunk := range strings.SplitSeq(s.out, "Content-Length: ") {
		start := strings.Index(chunk, "{")
		if start < 0 {
			continue
		}
		var message struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(chunk[start:]), &message) != nil || message.ID == nil || *message.ID != id {
			continue
		}
		return message.Result
	}
	t.Fatalf("no reply for id %d:\n%s", id, s.out)
	return nil
}

// locations decodes a references or definition reply (a Location, a list of
// them, or null) as sorted "file@offset" names.
func (s *navSession) locations(t *testing.T, id int) []string {
	t.Helper()
	raw := s.result(t, id)
	var list []lsp.Location
	if len(raw) != 0 && raw[0] == '{' {
		var one lsp.Location
		if err := json.Unmarshal(raw, &one); err != nil {
			t.Fatal(err)
		}
		list = []lsp.Location{one}
	} else if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list))
	for _, location := range list {
		path := strings.TrimPrefix(location.URI, "file://")
		source := s.nav.files[filepath.Base(path)]
		names = append(names, filepath.Base(path)+"@"+strconv.Itoa(byteOffsetAt(source, location.Range.Start)))
	}
	slices.Sort(names)
	return names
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
		ImportGraphBuilds: after.ImportGraphBuilds - before.ImportGraphBuilds,
		GSXParses:         after.GSXParses - before.GSXParses,
	}
}

// TestReferencesNavigationMatrix asserts the performance spec's navigation
// matrix (section 7) on a real Module: for every symbol kind — component,
// component parameter, type, method, field, embedded field (and its type),
// anonymous-struct field (a "#n" key), build-tag variant family, and filter
// stages reached through gsx.toml — from a .gsx cursor and from a .go cursor,
// across the declaring package, gsx importers and a Go-only importer:
//   - references (includeDeclaration): the exact location set;
//   - definition: the exact declaration set;
//   - hover: an answer naming the symbol from a .gsx cursor, and none from a
//     .go cursor (gopls owns .go hover);
//   - rename: the exact family, for every parameter cursor.
//
// A .go cursor answers .gsx locations only: gopls owns .go->.go.
func TestReferencesNavigationMatrix(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping module-resolution test in -short mode")
	}
	nav := writeNavModule(t, 2)
	at := func(file, needle string, delta int) string { return nav.at(t, file, needle, delta) }

	// Rename first, on the cold Module, so its counters are the rename's own.
	// Card's parameter family is declared in card/, which nothing imports: the
	// join is card alone, although card also invokes a components component.
	t.Run("rename family is scoped to its component's closure", func(t *testing.T) {
		facts, err := nav.analyzer.ComponentParamFamilies(context.Background(), nil, nav.paths["card.gsx"], strings.Index(navCard, "tone string"))
		if err != nil {
			t.Fatal(err)
		}
		if len(facts) != 1 || facts[0].Name != "tone" || facts[0].Key.ComponentKey != ".Card" {
			t.Fatalf("families = %+v, want Card.tone alone", facts)
		}
		if got := nav.counters(t); got.PackageAnalyses != 1 {
			t.Fatalf("rename analyzed %d gsx packages, want 1 (card)", got.PackageAnalyses)
		}
	})

	type symbol struct {
		all  []string // every occurrence, .gsx and .go
		defs []string // the declarations among them
	}
	input := symbol{
		all: []string{
			at("kit.gsx", "Input(", 0), at("page.gsx", "components.Input", len("components.")),
			at("helper.go", "components.Input", len("components.")), at("main.go", "components.Input", len("components.")),
		},
		defs: []string{at("kit.gsx", "Input(", 0)},
	}
	nameParam := symbol{
		all:  []string{at("kit.gsx", "name string", 0), at("kit.gsx", "{ name }", 2), at("page.gsx", `name="a"`, 0)},
		defs: []string{at("kit.gsx", "name string", 0)},
	}
	size := symbol{
		all: []string{
			at("kit.gsx", "Size int", 0), at("kit.gsx", "size Size", len("size ")),
			at("page.gsx", "components.Size", len("components.")), at("main.go", "components.Size", len("components.")),
		},
		defs: []string{at("kit.gsx", "Size int", 0)},
	}
	area := symbol{
		all:  []string{at("kit.gsx", "Area()", 0), at("page.gsx", "w.Area", 2), at("helper.go", "b.Area", 2)},
		defs: []string{at("kit.gsx", "Area()", 0)},
	}
	fieldW := symbol{
		all: []string{
			at("kit.gsx", "W int", 0), at("kit.gsx", "b.W", 2), at("page.gsx", "w.Box.W", len("w.Box.")),
			at("helper.go", "b.W", 2), at("main.go", "w.Box.W", len("w.Box.")),
		},
		defs: []string{at("kit.gsx", "W int", 0)},
	}
	embeddedBox := symbol{
		all:  []string{at("kit.gsx", "\tBox\n}", 1), at("page.gsx", "w.Box", 2), at("main.go", "w.Box", 2)},
		defs: []string{at("kit.gsx", "\tBox\n}", 1)},
	}
	typeBox := symbol{
		all: []string{
			at("kit.gsx", "Box struct", 0), at("kit.gsx", "b Box", 2), at("kit.gsx", "\tBox\n}", 1),
			at("helper.go", "components.Box", len("components.")),
		},
		defs: []string{at("kit.gsx", "Box struct", 0)},
	}
	hue := symbol{
		all:  []string{at("helper.go", "Hue string", 0), at("helper.go", "Hue:", 0), at("page.gsx", "palette.Hue", len("palette."))},
		defs: []string{at("helper.go", "Hue string", 0)},
	}
	icon := symbol{
		all: []string{
			at("icon_a.gsx", "Icon(", 0), at("icon_b.gsx", "Icon(", 0), at("page.gsx", "components.Icon", len("components.")),
			at("card.gsx", "components.Icon", len("components.")), at("main.go", "components.Icon", len("components.")),
		},
		defs: []string{at("icon_a.gsx", "Icon(", 0), at("icon_b.gsx", "Icon(", 0)},
	}
	// A filter package from gsx.toml: extraN reach filters/ only through
	// configuration, never an import spec.
	upper := symbol{
		all: []string{
			at("filters.go", "Upper(", 0), at("page.gsx", "|> upper", 3),
			at("extra0.gsx", "|> upper", 3), at("extra1.gsx", "|> upper", 3),
		},
		defs: []string{at("filters.go", "Upper(", 0)},
	}
	// An explicit filter alias from gsx.toml ([filters] shout = …).
	shout := symbol{
		all:  []string{at("filters2.go", "Shout(", 0), at("page.gsx", "|> shout", 3)},
		defs: []string{at("filters2.go", "Shout(", 0)},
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
		sym    symbol
		word   string // the identifier hover must name
		// definitionGap names a known, pre-existing definition shortfall: the
		// reply must then be a non-empty subset of the declarations, not all.
		definitionGap string
	}
	cells := []cell{
		{"component from its declaration (.gsx)", "kit.gsx", "Input(", 0, input, "Input", ""},
		{"component from a tag in a gsx importer (.gsx)", "page.gsx", "components.Input", len("components."), input, "Input", ""},
		{"component from a gsx package's .go (.go)", "helper.go", "components.Input", len("components."), input, "Input", ""},
		{"component from a Go-only importer (.go)", "main.go", "components.Input", len("components."), input, "Input", ""},
		{"component parameter from an attr (.gsx)", "page.gsx", `name="a"`, 0, nameParam, "name", ""},
		{"component parameter from its declaration (.gsx)", "kit.gsx", "name string", 0, nameParam, "name", ""},
		{"type from its declaration (.gsx)", "kit.gsx", "Size int", 0, size, "Size", ""},
		{"type from a gsx importer (.gsx)", "page.gsx", "components.Size", len("components."), size, "Size", ""},
		{"type from a Go-only importer (.go)", "main.go", "components.Size", len("components."), size, "Size", ""},
		{"method from a gsx importer (.gsx)", "page.gsx", "w.Area", 2, area, "Area", ""},
		{"method from a gsx package's .go (.go)", "helper.go", "b.Area", 2, area, "Area", ""},
		{"field from its declaration (.gsx)", "kit.gsx", "W int", 0, fieldW, "W", ""},
		{"field from a gsx importer (.gsx)", "page.gsx", "w.Box.W", len("w.Box."), fieldW, "W", ""},
		{"field from a Go-only importer (.go)", "main.go", "w.Box.W", len("w.Box."), fieldW, "W", ""},
		{"embedded field from a gsx importer (.gsx)", "page.gsx", "w.Box", 2, embeddedBox, "Box", ""},
		{"embedded field from a Go-only importer (.go)", "main.go", "w.Box", 2, embeddedBox, "Box", ""},
		{"embedded field's type from its declaration (.gsx)", "kit.gsx", "Box struct", 0, typeBox, "Box", ""},
		{"embedded field's type from a gsx package's .go (.go)", "helper.go", "components.Box", len("components."), typeBox, "Box", ""},
		{"anonymous-struct field (#n) from a use (.gsx)", "page.gsx", "palette.Hue", len("palette."), hue, "Hue", ""},
		{"anonymous-struct field (#n) from its declaration (.go)", "helper.go", "Hue string", 0, hue, "Hue", ""},
		{"variant family from a tag (.gsx)", "page.gsx", "components.Icon", len("components."), icon, "Icon", ""},
		{"variant family from the second variant (.gsx)", "icon_b.gsx", "Icon(", 0, icon, "Icon",
			"definition from a non-primary variant's own declaration answers only the primary variant (also on main)"},
		{"variant family from another gsx importer (.gsx)", "card.gsx", "components.Icon", len("components."), icon, "Icon", ""},
		{"variant family from a Go-only importer (.go)", "main.go", "components.Icon", len("components."), icon, "Icon", ""},
		{"filter package stage (.gsx)", "page.gsx", "|> upper", 3, upper, "Upper", ""},
		{"filter package stage in a config-only importer (.gsx)", "extra1.gsx", "|> upper", 3, upper, "Upper", ""},
		{"filter package declaration (.go)", "filters.go", "Upper(", 0, upper, "Upper", ""},
		{"filter alias stage (.gsx)", "page.gsx", "|> shout", 3, shout, "Shout", ""},
	}

	session := nav.session()
	type ids struct{ references, definition, hover int }
	requests := make([]ids, len(cells))
	for i, c := range cells {
		requests[i] = ids{
			references: session.request(t, "textDocument/references", c.file, c.needle, c.delta),
			definition: session.request(t, "textDocument/definition", c.file, c.needle, c.delta),
			hover:      session.request(t, "textDocument/hover", c.file, c.needle, c.delta),
		}
	}
	session.run(t)
	sorted := func(names []string) []string { return slices.Sorted(slices.Values(names)) }
	for i, c := range cells {
		goCursor := strings.HasSuffix(c.file, ".go")
		t.Run(c.name, func(t *testing.T) {
			wantRefs, wantDefs := c.sym.all, c.sym.defs
			if goCursor {
				wantRefs, wantDefs = gsxOnly(wantRefs), gsxOnly(wantDefs)
			}
			if got, want := session.locations(t, requests[i].references), sorted(wantRefs); !slices.Equal(got, want) {
				t.Errorf("references = %v\nwant           %v", got, want)
			}
			gotDefs := session.locations(t, requests[i].definition)
			if c.definitionGap != "" {
				if len(gotDefs) == 0 || !isSubset(gotDefs, wantDefs) {
					t.Errorf("definition = %v, want a non-empty subset of %v (known gap: %s)", gotDefs, wantDefs, c.definitionGap)
				}
			} else if want := sorted(wantDefs); !slices.Equal(gotDefs, want) {
				t.Errorf("definition = %v\nwant         %v", gotDefs, want)
			}
			hover := string(session.result(t, requests[i].hover))
			switch {
			case goCursor && hover != "null":
				t.Errorf("hover from a .go cursor = %s, want null (gopls owns .go hover)", hover)
			case !goCursor && !strings.Contains(hover, c.word):
				t.Errorf("hover = %s, want an answer naming %s", hover, c.word)
			}
		})
	}

	// Rename from every parameter cursor: the exact family; a .go cursor on a
	// component names no parameter.
	t.Run("rename", func(t *testing.T) {
		family := func(file, needle string, delta int) []string {
			t.Helper()
			offset := strings.Index(nav.files[file], needle) + delta
			facts, err := nav.analyzer.ComponentParamFamilies(context.Background(), nil, nav.paths[file], offset)
			if err != nil {
				t.Fatal(err)
			}
			var named []string
			for _, fact := range facts {
				if fact.Name != "name" && fact.Name != "label" {
					continue
				}
				for _, position := range append(append([]tokenPosition(nil), toPositions(fact.Decls)...), toPositions(fact.Refs)...) {
					named = append(named, fact.Name+":"+filepath.Base(position.file)+"@"+strconv.Itoa(position.offset))
				}
			}
			slices.Sort(named)
			return named
		}
		nameFamily := sorted([]string{"name:" + at("kit.gsx", "name string", 0), "name:" + at("kit.gsx", "{ name }", 2), "name:" + at("page.gsx", `name="a"`, 0)})
		labelFamily := sorted([]string{
			"label:" + at("icon_a.gsx", "label string", 0), "label:" + at("icon_b.gsx", "label string", 0),
			"label:" + at("icon_a.gsx", "{ label }", 2), "label:" + at("icon_b.gsx", "{ label }", 2),
			"label:" + at("page.gsx", `label="i"`, 0), "label:" + at("card.gsx", "label={", 0),
		})
		for _, tc := range []struct {
			file, needle string
			delta        int
			want         []string
		}{
			{"page.gsx", `name="a"`, 0, nameFamily},
			{"kit.gsx", "name string", 0, nameFamily},
			{"kit.gsx", "{ name }", 2, nameFamily},
			{"icon_b.gsx", "label string", 0, labelFamily},
			{"card.gsx", "label={", 0, labelFamily},
		} {
			got := family(tc.file, tc.needle, tc.delta)
			// Input's family list also carries its other parameter (size); keep
			// the named one under the cursor.
			var kept []string
			prefix := strings.SplitN(tc.want[0], ":", 2)[0] + ":"
			for _, name := range got {
				if strings.HasPrefix(name, prefix) {
					kept = append(kept, name)
				}
			}
			if !slices.Equal(kept, tc.want) {
				t.Errorf("rename from %s %q = %v\nwant %v", tc.file, tc.needle, kept, tc.want)
			}
		}
		if facts, err := nav.analyzer.ComponentParamFamilies(context.Background(), nil, nav.paths["helper.go"], strings.Index(navHelper, "components.Input")+len("components.")); err != nil || facts != nil {
			t.Errorf("rename from a .go component cursor = %+v, %v; want none", facts, err)
		}
	})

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

func isSubset(names, of []string) bool {
	for _, name := range names {
		if !slices.Contains(of, name) {
			return false
		}
	}
	return true
}

type tokenPosition struct {
	file   string
	offset int
}

func toPositions(positions []token.Position) []tokenPosition {
	out := make([]tokenPosition, len(positions))
	for i, position := range positions {
		out[i] = tokenPosition{position.Filename, position.Offset}
	}
	return out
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
		measure("syntax error in an unrelated gsx package", func(s *navSession) {
			s.open("extra0.gsx", nav.files["extra0.gsx"]+"\ncomponent Broken( {\n")
			fromGo(s)
		})
		measure("undo of the syntax error", func(s *navSession) {
			s.open("extra0.gsx", nav.files["extra0.gsx"]+"\n")
			fromGo(s)
		})
		// Independent entry points (a buffer's diagnostics, a references walk)
		// run side by side under the analysis gate (parallel analysis, step
		// 3), so the high-water mark depends on timing; the work counts above
		// do not. TestAnalysisSchedulerRendezvous pins the parallelism itself.
		if got := nav.counters(t).AnalysesInFlightMax; got < 1 {
			t.Fatalf("AnalysesInFlightMax = %d, want at least 1", got)
		}
		return steps
	}

	small := scenario(t, 2)
	// Exact budgets at N. components, app, card and deep are the gsx packages
	// in components' closure; cmd is the cursor's Go-only package. No extraN,
	// and not util, is ever analyzed — or parsed: the scope walk reads the
	// import graph from retained facts, so the only .gsx parses are the
	// scope's own six files (kit, icon_a, icon_b, page, card, deep). Any edit
	// drops the graph, which the next request rebuilds once without parsing.
	// GoPackageAnalyses also counts the scope's forward dependencies checked
	// from source for import: cmd, plus filters and filters2, which every gsx
	// package depends on through gsx.toml.
	want := []step{
		{"cold references from a Go-only package", codegen.IndexCounters{PackageAnalyses: 4, GoPackageAnalyses: 3, ShardBuilds: 5, ImportGraphBuilds: 1, GSXParses: 6}},
		{"warm repeat", codegen.IndexCounters{}},
		// didOpen analyzes (and parses) the edited package itself for
		// diagnostics; no shard the query reads is rebuilt.
		{"edit in an unrelated gsx package", codegen.IndexCounters{PackageAnalyses: 1, ImportGraphBuilds: 1, GSXParses: 1}},
		{"byte-identical open of an in-scope package", codegen.IndexCounters{}},
		// page.gsx's affected set is app alone (nothing imports it): app is
		// re-analyzed by didOpen and re-keyed; components' and cmd's shards
		// survive.
		{"edit in an in-scope importer", codegen.IndexCounters{PackageAnalyses: 1, ShardBuilds: 1, ImportGraphBuilds: 1, GSXParses: 1}},
		// kit.gsx's affected set is components plus its importers app, card,
		// deep and cmd: all five are re-analyzed (components by didOpen) and
		// re-keyed. Only the edited file is re-parsed.
		{"edit in the declaring package", codegen.IndexCounters{PackageAnalyses: 4, GoPackageAnalyses: 1, ShardBuilds: 5, ImportGraphBuilds: 1, GSXParses: 1}},
		// A failed parse is never cached, so each consumer in the request parses
		// the broken file again; the package is never analyzed.
		{"syntax error in an unrelated gsx package", codegen.IndexCounters{ImportGraphBuilds: 1, GSXParses: 3}},
		// …but it does not replace the last good parse: undoing the edit restores
		// bytes the cache still holds, so nothing is parsed.
		{"undo of the syntax error", codegen.IndexCounters{PackageAnalyses: 1, ImportGraphBuilds: 1}},
	}
	if !slices.Equal(small, want) {
		t.Fatalf("counters at N:\n got %+v\nwant %+v", small, want)
	}
	if large := scenario(t, 4); !slices.Equal(large, small) {
		t.Fatalf("counters differ between N and 2N unrelated packages:\n N: %+v\n2N: %+v", small, large)
	}
}
