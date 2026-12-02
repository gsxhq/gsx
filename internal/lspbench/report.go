package lspbench

import (
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// counterUnits are the gsx/stats deltas reported per sample, in benchstat
// units. Others stay in the progress log only.
var counterUnits = []struct{ counter, unit string }{
	{"ProjectLoadCalls", "loads/op"},
	{"GSXPackagesAnalyzed", "gsx-analyzed/op"},
	{"GoPackagesChecked", "go-checked/op"},
	{"DeclarationPackagesChecked", "decl-checked/op"},
	{"ShardBuilds", "shards/op"},
	{"PackagesInvalidated", "invalidated/op"},
	{"ModuleWalks", "walks/op"},
}

// WriteBenchstat writes one line per sample in Go benchmark format, so
// `benchstat old.txt new.txt` compares runs. target names the module
// (a preset or an external module's base name).
func WriteBenchstat(w io.Writer, header map[string]string, target string, results map[string][]Sample) {
	keys := make([]string, 0, len(header))
	for k := range header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s: %s\n", k, header[k])
	}
	for _, sc := range Scenarios {
		samples, ok := results[sc.Name]
		if !ok {
			continue
		}
		rssUnit := "RSS-MB"
		if sc.Cold {
			rssUnit = "peak-RSS-MB"
		}
		name := "BenchmarkLSP/target=" + target + "/" + benchName(sc.Name)
		for _, s := range samples {
			var b strings.Builder
			fmt.Fprintf(&b, "%s 1 %d ns/op %.0f %s", name, s.Latency.Nanoseconds(), s.RSSMB, rssUnit)
			for _, cu := range counterUnits {
				fmt.Fprintf(&b, " %d %s", s.Counters[cu.counter], cu.unit)
			}
			fmt.Fprintln(w, b.String())
		}
	}
}

// benchName makes a scenario name a benchmark sub-name: benchstat splits
// names on "/" and keys on "key=value" parts.
func benchName(scenario string) string {
	name, mode, ok := strings.Cut(scenario, "/")
	if !ok {
		return "scenario=" + name
	}
	return "scenario=" + name + "/mode=" + mode
}

// Quantile is the nearest-rank quantile of sorted durations.
func Quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[max(0, min(rank, len(sorted)-1))]
}

// WriteSummary writes a markdown table of p50/p95 latency, RSS and the
// median counter deltas per scenario.
func WriteSummary(w io.Writer, target string, results map[string][]Sample) {
	fmt.Fprintf(w, "| Scenario (%s) | n | p50 | p95 | RSS MB (max) | loads | gsx analyzed | go checked | decl checked | shards | invalidated | walks |\n", target)
	fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, sc := range Scenarios {
		samples, ok := results[sc.Name]
		if !ok || len(samples) == 0 {
			continue
		}
		latencies := make([]time.Duration, len(samples))
		rss := 0.0
		for i, s := range samples {
			latencies[i] = s.Latency
			rss = max(rss, s.RSSMB)
		}
		slices.Sort(latencies)
		fmt.Fprintf(w, "| %s | %d | %s | %s | %.0f |", sc.Name, len(samples), fmtDuration(Quantile(latencies, 0.5)), fmtDuration(Quantile(latencies, 0.95)), rss)
		for _, cu := range counterUnits {
			fmt.Fprintf(w, " %s |", medianCounter(samples, cu.counter))
		}
		fmt.Fprintln(w)
	}
}

// medianCounter renders the median delta, with the range when samples
// disagree.
func medianCounter(samples []Sample, counter string) string {
	values := make([]int64, len(samples))
	for i, s := range samples {
		values[i] = s.Counters[counter]
	}
	slices.Sort(values)
	median := values[len(values)/2]
	if values[0] == values[len(values)-1] {
		return fmt.Sprint(median)
	}
	return fmt.Sprintf("%d (%d–%d)", median, values[0], values[len(values)-1])
}

func fmtDuration(d time.Duration) string {
	switch {
	case d >= time.Second:
		return fmt.Sprintf("%.2f s", d.Seconds())
	case d >= 10*time.Millisecond:
		return fmt.Sprintf("%.0f ms", float64(d)/1e6)
	default:
		return fmt.Sprintf("%.1f ms", float64(d)/1e6)
	}
}
