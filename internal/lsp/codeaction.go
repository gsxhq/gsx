package lsp

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/gsxhq/gsx/internal/gsxfmt"
	"github.com/gsxhq/gsx/internal/wsfix"
	"github.com/gsxhq/gsx/internal/wsnorm"
)

// handleCodeAction answers textDocument/codeAction for a .gsx document. Two
// kinds are offered:
//
//   - source.organizeImports: removes unused imports and reorders (merge/dedup/
//     group/sort), ALWAYS, regardless of the configured [formatter] imports mode
//     — that is the point of the action, mirroring gopls (textDocument/formatting
//     may be plain gofmt while source.organizeImports still organizes). It also
//     adds a missing qualifier, but ONLY when Analyzer.ResolveImport reports
//     EXACTLY ONE candidate: this action is meant for format-on-save, so an
//     ambiguous name is left alone rather than guessed — a wrong import written
//     unattended is unrecoverable.
//   - quickfix: one action per distinct candidate import path across every
//     unresolved qualifier in the file (e.g. "Add import: crypto/rand",
//     "Add import: math/rand"), so the user picks when organizeImports could
//     not. Two qualifiers whose candidate sets overlap (e.g. rand.Int and
//     rand.Reader both offering crypto/rand) still yield only one action per
//     path — the loop dedupes request-wide, not per qualifier.
//
// Both edits are a single whole-document TextEdit: gsx has no partial
// formatter, so its canonical form is produced by a whole-document parse →
// print. Applying either action therefore also canonicalizes the rest of the
// document — a deliberate deviation from gopls's import-region-only edits.
//
// An empty result (no actions of a kind) is returned when the document is not
// .gsx, when context.only excludes the kind, when the buffer does not parse
// (mid-edit), or when the resulting document already equals the buffer — so an
// on-save action is a true no-op rather than a redundant edit.
func (s *snapshot) handleCodeAction(f frame) error {
	var p codeActionParams
	if err := json.Unmarshal(f.Params, &p); err != nil {
		return s.reply(f.ID, []CodeAction{})
	}
	if !s.diskViewValid {
		return s.reply(f.ID, []CodeAction{})
	}
	uri := p.TextDocument.URI
	path := uriToPath(uri)
	if !strings.HasSuffix(path, ".gsx") {
		return s.reply(f.ID, []CodeAction{}) // gopls owns .go
	}
	text, ok := s.docs.text(uri)
	if !ok {
		return s.reply(f.ID, []CodeAction{})
	}
	dir := filepath.Dir(path)
	var unused []gsxfmt.ImportRef
	if pkg := s.pkgs[dir]; pkg != nil {
		unused = pkg.UnusedImports[path] // nil when analysis is unavailable
	}
	missing := s.missingImportsFor(dir, path)
	// FormatSettings (gsx.toml [formatter] > .editorconfig > built-in) supplies the
	// layout budget for every edit this handler produces.
	fs := s.analyzer.FormatSettings(path)

	var actions []CodeAction
	if wantsKind(p.Context.Only, organizeImportsKind) {
		organized, err := gsxfmt.FormatWith(path, []byte(text), gsxfmt.FormatOptions{
			Unused:   unused,
			Add:      s.addsForOrganize(dir, missing),
			Width:    fs.Width,
			TabWidth: fs.TabWidth,
			Reorder:  true, // always: this action IS goimports
		})
		if err == nil && string(organized) != text {
			actions = append(actions, CodeAction{
				Title: "Organize Imports",
				Kind:  organizeImportsKind,
				Edit:  &WorkspaceEdit{Changes: map[string][]TextEdit{uri: {{Range: Range{Start: Position{Line: 0, Character: 0}, End: endPosition(text, s.enc)}, NewText: string(organized)}}}},
			})
		}
		// err != nil: unparseable mid-edit buffer, offer nothing.
		// organized == text: already organized, a true no-op.
	}
	if wantsKind(p.Context.Only, quickFixKind) {
		seen := map[string]bool{}
		for _, mi := range missing {
			for _, cand := range s.analyzer.ResolveImport(dir, mi.Name, mi.Symbol) {
				if seen[cand] {
					continue // same path already offered for an earlier missing qualifier
				}
				seen[cand] = true
				edited, err := gsxfmt.FormatWith(path, []byte(text), gsxfmt.FormatOptions{
					Unused: unused,
					// HARD CONTRACT: never pass a Name (alias) here. astutil.AddNamedImport
					// binds Name as the local identifier; if it happened to already be bound
					// to a different path, it would emit invalid Go (two imports aliased to
					// the same short name). A bare ImportRef{Path: cand} always binds the
					// import's own package name.
					Add:      []gsxfmt.ImportRef{{Path: cand}},
					Width:    fs.Width,
					TabWidth: fs.TabWidth,
					Reorder:  true,
				})
				if err != nil || string(edited) == text {
					continue // unparseable mid-edit, or this candidate changed nothing
				}
				actions = append(actions, CodeAction{
					Title: "Add import: " + cand,
					Kind:  quickFixKind,
					Edit:  &WorkspaceEdit{Changes: map[string][]TextEdit{uri: {{Range: Range{Start: Position{Line: 0, Character: 0}, End: endPosition(text, s.enc)}, NewText: string(edited)}}}},
				})
			}
		}
	}
	if wantsKind(p.Context.Only, quickFixKind) {
		actions = append(actions, whitespaceFixes(uri, path, text, p.Range, s.enc)...)
	}
	if actions == nil {
		actions = []CodeAction{}
	}
	return s.reply(f.ID, actions)
}

