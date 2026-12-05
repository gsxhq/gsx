package codegen

import (
	"context"
	"errors"
	"fmt"
	"os"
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
				for dir, outcome := range m.Packages(context.Background(), walkDirs, nil) {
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
	go func() { walk <- m.Packages(context.Background(), dirs, nil) }()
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
// a mutation made stale. Here an edit, applied while the walk's first task
// runs, makes x import y, which the plan ordered after it: the edit evicts
// nothing, so only the gate's epoch shows the plan is stale. Run on the stale
// plan, x's task would analyze y inline, an import the plan never saw
// (UnplannedImports); planned again, y runs first and x binds to it.
func TestAnalysisSchedulerReplansAfterEdit(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxreplan")
	src := func(pkg, imports, body string) string {
		return "package " + pkg + "\n\n" + imports + "component C() {\n\t" + body + "\n}\n"
	}
	a := makeSubPkg(t, tmp, "a", src("a", "", "<p>a</p>"))
	x := makeSubPkg(t, tmp, "x", src("x", "", "<p>x</p>"))
	y := makeSubPkg(t, tmp, "y", src("y", "", "<p>y</p>"))
	for range 3 {
		m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxreplan", AnalysisWorkers: 1})
		if err != nil {
			t.Fatal(err)
		}
		started, release := make(chan struct{}), make(chan struct{})
		m.beforeAnalysisTask = func(dir string) {
			if dir == a {
				close(started)
				<-release
			}
		}
		var reports progressLog
		walk := make(chan map[string]PackageOutcome)
		go func() { walk <- m.Packages(context.Background(), []string{a, x, y}, reports.record) }()
		<-started
		m.SetOverride(filepath.Join(x, "views.gsx"), []byte(src("x", "import \"gsxreplan/y\"\n\n", "<y.C />")))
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
		for _, dir := range []string{a, x, y} {
			if got := outcomeText(out[dir]); got != "" {
				t.Errorf("%s: %s; want no diagnostics", filepath.Base(dir), got)
			}
		}
		if c := m.IndexCounters(); c.UnplannedImports != 0 {
			t.Errorf("UnplannedImports = %d, want 0", c.UnplannedImports)
		}
		// Planned again: a's finished task still counts, and the walk ends
		// with every task of both plans done.
		reports.check(t, 3)
	}
}

// TestImportCycleCanonicalMember pins that an import cycle is named by its
// component's smallest member, wherever an analysis enters it and however
// analyses interleave. a, b and c form one component of two cycles (a<->b,
// b<->c), so a walk entered at c meets the b<->c cycle first: the name must
// still be a.
func TestImportCycleCanonicalMember(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxcanon")
	src := func(pkg string, deps ...string) string {
		var imports, body strings.Builder
		for _, dep := range deps {
			fmt.Fprintf(&imports, "import %q\n", "gsxcanon/"+dep)
			fmt.Fprintf(&body, "<%s.C />", dep)
		}
		return "package " + pkg + "\n\n" + imports.String() + "\ncomponent C() {\n\t<p>" + body.String() + "</p>\n}\n"
	}
	a := makeSubPkg(t, tmp, "a", src("a", "b"))
	b := makeSubPkg(t, tmp, "b", src("b", "a", "c"))
	c := makeSubPkg(t, tmp, "c", src("c", "b"))
	want := "import cycle through " + a
	check := func(how string, o PackageOutcome) {
		t.Helper()
		if got := outcomeText(o); !strings.Contains(got, "import cycle") || strings.Count(got, "import cycle through ") != strings.Count(got, want) {
			t.Errorf("%s: %s; want every cycle named %q", how, got, want)
		}
	}
	for _, entry := range []string{c, b, a} {
		m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxcanon", AnalysisWorkers: 1})
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.Package(entry)
		check("serial "+filepath.Base(entry), PackageOutcome{res, err})
	}
	for range 3 {
		m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxcanon", AnalysisWorkers: 4})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, entry := range []string{c, b, a} {
			wg.Go(func() {
				res, err := m.Package(entry)
				check("concurrent "+filepath.Base(entry), PackageOutcome{res, err})
			})
		}
		wg.Go(func() {
			for dir, o := range m.Packages(context.Background(), []string{a, b, c}, nil) {
				check("walk "+filepath.Base(dir), o)
			}
		})
		wg.Wait()
	}
}

// progressLog records a walk's progress reports.
type progressLog struct {
	mu      sync.Mutex
	reports [][2]int
}

func (l *progressLog) record(done, planned int) {
	l.mu.Lock()
	l.reports = append(l.reports, [2]int{done, planned})
	l.mu.Unlock()
}

// check pins a finished walk's reports: done never decreases and never passes
// planned, and the last report is (want, want).
func (l *progressLog) check(t *testing.T, want int) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.reports) == 0 {
		t.Fatal("no progress reported")
	}
	for i, r := range l.reports {
		if r[0] > r[1] || (i > 0 && r[0] < l.reports[i-1][0]) {
			t.Fatalf("progress %v: done went back or past planned at report %d", l.reports, i)
		}
	}
	if last := l.reports[len(l.reports)-1]; last != [2]int{want, want} {
		t.Fatalf("progress %v ends at %v, want [%d %d]", l.reports, last, want, want)
	}
}

