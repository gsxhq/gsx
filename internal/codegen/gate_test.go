package codegen

import (
	"testing"
	"time"
)

// TestAnalysisGate pins the gate's contract without opening a Module: tasks
// share it, a mutation excludes them, a pending mutation stops new tasks
// (writer preference) and is visible to a scheduler, tryMutation never waits,
// and the epoch counts mutations.
func TestAnalysisGate(t *testing.T) {
	const settle = 20 * time.Millisecond
	entered := func(enter func()) <-chan struct{} {
		ch := make(chan struct{})
		go func() { enter(); close(ch) }()
		return ch
	}
	blocked := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return false
		case <-time.After(settle):
			return true
		}
	}

	t.Run("tasks share", func(t *testing.T) {
		var g analysisGate
		g.enterTask()
		if blocked(entered(g.enterTask)) {
			t.Fatal("a second task waited on a running one")
		}
		if g.tryMutation() {
			t.Fatal("tryMutation entered while tasks run")
		}
		g.exitTask()
		g.exitTask()
		if !g.tryMutation() {
			t.Fatal("tryMutation failed on a free gate")
		}
		g.exitMutation()
	})

	t.Run("mutation excludes tasks", func(t *testing.T) {
		var g analysisGate
		g.enterMutation()
		task := entered(g.enterTask)
		if !blocked(task) {
			t.Fatal("a task entered during a mutation")
		}
		if g.tryMutation() {
			t.Fatal("tryMutation entered during a mutation")
		}
		g.exitMutation()
		<-task
		g.exitTask()
	})

	t.Run("pending mutation stops new tasks", func(t *testing.T) {
		var g analysisGate
		g.enterTask() // a running task
		mutation := entered(g.enterMutation)
		if !blocked(mutation) {
			t.Fatal("a mutation entered while a task runs")
		}
		if !g.mutationPending() {
			t.Fatal("mutationPending is false while a mutation waits")
		}
		late := entered(g.enterTask)
		if !blocked(late) {
			t.Fatal("a new task entered ahead of a pending mutation")
		}
		g.exitTask() // the running task finishes: the mutation runs, alone
		<-mutation
		if !g.mutationPending() {
			t.Fatal("mutationPending is false while the mutation runs")
		}
		if !blocked(late) {
			t.Fatal("a task entered during the mutation")
		}
		before := g.mutations()
		g.exitMutation()
		<-late
		if got := g.mutations(); got != before+1 {
			t.Fatalf("mutations() = %d, want %d", got, before+1)
		}
		if g.mutationPending() {
			t.Fatal("mutationPending is true once the mutation exited")
		}
		g.exitTask()
	})
}
