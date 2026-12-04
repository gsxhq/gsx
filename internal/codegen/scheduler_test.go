package codegen

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// schedulerFixture writes n independent gsx packages p0..p(n-1) and a page
// that imports them all, and returns the module root and the package dirs.
func schedulerFixture(t *testing.T, name string, n int) (string, []string, string) {
	t.Helper()
	tmp := tempModule(t, name)
	var dirs []string
	var imports, calls strings.Builder
	for i := range n {
		pkg := fmt.Sprintf("p%d", i)
		dirs = append(dirs, makeSubPkg(t, tmp, pkg, "package "+pkg+"\n\ncomponent C(n int) {\n\t<p>{ n }</p>\n}\n"))
		fmt.Fprintf(&imports, "\t%q\n", name+"/"+pkg)
		fmt.Fprintf(&calls, "<%s.C n={ %d } />", pkg, i)
	}
	page := makeSubPkg(t, tmp, "page", "package page\n\nimport (\n"+imports.String()+")\n\ncomponent Page() {\n\t<div>"+calls.String()+"</div>\n}\n")
	return tmp, dirs, page
}

// workCounters is the part of IndexCounters that counts work, which a walk's
// worker count must not change.
func workCounters(c IndexCounters) IndexCounters {
	return IndexCounters{
		PackageAnalyses:   c.PackageAnalyses,
		GoPackageAnalyses: c.GoPackageAnalyses,
		GSXParses:         c.GSXParses,
		GSXAnalyses:       c.GSXAnalyses,
		DeclarationChecks: c.DeclarationChecks,
		PlannedAnalyses:   c.PlannedAnalyses,
		UnplannedImports:  c.UnplannedImports,
	}
}

// TestAnalysisSchedulerRendezvous pins that a walk analyzes independent
// packages in parallel: at K workers, K tasks are running at once — each
// holds its token at the rendezvous until all K have arrived, so a scheduler
// that ran fewer would time out — and the walk does exactly the work it does
// at one worker, every package planned and none analyzed inline. The fixture
// is run at S = K packages under a page that imports them all, and at 2S.
//
// Neither the test nor its subtests are parallel: the rendezvous holds K
// tokens of the process-wide pool until all K tasks arrive, so it must run
// while no other test holds any. Go runs a package's sequential top-level
// tests before resuming the parallel ones, so this one runs alone.
func TestAnalysisSchedulerRendezvous(t *testing.T) {
	const k = 4
	for _, size := range []int{k, 2 * k} {
		t.Run(fmt.Sprintf("packages=%d", size), func(t *testing.T) {
			root, dirs, page := schedulerFixture(t, fmt.Sprintf("gsxsched%d", size), size)
			walkDirs := append(append([]string(nil), dirs...), page)
			run := func(workers int, hook func(string)) IndexCounters {
				m, err := Open(Options{ModuleRoot: root, ModulePath: fmt.Sprintf("gsxsched%d", size), AnalysisWorkers: workers})
				if err != nil {
					t.Fatal(err)
				}
				m.beforeAnalysisTask = hook
				for dir, outcome := range m.Packages(walkDirs) {
					if outcome.Err != nil || outcome.Result == nil || hasDiagErrors(outcome.Result.Diags) {
						t.Fatalf("workers=%d: %s: err=%v result=%v", workers, filepath.Base(dir), outcome.Err, outcome.Result)
					}
				}
				return m.IndexCounters()
			}

			var mu sync.Mutex
			arrived := 0
			all := make(chan struct{})
			parallel := run(k, func(dir string) {
				if dir == page {
					return // the page waits on every package: it runs alone
				}
				mu.Lock()
				arrived++
				if arrived == k {
					close(all)
				}
				mu.Unlock()
				select {
				case <-all:
				case <-time.After(30 * time.Second):
					t.Errorf("%s waited 30s at the rendezvous: fewer than %d tasks ran at once", filepath.Base(dir), k)
				}
			})
			serial := run(1, nil)

			if parallel.AnalysesInFlightMax < 2 {
				t.Errorf("AnalysesInFlightMax = %d at %d workers, want analyses to overlap", parallel.AnalysesInFlightMax, k)
			}
			if serial.AnalysesInFlightMax != 1 {
				t.Errorf("AnalysesInFlightMax = %d at one worker, want 1", serial.AnalysesInFlightMax)
			}
			if got, want := workCounters(parallel), workCounters(serial); got != want {
				t.Errorf("work at %d workers differs from one worker:\n got %+v\nwant %+v", k, got, want)
			}
			if want := size + 1; serial.PlannedAnalyses != want || serial.UnplannedImports != 0 {
				t.Errorf("PlannedAnalyses = %d, UnplannedImports = %d; want %d and 0", serial.PlannedAnalyses, serial.UnplannedImports, want)
			}
		})
	}
}

