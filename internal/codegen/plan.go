package codegen

import (
	"path/filepath"
	"sort"
)

// A shippingPlan is a walk's work, planned before any of it runs (parallel
// analysis design, section 4.2): one node per module-local package of the
// roots' uncached shipping closure, with the imports between them. The
// scheduler (scheduler.go) runs the nodes as tasks, a node once every node it
// waits on has finished.
//
// The plan is the shipping universe only. Declaration checks — a call site's
// target declarations, the configured renderers — depend on which imports
// carry component call sites, which only the analysis knows, so they stay
// joins inside the task that needs them.
type shippingPlan struct {
	nodes []planNode
	byDir map[string]int
	// order is DependencyOrder's answer: the roots, every input spelling of
	// each, dependencies first.
	order []string
	// external holds the external packages the uncached closure imports, for
	// prefetchExternal; true: checked with bodies.
	external map[string]bool
	// epoch is the analysis gate's mutation count when the plan was made,
	// under the planning task's entry. Any mutation since — an edit applied, a
	// refresh, an ephemeral analysis — may have changed the imports the plan
	// was made from, evicted work it counted on, or made a package reach a
	// cycle, so the plan is stale. A plan of roots alone (rootsOnlyPlan) has
	// no edges to go stale and never does.
	epoch     uint64
	epochless bool
}

// planNode is one package of a plan.
type planNode struct {
	dir string
	// root: the walk asked for dir's result. A root that another node imports
	// is still one node, with the root's purpose, so its importers bind to the
	// retained analysis (claimShippingRoot) exactly as they do in serial order.
	root bool
	// order is dir's position in DependencyOrder's visit (post-order):
	// the scheduler's priority. At one worker the tasks run in this order.
	order int
	// deps are the nodes dir imports.
	deps []int
	// scc is dir's strongly connected component; cyclic reports that the
	// component is an import cycle.
	scc    int
	cyclic bool
	// inline: dir is in an import cycle and not a root. It is never a task: the
	// first analysis to import it analyzes it inline, as serial order does, so
	// the cycle is entered where serial order enters it.
	inline bool
	// serial: dir's analysis can reach an import cycle. A cycle's error is not
	// kept (analyze), so every analysis reaching it enters it again, and the
	// member it enters first names the cycle. Serial tasks run one at a time,
	// in plan order, so each enters the cycle exactly as serial order would.
	serial bool
	// imported: another node of the plan imports dir.
	imported bool
	// waits are the tasks that must finish before this one starts.
	waits []int
}

// planShipping plans the shipping work of analyzing dirs. It visits exactly
// what DependencyOrder always visited — the uncached closure, through
// shippingImports, deps in sorted order, roots in input order — so a node's
// order is its DependencyOrder position. Assumes a task's entry.
func (m *Module) planShipping(dirs []string) *shippingPlan {
	p := &shippingPlan{
		byDir:    map[string]int{},
		external: map[string]bool{},
		epoch:    m.gate.mutations(),
	}
	spellings := make(map[string][]string, len(dirs))
	roots := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		clean := filepath.Clean(dir)
		if _, seen := spellings[clean]; !seen {
			roots = append(roots, clean)
		}
		spellings[clean] = append(spellings[clean], dir)
	}

	visited := map[string]bool{}
	edges := map[string][]string{}
	var visit func(string)
	visit = func(dir string) {
		if visited[dir] {
			return
		}
		visited[dir] = true
		// A cached package needs no import-time check, and neither do its
		// dependencies: invalidating a dependency drops its importers too, so
		// they are all cached. A cached root is still a node: its result is
		// what the walk asked for.
		m.mu.Lock()
		cached := m.pkgTypes.has(dir)
		m.mu.Unlock()
		if !cached {
			deps := m.shippingImports(dir, p.external)
			edges[dir] = deps
			for _, dep := range deps {
				visit(dep)
			}
		}
		_, root := spellings[dir]
		if !cached || root {
			p.byDir[dir] = len(p.nodes)
			p.nodes = append(p.nodes, planNode{dir: dir, root: root, order: len(p.nodes)})
		}
		p.order = append(p.order, spellings[dir]...)
	}
	for _, dir := range roots {
		visit(dir)
	}
	for i := range p.nodes {
		for _, dep := range edges[p.nodes[i].dir] {
			if j, ok := p.byDir[dep]; ok {
				p.nodes[i].deps = append(p.nodes[i].deps, j)
			}
		}
	}
	p.components()
	p.connect()
	return p
}

// components finds the plan's strongly connected components (Tarjan) and
// marks the import cycles, the cycle members that are not roots (inline), and
// every node whose analysis can reach a cycle (serial).
func (p *shippingPlan) components() {
	n := len(p.nodes)
	index := make([]int, n)
	low := make([]int, n)
	onStack := make([]bool, n)
	for i := range index {
		index[i] = -1
	}
	var stack []int
	next, comps := 0, 0
	var connect func(int)
	connect = func(v int) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range p.nodes[v].deps {
			if index[w] < 0 {
				connect(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] != index[v] {
			return
		}
		var members []int
		for {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			onStack[w] = false
			members = append(members, w)
			if w == v {
				break
			}
		}
		for _, w := range members {
			p.nodes[w].scc = comps
			p.nodes[w].cyclic = len(members) > 1
			p.nodes[w].inline = len(members) > 1 && !p.nodes[w].root
		}
		comps++
	}
	for v := range p.nodes {
		if index[v] < 0 {
			connect(v)
		}
	}

	importers := make([][]int, n)
	for v := range p.nodes {
		for _, w := range p.nodes[v].deps {
			importers[w] = append(importers[w], v)
			p.nodes[w].imported = true
		}
	}
	var queue []int
	for v := range p.nodes {
		if p.nodes[v].cyclic {
			p.nodes[v].serial = true
			queue = append(queue, v)
		}
	}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, w := range importers[v] {
			if !p.nodes[w].serial {
				p.nodes[w].serial = true
				queue = append(queue, w)
			}
		}
	}
}

// connect sets every task's waits: the tasks it imports, through any inline
// cycle members, outside its own component; and, for a serial task, the
// serial task before it. Every wait is on a task earlier in order — an import
// across components finishes earlier in post-order — so the waits cannot
// deadlock.
func (p *shippingPlan) connect() {
	prevSerial := -1
	for v := range p.nodes {
		node := &p.nodes[v]
		if node.inline {
			continue
		}
		waits := map[int]bool{}
		seen := map[int]bool{v: true}
		stack := append([]int(nil), node.deps...)
		for len(stack) > 0 {
			w := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[w] {
				continue
			}
			seen[w] = true
			dep := p.nodes[w]
			if dep.inline {
				stack = append(stack, dep.deps...)
				continue
			}
			if dep.scc != node.scc {
				waits[w] = true
			}
		}
		if node.serial {
			if prevSerial >= 0 {
				waits[prevSerial] = true
			}
			prevSerial = v
		}
		for w := range waits {
			if p.nodes[w].order >= node.order {
				panic("codegen: a plan task waits on a later task")
			}
			node.waits = append(node.waits, w)
		}
		sort.Ints(node.waits)
	}
}

// tasks returns the plan's tasks in order.
func (p *shippingPlan) tasks() []int {
	out := make([]int, 0, len(p.nodes))
	for v, node := range p.nodes {
		if !node.inline {
			out = append(out, v)
		}
	}
	return out
}
