package codegen

import (
	"sync"
	"sync/atomic"
)

// analysisGate orders a Module's analyses against the operations that change
// what analysis reads (parallel analysis design, section 4.3). Analyses —
// tasks — enter it shared and run side by side, publishing through slots.
// Mutations enter it exclusive: a fset rebuild, the external importer's load,
// a source refresh, an ephemeral analysis's overlay. A pending mutation stops
// new tasks from entering; the running ones finish, joins included, and then
// the mutation runs alone.
//
// The gate is not reentrant: a task never enters it again, so a join inside a
// task, or an analysis nested in one, runs on the task's entry. A goroutine
// holding it shared and entering it again would deadlock behind a pending
// mutation.
type analysisGate struct {
	// rw provides the ordering: sync.RWMutex blocks new readers once a writer
	// waits, so a mutation is never starved by a stream of tasks.
	rw sync.RWMutex
	// pending counts mutations waiting to enter or running. A scheduler reads
	// it before starting a task, to yield to the mutation (mutationPending).
	pending atomic.Int64
	// epoch counts the mutations that have run: a plan made under one epoch
	// may be stale under the next.
	epoch atomic.Uint64
}

// enterTask enters g shared, waiting while a mutation runs or is pending.
func (g *analysisGate) enterTask() { g.rw.RLock() }

// exitTask leaves a shared entry.
func (g *analysisGate) exitTask() { g.rw.RUnlock() }

// enterMutation enters g exclusive, waiting for running tasks to finish. From
// the moment it is called, no new task enters.
func (g *analysisGate) enterMutation() {
	g.pending.Add(1)
	g.rw.Lock()
}

// tryMutation enters g exclusive only if nothing holds it, and reports whether
// it did.
func (g *analysisGate) tryMutation() bool {
	if !g.rw.TryLock() {
		return false
	}
	g.pending.Add(1)
	return true
}

// exitMutation leaves an exclusive entry, advancing the epoch.
func (g *analysisGate) exitMutation() {
	g.epoch.Add(1)
	g.pending.Add(-1)
	g.rw.Unlock()
}

// mutationPending reports whether a mutation is waiting to enter or running:
// a task started now would wait for it.
func (g *analysisGate) mutationPending() bool { return g.pending.Load() > 0 }

// mutations returns the gate's epoch: how many mutations have run.
func (g *analysisGate) mutations() uint64 { return g.epoch.Load() }

// prologue names the work an entry point does before it analyzes: the steps
// today's entry points ran first under the old analysis mutex. Each of them
// changes what analysis reads, so it runs as a mutation, and only when it has
// work to do (prologueDueLocked): a warm entry enters as a task directly and
// never stalls the tasks already running.
type prologue uint8

const (
	// prologueRefresh settles pending authored-Go overrides, rebuilds the
	// FileSet when it is due (maybeRebuildFset), and applies the dirty set.
	prologueRefresh prologue = 1 << iota
	// prologueMergers validates the configured class mergers once.
	prologueMergers
	// prologueExternal loads the external importer.
	prologueExternal
)

// steps returns a prologue whatever the Module's state.
func steps(p prologue) func() prologue { return func() prologue { return p } }

// enterTask enters the gate as a task once the prologue steps() names has
// nothing left to do, running it as a mutation first when it has. steps is
// evaluated inside the gate — shared, or exclusive after the refresh — so an
// entry point can choose its steps from the Module's state, as Package does
// from whether dir is a gsx package. An error from the prologue is the entry
// point's, and it does not enter.
func (m *Module) enterTask(steps func() prologue) (exit func(), err error) {
	for {
		m.gate.enterTask()
		p := steps()
		m.mu.Lock()
		due := m.prologueDueLocked(p)
		m.mu.Unlock()
		if !due {
			return m.gate.exitTask, nil
		}
		m.gate.exitTask()
		m.gate.enterMutation()
		err := m.runPrologue(steps)
		m.gate.exitMutation()
		if err != nil {
			return nil, err
		}
	}
}

// prologueDueLocked reports whether any step of p has work to do. Assumes mu.
func (m *Module) prologueDueLocked(p prologue) bool {
	if p&prologueRefresh != 0 &&
		(len(m.dirty) != 0 || len(m.goOverridesPending) != 0 || m.fsetRebuildDueLocked()) {
		return true
	}
	if p&prologueMergers != 0 && !m.classMergers.has(cellKey) {
		return true
	}
	return p&prologueExternal != 0 && m.opts.Bundle == nil && m.ext == nil
}

// runPrologue runs an entry point's prologue, in the order the entry points
// always ran it: the refresh, then the steps chosen from the refreshed state.
// Assumes the gate held exclusive.
func (m *Module) runPrologue(steps func() prologue) error {
	if steps()&prologueRefresh != 0 {
		m.maybeRebuildFset()
		m.applyDirty()
	}
	p := steps()
	if p&prologueMergers != 0 {
		if err := m.validateConfiguredMergers(); err != nil {
			return err
		}
	}
	if p&prologueExternal != 0 {
		if _, err := m.externalImporter(); err != nil {
			return err
		}
	}
	return nil
}
