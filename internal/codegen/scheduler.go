package codegen

import (
	"container/heap"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"

	"github.com/gsxhq/gsx/internal/sourceintel"
)

// defaultAnalysisWorkers caps a walk's concurrent analyses when neither
// Options.AnalysisWorkers nor GSX_ANALYSIS_WORKERS says otherwise (parallel
// analysis design, decision 2).
const defaultAnalysisWorkers = 8

// analysisWorkers resolves a Module's workers: the option when set, else
// analysisWorkersFromEnv.
func analysisWorkers(option int) int {
	if option > 0 {
		return option
	}
	return analysisWorkersFromEnv()
}

// analysisWorkersFromEnv returns the GSX_ANALYSIS_WORKERS override if it is a
// positive integer, else defaultAnalysisWorkers.
func analysisWorkersFromEnv() int {
	if v, ok := os.LookupEnv("GSX_ANALYSIS_WORKERS"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultAnalysisWorkers
}

// analysisPool is the process-wide pool of project analysis workers: a task
// holds one token from its start to its end. It is sized by the largest
// Module that has asked (grow), and each walk also caps its own tasks in
// flight at its Module's workers, so a one-worker Module stays serial in a
// process whose pool is larger. External package checks have their own limit
// (externalCheckLimit): a task waits on them from inside the type checker,
// which knows nothing of its token.
//
// A task keeps its token while it waits on another walk's slot. That is what
// makes the pool deadlock-free: every token is held by a task that is running
// or waiting on a slot, and a chain of slot waits always ends at a running
// owner (waitCycle refuses the rest), which needs no new token to finish. A
// wait therefore idles a worker; DeclarationJoinWaits shows how often.
type analysisPool struct {
	mu   sync.Mutex
	cond sync.Cond
	size int
	busy int
}

var projectPool = newAnalysisPool()

func newAnalysisPool() *analysisPool {
	p := &analysisPool{}
	p.cond.L = &p.mu
	return p
}

// grow raises the pool to at least n tokens.
func (p *analysisPool) grow(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n > p.size {
		p.size = n
		p.cond.Broadcast()
	}
}

func (p *analysisPool) acquire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.busy >= p.size {
		p.cond.Wait()
	}
	p.busy++
}

func (p *analysisPool) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy--
	p.cond.Signal()
}

// walkTask is the plan node a scheduler task's walk runs.
type walkTask struct {
	plan *shippingPlan
	node int
}

// noteAnalysis counts an analysis of dir on w that its plan did not schedule
// there (UnplannedImports): a scheduler task analyzing a package other than
// its own node or a member of a cycle it reaches.
func (m *Module) noteAnalysis(w *walk, dir string) {
	t := w.task
	if t == nil || t.plan.nodes[t.node].dir == dir {
		return
	}
	// A cycle's error is not kept, so the tasks reaching a cycle enter it
	// again: that is planned, for every member.
	if i, ok := t.plan.byDir[dir]; ok && t.plan.nodes[i].cyclic {
		return
	}
	m.work.unplannedImports.Add(1)
}

// Progress receives a walk's progress: the tasks finished and the tasks
// planned so far. A walk calls it from one goroutine, after planning and after
// each finished task. done never decreases; planned changes only when a stale
// plan is made again, to the tasks done plus the new plan's, which may be more
// or fewer than before.
type Progress func(done, planned int)

// PackageOutcome is one dir's Package result in a walk.
type PackageOutcome struct {
	Result *PackageResult
	Err    error
}

