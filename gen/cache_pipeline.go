package gen

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/gsxhq/gsx/internal/attrclass"
	"github.com/gsxhq/gsx/internal/codegen"
	"github.com/gsxhq/gsx/internal/diag"
	"github.com/gsxhq/gsx/internal/sourceview"
)

type moduleGenerateConfig struct {
	filterPkgs   []string
	aliases      []codegen.FilterAlias
	renderers    []codegen.RendererAlias
	classifier   *attrclass.Classifier
	useCache     bool
	cssMin       func(string) (string, error)
	jsMin        func(string) (string, error)
	jsonMin      func(string) (string, error)
	cssMinify    bool
	jsMinify     bool
	verbatimTags bool
	classMerger  *codegen.ClassMergerRef
	lint         diag.LintPolicy
	// configPath is the gsx.toml these knobs were resolved from ("" when none
	// or when the config is programmatic); see moduleGenerateConfig.inheritedFrom.
	configPath string
}

type cachePreparation struct {
	root         string
	dirs         []string
	cacheDir     string
	goContext    *codegen.GoCommandContext
	manifest     *sourceview.Manifest
	projection   *sourceview.CacheProjection
	genOpts      codegen.Options
	keyConfig    cacheKeyConfig
	cacheReady   bool
	bypassReason cacheReason
	bypassDetail string
}

type cacheClassification struct {
	keys        map[string]string
	hits        map[string]cacheEntry
	misses      []string
	uncacheable []string
	dirReports  []cacheDirReport
}

type cacheStoreCandidate struct {
	dir   string
	key   string
	entry cacheEntry
}

// prepareCache captures the semantic source and Go-command inputs exactly once,
// then derives the shared cache projection when persistent caching is safe.
func prepareCache(g moduleGroup, config moduleGenerateConfig) (prep cachePreparation, report moduleCacheReport, err error) {
	prepareStart := time.Now()
	defer func() {
		report.Durations.Prepare = time.Since(prepareStart)
	}()

	prep.root = g.root
	prep.dirs = append([]string(nil), g.dirs...)
	report.Root = g.root
	cacheAdmitted := false
	switch {
	case !config.useCache:
		prep.bypassReason = cacheReasonDisabledByOption
		prep.bypassDetail = "cache disabled by option"
		report.BypassReason = prep.bypassReason
		report.BypassDetail = prep.bypassDetail
	case g.modPath == "":
		prep.bypassReason = cacheReasonMissingModulePath
		prep.bypassDetail = "module path is empty"
		report.BypassReason = prep.bypassReason
		report.BypassDetail = prep.bypassDetail
	default:
		var cacheEnabled bool
		prep.cacheDir, cacheEnabled = cacheDir()
		if cacheEnabled {
			report.Enabled = true
			cacheAdmitted = true
		} else {
			prep.bypassReason = cacheReasonDisabledByOption
			prep.bypassDetail = "cache unavailable"
			report.BypassReason = prep.bypassReason
			report.BypassDetail = prep.bypassDetail
		}
	}

	prep.goContext = codegen.CaptureGoCommandContext(g.root)
	prep.manifest, err = sourceview.Build(sourceview.BuildOptions{
		ModuleRoot: g.root,
		ModulePath: g.modPath,
	})
	if err != nil {
		return prep, report, fmt.Errorf("gen: build source manifest: %w", err)
	}
	prep.genOpts = config.codegenOptions()
	prep.genOpts.ModulePath = g.modPath
	prep.genOpts.GoCommandContext = prep.goContext
	prep.genOpts.SourceManifest = prep.manifest

	if !cacheAdmitted {
		return prep, report, nil
	}

	buildContext, contextErr := prep.goContext.CacheFingerprint()
	if contextErr != nil {
		if errors.Is(contextErr, codegen.ErrUncacheableGoContext) {
			prep.bypassReason = cacheReasonGoContextUncacheable
			prep.bypassDetail = contextErr.Error()
			report.BypassReason = prep.bypassReason
			report.BypassDetail = prep.bypassDetail
			return prep, report, nil
		}
		return prep, report, fmt.Errorf("gen: fingerprint Go command context: %w", contextErr)
	}

	prep.keyConfig = cacheKeyConfig{
		buildContext:          buildContext,
		codegenIdentity:       codegenIdentity(),
		additionalSourceRoots: []string{"github.com/gsxhq/gsx"},
		filterPackages:        config.filterPkgs,
		aliases:               config.aliases,
		renderers:             config.renderers,
		classifierFingerprint: config.classifier.Fingerprint(),
		cssMinify:             config.cssMinify,
		jsMinify:              config.jsMinify,
		verbatimTags:          config.verbatimTags,
		classMerger:           config.classMerger,
		lint:                  config.lint.Fingerprint(),
	}
	graphRoots := []string{"github.com/gsxhq/gsx"}
	graphRoots = append(graphRoots, configuredPackagePaths(config.filterPkgs, config.aliases, config.renderers, config.classMerger)...)
	graph, graphOutcome, graphErr := loadGraphCached(prep, dedupSorted(graphRoots))
	report.Graph = graphOutcome
	if graphErr != nil {
		prep.bypassReason = cacheReasonGraphQueryFailed
		prep.bypassDetail = graphErr.Error()
		report.BypassReason = prep.bypassReason
		report.BypassDetail = prep.bypassDetail
		return prep, report, nil
	}
	prep.projection, err = sourceview.NewCacheProjection(prep.manifest, graph)
	if err != nil {
		prep.bypassReason = cacheReasonProjectionFailed
		prep.bypassDetail = err.Error()
		report.BypassReason = prep.bypassReason
		report.BypassDetail = prep.bypassDetail
		return prep, report, nil
	}
	prep.cacheReady = true
	return prep, report, nil
}

