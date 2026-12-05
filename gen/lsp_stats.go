package gen

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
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

// Stats implements lsp.StatsProvider: the process-wide load counters, the
// whole-module walk counters, the work counters of every Module the server has
// held (codegen.IndexCounters), and what the warm Modules retain right now.
// Names ending in "Retained" and ExternalClosureSize (summed over the warm
// Modules) are gauges, PackagesInvalidatedMax, ExternalChecksInFlightMax and
// AnalysesInFlightMax are high-water marks, and the rest are monotonic
// counters.
func (a lspAnalyzer) Stats() map[string]int64 {
	c := codegen.Counters()
	w := a.mods.workCounters()
	out := map[string]int64{
		"ProjectLoadCalls":           c.ProjectLoadCalls,
		"ExternalWorldLoads":         c.ExternalWorldLoads,
		"ExternalWorldHits":          c.ExternalWorldHits,
		"MetadataLoads":              c.MetadataLoads,
		"MetadataCacheHits":          c.MetadataCacheHits,
		"TypedLoads":                 c.TypedLoads,
		"ExternalPackagesChecked":    c.ExternalPackagesChecked,
		"GoFilesParsed":              c.GoFilesParsed,
		"ProjectGoFilesParsed":       c.ProjectGoFilesParsed,
		"ExternalChecksInFlightMax":  c.ExternalChecksInFlightMax,
		"GSXPackagesAnalyzed":        int64(w.GSXAnalyses),
		"IndexedPackageAnalyses":     int64(w.PackageAnalyses),
		"GoPackagesChecked":          int64(w.GoPackageAnalyses),
		"DeclarationPackagesChecked": int64(w.DeclarationChecks),
		"ShardBuilds":                int64(w.ShardBuilds),
		"ImportGraphBuilds":          int64(w.ImportGraphBuilds),
		"GSXParses":                  int64(w.GSXParses),
		"Invalidations":              int64(w.Invalidations),
		"PackagesInvalidated":        int64(w.PackagesInvalidated),
		"PackagesInvalidatedMax":     int64(w.MaxPackagesInvalidated),
		"EphemeralLockDeclines":      int64(w.EphemeralLockDeclines),
		"AnalysesInFlightMax":        int64(w.AnalysesInFlightMax),
		"PlannedAnalyses":            int64(w.PlannedAnalyses),
		"UnplannedImports":           int64(w.UnplannedImports),
		"SchedulerYields":            int64(w.SchedulerYields),
		"DeclarationJoinWaits":       int64(w.DeclarationJoinWaits),
		"AnalysesNotStarted":         int64(w.AnalysesNotStarted),
		"ManifestWalks":              sourceview.ManifestWalks(),
		"GSXDirWalks":                gsxDirWalks.Load(),
	}
	out["ModuleWalks"] = out["ManifestWalks"] + out["GSXDirWalks"]
	_, modules := a.mods.snapshot()
	var retained codegen.RetainedCounts
	var closure int
	for _, m := range modules {
		closure += m.ExternalClosureSize()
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
	out["ExternalClosureSize"] = int64(closure)
	return out
}

// parseLSPFlags parses gsx lsp's arguments. --stdio and --clientProcessId
// are the LSP specification's conventional server arguments (VS Code's client
// passes --stdio); stdio is the only transport, and the client's process id
// is not watched. -debounce is hidden from usage: it overrides the
// diagnostics debounce for gsx-lspbench (diagnostics are measured at 0, warm
// queries with background analysis held off). It returns a negative debounce
// when the flag is absent.
func parseLSPFlags(args []string, stderr io.Writer) (time.Duration, bool) {
	fs := flag.NewFlagSet("gsx lsp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, "usage: gsx lsp [--stdio]") }
	fs.Bool("stdio", true, "")
	fs.Int("clientProcessId", 0, "")
	debounce := fs.Duration("debounce", -1, "")
	if err := fs.Parse(args); err != nil {
		return 0, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "gsx lsp: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 0, false
	}
	return *debounce, true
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
