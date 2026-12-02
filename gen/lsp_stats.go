package gen

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gsxhq/gsx/internal/codegen"
	"github.com/gsxhq/gsx/internal/lsp"
	"github.com/gsxhq/gsx/internal/sourceview"
)

// gsxDirWalks counts discoverDirs' whole-tree walks for .gsx directories. The
// language server runs one per module-wide query (references, rename,
// workspace symbols); gsx/stats reports it as GSXDirWalks.
var gsxDirWalks atomic.Int64

// Stats implements lsp.StatsProvider: the process-wide codegen counters, the
// whole-module walk counters, and what the warm Modules retain right now.
// Names ending in "Retained" are gauges and PackagesInvalidatedMax is a
// high-water mark; the rest are monotonic counters.
func (a lspAnalyzer) Stats() map[string]int64 {
	c := codegen.Counters()
	out := map[string]int64{
		"ProjectLoadCalls":             c.ProjectLoadCalls,
		"SharedWorldLoads":             c.SharedWorldLoads,
		"SharedWorldHits":              c.SharedWorldHits,
		"SharedWorldCoverageFallbacks": c.SharedWorldCoverageFallbacks,
		"GSXPackagesAnalyzed":          c.GSXPackagesAnalyzed,
		"GoPackagesChecked":            c.GoPackagesChecked,
		"DeclarationPackagesChecked":   c.DeclarationPackagesChecked,
		"Invalidations":                c.Invalidations,
		"PackagesInvalidated":          c.PackagesInvalidated,
		"PackagesInvalidatedMax":       c.MaxPackagesInvalidated,
		"EphemeralLockDeclines":        c.EphemeralLockDeclines,
		"ManifestWalks":                sourceview.ManifestWalks(),
		"GSXDirWalks":                  gsxDirWalks.Load(),
	}
	out["ModuleWalks"] = out["ManifestWalks"] + out["GSXDirWalks"]
	_, modules := a.mods.snapshot()
	var retained codegen.RetainedCounts
	for _, m := range modules {
		r := m.Retained()
		retained.PackageResults += r.PackageResults
		retained.GoAnalyses += r.GoAnalyses
		retained.TypesPackages += r.TypesPackages
		retained.ExternalPackages += r.ExternalPackages
	}
	out["ModulesRetained"] = int64(len(modules))
	out["PackageResultsRetained"] = int64(retained.PackageResults)
	out["GoAnalysesRetained"] = int64(retained.GoAnalyses)
	out["TypesPackagesRetained"] = int64(retained.TypesPackages)
	out["ExternalPackagesRetained"] = int64(retained.ExternalPackages)
	return out
}

// lspDebounceEnv overrides the diagnostics debounce for benchmarking
// (a Go duration, e.g. "0s"). Not a user setting: the spec keeps 1 s.
const lspDebounceEnv = "GSX_LSP_DEBOUNCE"

// configureLSPServer applies the benchmark-only environment knobs.
func configureLSPServer(srv *lsp.Server, stderr io.Writer) {
	v, ok := os.LookupEnv(lspDebounceEnv)
	if !ok {
		return
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		// Accept a bare integer as milliseconds.
		ms, convErr := strconv.Atoi(v)
		if convErr != nil || ms < 0 {
			fmt.Fprintf(stderr, "gsx: lsp: ignoring %s=%q: %v\n", lspDebounceEnv, v, err)
			return
		}
		d = time.Duration(ms) * time.Millisecond
	}
	srv.SetDebounce(d)
}

// logLSPStats writes the final gsx/stats report to stderr at shutdown.
func logLSPStats(srv *lsp.Server, stderr io.Writer) {
	report, err := json.Marshal(srv.Stats(false))
	if err != nil {
		fmt.Fprintf(stderr, "gsx: lsp: stats: %v\n", err)
		return
	}
	fmt.Fprintf(stderr, "gsx: lsp: stats at shutdown: %s\n", report)
}
