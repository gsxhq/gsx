package lspbench

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"time"
)

// Sample is one measured run of a scenario.
type Sample struct {
	Latency time.Duration
	// RSSMB is the server's resident set: ru_maxrss for a cold scenario (one
	// process per sample), the current RSS after the sample for a warm one.
	RSSMB float64
	// Counters are gsx/stats counter deltas across the measured operation.
	Counters map[string]int64
}

// Scenario is one benchmark from spec section 3.
type Scenario struct {
	Name string
	// Cold scenarios start a fresh server for every sample. Warm ones share
	// one server: an untimed pre-warm, then Count timed samples.
	Cold bool
	// Debounce, when set, is passed as gsx lsp's hidden -debounce flag (diagnostics are
	// measured with debounce 0, as gopls' bench does).
	Debounce string
	// setup runs once per server before any sample (cold: before the one
	// sample; warm: before the pre-warm).
	setup func(r *run) error
	// measure performs one sample and returns its latency. It is called once
	// untimed as the pre-warm for warm scenarios.
	measure func(r *run) (time.Duration, error)
}

// run is the state one server's scenario shares across samples.
type run struct {
	c      *client
	probes Probes
	docs   map[string]*document
	edits  int
}

func (r *run) doc(rel string) (*document, error) {
	if d := r.docs[rel]; d != nil {
		return d, nil
	}
	d, err := r.c.open(rel)
	if err != nil {
		return nil, err
	}
	r.docs[rel] = d
	return d, nil
}

// at returns textDocument/position params for p in its (open) document.
func (r *run) at(p Position) (map[string]any, error) {
	d, err := r.doc(p.File)
	if err != nil {
		return nil, err
	}
	pos, err := position(d.text, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"textDocument": map[string]any{"uri": d.uri}, "position": pos}, nil
}

// editGSX replaces the edit marker with a value never used before in this
// server, so every edit misses every cache.
func (r *run) editGSX() (*document, error) {
	d, err := r.doc(r.probes.Edit.File)
	if err != nil {
		return nil, err
	}
	r.edits++
	current := r.probes.Edit.Find
	if strings.Count(d.text, current) != 1 {
		return nil, fmt.Errorf("edit marker %q occurs %d times in %s, want once", current, strings.Count(d.text, current), r.probes.Edit.File)
	}
	// The marker stays a valid identifier-free text run in any context.
	next := fmt.Sprintf("bench%dx%d", r.edits, time.Now().UnixNano()%1e9)
	r.probes.Edit.Find = next
	return d, r.c.change(d, strings.Replace(d.text, current, next, 1))
}

// editGo appends a unique comment to the .go probe file.
func (r *run) editGo() (*document, error) {
	d, err := r.doc(r.probes.DefGoToGSX.File)
	if err != nil {
		return nil, err
	}
	r.edits++
	return d, r.c.change(d, d.text+fmt.Sprintf("\n// edit %d %d\n", r.edits, time.Now().UnixNano()))
}

func (r *run) request(method string, params map[string]any) (time.Duration, error) {
	d, result, err := r.c.timed(method, params)
	if err != nil {
		return 0, err
	}
	if string(result) == "null" || string(result) == "[]" {
		return d, fmt.Errorf("%s answered %s: the probe resolves nothing", method, result)
	}
	return d, nil
}

func (r *run) positional(method string, p Position, extra map[string]any) (time.Duration, error) {
	params, err := r.at(p)
	if err != nil {
		return 0, err
	}
	maps.Copy(params, extra)
	return r.request(method, params)
}

func definitionGoToGSX(r *run) (time.Duration, error) {
	return r.positional("textDocument/definition", r.probes.DefGoToGSX, nil)
}

func definitionGSXToGSX(r *run) (time.Duration, error) {
	return r.positional("textDocument/definition", r.probes.DefGSXToGSX, nil)
}

func hover(r *run) (time.Duration, error) {
	return r.positional("textDocument/hover", r.probes.Hover, nil)
}

func completion(r *run) (time.Duration, error) {
	return r.positional("textDocument/completion", r.probes.Completion, nil)
}