// Packages returns Package's result for every dir, keyed by the spelling it
// was given. The walk is planned (planShipping) and its packages analyzed as
// tasks on the analysis pool, dependencies first, so each package is
// type-checked once; independent packages run side by side.
//
// Once ctx is done the walk starts no new task: the running ones finish and
// keep their results, and every dir whose task never ran reports ctx.Err().
// progress, when not nil, receives the walk's progress.
func (m *Module) Packages(ctx context.Context, dirs []string, progress Progress) map[string]PackageOutcome {
	byDir := make(map[string]PackageOutcome, len(dirs))
	var mu sync.Mutex
	set := func(dir string, outcome PackageOutcome) {
		mu.Lock()
		byDir[dir] = outcome
		mu.Unlock()
	}
	m.runWalk(ctx, dirs, walkWork{
		root: func(dir string, w *walk) {
			res, err := m.packageOn(dir, w)
			set(dir, PackageOutcome{res, err})
		},
		failed:   func(dir string, err error) { set(dir, PackageOutcome{nil, err}) },
		progress: progress,
	})
	out := make(map[string]PackageOutcome, len(dirs))
	for _, dir := range dirs {
		out[dir] = byDir[filepath.Clean(dir)]
	}
	return out
}

// referenceShardsOf returns the shards of dirs, each built inside its task:
// a dir that cannot be analyzed, or whose task a cancelled ctx never started,
// contributes nothing. The shards come back in dirs' order.
func (m *Module) referenceShardsOf(ctx context.Context, dirs []string, progress Progress) []*sourceintel.SymbolGraph {
	byDir := map[string]*sourceintel.SymbolGraph{}
	var mu sync.Mutex
	m.runWalk(ctx, dirs, walkWork{
		root: func(dir string, w *walk) {
			if shard, err := m.packageShardOn(dir, w); err == nil && shard != nil {
				mu.Lock()
				byDir[dir] = shard
				mu.Unlock()
			}
		},
		failed:   func(string, error) {},
		progress: progress,
	})
	shards := make([]*sourceintel.SymbolGraph, 0, len(byDir))
	for _, dir := range dirs {
		if shard := byDir[filepath.Clean(dir)]; shard != nil {
			shards = append(shards, shard)
		}
	}
	return shards
}

// walkWork is what a walk does with each root.
type walkWork struct {
	// root runs a root's purpose on its task's walk, inside the gate.
	root func(dir string, w *walk)
	// failed reports a root whose task did not run: its prologue failed, or
	// the walk was cancelled before it started (ctx.Err()).
	failed func(dir string, err error)
	// progress, when not nil, receives the walk's progress.
	progress Progress
	// planned, when not nil, receives the roots in the walk's first plan's
	// order (shippingPlan.order), one entry per distinct root.
	planned func(roots []string)
}

// runWalk plans dirs and runs the plan. A plan a mutation made stale is
// planned again for the roots it had not finished. Once ctx is done nothing is
// planned or started again, and every root that did not run fails with
// ctx.Err().
func (m *Module) runWalk(ctx context.Context, dirs []string, work walkWork) {
	var roots []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		if clean := filepath.Clean(dir); !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	done := 0
	first := true
	for len(roots) > 0 {
		if err := ctx.Err(); err != nil {
			for _, dir := range roots {
				work.failed(dir, err)
			}
			return
		}
		p := m.planWalk(roots)
		if first && work.planned != nil {
			var order []string
			for _, node := range p.nodes {
				if node.root {
					order = append(order, node.dir)
				}
			}
			work.planned(order)
		}
		first = false
		roots, done = m.runPlan(ctx, p, work, done)
	}
}

// planWalk plans roots under a task's entry, and starts typing the plan's
// external closure. Its prologue runs the steps the walk's tasks need — the
// merger validation too when a root is a gsx package — so a task's own
// prologue normally has nothing left: one that ran would be a mutation, which
// waits for every running task and makes the plan stale. (A SourceOnly Module
// is Bundle-backed, so its external step is never due.) When the prologue
// fails, the plan is the roots alone, in input order: each one's analysis then
// reports the error, as it always has.
func (m *Module) planWalk(roots []string) *shippingPlan {
	exit, err := m.enterTask(func() prologue {
		p := prologueRefresh
		if m.opts.Bundle == nil && !m.opts.SourceOnly {
			p |= prologueExternal
		}
		if slices.ContainsFunc(roots, m.isGsxPackage) {
			p |= prologueMergers
		}
		return p
	})
	if err != nil {
		return rootsOnlyPlan(roots)
	}
	defer exit()
	plan := m.planShipping(roots)
	m.prefetchExternal(plan.external)
	return plan
}