// beforeListGraph and afterListGraph, when set by a test, run just before and
// just after go list on a graph cache miss.
var beforeListGraph, afterListGraph func()

// graphQuery is one go list query the graph cache serves: the generate
// closure query (listGraph) or the Module's metadata query
// (codegen.ListMetadataGraph).
type graphQuery struct {
	// identity is hashed into the key, so two queries never share an entry.
	identity string
	list     func(*codegen.GoCommandContext, *sourceview.Manifest, []string) (sourceview.Graph, error)
	// underModuleRoot: the query runs with PWD at the module root, as
	// go/packages runs go list, so main-module paths are spelled under the
	// manifest's module root rather than under filepath.Dir(GOMOD), which go
	// env reports through resolved symlinks.
	underModuleRoot bool
}

// generateGraphQuery is the generate closure query. Its identity is empty,
// which keeps its keys those of the single-query cache.
var generateGraphQuery = graphQuery{list: listGraph}

// metadataGraphQuery is the Module's metadata-only query
// (codegen.MetadataGraphSource): run with -e, so it lists packages with
// errors, which are never stored (see storeListedGraph).
var metadataGraphQuery = graphQuery{
	identity:        codegen.MetadataGraphQueryIdentity(),
	list:            codegen.ListMetadataGraph,
	underModuleRoot: true,
}

// loadGraphCached returns the go list graph for prep's selected closure plus
// roots, reusing a stored graph whose witness matches the manifest. On a miss
// it runs go list and stores the result only when the witnessed files still
// match the manifest afterwards. Inputs the cache cannot key or witness fall
// through to a live go list. Errors are go list's (or the patterns'), as with
// loadGraphWithContext.
func loadGraphCached(prep cachePreparation, roots []string) (sourceview.Graph, graphCacheOutcome, error) {
	patterns, err := graphQueryPatterns(prep.manifest, prep.dirs, roots)
	if err != nil {
		// No graph query ran; the module reports graph-query-failed.
		return nil, graphCacheOutcome{}, err
	}
	return cachedGraph(prep.cacheDir, prep.goContext, prep.manifest, patterns, generateGraphQuery)
}

// metadataGraphSource returns the Module metadata graph source backed by the
// graph cache in cacheDir: a codegen.Module opened with it lists its
// metadata-only graph once per witnessed source state, and a session after a
// generate with the same configuration lists nothing.
func metadataGraphSource(cacheDir string) codegen.MetadataGraphSource {
	return func(context *codegen.GoCommandContext, manifest *sourceview.Manifest, patterns []string) (sourceview.Graph, bool, error) {
		graph, outcome, err := cachedGraph(cacheDir, context, manifest, patterns, metadataGraphQuery)
		return graph, outcome.Hit(), err
	}
}

// moduleMetadataGraphSource is metadataGraphSource for the persistent cache
// directory, or nil (codegen lists the graph uncached) when the cache is
// disabled.
func moduleMetadataGraphSource() codegen.MetadataGraphSource {
	dir, ok := cacheDir()
	if !ok {
		return nil
	}
	return metadataGraphSource(dir)
}