// TestAnalysisSchedulerCancel pins a cancelled walk (parallel analysis step
// 4): at K workers, K of P independent packages enter their tasks and wait;
// the walk's context is cancelled; they are released. Nothing else starts:
// AnalysesNotStarted = P - K, the K packages are retained, the others report
// the cancellation, and the same walk on a fresh context analyzes exactly the
// P - K it dropped. Its progress still counts all P roots: a retained root is a
// task too, one that finds its result.
//
// Not parallel, for the reason TestAnalysisSchedulerRendezvous gives: the
// held tasks hold K tokens of the process-wide pool.
func TestAnalysisSchedulerCancel(t *testing.T) {
	const k, p = 2, 6
	root, dirs, _ := schedulerFixture(t, "gsxcancel", p)
	m, err := Open(Options{ModuleRoot: root, ModulePath: "gsxcancel", AnalysisWorkers: k})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	m.beforeAnalysisTask = func(string) {
		mu.Lock()
		if arrived++; arrived == k {
			cancel()
			close(release)
		}
		mu.Unlock()
		select {
		case <-release:
		case <-time.After(30 * time.Second):
			t.Errorf("fewer than %d tasks entered", k)
		}
	}
	out := m.Packages(ctx, dirs, nil)
	m.beforeAnalysisTask = nil

	ran, dropped := 0, 0
	for _, dir := range dirs {
		switch o := out[dir]; {
		case o.Err == nil && o.Result != nil:
			ran++
		case errors.Is(o.Err, context.Canceled):
			dropped++
		default:
			t.Errorf("%s: err=%v result=%v; want a result or the cancellation", filepath.Base(dir), o.Err, o.Result)
		}
	}
	c := m.IndexCounters()
	if ran != k || dropped != p-k || c.AnalysesNotStarted != p-k {
		t.Fatalf("ran %d, dropped %d, AnalysesNotStarted %d; want %d, %d, %d", ran, dropped, c.AnalysesNotStarted, k, p-k, p-k)
	}

	var reports progressLog
	before := c.GSXAnalyses
	for dir, o := range m.Packages(context.Background(), dirs, reports.record) {
		if o.Err != nil || o.Result == nil {
			t.Fatalf("again: %s: err=%v", filepath.Base(dir), o.Err)
		}
	}
	if got := m.IndexCounters().GSXAnalyses - before; got != p-k {
		t.Errorf("the walk again analyzed %d packages, want the %d it dropped", got, p-k)
	}
	reports.check(t, p)
}

// TestGenerateDirsHardErrorIsEarliestInOrder pins GenerateDirs on the
// scheduler (parallel analysis step 5): when several dirs fail hard, the error
// returned is the earliest failing dir's in dependency order — the dir the
// serial loop stopped at — whatever order the tasks ran in.
func TestGenerateDirsHardErrorIsEarliestInOrder(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxharderr")
	clauses := func(name string) string {
		dir := makeSubPkg(t, tmp, name, "package "+name+"\n\ncomponent C() {\n\t<p>x</p>\n}\n")
		if err := os.WriteFile(filepath.Join(dir, "other.gsx"), []byte("package other\n\ncomponent D() {\n\t<p>y</p>\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	ok := makeSubPkg(t, tmp, "ok", "package ok\n\ncomponent C() {\n\t<p>ok</p>\n}\n")
	a, b := clauses("a"), clauses("b")
	for _, workers := range []int{1, 4} {
		for range 3 {
			_, err := GenerateDirs(tmp, []string{ok, b, a}, Options{ModulePath: "gsxharderr", AnalysisWorkers: workers}, nil)
			if err == nil || !strings.Contains(err.Error(), "generate "+b+":") {
				t.Fatalf("workers=%d: err = %v; want b's, the earliest failing dir in order", workers, err)
			}
		}
	}
}

// TestCancelledTaskWaitingForTokenDoesNotRun pins that a task of a cancelled
// walk that was still waiting for a pool token — other walks share the pool —
// does not run once it gets one: it is dropped (AnalysesNotStarted), not
// analyzed. Not parallel: the test holds every token of the process-wide pool.
func TestCancelledTaskWaitingForTokenDoesNotRun(t *testing.T) {
	const k, p = 2, 4
	root, dirs, _ := schedulerFixture(t, "gsxtokenwait", p)
	m, err := Open(Options{ModuleRoot: root, ModulePath: "gsxtokenwait", AnalysisWorkers: k})
	if err != nil {
		t.Fatal(err)
	}
	// Hold every token, so the walk's first k tasks wait in acquire.
	projectPool.grow(k)
	projectPool.mu.Lock()
	held := projectPool.size
	projectPool.mu.Unlock()
	for range held {
		projectPool.acquire()
	}
	ctx, cancel := context.WithCancel(context.Background())
	walk := make(chan map[string]PackageOutcome)
	go func() { walk <- m.Packages(ctx, dirs, nil) }()
	// Once the walk has planned, its first k tasks launch and block in
	// acquire. sync.Cond does not expose its waiters, so the test gives them
	// a moment to get there; were they not there yet, the walk would drop
	// them before launch, and the assertions would hold without testing the
	// token wait (the mutant check in the plan's as-built notes shows they
	// do get there).
	deadline := time.Now().Add(30 * time.Second)
	for m.IndexCounters().PlannedAnalyses != p {
		if time.Now().After(deadline) {
			t.Fatal("the walk never planned")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	for range held {
		projectPool.release()
	}
	out := <-walk
	for _, dir := range dirs {
		if o := out[dir]; !errors.Is(o.Err, context.Canceled) {
			t.Errorf("%s: err=%v result=%v; want the cancellation", filepath.Base(dir), o.Err, o.Result)
		}
	}
	if c := m.IndexCounters(); c.GSXAnalyses != 0 || c.AnalysesNotStarted != p {
		t.Errorf("GSXAnalyses = %d, AnalysesNotStarted = %d; want 0 and %d", c.GSXAnalyses, c.AnalysesNotStarted, p)
	}
}