// rootsOnlyPlan plans roots as independent tasks in input order.
func rootsOnlyPlan(roots []string) *shippingPlan {
	p := &shippingPlan{byDir: map[string]int{}, epochless: true}
	for _, dir := range roots {
		p.byDir[dir] = len(p.nodes)
		p.nodes = append(p.nodes, planNode{dir: dir, root: true, order: len(p.nodes)})
		p.order = append(p.order, dir)
	}
	return p
}

// taskSteps is the prologue a task for dir needs: what its analysis reads.
func (m *Module) taskSteps(dir string) func() prologue {
	return func() prologue {
		p := prologueRefresh | prologueExternal
		if m.isGsxPackage(dir) {
			p |= prologueMergers
		}
		return p
	}
}

// stale reports whether a mutation has run since p was made.
func (p *shippingPlan) stale(m *Module) bool {
	return !p.epochless && m.gate.mutations() != p.epoch
}

// taskDone reports a finished task to its walk's scheduler. skipped: the task
// did not run — it entered after a mutation made its plan stale, or got its
// pool token after the walk was cancelled.
type taskDone struct {
	node     int
	skipped  bool
	panicked any
}

// runPlan runs p's tasks on the analysis pool and returns the roots it did not
// finish: none, unless a mutation made the plan stale (shippingPlan.epoch) or
// ctx is done. Either way it starts nothing more, drains the running tasks and
// returns the rest: to be planned again, or failed by runWalk. A cancelled
// plan's unstarted tasks are counted (AnalysesNotStarted).
//
// done is the tasks the walk finished in earlier plans; runPlan returns it
// with this plan's added, and reports progress as (done, done + this plan's
// tasks).
//
// A task is ready once every task it waits on has finished; ready tasks start
// in plan order, at most the Module's workers at a time. Before starting one,
// the scheduler yields to a pending mutation (SchedulerYields): it starts
// nothing until the running tasks have finished and the mutation has run.
// A panic in a task is re-raised here once the running tasks have finished.
func (m *Module) runPlan(ctx context.Context, p *shippingPlan, work walkWork, done int) ([]string, int) {
	tasks := p.tasks()
	m.work.plannedAnalyses.Add(int64(len(tasks)))
	planned := done + len(tasks)
	report := func() {
		if work.progress != nil {
			work.progress(done, planned)
		}
	}
	report()
	waiting := make([]int, len(p.nodes))
	dependents := make([][]int, len(p.nodes))
	ready := &taskQueue{plan: p}
	for _, v := range tasks {
		waiting[v] = len(p.nodes[v].waits)
		for _, u := range p.nodes[v].waits {
			dependents[u] = append(dependents[u], v)
		}
		if waiting[v] == 0 {
			heap.Push(ready, v)
		}
	}
	workers := m.workers
	projectPool.grow(workers)
	results := make(chan taskDone)
	finished := make([]bool, len(p.nodes))
	inFlight, remaining := 0, len(tasks)
	var panicked any
	yielding := false
	unfinished := func() []string {
		var rest []string
		for v, node := range p.nodes {
			if node.root && !finished[v] {
				rest = append(rest, node.dir)
			}
		}
		return rest
	}
	for remaining > 0 {
		stale := p.stale(m)
		cancelled := ctx.Err() != nil
		for inFlight < workers && ready.Len() > 0 && panicked == nil && !stale && !cancelled {
			if m.gate.mutationPending() {
				if !yielding {
					yielding = true
					m.work.schedulerYields.Add(1)
				}
				break
			}
			yielding = false
			v := heap.Pop(ready).(int)
			inFlight++
			go m.runTask(ctx, p, v, work, results)
		}
		if inFlight == 0 {
			switch {
			case panicked != nil:
				panic(panicked)
			case cancelled:
				// Nothing runs: every task left never started.
				m.work.analysesNotStarted.Add(int64(remaining))
				return unfinished(), done
			case stale:
				return unfinished(), done
			case yielding:
				// Nothing runs: the mutation enters now. Wait it out.
				m.gate.enterTask()
				m.gate.exitTask()
				continue
			case ready.Len() == 0:
				panic(fmt.Sprintf("codegen: walk scheduler stalled with %d task(s) never ready", remaining))
			}
			continue
		}
		result := <-results
		inFlight--
		if result.skipped {
			continue // not run: the plan is made again, or the walk is cancelled
		}
		remaining--
		done++
		finished[result.node] = true
		if ctx.Err() == nil {
			report()
		}
		if result.panicked != nil && panicked == nil {
			panicked = result.panicked
		}
		for _, v := range dependents[result.node] {
			if waiting[v]--; waiting[v] == 0 {
				heap.Push(ready, v)
			}
		}
	}
	if panicked != nil {
		panic(panicked)
	}
	return nil, done
}