// cachedGraph is loadGraphCached for any query and explicit patterns.
func cachedGraph(cacheDirPath string, goContext *codegen.GoCommandContext, manifest *sourceview.Manifest, patterns []string, query graphQuery) (sourceview.Graph, graphCacheOutcome, error) {
	key, goModDir, err := graphCacheKey(cacheDirPath, goContext, manifest, patterns, query)
	if err != nil {
		graph, listErr := query.list(goContext, manifest, patterns)
		return graph, graphCacheOutcome{Reason: graphUncacheable, Detail: err.Error()}, listErr
	}
	graph, outcome := lookupGraph(cacheDirPath, key, manifest, goModDir)
	if outcome.Hit() {
		return graph, outcome, nil
	}
	// Content re-reads after go list cannot see an edit reverted while it
	// ran, so the witnessed paths' stat identities must also be unchanged.
	// The manifest holds no listing of the unwalked directories embed
	// patterns reach, so theirs are captured here and stored as go list
	// read them.
	unwalked := manifest.CaptureUnwalkedListings()
	statPaths := slices.Concat(manifest.GraphStatPaths(), unwalked.Paths())
	statsBefore, statErr := statSnapshot(statPaths)
	if beforeListGraph != nil {
		beforeListGraph()
	}
	graph, err = query.list(goContext, manifest, patterns)
	if err != nil {
		return nil, outcome, err
	}
	if afterListGraph != nil {
		afterListGraph()
	}
	// go list re-reads go.mod and go.sum: a graph listed after they changed
	// must not be stored under the key of their earlier bytes.
	if after, _, err := graphCacheKey(cacheDirPath, goContext, manifest, patterns, query); err != nil {
		return graph, graphCacheOutcome{Reason: graphUncacheable, Detail: err.Error()}, nil
	} else if after != key {
		return graph, graphCacheOutcome{Reason: graphStoreSkipped, Detail: "graph key inputs changed while go list ran"}, nil
	}
	if statErr != nil {
		return graph, graphCacheOutcome{Reason: graphStoreSkipped, Detail: "stat witnessed files: " + statErr.Error()}, nil
	}
	statsAfter, err := statSnapshot(statPaths)
	if err != nil {
		return graph, graphCacheOutcome{Reason: graphStoreSkipped, Detail: "stat witnessed files: " + err.Error()}, nil
	}
	if changed, ok := firstChanged(statPaths, statsBefore, statsAfter); ok {
		return graph, graphCacheOutcome{Reason: graphStoreSkipped, Detail: changed + " changed while go list ran"}, nil
	}
	if changed, ok := unwalked.FirstDifference(manifest.CaptureUnwalkedListings()); ok {
		return graph, graphCacheOutcome{Reason: graphStoreSkipped, Detail: "embedded directory " + changed + " changed while go list ran"}, nil
	}
	if stored := storeListedGraph(cacheDirPath, manifest, patterns, key, goModDir, graph, unwalked); stored.Reason != "" {
		outcome = stored
	} else {
		outcome.Stored = true
	}
	return graph, outcome, nil
}

// graphCacheKey returns the graph key for query over patterns and the
// directory that main-module paths are stored relative to: the root go list
// spells them from, filepath.Dir of this run's GOMOD or, for a query run
// under the module root, the manifest's module root.
func graphCacheKey(cacheDirPath string, goContext *codegen.GoCommandContext, manifest *sourceview.Manifest, patterns []string, query graphQuery) (string, string, error) {
	if cacheDirPath == "" {
		return "", "", errors.New("cache disabled")
	}
	goMod, err := goContext.GoMod()
	if err != nil {
		return "", "", err
	}
	fingerprint, err := goContext.CacheFingerprint()
	if err != nil {
		return "", "", err
	}
	key, err := graphKey(fingerprint, codegenIdentity(), query.identity, manifest, patterns)
	if err != nil {
		return "", "", err
	}
	if query.underModuleRoot {
		return key, manifest.ModuleRoot(), nil
	}
	return key, filepath.Dir(goMod), nil
}

