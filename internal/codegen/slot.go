package codegen

import (
	"errors"
	"fmt"
	"sync"
)

// A slot memoizes one computation of one key in one analysis universe — a
// package's shipping types, its declaration-universe types, a parsed .gsx
// file — so that it is computed once and published once
// (docs/superpowers/specs/2026-12-04-parallel-analysis-design.md, section
// 4.1). Every slot table is guarded by the owning Module's mu; a slot's
// computation runs without it.
//
// A caller joins a key (joinLocked): it finds the slot filled and reads it,
// finds it in flight and waits for it, or finds it absent and claims it,
// computing on its own goroutine and finishing the slot (finishLocked) on
// every path. A result the table does not keep — a failure today's maps do
// not cache — is handed to the slot's waiters, and the key reverts.

// walk is one entry point's analysis on one goroutine: what it has claimed and
// what it is blocked on, for cycle detection across joins. It is passed down
// the call chain, never stored on the Module.
type walk struct {
	// shipStack is the shipping universe's import stack: the dirs whose
	// analysis is running on this walk, for cycle detection.
	shipStack map[string]bool
	// waitingOn is the in-flight slot this walk is blocked on, nil when it is
	// running. Guarded by the slot tables' mutex.
	waitingOn *slotHeader
	// claims counts the slots this walk owns and has not finished.
	claims int
	// depth counts the analyses running on this walk, nested inline
	// (Module.enterAnalysis).
	depth int
	// task is the plan node a scheduler task runs on this walk; nil for an
	// entry point's own walk.
	task *walkTask
}

// newWalk starts an entry point's walk.
func newWalk() *walk { return &walk{shipStack: map[string]bool{}} }

// done asserts that the walk finished every slot it claimed. A leaked claim
// would block every later joiner of its key forever.
func (w *walk) done() {
	if w.claims != 0 {
		panic(fmt.Sprintf("codegen: analysis walk ended holding %d unfinished slot(s)", w.claims))
	}
}

type slotState uint8

const (
	slotInFlight slotState = iota
	slotFilled             // finished and kept: the published result
	slotDropped            // finished and not kept: its result went to its waiters only
)

// slotHeader is the part of a slot cycle detection reads, whatever its value
// type.
type slotHeader struct {
	done  chan struct{} // closed when the computation finishes, kept or not
	owner *walk         // the computing walk while in flight; nil once finished
	state slotState
}

// slot is one key's computation and its result.
type slot[V any] struct {
	slotHeader
	value V
	err   error
	// prev is the filled slot this one replaces while it is in flight
	// (claimReplacingLocked): restored if this one is not kept.
	prev *slot[V]
}

// slotTable maps keys to slots. It is guarded by the owning Module's mu and
// created on first claim.
type slotTable[V any] map[string]*slot[V]

// filled returns key's filled value, if any. Assumes mu.
func (t slotTable[V]) filled(key string) (V, bool) {
	if s := t[key]; s != nil && s.state == slotFilled {
		return s.value, true
	}
	var zero V
	return zero, false
}

// has reports whether key is filled. Assumes mu.
func (t slotTable[V]) has(key string) bool {
	s := t[key]
	return s != nil && s.state == slotFilled
}

// filledLen counts the filled slots: in-flight ones are not results yet.
// Assumes mu.
func (t slotTable[V]) filledLen() int {
	n := 0
	for _, s := range t {
		if s.state == slotFilled {
			n++
		}
	}
	return n
}

type joinResult uint8

const (
	// joinFilled: the slot holds a kept result.
	joinFilled joinResult = iota
	// joinClaimed: the caller owns the slot and must compute and finish it.
	joinClaimed
	// joinWaited: another walk computed the slot while the caller waited; its
	// result (kept or not) is on the returned slot, which may have left the
	// table.
	joinWaited
	// joinCycle: waiting would never end — the caller, or a walk the owner is
	// (transitively) waiting on, owns the slot. Nothing was claimed.
	joinCycle
)

// joinLocked joins key in *table for w. mu must be held on entry; it is held on
// return, and released only while waiting.
func joinLocked[V any](mu *sync.Mutex, table *slotTable[V], key string, w *walk) (*slot[V], joinResult) {
	s := (*table)[key]
	if s == nil {
		return claimLocked(table, key, w, nil), joinClaimed
	}
	if s.state == slotFilled {
		return s, joinFilled
	}
	if !waitLocked(mu, &s.slotHeader, w) {
		return s, joinCycle
	}
	return s, joinWaited
}

// waitLocked blocks w until the in-flight slot h finishes, releasing mu
// meanwhile. It reports false, without waiting, when the wait would never end
// (waitCycle). mu must be held on entry; it is held on return.
func waitLocked(mu *sync.Mutex, h *slotHeader, w *walk) bool {
	if waitCycle(w, h) {
		return false
	}
	w.waitingOn = h
	mu.Unlock()
	<-h.done
	mu.Lock()
	w.waitingOn = nil
	return true
}

// claimReplacingLocked claims key for w over a filled slot that no longer
// answers the caller (a stale parse, say): the filled slot stays reachable as
// prev until the new computation is kept. The caller has checked that the
// current slot, if any, is filled. Assumes mu.
func claimReplacingLocked[V any](table *slotTable[V], key string, w *walk) *slot[V] {
	prev := (*table)[key]
	if prev != nil && prev.state != slotFilled {
		panic("codegen: claimReplacingLocked over an in-flight slot")
	}
	return claimLocked(table, key, w, prev)
}

