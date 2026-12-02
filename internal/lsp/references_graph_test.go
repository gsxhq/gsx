package lsp

import (
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

// symbolGraphPage / symbolGraphHelper are one gsx package whose symbols are
// declared in the .gsx (a type, a method, a field, a component and its
// parameter) and referenced from both the .gsx (expression, <Tag/>, attr=) and
// a hand-written .go sibling.
const symbolGraphPage = "package page\n\ntype Model struct{ N int }\n\nfunc (m Model) inc() Model { m.N++; return m }\n\ncomponent Card(title string) {\n\t<p>{ title }</p>\n}\n\ncomponent Page(m Model) {\n\t<main><Card title=\"x\"/>{ m.inc().N }</main>\n}\n"

// Wrap embeds Model: the `Model` ident there is simultaneously a field
// definition and a use of the .gsx-declared type, which is the go-definition
// case symbolDefinitionAt (SymbolGraph.UseAt) exists for.
const symbolGraphHelper = "package page\n\ntype Wrap struct{ Model }\n\nfunc use() { _ = Model{}.inc(); _ = Card }\n"

// TestSymbolGraphHandlers covers both handlers the module symbol graph feeds —
// textDocument/references and textDocument/definition from a .go cursor — over
// ONE analyzed module (a codegen.Module open costs ~0.3s; see CLAUDE.md).
func TestSymbolGraphHandlers(t *testing.T) {
	pkg, path := analyzedLSPModule(t, map[string]string{
		"page/page.gsx":  symbolGraphPage,
		"page/helper.go": symbolGraphHelper,
	}, "page/page.gsx")
	graph := sourceintel.NewSymbolGraph()
	graph.AddIndex(pkg.SourceIndex, sourceintel.NewKeyer(pkg.Types))
	analyzer := &moduleRefsAnalyzer{moduleGraph: graph, pkg: pkg}
	uri := pathToURI(path)
	helperURI := pathToURI(filepath.Join(filepath.Dir(path), "helper.go"))
	opened := initFrame() + didOpenFrame(uri, symbolGraphPage) + didOpenFrame(helperURI, symbolGraphHelper)

	t.Run("references", func(t *testing.T) {
		cases := []struct {
			name          string
			fromURI, text string
			needle        string
			offset        int
			wantFiles     map[string]int // base filename → count, includeDeclaration=true
		}{
			// The Model type: declared in the .gsx, used by the method receiver
			// and result, the Page parameter type and the .go sibling (twice:
			// the Wrap embedding and the Model{} composite literal).
			{"type from gsx decl", uri, symbolGraphPage, "Model struct", 0, map[string]int{"page.gsx": 4, "helper.go": 2}},
			// A method declared in the .gsx, referenced from the .gsx body and
			// from the .go sibling. Cursor is in the .go file: gopls owns
			// .go->.go, so the reply is .gsx locations only — the .go site
			// (which would otherwise appear here too) is filtered out.
			{"method from helper.go", helperURI, symbolGraphHelper, "inc()", 0, map[string]int{"page.gsx": 2}},
			// The component: cursor on the <Card/> TAG (the deferral is gone) —
			// the declaration, the tag site and the .go value reference.
			{"component from tag cursor", uri, symbolGraphPage, "<Card", 1, map[string]int{"page.gsx": 2, "helper.go": 1}},
			// A component parameter: cursor on the `title=` attribute name — the
			// declaration, the attribute binding and the body interpolation.
			{"param from attr cursor", uri, symbolGraphPage, "title=\"x\"", 0, map[string]int{"page.gsx": 3}},
			// A struct field declared in the .gsx.
			{"field", uri, symbolGraphPage, "N int", 0, map[string]int{"page.gsx": 3}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				off := strings.Index(tc.text, tc.needle)
				if off < 0 {
					t.Fatalf("needle %q not in source", tc.needle)
				}
				off += tc.offset
				pos := positionForByteOffset(tc.text, off, encUTF16)
				out := drive(t, analyzer, opened+refsFrameDecl(7, tc.fromURI, pos.Line, pos.Character, true)+exitFrame())
				got := map[string]int{}
				for _, location := range referenceLocations(t, out, 7) {
					got[filepath.Base(uriToPath(location.URI))]++
				}
				if !maps.Equal(got, tc.wantFiles) {
					t.Fatalf("references = %v, want %v\n%s", got, tc.wantFiles, out)
				}
				// gopls owns .go->.go: a request from a .go cursor must never
				// surface a .go location, regardless of what the table above
				// expects file-by-file.
				if tc.fromURI == helperURI {
					for _, location := range referenceLocations(t, out, 7) {
						if strings.HasSuffix(uriToPath(location.URI), ".go") {
							t.Fatalf("references from .go cursor returned a .go location: %+v\n%s", location, out)
						}
					}
				}
			})
		}
	})

	t.Run("references without declaration", func(t *testing.T) {
		off := strings.Index(symbolGraphPage, "Model struct")
		pos := positionForByteOffset(symbolGraphPage, off, encUTF16)
		out := drive(t, analyzer, opened+refsFrameDecl(8, uri, pos.Line, pos.Character, false)+exitFrame())
		got := map[string]int{}
		for _, location := range referenceLocations(t, out, 8) {
			got[filepath.Base(uriToPath(location.URI))]++
		}
		want := map[string]int{"page.gsx": 3, "helper.go": 2}
		if !maps.Equal(got, want) {
			t.Fatalf("references (no declaration) = %v, want %v\n%s", got, want, out)
		}
	})

	t.Run("go definition", func(t *testing.T) {
		scopeCalls := len(analyzer.scopeCalls)
		for _, tc := range []struct{ needle, wantFile string }{
			{"Model{}", "page.gsx"}, // type declared in .gsx
			// Embedded field: the ident is a field DEFINITION in helper.go and a
			// USE of the .gsx type at the same span. Definition must travel to
			// the type, not sit still on the field it is written on.
			{"Model }", "page.gsx"},
			{"inc()", "page.gsx"},  // method declared in .gsx
			{"Card }", "page.gsx"}, // component declared in .gsx
			// use() is declared only in helper.go — no .gsx declaration exists,
			// so a .go-cursor request (gopls owns .go->.go) filters it away and
			// answers null.
			{"use()", ""},
		} {
			off := strings.Index(symbolGraphHelper, tc.needle)
			if off < 0 {
				t.Fatalf("needle %q not in helper.go", tc.needle)
			}
			pos := positionForByteOffset(symbolGraphHelper, off, encUTF16)
			out := drive(t, analyzer, opened+definitionFrame(9, helperURI, pos)+exitFrame())
			got := definitionLocation(t, out, 9)
			if tc.wantFile == "" {
				if got != nil {
					t.Fatalf("%s: definition = %+v, want null (.go-only declaration filtered)\n%s", tc.needle, got, out)
				}
				continue
			}
			if got == nil || filepath.Base(uriToPath(got.URI)) != tc.wantFile {
				t.Fatalf("%s: definition = %+v, want %s\n%s", tc.needle, got, tc.wantFile, out)
			}
		}
		// Definition is answered by the cursor's package and the declaring
		// package alone: the whole-module graph is references' cost, not its.
		if len(analyzer.scopeCalls) != scopeCalls {
			t.Fatalf("go definition asked for a reference scope %d times", len(analyzer.scopeCalls)-scopeCalls)
		}
	})

	t.Run("go definition, same package never consults a second graph", func(t *testing.T) {
		// Every key here is defined in the cursor's own package, so the
		// answer comes from that package's graph alone: another graph's
		// Keyer numbers "#n" keys differently and could name another object.
		// The declaration graph is unavailable to prove it is not needed.
		samePackage := &moduleRefsAnalyzer{moduleGraph: graph, pkg: pkg, withoutDeclarations: true}
		off := strings.Index(symbolGraphHelper, "Model{}")
		out := drive(t, samePackage, opened+definitionFrame(9, helperURI, positionForByteOffset(symbolGraphHelper, off, encUTF16))+exitFrame())
		if got := definitionLocation(t, out, 9); got == nil || filepath.Base(uriToPath(got.URI)) != "page.gsx" {
			t.Fatalf("definition = %+v, want page.gsx\n%s", got, out)
		}
		if len(samePackage.declarationKeys) != 0 {
			t.Fatalf("same-package key consulted the declaration graph: %q", samePackage.declarationKeys)
		}
	})
}