// runTask runs plan node v as a task: it enters the gate (running its
// prologue as a mutation if due), takes a pool token, and runs the node's work
// on a walk of its own. A root runs its purpose; a package that is imported
// and that the purpose did not publish into its shipping slot — a dependency,
// or a root that is not a gsx package — is type-checked into it, so its
// importers bind to it instead of checking it inline.
func (m *Module) runTask(ctx context.Context, p *shippingPlan, v int, work walkWork, done chan<- taskDone) {
	result := taskDone{node: v}
	defer func() {
		result.panicked = recover()
		done <- result
	}()
	node := p.nodes[v]
	exit, err := m.enterTask(m.taskSteps(node.dir))
	if err != nil {
		if node.root {
			work.failed(node.dir, err)
		}
		return
	}
	defer exit()
	// A mutation between planning and this entry — this task's own prologue
	// included — may have changed what the plan was made from: running on it
	// could run a package before one it now imports, or run a package that is
	// now a cycle member as a task of its own. No mutation runs while
	// the task holds its entry, so the check holds for the whole task.
	if p.stale(m) {
		result.skipped = true
		return
	}
	projectPool.acquire()
	defer projectPool.release()
	// The token may have taken a while: other walks share the pool. A walk
	// cancelled meanwhile starts nothing, this task included.
	if ctx.Err() != nil {
		result.skipped = true
		return
	}
	w := newWalk()
	w.task = &walkTask{plan: p, node: v}
	defer w.done()
	if hook := m.beforeAnalysisTask; hook != nil {
		hook(node.dir)
	}
	gsx := m.isGsxPackage(node.dir)
	if node.root {
		work.root(node.dir, w)
	}
	if !node.root || node.imported && !gsx {
		if ext, err := m.externalImporter(); err == nil {
			_, _ = m.typesPackageWith(node.dir, newModuleImporterOn(m, ext, w))
		}
	}
}

// taskQueue is a heap of ready plan nodes, lowest order first.
type taskQueue struct {
	plan  *shippingPlan
	nodes []int
}

func (q *taskQueue) Len() int { return len(q.nodes) }
func (q *taskQueue) Less(i, j int) bool {
	return q.plan.nodes[q.nodes[i]].order < q.plan.nodes[q.nodes[j]].order
}
func (q *taskQueue) Swap(i, j int) { q.nodes[i], q.nodes[j] = q.nodes[j], q.nodes[i] }
func (q *taskQueue) Push(x any)    { q.nodes = append(q.nodes, x.(int)) }
func (q *taskQueue) Pop() any {
	last := q.nodes[len(q.nodes)-1]
	q.nodes = q.nodes[:len(q.nodes)-1]
	return last
}