// TestAnalysisSchedulerYieldsToEdit pins an edit made while a walk runs: the
// analysis that needs the edit applied waits for the running task, the walk
// starts nothing more until that mutation has run (SchedulerYields == 1), and
// the walk's later tasks see the edit.
func TestAnalysisSchedulerYieldsToEdit(t *testing.T) {
	t.Parallel()
	root, dirs, _ := schedulerFixture(t, "gsxyield", 3)
	m, err := Open(Options{ModuleRoot: root, ModulePath: "gsxyield", AnalysisWorkers: 1})
	if err != nil {
		t.Fatal(err)
	}
	first, edited := dirs[0], dirs[2]
	started, release := make(chan struct{}), make(chan struct{})
	m.beforeAnalysisTask = func(dir string) {
		if dir == first {
			close(started)
			<-release
		}
	}
	walk := make(chan map[string]PackageOutcome)
	go func() { walk <- m.Packages(dirs) }()
	<-started

	// The walk holds its first task. An edit lands, and a hover asks for the
	// edited package: its prologue must apply the edit, a mutation, which
	// waits for the running task.
	m.SetOverride(filepath.Join(edited, "p2.gsx"), []byte("package p2\n\ncomponent Edited(n int) {\n\t<p>{ n }</p>\n}\n"))
	hover := make(chan PackageOutcome)
	go func() {
		res, err := m.Package(edited)
		hover <- PackageOutcome{res, err}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !m.gate.mutationPending() {
		if time.Now().After(deadline) {
			t.Fatal("the hover's prologue never asked for a mutation")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)

	outcomes := <-walk
	got := <-hover
	if got.Err != nil || got.Result == nil || got.Result.Types.Scope().Lookup("Edited") == nil {
		t.Fatalf("hover: err=%v; want the edited package", got.Err)
	}
	walked := outcomes[edited]
	if walked.Err != nil || walked.Result == nil || walked.Result.Types.Scope().Lookup("Edited") == nil {
		t.Fatalf("walk: err=%v; want its later task to see the edit", walked.Err)
	}
	if yields := m.IndexCounters().SchedulerYields; yields != 1 {
		t.Fatalf("SchedulerYields = %d, want 1", yields)
	}
}

// outcomeText is an outcome's error, or its diagnostics' messages, sorted.
func outcomeText(o PackageOutcome) string {
	if o.Err != nil {
		return "error: " + o.Err.Error()
	}
	if o.Result == nil {
		return "nil"
	}
	var out []string
	for _, d := range o.Result.Diags {
		out = append(out, d.Message)
	}
	sort.Strings(out)
	return strings.Join(out, " | ")
}

// TestAnalysisSchedulerReplansAfterEdit pins that a walk never runs on a plan
// a mutation made stale. Here an edit, applied while the walk's first tasks
// run, makes two packages that no one has analyzed yet import each other:
// the edit evicts nothing, so only the gate's epoch shows the plan is stale.
// Planned again, the two run one at a time, so each names the cycle exactly
// as serial order does — the member it enters first.
func TestAnalysisSchedulerReplansAfterEdit(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxreplan")
	src := func(pkg, imports, body string) string {
		return "package " + pkg + "\n\n" + imports + "component C() {\n\t" + body + "\n}\n"
	}
	a := makeSubPkg(t, tmp, "a", src("a", "", "<p>a</p>"))
	b := makeSubPkg(t, tmp, "b", src("b", "", "<p>b</p>"))
	d := makeSubPkg(t, tmp, "d", src("d", "", "<p>d</p>"))
	e := makeSubPkg(t, tmp, "e", src("e", "", "<p>e</p>"))
	for range 3 {
		m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxreplan", AnalysisWorkers: 2})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		arrived := 0
		allIn, release := make(chan struct{}), make(chan struct{})
		m.beforeAnalysisTask = func(dir string) {
			if dir != a && dir != b {
				return
			}
			mu.Lock()
			if arrived++; arrived == 2 {
				close(allIn)
			}
			mu.Unlock()
			<-release
		}
		walk := make(chan map[string]PackageOutcome)
		go func() { walk <- m.Packages([]string{a, b, d, e}) }()
		<-allIn
		m.SetOverride(filepath.Join(d, "views.gsx"), []byte(src("d", "import \"gsxreplan/e\"\n\n", "<e.C />")))
		m.SetOverride(filepath.Join(e, "views.gsx"), []byte(src("e", "import \"gsxreplan/d\"\n\n", "<d.C />")))
		go m.UnusedImports(a) // a mutation: its prologue applies the edit
		deadline := time.Now().Add(30 * time.Second)
		for !m.gate.mutationPending() {
			if time.Now().After(deadline) {
				t.Fatal("the edit's mutation never became pending")
			}
			time.Sleep(time.Millisecond)
		}
		close(release)
		out := <-walk
		if got := outcomeText(out[d]); !strings.Contains(got, "import cycle through "+d) {
			t.Errorf("d: %s; want the cycle through d, which it enters first", got)
		}
		if got := outcomeText(out[e]); !strings.Contains(got, "import cycle through "+e) {
			t.Errorf("e: %s; want the cycle through e, which it enters first", got)
		}
		if c := m.IndexCounters(); c.UnplannedImports != 0 {
			t.Errorf("UnplannedImports = %d, want 0", c.UnplannedImports)
		}
	}
}
