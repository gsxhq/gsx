package codegen

import (
	"errors"
	"go/types"
	"sync"
	"testing"
	"time"
)

// TestSlotJoinProtocol pins the slot primitive's join and finish rules on a
// bare table: no Module is opened.
func TestSlotJoinProtocol(t *testing.T) {
	var mu sync.Mutex
	lock := func() func() { mu.Lock(); return mu.Unlock }

	t.Run("claim, keep, then filled", func(t *testing.T) {
		defer lock()()
		var table slotTable[int]
		w := &walk{}
		s, r := joinLocked(&mu, &table, "a", w)
		if r != joinClaimed || w.claims != 1 {
			t.Fatalf("first join = %v, claims %d; want claimed, 1", r, w.claims)
		}
		if _, ok := table.filled("a"); ok {
			t.Fatal("an in-flight slot reads as filled")
		}
		finishLocked(&table, "a", s, 7, nil, true)
		if w.claims != 0 {
			t.Fatalf("claims after finish = %d", w.claims)
		}
		got, r := joinLocked(&mu, &table, "a", &walk{})
		if r != joinFilled || got.value != 7 {
			t.Fatalf("second join = %v %d; want filled 7", r, got.value)
		}
		w.done()
	})

	t.Run("not kept: key reverts, error reaches the waiter", func(t *testing.T) {
		var table slotTable[int]
		owner := &walk{}
		mu.Lock()
		s, _ := joinLocked(&mu, &table, "a", owner)
		mu.Unlock()

		waiter := &walk{}
		type joined struct {
			s *slot[int]
			r joinResult
		}
		out := make(chan joined)
		go func() {
			mu.Lock()
			s, r := joinLocked(&mu, &table, "a", waiter)
			mu.Unlock()
			out <- joined{s, r}
		}()
		waitFor(t, &mu, func() bool { return waiter.waitingOn == &s.slotHeader })

		boom := errors.New("boom")
		mu.Lock()
		finishLocked(&table, "a", s, 0, boom, false)
		mu.Unlock()
		got := <-out
		if got.r != joinWaited || got.s.err != boom || got.s.state != slotDropped {
			t.Fatalf("waiter got %v err=%v state=%v; want waited boom dropped", got.r, got.s.err, got.s.state)
		}
		defer lock()()
		if _, present := table["a"]; present {
			t.Fatal("a dropped slot stayed in the table")
		}
		if waiter.waitingOn != nil {
			t.Fatal("the waiter still records the slot it waited on")
		}
		if _, r := joinLocked(&mu, &table, "a", &walk{}); r != joinClaimed {
			t.Fatalf("join after a dropped result = %v; want a fresh claim", r)
		}
	})

	t.Run("replacement: prev restored when not kept, released when kept", func(t *testing.T) {
		defer lock()()
		var table slotTable[string]
		w := &walk{}
		first, _ := joinLocked(&mu, &table, "f", w)
		finishLocked(&table, "f", first, "v1", nil, true)

		second := claimReplacingLocked(&table, "f", w)
		finishLocked(&table, "f", second, "", errors.New("parse error"), false)
		if got, ok := table.filled("f"); !ok || got != "v1" {
			t.Fatalf("after a failed replacement, filled = %q %v; want v1", got, ok)
		}

		third := claimReplacingLocked(&table, "f", w)
		finishLocked(&table, "f", third, "v2", nil, true)
		if got, _ := table.filled("f"); got != "v2" || third.prev != nil {
			t.Fatalf("after a kept replacement, filled = %q, prev kept = %v", got, third.prev != nil)
		}
		w.done()
	})

	t.Run("detached by invalidation: kept result is not republished", func(t *testing.T) {
		defer lock()()
		table := slotTable[int]{}
		w := &walk{}
		s, _ := joinLocked(&mu, &table, "a", w)
		table = slotTable[int]{} // a whole-scope invalidation replaces the table
		finishLocked(&table, "a", s, 1, nil, true)
		if _, present := table["a"]; present {
			t.Fatal("a slot detached by invalidation was republished")
		}
		if s.state != slotFilled {
			t.Fatal("the detached computation's own waiters lost its kept result")
		}

		table = slotTable[int]{}
		s, _ = joinLocked(&mu, &table, "b", w)
		replacement, _ := joinLocked(&mu, &table, "c", w)
		delete(table, "b") // a scoped invalidation deletes the key
		finishLocked(&table, "b", s, 0, errors.New("x"), false)
		finishLocked(&table, "c", replacement, 2, nil, true)
		if _, present := table["b"]; present {
			t.Fatal("a dropped, detached slot was reinserted")
		}
		w.done()
	})

	t.Run("cycles: own claim and a wait-for chain", func(t *testing.T) {
		var table slotTable[int]
		a, b := &walk{}, &walk{}
		mu.Lock()
		sa, _ := joinLocked(&mu, &table, "A", a)
		sb, _ := joinLocked(&mu, &table, "B", b)
		if _, r := joinLocked(&mu, &table, "A", a); r != joinCycle {
			t.Fatalf("a walk joining its own in-flight slot = %v; want cycle", r)
		}
		mu.Unlock()

		// b blocks on A (owned by a); a joining B must then see the cycle
		// instead of blocking forever.
		blocked := make(chan joinResult)
		go func() {
			mu.Lock()
			_, r := joinLocked(&mu, &table, "A", b)
			mu.Unlock()
			blocked <- r
		}()
		waitFor(t, &mu, func() bool { return b.waitingOn == &sa.slotHeader })
		mu.Lock()
		if _, r := joinLocked(&mu, &table, "B", a); r != joinCycle {
			t.Fatalf("joining a slot whose owner waits on us = %v; want cycle", r)
		}
		finishLocked(&table, "A", sa, 1, nil, true)
		mu.Unlock()
		if r := <-blocked; r != joinWaited {
			t.Fatalf("b's wait ended with %v; want waited", r)
		}
		mu.Lock()
		finishLocked(&table, "B", sb, 2, nil, true)
		mu.Unlock()
		a.done()
		b.done()
	})

	t.Run("a leaked claim is reported", func(t *testing.T) {
		defer lock()()
		var table slotTable[int]
		w := &walk{}
		joinLocked(&mu, &table, "a", w)
		defer func() {
			if recover() == nil {
				t.Fatal("walk.done did not report an unfinished claim")
			}
		}()
		w.done()
	})

	t.Run("once-cell: kept result is reused, dropped one is recomputed", func(t *testing.T) {
		defer lock()()
		var table slotTable[int]
		calls := 0
		compute := func() (int, error) { calls++; return calls, errors.New("transient") }
		for range 2 {
			if _, err := onceLocked(&mu, &table, cellKey, &walk{}, compute, keepSuccess[int]); err == nil {
				t.Fatal("want the transient error")
			}
		}
		if calls != 2 || len(table) != 0 {
			t.Fatalf("dropped results: %d computations, table %v; want 2, empty", calls, table)
		}
		for range 2 {
			if v, _ := onceLocked(&mu, &table, cellKey, &walk{}, compute, keepAlways[int]); v != 3 {
				t.Fatalf("kept result = %d, want 3", v)
			}
		}
		if calls != 3 {
			t.Fatalf("a kept result was recomputed: %d computations", calls)
		}
	})

	t.Run("once-cell: a panicking computation releases its slot", func(t *testing.T) {
		var table slotTable[int]
		func() {
			defer lock()()
			defer func() {
				if recover() == nil {
					t.Fatal("the panic did not propagate")
				}
			}()
			onceLocked(&mu, &table, cellKey, &walk{}, func() (int, error) { panic("boom") }, keepAlways[int])
		}()
		defer lock()()
		if len(table) != 0 {
			t.Fatal("an abandoned computation stayed in the table")
		}
	})

	if got := (&importCycleError{dir: "/m/a"}).Error(); got != "import cycle through /m/a" {
		t.Fatalf("importCycleError text = %q", got)
	}
}

// waitFor polls cond under mu until it holds, failing after a few seconds.
func waitFor(t *testing.T, mu *sync.Mutex, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		ok := cond()
		mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
		time.Sleep(time.Millisecond)
	}
}

// filledSlot returns a finished, kept slot holding v, for seeding hand-built
// tables.
func filledSlot[V any](v V) *slot[V] {
	done := make(chan struct{})
	close(done)
	return &slot[V]{slotHeader: slotHeader{done: done, state: slotFilled}, value: v}
}

// shippingTypes returns dir's published shipping package, nil when none is
// filled.
func (m *Module) shippingTypes(dir string) *types.Package {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, _ := m.pkgTypes.filled(dir)
	return p
}

// goAnalysis returns dir's retained Go-only analysis, nil when none is filled.
func (m *Module) goAnalysis(dir string) *goPackageAnalysis {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, _ := m.goPkgAnalyses.filled(dir)
	return a
}

// targetTypes returns dir's exact-declaration package, nil when none is
// filled.
func (m *Module) targetTypes(dir string) *types.Package {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, _ := m.targetDeclTypes.filled(dir)
	return p
}