func claimLocked[V any](table *slotTable[V], key string, w *walk, prev *slot[V]) *slot[V] {
	if *table == nil {
		*table = slotTable[V]{}
	}
	s := &slot[V]{slotHeader: slotHeader{done: make(chan struct{}), owner: w, state: slotInFlight}, prev: prev}
	(*table)[key] = s
	w.claims++
	return s
}

// waitCycle reports whether w waiting on h would never end: h's owner is w, or
// is waiting (transitively) on a slot w owns. Assumes mu.
func waitCycle(w *walk, h *slotHeader) bool {
	for h != nil {
		owner := h.owner
		if owner == nil {
			return false
		}
		if owner == w {
			return true
		}
		h = owner.waitingOn
	}
	return false
}

// finishLocked records s's result and releases its waiters. keep publishes it:
// the slot becomes filled wherever it is — a slot that invalidation already
// detached from *table stays detached. Otherwise the key reverts to s.prev, or
// to absent, provided *table still holds s. table must be the Module's CURRENT
// field, not one captured at claim time: invalidation may have replaced it.
// Assumes mu.
func finishLocked[V any](table *slotTable[V], key string, s *slot[V], value V, err error, keep bool) {
	if s.state != slotInFlight || s.owner == nil {
		panic("codegen: finishLocked on a finished slot")
	}
	s.value, s.err = value, err
	s.owner.claims--
	s.owner = nil
	if keep {
		s.state = slotFilled
		s.prev = nil
	} else {
		s.state = slotDropped
		if (*table)[key] == s {
			if s.prev != nil {
				(*table)[key] = s.prev
			} else {
				delete(*table, key)
			}
		}
		s.prev = nil
	}
	close(s.done)
}

// cellKey is the one key of a once-cell: a slot table memoizing a single
// Module-wide computation.
const cellKey = ""

// errComputationAbandoned finishes a claim whose computation panicked, so its
// waiters are released; the panic itself propagates to the claiming caller.
var errComputationAbandoned = errors.New("codegen: memoized computation abandoned")

// claimOutcome is a claim's finish verdict from its deferred finish: the
// error to hand its waiters and whether to keep the result. A computation that
// panicked (panicked != nil) is abandoned, never kept, whatever its named
// results hold; the caller re-panics after finishing.
func claimOutcome(err error, panicked any, keepOnSuccess bool) (error, bool) {
	if panicked != nil {
		return errComputationAbandoned, false
	}
	return err, keepOnSuccess && err == nil
}

// onceLocked returns key's kept result in *table, or computes it once: w
// claims the slot and runs compute without mu. keep decides whether the result
// is published; a result that is not is handed to the computation's waiters
// only, and a later caller computes again. w must be the walk compute runs on,
// so a waiter can see through this slot to what compute waits on; a Module-wide
// cell, whose computation joins only cells below it, passes a walk of its own.
// mu must be held on entry; it is held on return, panics included.
func onceLocked[V any](mu *sync.Mutex, table *slotTable[V], key string, w *walk, compute func() (V, error), keep func(V, error) bool) (V, error) {
	s, joined := joinLocked(mu, table, key, w)
	switch joined {
	case joinFilled, joinWaited:
		return s.value, s.err
	case joinCycle:
		var zero V
		return zero, fmt.Errorf("codegen: a memoized computation (key %q) waits on itself", key)
	}
	return runClaimedLocked(mu, table, key, s, compute, keep)
}

func runClaimedLocked[V any](mu *sync.Mutex, table *slotTable[V], key string, s *slot[V], compute func() (V, error), keep func(V, error) bool) (value V, err error) {
	mu.Unlock()
	completed := false
	defer func() {
		mu.Lock()
		if !completed {
			finishLocked(table, key, s, value, errComputationAbandoned, false)
			return
		}
		finishLocked(table, key, s, value, err, keep(value, err))
	}()
	value, err = compute()
	completed = true
	return value, err
}

// importCycleError reports an import cycle through dir, in the text the
// shipping importer has always used. dir is the cycle's canonical member
// (importCycleMember), not the one an analysis happened to enter first.
type importCycleError struct{ dir string }

// importCycle is the error for an import cycle met at dir.
func (m *Module) importCycle(dir string) error {
	return &importCycleError{dir: m.importCycleMember(dir)}
}

// importCycleMember names the import cycle met at dir canonically: the
// smallest dir of dir's strongly connected component in the module's source
// import graph (shippingImports' edges). The member an analysis enters first
// depends on where it started and, with analyses running side by side, on
// their interleaving; the component does not, so every analysis that meets
// the cycle names it alike. It runs only on the error path. Assumes a task's
// entry, and not m.mu.
func (m *Module) importCycleMember(dir string) string {
	external := map[string]bool{}
	imports := map[string][]string{}
	for stack := []string{dir}; len(stack) > 0; {
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := imports[d]; seen {
			continue
		}
		deps := m.shippingImports(d, external)
		imports[d] = deps
		stack = append(stack, deps...)
	}
	importers := map[string][]string{}
	for d, deps := range imports {
		for _, dep := range deps {
			importers[dep] = append(importers[dep], d)
		}
	}
	// dir's component: what dir reaches (imports' keys) that reaches dir.
	member := dir
	reached := map[string]bool{dir: true}
	for stack := []string{dir}; len(stack) > 0; {
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		member = min(member, d)
		for _, importer := range importers[d] {
			if !reached[importer] {
				reached[importer] = true
				stack = append(stack, importer)
			}
		}
	}
	return member
}

func (e *importCycleError) Error() string { return "import cycle through " + e.dir }