func references(r *run) (time.Duration, error) {
	return r.positional("textDocument/references", r.probes.References, map[string]any{"context": map[string]any{"includeDeclaration": true}})
}

func rename(r *run) (time.Duration, error) {
	return r.positional("textDocument/rename", r.probes.Rename, map[string]any{"newName": r.probes.RenameTo})
}

func workspaceSymbol(r *run) (time.Duration, error) {
	return r.request("workspace/symbol", map[string]any{"query": r.probes.WorkspaceSymbol})
}

// afterGSXEdit measures op right after a unique .gsx edit (C3).
func afterGSXEdit(op func(*run) (time.Duration, error)) func(*run) (time.Duration, error) {
	return func(r *run) (time.Duration, error) {
		if _, err := r.editGSX(); err != nil {
			return 0, err
		}
		return op(r)
	}
}

// openGoOnly opens a .go file in a Go-only package and times didOpen through
// the next request's reply: a notification has no reply of its own (C1). The
// module warm-up the open starts runs in the background and is not timed; the
// counters, read once the server settles, include it.
func openGoOnly(r *run) (time.Duration, error) {
	start := time.Now()
	if _, err := r.c.open(r.probes.GoOnlyFile); err != nil {
		return 0, err
	}
	if _, err := r.c.call("gsx/stats", nil, 0); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// diagnoseFirst opens a .gsx file and times its first publish (C6, first).
func diagnoseFirst(r *run) (time.Duration, error) {
	rel := r.probes.Edit.File
	published := r.c.diagnosticsFor(pathURI(filepath.Join(r.c.root, filepath.FromSlash(rel))), 1)
	start := time.Now()
	if _, err := r.doc(rel); err != nil {
		return 0, err
	}
	select {
	case <-published:
		return time.Since(start), nil
	case <-time.After(requestTimeout):
		return 0, fmt.Errorf("no diagnostics for %s", rel)
	}
}

// diagnoseChange times a unique .gsx edit to its publishDiagnostics (C6).
func diagnoseChange(r *run) (time.Duration, error) {
	d, err := r.doc(r.probes.Edit.File)
	if err != nil {
		return 0, err
	}
	published := r.c.diagnosticsFor(d.uri, d.version+1)
	start := time.Now()
	if _, err := r.editGSX(); err != nil {
		return 0, err
	}
	select {
	case <-published:
		return time.Since(start), nil
	case <-time.After(requestTimeout):
		return 0, fmt.Errorf("no diagnostics for %s", d.uri)
	}
}

// mixed sends a slow module-wide query after an edit and, while it is in
// flight, a warm hover; it reports the hover's latency (C7).
func mixed(r *run) (time.Duration, error) {
	if _, err := r.editGSX(); err != nil {
		return 0, err
	}
	refs, err := r.at(r.probes.References)
	if err != nil {
		return 0, err
	}
	refs["context"] = map[string]any{"includeDeclaration": true}
	slow, err := r.c.send("textDocument/references", refs)
	if err != nil {
		return 0, err
	}
	d, hoverErr := hover(r)
	if _, err := r.c.wait(slow, "textDocument/references", 0); err != nil {
		return 0, err
	}
	return d, hoverErr
}

func openFile(rel func(Probes) string) func(r *run) error {
	return func(r *run) error {
		_, err := r.doc(rel(r.probes))
		return err
	}
}

func goProbeFile(p Probes) string  { return p.DefGoToGSX.File }
func gsxProbeFile(p Probes) string { return p.DefGSXToGSX.File }
func refProbeFile(p Probes) string { return p.References.File }

var (
	openGoProbe  = openFile(goProbeFile)
	openGSXProbe = openFile(gsxProbeFile)
	openRefProbe = openFile(refProbeFile)
)

// coldOpen times opening the file op needs plus op itself: on a cold server
// didOpen of a .gsx already analyzes, so timing op alone would hide the cost
// (C4 is time to first result).
func coldOpen(file func(Probes) string, op func(*run) (time.Duration, error)) func(*run) (time.Duration, error) {
	return func(r *run) (time.Duration, error) {
		start := time.Now()
		if _, err := r.doc(file(r.probes)); err != nil {
			return 0, err
		}
		if _, err := op(r); err != nil {
			return 0, err
		}
		return time.Since(start), nil
	}
}

// coldWarmedUp times what a user waits for a first real answer on a cold
// server: the open, the background warm-up it starts (U3), then op. During
// the warm-up a .go query answers null within 200 ms (U4), so op is issued
// once the server has settled.
func coldWarmedUp(file func(Probes) string, op func(*run) (time.Duration, error)) func(*run) (time.Duration, error) {
	return func(r *run) (time.Duration, error) {
		start := time.Now()
		if _, err := r.doc(file(r.probes)); err != nil {
			return 0, err
		}
		if _, err := r.c.call("gsx/stats", map[string]any{"settle": true}, 0); err != nil {
			return 0, err
		}
		if _, err := op(r); err != nil {
			return 0, err
		}
		return time.Since(start), nil
	}
}

// firstReply times a query issued right after opening its file on a cold
// server, whatever it answers: what the editor shows first. A .go query
// answers null within the warm-up budget (U4); a .gsx query waits.
func firstReply(file func(Probes) string, p func(Probes) Position, method string) func(*run) (time.Duration, error) {
	return func(r *run) (time.Duration, error) {
		start := time.Now()
		params, err := r.at(p(r.probes))
		if err != nil {
			return 0, err
		}
		if _, err := r.c.call(method, params, 0); err != nil {
			return 0, err
		}
		return time.Since(start), nil
	}
}

// progressShown times opening a .gsx on a cold server until the user sees
// something: the first $/progress begin, or the file's first diagnostics when
// they arrive before progress is due (U1). It cannot wait with a settling
// gsx/stats: the barrier stops the server reading the client's reply to
// window/workDoneProgress/create, so no begin could follow.
func progressShown(r *run) (time.Duration, error) {
	rel := r.probes.Edit.File
	published := r.c.diagnosticsFor(pathURI(filepath.Join(r.c.root, filepath.FromSlash(rel))), 1)
	start := time.Now()
	if _, err := r.doc(rel); err != nil {
		return 0, err
	}
	select {
	case <-r.c.progressBegun:
	case <-published:
	case <-time.After(requestTimeout):
		return 0, fmt.Errorf("neither progress nor diagnostics for %s", rel)
	}
	return time.Since(start), nil
}

// cancelWaiting times $/cancelRequest on a .gsx query that waits for a cold
// server's warm-up, from the cancel to the RequestCancelled reply (U5). The
// warm-up itself is not cancellable and keeps running.
func cancelWaiting(r *run) (time.Duration, error) {
	params, err := r.at(r.probes.DefGSXToGSX)
	if err != nil {
		return 0, err
	}
	ch, id, err := r.c.sendID("textDocument/definition", params)
	if err != nil {
		return 0, err
	}
	start := time.Now()
	if err := r.c.notify("$/cancelRequest", map[string]any{"id": id}); err != nil {
		return 0, err
	}
	select {
	case resp := <-ch:
		d := time.Since(start)
		if resp.Error == nil || resp.Error.Code != -32800 {
			return 0, fmt.Errorf("cancelled definition answered %s %+v, want RequestCancelled", resp.Result, resp.Error)
		}
		return d, nil
	case <-time.After(requestTimeout):
		return 0, errors.New("no reply to the cancelled definition")
	}
}

// cancelWalkAfter is how long cancelWalk lets a cold references request run
// before cancelling it: past the module load (about 2.5 s on the 231-package
// module), inside the walk, which takes several seconds at one worker.
const cancelWalkAfter = 3500 * time.Millisecond

// cancelWalk cancels a cold references request once its walk is under way and
// times how long the server takes to go idle after the cancel (criteria C7,
// U5): with cancellable walks, the analyses already running; without, the
// rest of the walk. Run it at GSX_ANALYSIS_WORKERS=1, where the walk is long
// enough to cancel inside.
func cancelWalk(r *run) (time.Duration, error) {
	params, err := r.at(r.probes.References)
	if err != nil {
		return 0, err
	}
	params["context"] = map[string]any{"includeDeclaration": true}
	ch, id, err := r.c.sendID("textDocument/references", params)
	if err != nil {
		return 0, err
	}
	time.Sleep(cancelWalkAfter)
	start := time.Now()
	if err := r.c.notify("$/cancelRequest", map[string]any{"id": id}); err != nil {
		return 0, err
	}
	select {
	case resp := <-ch:
		if resp.Error == nil || resp.Error.Code != -32800 {
			return 0, fmt.Errorf("references finished before the cancel at %s; raise cancelWalkAfter's margin", cancelWalkAfter)
		}
	case <-time.After(requestTimeout):
		return 0, errors.New("no reply to the cancelled references")
	}
	if _, err := r.c.stats(false); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// quietDebounce keeps the debounced background analysis of one sample's edit
// from running inside the next sample, so warm after-edit samples measure
// the query alone (as the CI counter gate does). Contention with background
// work is what the mixed scenario and C7 are about, measured separately.
const quietDebounce = "1h"

// Scenarios lists every scenario in report order.
var Scenarios = []Scenario{
	{Name: "open-go-only", Cold: true, measure: openGoOnly},
	{Name: "definition-go-gsx/cold", Cold: true, measure: coldWarmedUp(goProbeFile, definitionGoToGSX)},
	{Name: "first-reply-go/cold", Cold: true, measure: firstReply(goProbeFile, func(p Probes) Position { return p.DefGoToGSX }, "textDocument/definition")},
	{Name: "first-reply-gsx/cold", Cold: true, measure: firstReply(gsxProbeFile, func(p Probes) Position { return p.DefGSXToGSX }, "textDocument/definition")},
	{Name: "progress-shown/cold", Cold: true, measure: progressShown},
	{Name: "cancel-waiting/cold", Cold: true, measure: cancelWaiting},
	{Name: "cancel-walk/cold", Cold: true, measure: cancelWalk},
	{Name: "definition-go-gsx/warm", setup: openGoProbe, measure: definitionGoToGSX},
	{Name: "definition-gsx-gsx/cold", Cold: true, measure: coldOpen(gsxProbeFile, definitionGSXToGSX)},
	{Name: "definition-gsx-gsx/warm", setup: openGSXProbe, measure: definitionGSXToGSX},
	{Name: "hover/warm", setup: openGSXProbe, measure: hover},
	{Name: "completion/warm", setup: openGSXProbe, measure: completion},
	{Name: "definition-after-edit/gsx", Debounce: quietDebounce, setup: openGSXProbe, measure: afterGSXEdit(definitionGSXToGSX)},
	{Name: "definition-after-edit/go", Debounce: quietDebounce, setup: openGoProbe, measure: func(r *run) (time.Duration, error) {
		if _, err := r.editGo(); err != nil {
			return 0, err
		}
		return definitionGoToGSX(r)
	}},
	{Name: "hover-after-edit", Debounce: quietDebounce, setup: openGSXProbe, measure: afterGSXEdit(hover)},
	{Name: "completion-after-edit", Debounce: quietDebounce, setup: openGSXProbe, measure: afterGSXEdit(completion)},
	{Name: "diagnose-first/cold", Cold: true, Debounce: "0s", measure: diagnoseFirst},
	{Name: "diagnose-change", Debounce: "0s", setup: openGSXProbe, measure: diagnoseChange},
	{Name: "references/cold", Cold: true, measure: coldOpen(refProbeFile, references)},
	{Name: "references/warm", setup: openRefProbe, measure: references},
	{Name: "rename/cold", Cold: true, measure: coldOpen(refProbeFile, rename)},
	{Name: "rename/warm", setup: openRefProbe, measure: rename},
	{Name: "workspace-symbol/cold", Cold: true, measure: coldOpen(gsxProbeFile, workspaceSymbol)},
	{Name: "workspace-symbol/warm", setup: openGSXProbe, measure: workspaceSymbol},
	{Name: "mixed", Debounce: quietDebounce, setup: openGSXProbe, measure: mixed},
}

// Options configure a harness run.
type Options struct {
	GSXBin    string // the gsx binary to serve `gsx lsp`
	Root      string // module root
	Probes    Probes
	Count     int      // samples per scenario
	Scenarios []string // names or prefixes; empty means all
	Stderr    io.Writer
	Progress  io.Writer
}

func selected(name string, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, f := range filter {
		if name == f || strings.HasPrefix(name, f+"/") {
			return true
		}
	}
	return false
}

// Run executes the selected scenarios and returns samples by scenario name.
func Run(opts Options) (map[string][]Sample, error) {
	results := map[string][]Sample{}
	for _, sc := range Scenarios {
		if !selected(sc.Name, opts.Scenarios) {
			continue
		}
		var samples []Sample
		var err error
		if sc.Cold {
			samples, err = runCold(opts, sc)
		} else {
			samples, err = runWarm(opts, sc)
		}
		if err != nil {
			return results, fmt.Errorf("%s: %w", sc.Name, err)
		}
		results[sc.Name] = samples
	}
	return results, nil
}

func (o Options) start(sc Scenario) (*run, error) {
	args := []string{"lsp"}
	if sc.Debounce != "" {
		args = append(args, "-debounce="+sc.Debounce)
	}
	c, err := startClient(o.GSXBin, o.Root, args, o.Stderr)
	if err != nil {
		return nil, err
	}
	r := &run{c: c, probes: o.Probes, docs: map[string]*document{}}
	if sc.setup != nil {
		if err := sc.setup(r); err != nil {
			_ = c.kill()
			return nil, err
		}
		// The first open warms the module in the background (U3); a warm
		// scenario starts once that is done.
		if _, err := c.stats(false); err != nil {
			_ = c.kill()
			return nil, err
		}
	}
	return r, nil
}

// measured runs measure between two gsx/stats calls.
func measured(r *run, measure func(*run) (time.Duration, error)) (Sample, error) {
	before, err := r.c.stats(false)
	if err != nil {
		return Sample{}, err
	}
	d, err := measure(r)
	if err != nil {
		return Sample{}, err
	}
	after, err := r.c.stats(false)
	if err != nil {
		return Sample{}, err
	}
	delta := map[string]int64{}
	for k, v := range after.Counters {
		if strings.HasSuffix(k, "Retained") || strings.HasSuffix(k, "Max") {
			delta[k] = v // a gauge or high-water mark: report its level
			continue
		}
		delta[k] = v - before.Counters[k]
	}
	return Sample{Latency: d, Counters: delta}, nil
}

func runCold(opts Options, sc Scenario) ([]Sample, error) {
	var samples []Sample
	for i := range opts.Count {
		r, err := opts.start(sc)
		if err != nil {
			return samples, err
		}
		s, err := measured(r, sc.measure)
		if err != nil {
			_ = r.c.kill()
			return samples, err
		}
		if s.RSSMB, err = r.c.close(); err != nil {
			return samples, err
		}
		samples = append(samples, s)
		opts.progress(sc.Name, i, s)
	}
	return samples, nil
}

func runWarm(opts Options, sc Scenario) ([]Sample, error) {
	r, err := opts.start(sc)
	if err != nil {
		return nil, err
	}
	// One untimed pre-warm query, as gopls' bench does.
	if _, err := sc.measure(r); err != nil {
		_ = r.c.kill()
		return nil, fmt.Errorf("pre-warm: %w", err)
	}
	var samples []Sample
	for i := range opts.Count {
		s, err := measured(r, sc.measure)
		if err != nil {
			_ = r.c.kill()
			return samples, err
		}
		s.RSSMB = r.c.rssMB()
		samples = append(samples, s)
		opts.progress(sc.Name, i, s)
	}
	_, err = r.c.close()
	return samples, err
}

func (o Options) progress(name string, i int, s Sample) {
	if o.Progress == nil {
		return
	}
	counters, _ := json.Marshal(nonZero(s.Counters))
	fmt.Fprintf(o.Progress, "%-28s #%-3d %9.1f ms  %7.0f MB  %s\n", name, i+1, float64(s.Latency)/1e6, s.RSSMB, counters)
}

func nonZero(m map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for k, v := range m {
		if v != 0 {
			out[k] = v
		}
	}
	return out
}