// storeListedGraph stores a freshly listed graph under the manifest's witness,
// with unwalked embedded directories as captured before go list, when a
// re-read of the witnessed files still matches it. It returns the zero
// outcome when the graph was stored. A graph with package errors is not
// stored: an error can come from state no witness covers (a module missing
// from the module cache, a network failure).
func storeListedGraph(cacheDirPath string, manifest *sourceview.Manifest, patterns []string, key, goModDir string, graph sourceview.Graph, unwalked *sourceview.UnwalkedListings) graphCacheOutcome {
	uncacheable := func(err error) graphCacheOutcome {
		return graphCacheOutcome{Reason: graphUncacheable, Detail: err.Error()}
	}
	if graph.HasErrors() {
		return uncacheable(errors.New("graph lists package errors"))
	}
	input, err := witnessInputForGraph(graph, manifest)
	if err != nil {
		return uncacheable(err)
	}
	input.Tree = slices.Contains(patterns, "./...")
	digest, cgoSources, err := manifest.GraphWitnessFrom(input, unwalked)
	if errors.Is(err, sourceview.ErrListingNotCaptured) {
		// go list embedded from a directory the manifest's patterns did not
		// reach before it ran.
		return graphCacheOutcome{Reason: graphStoreSkipped, Detail: err.Error()}
	}
	if err != nil {
		return uncacheable(err)
	}
	if err := checkCgoSourcesExcluded(graph, manifest, cgoSources); err != nil {
		return uncacheable(err)
	}
	stored, err := relativizeGraph(graph, goModDir)
	if err != nil {
		return uncacheable(err)
	}
	disk, err := manifest.DiskGraphWitness(input)
	if err != nil {
		return uncacheable(err)
	}
	if disk != digest {
		return graphCacheOutcome{Reason: graphStoreSkipped, Detail: "witnessed files changed while go list ran"}
	}
	if err := storeGraph(cacheDirPath, key, graphVariant{Witness: input, Digest: digest, Graph: stored}); err != nil {
		return graphCacheOutcome{Reason: graphStoreFailed, Detail: err.Error()}
	}
	return graphCacheOutcome{}
}

// classifyCache makes independent per-directory cache decisions from the
// immutable preparation. It never restores or generates output.
func classifyCache(prep cachePreparation) cacheClassification {
	classification := cacheClassification{
		keys: make(map[string]string),
		hits: make(map[string]cacheEntry),
	}
	for _, dir := range prep.dirs {
		if !prep.cacheReady {
			classification.uncacheable = append(classification.uncacheable, dir)
			classification.dirReports = append(classification.dirReports, cacheDirReport{
				Dir:      dir,
				Decision: cacheDecisionUncacheable,
				Reason:   prep.bypassReason,
				Detail:   prep.bypassDetail,
			})
			continue
		}
		key, err := computeKey(dir, prep.projection, prep.keyConfig)
		if err != nil {
			classification.uncacheable = append(classification.uncacheable, dir)
			classification.dirReports = append(classification.dirReports, cacheDirReport{
				Dir:      dir,
				Decision: cacheDecisionUncacheable,
				Reason:   cacheReasonKeyFailed,
				Detail:   err.Error(),
			})
			continue
		}
		classification.keys[dir] = key
		cached, status, lookupErr := storeGet(prep.cacheDir, key)
		if status == cacheLookupHit {
			classification.hits[dir] = cached
			classification.dirReports = append(classification.dirReports, cacheDirReport{
				Dir:      dir,
				Decision: cacheDecisionHit,
				Reason:   cacheReasonEntryHit,
			})
			continue
		}
		var reason cacheReason
		var detail string
		switch status {
		case cacheLookupMissing:
			reason = cacheReasonEntryMissing
		case cacheLookupCorrupt:
			reason = cacheReasonEntryCorrupt
		case cacheLookupUnreadable:
			reason = cacheReasonEntryReadFailed
			detail = lookupErr.Error()
		default:
			panic(fmt.Sprintf("gen: unknown cache lookup status %d", status))
		}
		classification.misses = append(classification.misses, dir)
		classification.dirReports = append(classification.dirReports, cacheDirReport{
			Dir:      dir,
			Decision: cacheDecisionMiss,
			Reason:   reason,
			Detail:   detail,
		})
	}
	classification.misses = dedupSorted(classification.misses)
	classification.uncacheable = dedupSorted(classification.uncacheable)
	return classification
}

func (classification cacheClassification) generationDirs() []string {
	dirs := append([]string(nil), classification.misses...)
	dirs = append(dirs, classification.uncacheable...)
	return dedupSorted(dirs)
}

