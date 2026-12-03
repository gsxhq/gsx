package codegen

import (
	"crypto/sha256"
	"fmt"
	goast "go/ast"
	goparser "go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	gsxast "github.com/gsxhq/gsx/ast"
	"github.com/gsxhq/gsx/internal/diag"
	"github.com/gsxhq/gsx/internal/sourceintel"
	"github.com/gsxhq/gsx/internal/sourceview"
)

type componentTargetPackageResult struct {
	pkg             *types.Package
	info            *types.Info
	files           []*goast.File
	facts           map[callSiteID]componentTargetFact
	expressionFacts map[gsxast.Node]expressionFact
	diagnostics     []diag.Diagnostic
	// missingImports are the undefined qualifiers used as the package half of a
	// component tag, per .gsx path — see missingFromTargetMarkers for why the
	// shipping skeleton cannot report them. Published even when diagnostics
	// reject the package, since an unresolved qualifier is BOTH the rejection's
	// cause and the fact the add-import code action needs.
	missingImports map[string][]MissingImport
}

type componentTargetExpressionHarvest struct {
	parsed          *goast.File
	source          *gsxast.File
	embeddedMarkups [][]gsxast.Markup
}

func pairedTargetOutputs(gsxFiles map[string]*gsxast.File) map[string]bool {
	paired := make(map[string]bool, len(gsxFiles))
	for path := range gsxFiles {
		output, ok := sourceview.PairedGeneratedOutputPath(path)
		if ok {
			paired[output] = true
		}
	}
	return paired
}

// companionGoFile pairs one retained hand-written Go syntax tree with the
// logical module path the Go command reported for it (the compiledGoFiles
// entry). The path is what the source-map/index surface keys spans by, so it
// must travel with the AST — a token.File name is the physical path.
type companionGoFile struct {
	path string
	file *goast.File
	// tokenName and hash are the retained parse-time provenance of file: the
	// name the parser stamped on its token.File and the SHA-256 of the bytes it
	// was parsed from. They let a consumer that publishes authored byte spans
	// against this AST prove exactly which bytes it was built from.
	tokenName string
	hash      [sha256.Size]byte
}

// identityMappedCompanionFile maps one retained hand-written Go sibling onto
// itself (sourceintel.IdentitySourceMap) for a symbol index: the authored bytes
// ARE the parsed bytes, so every AST offset is an authored offset. Publishing
// that mapping is sound only when THREE things hold, all checked exactly here:
//
//  1. the bytes currently backing the path hash to the SHA-256 the retained
//     syntax was parsed from (parsedSourceHashes records it at ParseFile time,
//     so this compares against the parser's own input, not against a second
//     read of the file);
//  2. that AST's token.Pos still resolves to the token.File the parser stamped,
//     so an fset rebuild cannot silently repoint the positions into another
//     file's range;
//  3. that token.File's size equals the byte length, so every offset the index
//     derives lies inside the source it is keyed by.
//
// A file failing any of them is reported as not mappable (ok=false, counted in
// companionIndexSkips) and must be left out of the index entirely, rather than
// publishing spans against bytes it was not built from — the same fail-closed
// rule SourceVersion.Matches enforces for .gsx. The returned SourceVersion is
// the currentSource bytes, so it is exactly those bytes that had to hash equal.
func (m *Module) identityMappedCompanionFile(source companionGoFile, fset *token.FileSet) (sourceintel.MappedFile, bool, error) {
	src, known := m.currentSource(source.path)
	tokenFile := fset.File(source.file.Pos())
	hash := sha256.Sum256(src)
	if !known || tokenFile == nil ||
		hash != source.hash ||
		filepath.Clean(tokenFile.Name()) != source.tokenName ||
		tokenFile.Size() != len(src) {
		m.mu.Lock()
		m.companionIndexSkips++
		m.mu.Unlock()
		return sourceintel.MappedFile{}, false, nil
	}
	sourceMap, err := sourceintel.IdentitySourceMap(source.path, len(src))
	if err != nil {
		return sourceintel.MappedFile{}, false, err
	}
	return sourceintel.MappedFile{
		AST:       source.file,
		TokenFile: tokenFile,
		SourceMap: sourceMap,
		SourceVersion: sourceintel.SourceVersion{
			Size:   len(src),
			SHA256: hash,
		},
	}, true, nil
}

