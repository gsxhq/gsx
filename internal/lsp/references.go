package lsp

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

// handleReferences answers textDocument/references from per-package symbol
// graph shards. The cursor's own package shard resolves the occurrence under
// the cursor — in any indexed .gsx or .go file, including a component tag
// name, an `attr=` binding and a `|> pipe` stage — to an ObjectKey; the reply
// is every reference span of that key in the declaring package and its reverse
// dependencies (Analyzer.ReferenceScope), plus its definition spans when
// includeDeclaration is set. Nothing outside that closure can name the object,
// so the rest of the module is never analyzed. When the cursor's shard does not
// cover it, the retained per-package index answers same-package requests.
func (s *Server) handleReferences(f frame) error {
	var p referenceParams
	if err := json.Unmarshal(f.Params, &p); err != nil {
		return s.reply(f.ID, []Location{})
	}
	if !s.diskViewValid {
		return s.reply(f.ID, []Location{})
	}
	path := uriToPath(p.TextDocument.URI)
	sources := s.sourceSnapshot()
	text, ok := sources.sourceString(path)
	if !ok {
		return s.reply(f.ID, []Location{})
	}
	source, _ := sources.sourceText(path) // same captured source, validated above
	dir := filepath.Dir(path)
	off := byteOffsetForPosition(text, p.Position.Line, p.Position.Character, s.enc)
	// gopls owns .go->.go navigation; from a .go cursor gsx answers with .gsx
	// locations only so editors that merge both servers' results don't show a
	// .go site twice. A .gsx cursor is gsx's alone (gopls is not attached to
	// .gsx), so it keeps both .gsx and .go locations.
	goCursor := strings.HasSuffix(path, ".go")

	definitions, references, found := s.referenceSpans(dir, path, source, off, goCursor)
	if !found {
		return s.reply(f.ID, []Location{})
	}
	if goCursor {
		definitions = filterAuthoredGSX(definitions)
		references = filterAuthoredGSX(references)
	}

	locations := make([]Location, 0)
	if p.Context.IncludeDeclaration {
		locations = appendSpanLocations(locations, sources, definitions)
	}
	locations = appendSpanLocations(locations, sources, references)
	return s.reply(f.ID, locations)
}

// referenceSpans resolves the cursor in its own package's shard and unions the
// key's spans over the reference scope. The cursor's shard instance answers its
// own package: a package-local "#n" key is numbered by that shard's Keyer, so
// it is answered from that shard alone and never looked up in another.
func (s *Server) referenceSpans(dir, path string, source []byte, off int, gsxOnly bool) (definitions, references []sourceintel.Span, found bool) {
	cursor, _ := s.analyzer.PackageSymbolGraph(dir)
	key, found := symbolAt(cursor, path, source, off)
	if !found {
		// Degraded: the server's retained analysis of the cursor's package.
		cursor = packageSymbolGraph(s.pkgs[dir])
		if key, found = symbolAt(cursor, path, source, off); !found {
			return nil, nil, false
		}
		return cursor.Definitions(key), cursor.References(key), true
	}
	definitions, references = cursor.Definitions(key), cursor.References(key)
	if key.IsPackageLocal() {
		return definitions, references, true
	}
	scope, err := s.analyzer.ReferenceScope(dir, key, gsxOnly)
	if err != nil {
		return definitions, references, true
	}
	for _, scopeDir := range scope {
		if filepath.Clean(scopeDir) == filepath.Clean(dir) {
			continue // answered by the cursor's shard above
		}
		shard, err := s.analyzer.PackageSymbolGraph(scopeDir)
		if err != nil || shard == nil {
			continue // an un-analyzable package contributes nothing (partial answer)
		}
		definitions = append(definitions, shard.Definitions(key)...)
		references = append(references, shard.References(key)...)
	}
	return sourceintel.SortSpans(definitions), sourceintel.SortSpans(references), true
}

func appendSpanLocations(locations []Location, sources *requestSourceSnapshot, spans []sourceintel.Span) []Location {
	for _, span := range spans {
		if location, ok := sources.locationForSpan(span); ok {
			locations = append(locations, location)
		}
	}
	return locations
}

// filterAuthoredGSX keeps only spans in .gsx-authored files. gopls owns
// .go->.go navigation, so a request from a .go cursor answers with .gsx
// locations only — otherwise an editor that merges gsx's and gopls' results
// would show every .go site twice.
func filterAuthoredGSX(spans []sourceintel.Span) []sourceintel.Span {
	filtered := spans[:0:0]
	for _, span := range spans {
		if strings.HasSuffix(span.Path, ".gsx") {
			filtered = append(filtered, span)
		}
	}
	return filtered
}

// packageSymbolGraph is the degraded, same-package answer for when the cursor
// package's shard does not cover the cursor, and the decl oracle for a
// same-package component tag: one package's retained index, keyed on its own
// types.
//
// It is limited to packages this server owns — ones that actually author .gsx
// files; answering a Go-only package from its retained index would duplicate
// gopls in packages gsx has no business in.
//
// Building the graph costs ~0.26µs per indexed occurrence (measured), so a
// per-request build is affordable and no cache has to be kept coherent with
// re-analysis.
func packageSymbolGraph(pkg *Package) *sourceintel.SymbolGraph {
	if pkg == nil || pkg.SourceIndex == nil || len(pkg.Files) == 0 {
		return nil
	}
	graph := sourceintel.NewSymbolGraph()
	graph.AddIndex(pkg.SourceIndex, sourceintel.NewKeyer(pkg.Types))
	return graph
}

// symbolAt resolves a cursor to the key of the symbol it names. It is
// fail-closed on staleness: the graph must have been built from exactly the
// bytes the request is resolving against, or the offset means nothing.
func symbolAt(graph *sourceintel.SymbolGraph, path string, source []byte, offset int) (sourceintel.ObjectKey, bool) {
	if graph == nil || !graph.MatchesSource(path, source) {
		return "", false
	}
	key, _, ok := graph.At(path, offset)
	return key, ok
}

// symbolDefinitionAt is symbolAt for go-to-definition: it prefers the USE at
// the cursor over a definition at the same span. The only ident that is both is
// an embedded struct field, where the use (the embedded type) is what F12
// should travel to; every other cursor has at most one of the two, so the
// preference is a no-op. References and hover keep symbolAt's tie-break.
func symbolDefinitionAt(graph *sourceintel.SymbolGraph, path string, source []byte, offset int) (sourceintel.ObjectKey, bool) {
	if graph == nil || !graph.MatchesSource(path, source) {
		return "", false
	}
	if key, _, ok := graph.UseAt(path, offset); ok {
		return key, true
	}
	key, _, ok := graph.At(path, offset)
	return key, ok
}