// commitCache establishes the final semantic boundary before consuming any
// classified hit or publishing generated output.
func commitCache(prep cachePreparation, classification cacheClassification, report *moduleCacheReport, result *Result) {
	if err := prep.goContext.ValidateCurrent(); err != nil {
		result.Errs = append(result.Errs, fmt.Errorf("gen: validate Go command context before cache commit: %w", err))
		return
	}

	restoreStart := time.Now()
	hits, restoreErr := restoreCacheHits(prep, classification)
	for _, dir := range prep.dirs {
		hit, ok := hits[dir]
		if !ok {
			continue
		}
		result.Diags = append(result.Diags, hit.diags...)
		result.Written = append(result.Written, hit.written...)
		result.UpToDate += hit.upToDate
	}
	report.Durations.Restore = time.Since(restoreStart)
	if failure := (*restoreFailure)(nil); errors.As(restoreErr, &failure) {
		result.Errs = append(result.Errs, failure.err)
		return
	}

	generationDirs := classification.generationDirs()
	if len(generationDirs) == 0 {
		return
	}
	report.SemanticGeneration = true
	generateStart := time.Now()
	generated, err := codegen.GenerateDirs(prep.root, generationDirs, prep.genOpts, nil)
	report.Durations.Generate = time.Since(generateStart)
	if err != nil {
		result.Errs = append(result.Errs, err)
		return
	}
	candidates := writeGeneratedOutputs(prep.root, generationDirs, generated, classification, result)
	storeGeneratedOutputs(prep.cacheDir, candidates, report)
}

// restoredDir is one cache hit as restored to disk: the paths written, the
// outputs already current, and the cached warnings under prep's root.
type restoredDir struct {
	written  []string
	upToDate int
	diags    []diag.Diagnostic
}

// restoreFailure is the restore error of one hit dir, with the paths restore
// wrote there before failing.
type restoreFailure struct {
	dir     string
	written []string
	err     error
}

func (f *restoreFailure) Error() string { return f.err.Error() }
func (f *restoreFailure) Unwrap() error { return f.err }

// restoreCacheHits writes every classified hit's cached output to disk, in
// prep.dirs order, skipping bytes that are already current. It stops at the
// first restore error and returns the hits restored before it alongside the
// failure, a *restoreFailure; the failing dir is not among them. It reads no
// Module state.
func restoreCacheHits(prep cachePreparation, classification cacheClassification) (hits map[string]restoredDir, err error) {
	hits = make(map[string]restoredDir, len(classification.hits))
	for _, dir := range prep.dirs {
		entry, ok := classification.hits[dir]
		if !ok {
			continue
		}
		written, upToDate, rerr := restore(dir, entry.files)
		if rerr != nil {
			return hits, &restoreFailure{dir: dir, written: written, err: rerr}
		}
		hits[dir] = restoredDir{written: written, upToDate: upToDate, diags: absWarnings(prep.root, entry.warnings)}
	}
	return hits, nil
}

// writeGeneratedOutputs completes the entire generated-output write phase and
// returns the successful cacheable misses that become eligible for the later
// store phase. It deliberately has no cache-directory or store access.
func writeGeneratedOutputs(root string, generationDirs []string, generated map[string]codegen.DirResult, classification cacheClassification, result *Result) []cacheStoreCandidate {
	cacheableMisses := make(map[string]bool, len(classification.misses))
	for _, dir := range classification.misses {
		cacheableMisses[dir] = true
	}
	var candidates []cacheStoreCandidate
	for _, dir := range generationDirs {
		dirResult, ok := generated[dir]
		if !ok {
			continue
		}
		result.Diags = append(result.Diags, dirResult.Diags...)
		output := writeDirOutcome(dir, dirResult, result)
		if output == nil || !cacheableMisses[dir] {
			continue
		}
		key, ok := classification.keys[dir]
		if !ok {
			continue
		}
		warnings, ok := relWarnings(root, dirResult.Diags)
		if !ok {
			continue
		}
		candidates = append(candidates, cacheStoreCandidate{dir: dir, key: key, entry: cacheEntry{files: output, warnings: warnings}})
	}
	return candidates
}

func storeGeneratedOutputs(cacheDir string, candidates []cacheStoreCandidate, report *moduleCacheReport) {
	for _, candidate := range candidates {
		if err := storePut(cacheDir, candidate.key, candidate.entry); err != nil {
			report.StoreFailures = append(report.StoreFailures, cacheDirReport{
				Dir:    candidate.dir,
				Reason: cacheReasonStoreWriteFailed,
				Detail: err.Error(),
			})
		}
	}
}
