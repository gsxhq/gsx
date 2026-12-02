package gen

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestGoToGsxDefinition drives every ".go cursor → .gsx declaration" shape over
// ONE runLSP session (one codegen.Module open), plus the `gr` counterpart from
// the .gsx declaration itself:
//
//	id 2  gd  main.go  on Card   → card.gsx  (a .gsx-declared component func)
//	id 3  gd  main.go  on Model  → card.gsx  (a .gsx-declared TYPE)
//	id 4  gr  card.gsx on Model  → the .go site AND both .gsx sites
//	id 5  gd  cmd/main.go on x.Card → card.gsx (Go-only package, cross-package)
//	id 6  gd  cmd/main.go on util.U → null     (declared in a Go-only package)
//	id 10+ gd main.go  on theme.Color, repeated → card.gsx's Color field every
//	        time. The field of an anonymous struct has no objectpath, so its key
//	        is a per-Keyer ordinal ("#n"); resolving it through a second graph
//	        named a random other object (one fresh Keyer per request).
//
// No location may name a generated .x.go, and generation stays in memory.
func TestGoToGsxDefinition(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skips module resolution in -short")
	}
	dir := t.TempDir()
	repoRoot, _ := filepath.Abs("..")
	must := func(p, c string) {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("go.mod", "module example.com/x\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => "+repoRoot+"\n")
	cardSrc := "package x\n\ntype Model struct{ Title string }\n\nvar theme = struct {\n\tColor string\n\tSize  int\n}{Color: \"red\"}\n\ncomponent Card(m Model) {\n\t{{ a := 1; b := 2; _ = a + b }}\n\t<div>{ m.Title }{ theme.Color }</div>\n}\n"
	must("card.gsx", cardSrc)
	// page.gsx uses Model (and Card) from a second .gsx in the same package.
	must("page.gsx", "package x\n\ncomponent Page() {\n\t<main><Card m={ Model{} }/></main>\n}\n")
	mainSrc := "package x\n\nfunc use() string { _ = Card; _ = Model{}; x, y := 1, 2; _ = x + y + theme.Size; return theme.Color }\n"
	must("main.go", mainSrc)
	for _, sub := range []string{"cmd", "util"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmdSrc := "package main\n\nimport (\n\t\"example.com/x\"\n\t\"example.com/x/util\"\n)\n\nfunc main() { _ = x.Card; util.U() }\n"
	must("cmd/main.go", cmdSrc)
	must("util/util.go", "package util\n\nfunc U() {}\n")
	cmdURI := "file://" + filepath.Join(dir, "cmd", "main.go")
	goURI := "file://" + filepath.Join(dir, "main.go")
	cardURI := "file://" + filepath.Join(dir, "card.gsx")

	// cursorOn returns the (line, character) of the first occurrence of needle
	// in src, offset by skip bytes into the match.
	cursorOn := func(src, needle string, skip int) (int, int) {
		t.Helper()
		for i, l := range strings.Split(src, "\n") {
			if c := strings.Index(l, needle); c >= 0 {
				return i, c + skip
			}
		}
		t.Fatalf("needle %q not found", needle)
		return 0, 0
	}
	cardLine, cardChar := cursorOn(mainSrc, "_ = Card", 4)      // the 'C'
	modelLine, modelChar := cursorOn(mainSrc, "_ = Model{}", 4) // the 'M'
	declLine, declChar := cursorOn(cardSrc, "type Model", len("type "))
	colorLine, colorChar := cursorOn(mainSrc, "theme.Color", len("theme."))
	colorDeclLine, _ := cursorOn(cardSrc, "Color string", 0)
	crossLine, crossChar := cursorOn(cmdSrc, "x.Card", len("x."))
	utilLine, utilChar := cursorOn(cmdSrc, "util.U", len("util."))
	const colorRepeats = 20

	frame := func(v any) string {
		b, _ := json.Marshal(v)
		return "Content-Length: " + strconv.Itoa(len(b)) + "\r\n\r\n" + string(b)
	}
	definition := func(id int, uri string, line, char int) string {
		return frame(map[string]any{"jsonrpc": "2.0", "id": id, "method": "textDocument/definition",
			"params": map[string]any{"textDocument": map[string]any{"uri": uri},
				"position": map[string]any{"line": line, "character": char}}})
	}
	in := frame(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	in += frame(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": goURI, "version": 1, "text": mainSrc, "languageId": "go"}}})
	in += frame(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": cardURI, "version": 1, "text": cardSrc, "languageId": "gsx"}}})
	in += frame(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": goURI},
			"position": map[string]any{"line": cardLine, "character": cardChar}}})
	in += frame(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": goURI},
			"position": map[string]any{"line": modelLine, "character": modelChar}}})
	in += frame(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "textDocument/references",
		"params": map[string]any{"textDocument": map[string]any{"uri": cardURI},
			"position": map[string]any{"line": declLine, "character": declChar},
			"context":  map[string]any{"includeDeclaration": true}}})
	in += frame(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": cmdURI, "version": 1, "text": cmdSrc, "languageId": "go"}}})
	in += definition(5, cmdURI, crossLine, crossChar)
	in += definition(6, cmdURI, utilLine, utilChar)
	for i := range colorRepeats {
		in += definition(10+i, goURI, colorLine, colorChar)
	}
	in += frame(map[string]any{"jsonrpc": "2.0", "method": "exit"})

	var out, errBuf bytes.Buffer
	if code := runLSP(strings.NewReader(in), &out, &errBuf, config{}, nil); code != 0 {
		t.Fatalf("runLSP=%d stderr=%s", code, errBuf.String())
	}
	s := out.String()

	componentDef := lspLocationPaths(t, dir, lspTestResponse(t, s, 2).Result)
	if len(componentDef) != 1 || componentDef[0] != "card.gsx" {
		t.Errorf("gd from main.go on the component Card = %v, want [card.gsx]", componentDef)
	}
	typeDef := lspLocationPaths(t, dir, lspTestResponse(t, s, 3).Result)
	if len(typeDef) != 1 || typeDef[0] != "card.gsx" {
		t.Errorf("gd from main.go on the .gsx-declared type Model = %v, want [card.gsx]", typeDef)
	}
	typeRefs := lspLocationPaths(t, dir, lspTestResponse(t, s, 4).Result)
	for _, want := range []string{"card.gsx", "main.go", "page.gsx"} {
		if !slices.Contains(typeRefs, want) {
			t.Errorf("gr on the .gsx-declared type Model missing %s; got %v", want, typeRefs)
		}
	}

	if cross := lspLocationPaths(t, dir, lspTestResponse(t, s, 5).Result); len(cross) != 1 || cross[0] != "card.gsx" {
		t.Errorf("gd from Go-only cmd/main.go on x.Card = %v, want [card.gsx]", cross)
	}
	if goOnly := lspTestResponse(t, s, 6).Result; string(goOnly) != "null" {
		t.Errorf("gd on util.U (declared in a Go-only package) = %s, want null", goOnly)
	}
	for i := range colorRepeats {
		var location struct {
			URI   string `json:"uri"`
			Range struct {
				Start struct{ Line int } `json:"start"`
			} `json:"range"`
		}
		result := lspTestResponse(t, s, 10+i).Result
		if err := json.Unmarshal(result, &location); err != nil || filepath.Base(location.URI) != "card.gsx" || location.Range.Start.Line != colorDeclLine {
			t.Fatalf("gd #%d on theme.Color = %s, want card.gsx line %d", i+1, result, colorDeclLine)
		}
	}

	if strings.Contains(s, ".x.go") {
		t.Fatalf("leaked a generated-code location; out:\n%s", s)
	}
	// no .x.go written to disk (in-memory only)
	if _, err := os.Stat(filepath.Join(dir, "card.x.go")); !os.IsNotExist(err) {
		t.Fatalf("card.x.go must NOT be written to disk")
	}
}