// parseTargetCompanionGoFiles loads the active hand-written Go surface while
// excluding exactly the generated output paired with each authoritative GSX
// file. Other .x.go files remain ordinary source; broad extension filtering
// would hide legitimate hand-written or orphan declarations.
func (m *Module) parseTargetCompanionGoFiles(dir string, gsxFiles map[string]*gsxast.File) ([]*goast.File, []string, error) {
	sources, imports, err := m.companionGoSources(dir, gsxFiles)
	if err != nil {
		return nil, nil, err
	}
	if len(sources) == 0 {
		return nil, imports, nil
	}
	files := make([]*goast.File, 0, len(sources))
	for _, source := range sources {
		files = append(files, source.file)
	}
	return files, imports, nil
}

// companionGoSources is parseTargetCompanionGoFiles' path-carrying form: the
// per-package symbol index maps each hand-written sibling onto itself
// (sourceintel.IdentitySourceMap), which needs the logical path alongside the
// syntax.
func (m *Module) companionGoSources(dir string, gsxFiles map[string]*gsxast.File) ([]companionGoFile, []string, error) {
	if m.opts.SourceOnly {
		return nil, nil, nil
	}
	paired := pairedTargetOutputs(gsxFiles)
	packageInfo, found, ready := m.targetSourcePackage(dir)
	if !ready && m.opts.Bundle == nil {
		// Normal mode has one authoritative Go-command source inventory. Ensure it
		// exists before answering instead of falling back to a build-oblivious disk
		// scan when a semantic caller reaches companion facts before another cold
		// load happened to run.
		if _, err := m.externalImporter(); err != nil {
			return nil, nil, err
		}
		packageInfo, found, ready = m.targetSourcePackage(dir)
	}
	if !ready {
		entries, err := os.ReadDir(dir)
		if err != nil {
			// Bundle callers may supply the entire package as in-memory GSX into a
			// virtual directory. A directory that does not exist cannot contain a
			// handwritten Go companion; the parsed override set is therefore the
			// complete source surface for this package.
			if os.IsNotExist(err) && len(gsxFiles) != 0 {
				return nil, nil, nil
			}
			return nil, nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(filepath.Clean(dir), entry.Name())
			if !paired[path] {
				return nil, nil, fmt.Errorf("codegen: exact component target discovery requires the normal module resolver to select active companion Go files in %s", dir)
			}
		}
		return nil, nil, nil
	}
	if !found {
		return nil, nil, nil
	}
	syntax := packageInfo.syntax.parsed()
	if len(syntax.metadataErrors) != 0 {
		messages := make([]string, 0, len(syntax.metadataErrors))
		for _, loadErr := range syntax.metadataErrors {
			messages = append(messages, loadErr.Error())
		}
		return nil, nil, fmt.Errorf("codegen: cannot determine active companion Go files in %s: %s", dir, strings.Join(messages, "; "))
	}
	if len(syntax.invariantErrors) != 0 {
		return nil, nil, fmt.Errorf("codegen: incomplete active companion syntax inventory in %s: %s", dir, strings.Join(syntax.invariantErrors, "; "))
	}
	var files []companionGoFile
	var imports []string
	for _, path := range packageInfo.compiledGoFiles {
		if paired[path] {
			continue
		}
		retained := syntax.syntaxByFile[path]
		file := retained.file
		if file == nil {
			return nil, nil, fmt.Errorf("codegen: active companion syntax missing for %s", path)
		}
		files = append(files, companionGoFile{path: path, file: file, tokenName: retained.tokenName, hash: retained.hash})
		for _, spec := range file.Imports {
			if path, err := strconv.Unquote(spec.Path.Value); err == nil {
				imports = append(imports, path)
			}
		}
	}
	return files, imports, nil
}