// whitespaceFixes offers one quick fix per punctuation-space or
// redundant-space-literal finding in the current buffer that overlaps rng. The
// findings are recomputed from the buffer itself (they are syntactic), so a
// fix always matches the text it edits; an unparseable buffer offers none.
func whitespaceFixes(uri, path, text string, rng Range, enc encoding) []CodeAction {
	findings, file, err := wsfix.Findings(path, []byte(text))
	if err != nil {
		return nil
	}
	var actions []CodeAction
	for _, f := range findings {
		start := positionForByteOffset(text, file.Offset(f.Pos), enc)
		end := positionForByteOffset(text, file.Offset(f.End), enc)
		if positionLess(rng.End, start) || positionLess(end, rng.Start) {
			continue
		}
		edits := make([]TextEdit, 0, len(f.Edits))
		for _, e := range f.Edits {
			edits = append(edits, TextEdit{
				Range:   Range{Start: positionForByteOffset(text, file.Offset(e.Pos), enc), End: positionForByteOffset(text, file.Offset(e.End), enc)},
				NewText: e.New,
			})
		}
		title := "Remove space to keep punctuation attached"
		if f.Kind == wsnorm.RedundantSpaceLiteral {
			title = "Remove space (the string supplies it)"
		}
		actions = append(actions, CodeAction{
			Title: title,
			Kind:  quickFixKind,
			Edit:  &WorkspaceEdit{Changes: map[string][]TextEdit{uri: edits}},
		})
	}
	return actions
}

// positionLess reports whether a sorts strictly before b.
func positionLess(a, b Position) bool {
	return a.Line < b.Line || (a.Line == b.Line && a.Character < b.Character)
}

// missingImportsFor returns the file's unresolved qualifiers, or nil when
// analysis is unavailable for dir or reports none for path.
func (s *snapshot) missingImportsFor(dir, path string) []MissingImport {
	pkg := s.pkgs[dir]
	if pkg == nil {
		return nil
	}
	return pkg.MissingImports[path]
}

// addsForOrganize resolves each missing qualifier and keeps only those with
// EXACTLY ONE candidate.
//
// organizeImports runs non-interactively (format-on-save). An ambiguous name has
// no safe answer without asking the user, and a wrong import written on save is
// unrecoverable — so ambiguity is left to the quickfix, which offers one action
// per candidate. Never guess here.
func (s *snapshot) addsForOrganize(dir string, missing []MissingImport) []gsxfmt.ImportRef {
	seen := map[string]bool{}
	var adds []gsxfmt.ImportRef
	for _, mi := range missing {
		cands := s.analyzer.ResolveImport(dir, mi.Name, mi.Symbol)
		if len(cands) != 1 || seen[cands[0]] {
			continue
		}
		seen[cands[0]] = true
		// HARD CONTRACT: Name is deliberately left unset (never an alias). See the
		// quickfix branch above for why an aliased ImportRef is unsafe here.
		adds = append(adds, gsxfmt.ImportRef{Path: cands[0]})
	}
	return adds
}

// wantsKind reports whether a client asking for the kinds in `only` wants `kind`.
// An empty `only` means "any kind". LSP kinds are dot-separated hierarchies, so a
// requested "source" matches "source.organizeImports".
func wantsKind(only []string, kind string) bool {
	if len(only) == 0 {
		return true
	}
	for _, k := range only {
		if k == kind || strings.HasPrefix(kind, k+".") {
			return true
		}
	}
	return false
}