func discoverComponentTargets(
	module *Module,
	dir, pkgPath, pkgName string,
	gsxFiles map[string]*gsxast.File,
	gsxSources map[string][]byte,
	plan componentTargetPlan,
	callSites *callSiteRegistry,
	table funcTables,
	fset *token.FileSet,
	bag *diag.Bag,
	importer types.Importer,
	typeEnvironment typeCheckEnvironment,
) (componentTargetPackageResult, []types.Error, error) {
	if bag.HasErrors() {
		return componentTargetPackageResult{diagnostics: bag.Sorted()}, nil, nil
	}
	markers, err := newComponentTargetMarkerRegistry(callSites)
	if err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	paths := make([]string, 0, len(gsxFiles))
	for path := range gsxFiles {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var goFiles []*goast.File
	var importPaths []string
	var expressionHarvests []componentTargetExpressionHarvest
	for _, path := range paths {
		markerStart := len(markers.ordered)
		skeleton, err := buildComponentTargetSkeleton(
			gsxFiles[path], table, fset, bag, markers, plan, skeletonTargetDiscovery,
		)
		if err != nil {
			return componentTargetPackageResult{}, nil, err
		}
		for _, spec := range skeleton.imports {
			importPaths = append(importPaths, spec.path)
		}
		base := strings.TrimSuffix(filepath.Base(path), ".gsx")
		skeletonPath := filepath.Join(dir, base+".target.x.go")
		parsed, err := goparser.ParseFile(fset, skeletonPath, skeleton.source, goparser.SkipObjectResolution)
		if err != nil {
			return componentTargetPackageResult{}, nil, skeletonParseError(err)
		}
		if err := bindComponentTargetMarkers(parsed, markerStart, fset, markers); err != nil {
			return componentTargetPackageResult{}, nil, err
		}
		goFiles = append(goFiles, parsed)
		expressionHarvests = append(expressionHarvests, componentTargetExpressionHarvest{
			parsed:          parsed,
			source:          gsxFiles[path],
			embeddedMarkups: skeleton.embeddedMarkups,
		})
	}
	if bag.HasErrors() {
		return componentTargetPackageResult{diagnostics: bag.Sorted()}, nil, nil
	}
	if err := markers.validateComplete(); err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	preludePath := filepath.Join(dir, "_gsxtarget_shared.x.go")
	prelude, err := goparser.ParseFile(fset, preludePath, analysisPreludeSource(pkgName), goparser.SkipObjectResolution)
	if err != nil {
		return componentTargetPackageResult{}, nil, skeletonParseError(err)
	}
	goFiles = append(goFiles, prelude)
	companions, companionImports, err := module.parseTargetCompanionGoFiles(dir, gsxFiles)
	if err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	goFiles = append(goFiles, companions...)
	importPaths = append(importPaths, companionImports...)
	if err := module.rejectExternalBackedgeImports(goFiles); err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	// Publish the complete direct path surface before recursive type-checking.
	// These path-only edges are invalidation provenance, not semantic package
	// facts: they must survive an imported declaration failure while packages,
	// target facts, and type objects remain unpublished.
	module.recordTargetImports(dir, importPaths)

	module.work.declarationChecks.Add(1)
	pkg, info, typeErrs := checkComponentTargetPackage(pkgPath, pkgName, goFiles, fset, importer, componentTargetCheckConfig{typeEnvironment: typeEnvironment})
	// Computed from the markers and the info this check just produced, BEFORE
	// any rejection path can discard them: an unimported component package is
	// exactly the case that rejects the site, so waiting until after would mean
	// only ever reporting the qualifiers that did not need reporting.
	missingImports := missingFromTargetMarkers(markers, fset, info)
	facts, unrelated, err := harvestComponentTargetFacts(goFiles, fset, info, typeErrs, markers)
	if err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	rootProvenance, err := componentTargetDeclarationProvenances(gsxFiles, gsxSources, fset, plan)
	if err != nil {
		return componentTargetPackageResult{}, nil, err
	}
	for site, fact := range facts {
		identity := fact.origin
		if identity == nil {
			identity = fact.object
		}
		key := componentCallTargetKey(identity)
		switch {
		case identity == nil || identity.Pkg() == nil || key == "":
		case identity.Pkg().Path() == pkgPath:
			fact.declaration = cloneComponentTargetDeclarationProvenance(rootProvenance[key])
		default:
			fact.declaration = module.componentTargetDeclarationProvenance(identity.Pkg().Path(), key)
		}
		facts[site] = fact
	}
	expressionFacts := make(map[gsxast.Node]expressionFact)
	for _, harvest := range expressionHarvests {
		maps.Copy(expressionFacts, harvestComponentTargetExpressionFacts(
			harvest.parsed, harvest.source, pkg, info, fset,
			harvest.embeddedMarkups, plan, callSites,
		))
	}
	return componentTargetPackageResult{
		pkg:             pkg,
		info:            info,
		files:           goFiles,
		facts:           facts,
		expressionFacts: expressionFacts,
		diagnostics:     bag.Sorted(),
		missingImports:  missingImports,
	}, unrelated, nil
}

func (m *Module) componentTargetDeclarationProvenance(packagePath, key string) componentTargetDeclarationProvenance {
	return cloneComponentTargetDeclarationProvenance(m.componentTargetPackageProvenance(packagePath)[key])
}

func (m *Module) componentTargetPackageProvenance(packagePath string) map[string]componentTargetDeclarationProvenance {
	dir, ok := m.sourcePackageDir(packagePath)
	if !ok {
		return nil
	}
	m.mu.Lock()
	cached := m.targetDeclProvenance[dir]
	provenance := make(map[string]componentTargetDeclarationProvenance, len(cached))
	for key, declaration := range cached {
		provenance[key] = cloneComponentTargetDeclarationProvenance(declaration)
	}
	m.mu.Unlock()
	return provenance
}

// harvestComponentTargetExpressionFacts resolves authored component-call
// operands from the exact discovery skeleton that was type-checked to resolve
// their targets. The skeleton's probe registry and embedded-markup index are
// part of that artifact: rebuilding either after checking could associate a
// source node with a different expression AST.
func harvestComponentTargetExpressionFacts(
	parsed *goast.File,
	source *gsxast.File,
	pkg *types.Package,
	info *types.Info,
	fset *token.FileSet,
	embeddedMarkups [][]gsxast.Markup,
	plan componentTargetPlan,
	candidates *callSiteRegistry,
) map[gsxast.Node]expressionFact {
	resolved := make(map[gsxast.Node]types.Type)
	expressions := make(map[gsxast.Node]goast.Expr)
	var components []*gsxast.Component
	for _, declaration := range source.Decls {
		if component, ok := declaration.(*gsxast.Component); ok {
			components = append(components, component)
		}
	}
	harvest(parsed, components, info, resolved, expressions, &plan, candidates)
	harvestEmbeddedElements(parsed, embeddedMarkups, info, resolved, expressions, candidates)

	facts := make(map[gsxast.Node]expressionFact, len(expressions))
	for node, expr := range expressions {
		// The variadic _gsxuse/_gsxuseq probe gives the package checker enough
		// context to validate every shape, including tuples, but assigning an
		// untyped constant to its `any` element type defaults that constant. Recheck
		// the SAME AST node at the SAME lexical position without an assignment/call
		// context. CheckExpr neither reconstructs nor reparses source, and therefore
		// recovers the authored TypeAndValue while resolving locals against the
		// already-checked package's scope tree.
		//
		// A nested construct's probe body is not part of this operand: the
		// package check owns its diagnostics, including the omitted inference
		// error of an inferred generic target in a nested element, and the
		// operand's type depends only on the probe's signature. So the recheck
		// sees each probe body as just its final return.
		checked := withOpaqueEmbeddedProbes(expr)
		exactInfo := &types.Info{Types: make(map[goast.Expr]types.TypeAndValue)}
		if err := types.CheckExpr(fset, pkg, expr.Pos(), checked, exactInfo); err != nil {
			// The package check already owns expression diagnostics. An invalid
			// expression has no authoritative standalone operand fact to publish.
			continue
		}
		tv, ok := exactInfo.Types[checked]
		if !ok {
			continue
		}
		fact := expressionFact{
			tv:                  tv,
			isNil:               tv.IsNil(),
			hasOrderedOperation: expressionHasOrderedOperation(expr),
		}
		fact.tuple, _ = tv.Type.(*types.Tuple)
		facts[node] = fact
	}
	return facts
}

// withOpaqueEmbeddedProbes returns expr with the body of every nested
// literal or element probe (the `_gsxelem(N)`-tagged IIFEs, see
// isEmbeddedElemProbeFuncLit) reduced to its final return statement, which
// reads nothing the body declares (`return nil`, or the literal's constant
// seed). The nodes on the path to a reduced body are shallow copies; expr
// itself is never mutated, and is returned as is when it holds no probe.
func withOpaqueEmbeddedProbes(expr goast.Expr) goast.Expr {
	out, _ := reduceEmbeddedProbeBodies(reflect.ValueOf(expr))
	return out.Interface().(goast.Expr)
}

var goastNodeType = reflect.TypeFor[goast.Node]()

// reduceEmbeddedProbeBodies rewrites v (a go/ast node value: an interface or a
// pointer to a node struct) and reports whether anything below it changed.
func reduceEmbeddedProbeBodies(v reflect.Value) (reflect.Value, bool) {
	if !v.IsValid() || v.IsNil() {
		return v, false
	}
	if fl, ok := reflect.TypeAssert[*goast.FuncLit](v); ok && isEmbeddedElemProbeFuncLit(fl) {
		opaque := *fl
		body := *fl.Body
		body.List = body.List[len(body.List)-1:]
		opaque.Body = &body
		return reflect.ValueOf(&opaque), true
	}
	ptr := v
	if v.Kind() == reflect.Interface {
		ptr = v.Elem()
	}
	if ptr.Kind() != reflect.Pointer || ptr.Elem().Kind() != reflect.Struct {
		return v, false
	}
	var copied reflect.Value
	elem := ptr.Elem()
	for i := range elem.NumField() {
		field := elem.Field(i)
		if !field.CanInterface() {
			continue
		}
		switch {
		case (field.Kind() == reflect.Interface || field.Kind() == reflect.Pointer) && field.Type().Implements(goastNodeType):
			next, changed := reduceEmbeddedProbeBodies(field)
			if !changed {
				continue
			}
			if !copied.IsValid() {
				copied = reflect.New(elem.Type())
				copied.Elem().Set(elem)
			}
			copied.Elem().Field(i).Set(next)
		case field.Kind() == reflect.Slice && field.Type().Elem().Implements(goastNodeType):
			var list reflect.Value
			for j := range field.Len() {
				next, changed := reduceEmbeddedProbeBodies(field.Index(j))
				if !changed {
					continue
				}
				if !list.IsValid() {
					list = reflect.MakeSlice(field.Type(), field.Len(), field.Len())
					reflect.Copy(list, field)
				}
				list.Index(j).Set(next)
			}
			if !list.IsValid() {
				continue
			}
			if !copied.IsValid() {
				copied = reflect.New(elem.Type())
				copied.Elem().Set(elem)
			}
			copied.Elem().Field(i).Set(list)
		}
	}
	if !copied.IsValid() {
		return v, false
	}
	return copied, true
}
