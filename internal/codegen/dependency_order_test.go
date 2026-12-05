package codegen

import (
	"context"
	"go/types"
	"path/filepath"
	"slices"
	"testing"
)

// TestCachedPackageKeptAcrossEntryPoints pins #242 through the Module entry
// points in the order a walk's plan avoids: holder imports decl (caching it)
// before decl is analyzed itself. The cached decl must be kept, so holder stays
// cached and user sees one decl.T through holder and directly.
func TestCachedPackageKeptAcrossEntryPoints(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxkeep")
	dirHolder := makeSubPkg(t, tmp, "holder",
		"package holder\n\nimport \"gsxkeep/decl\"\n\ntype Props struct{ T decl.T }\n\ncomponent Card(p Props) {\n\t<div>{ p.T.N }</div>\n}\n",
	)
	dirDecl := makeSubPkg(t, tmp, "decl",
		"package decl\n\ntype T struct{ N int }\n\ncomponent Show(t T) {\n\t<span>{ t.N }</span>\n}\n",
	)
	dirUser := makeSubPkg(t, tmp, "user",
		"package user\n\nimport (\n\t\"gsxkeep/decl\"\n\t\"gsxkeep/holder\"\n)\n\ncomponent Page() {\n\t<holder.Card p={ holder.Props{T: decl.T{N: 1}} } />\n}\n",
	)
	m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxkeep"})
	if err != nil {
		t.Fatal(err)
	}
	cached := func() (decl, holder *types.Package) {
		return m.shippingTypes(dirDecl), m.shippingTypes(dirHolder)
	}

	if _, err := m.Package(dirHolder); err != nil {
		t.Fatal(err)
	}
	decl, holder := cached()
	if decl == nil || holder == nil {
		t.Fatal("Package(holder) did not cache holder and decl; fixture broken")
	}
	if _, err := m.Package(dirDecl); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Generate(dirDecl); err != nil {
		t.Fatal(err)
	}
	if gotDecl, gotHolder := cached(); gotDecl != decl || gotHolder != holder {
		t.Fatal("analyzing decl replaced its cached package or dropped holder; importers must stay bound to the cached decl")
	}
	res, err := m.Package(dirUser)
	if err != nil {
		t.Fatal(err)
	}
	if hasDiagErrors(res.Diags) {
		t.Fatalf("Package(user): %v", res.Diags)
	}
	if _, diags, err := m.Generate(dirUser); err != nil || hasDiagErrors(diags) {
		t.Fatalf("Generate(user): err=%v diags=%v", err, diags)
	}
}

// planOrder is a walk's plan order for dirs (shippingPlan.order), planned
// under a task's entry as planWalk plans it.
func planOrder(t *testing.T, m *Module, dirs []string) []string {
	t.Helper()
	exit, err := m.enterTask(steps(prologueRefresh | prologueExternal))
	if err != nil {
		t.Fatal(err)
	}
	defer exit()
	return m.planShipping(dirs).order
}

// TestDependencyOrder pins a walk's plan order (shippingPlan.order, which
// GenerateAll returns): every dir follows the dirs it imports — through .gsx
// imports, companion .go imports, and Go-only intermediaries outside the input
// — ties keep input order, input spellings are returned as given, and an
// import cycle terminates. On the same Module it pins the plan behind that
// order: its nodes, its import cycles, and the waits the scheduler runs them
// by.
func TestDependencyOrder(t *testing.T) {
	t.Parallel()
	tmp := tempModule(t, "gsxorder")
	comp := func(pkg, imports, body string) string {
		return "package " + pkg + "\n\n" + imports + "component C() {\n\t" + body + "\n}\n"
	}
	// Each edge kind has its own dependency, listed after its importer:
	// a -> za via a .gsx import, b -> zb via the Go-only shim, c -> zc via its
	// companion .go file. d imports a and b; x and y import each other.
	dirZA := makeSubPkg(t, tmp, "za", comp("za", "", "<p>za</p>"))
	dirZB := makeSubPkg(t, tmp, "zb", comp("zb", "", "<p>zb</p>"))
	dirZC := makeSubPkg(t, tmp, "zc", comp("zc", "", "<p>zc</p>"))
	dirA := makeSubPkg(t, tmp, "a", comp("a", "import \"gsxorder/za\"\n\n", "<za.C />"))
	writeFile(t, filepath.Join(tmp, "shim"), "shim.go", "package shim\n\nimport \"gsxorder/zb\"\n\nvar C = zb.C\n")
	dirB := makeSubPkg(t, tmp, "b", comp("b", "import \"gsxorder/shim\"\n\n", "<shim.C />"))
	dirC := makeSubPkg(t, tmp, "c", comp("c", "", "<p>c</p>"))
	writeFile(t, dirC, "dep.go", "package c\n\nimport \"gsxorder/zc\"\n\nvar _ = zc.C\n")
	dirD := makeSubPkg(t, tmp, "d", comp("d", "import (\n\t\"gsxorder/a\"\n\t\"gsxorder/b\"\n)\n\n", "<a.C /><b.C />"))
	dirX := makeSubPkg(t, tmp, "x", comp("x", "import \"gsxorder/y\"\n\n", "<y.C />"))
	dirY := makeSubPkg(t, tmp, "y", comp("y", "import \"gsxorder/x\"\n\n", "<x.C />"))
	// r imports p, and p and q, neither of them asked for, import each other.
	dirP := makeSubPkg(t, tmp, "p", comp("p", "import \"gsxorder/q\"\n\n", "<q.C />"))
	dirQ := makeSubPkg(t, tmp, "q", comp("q", "import \"gsxorder/p\"\n\n", "<p.C />"))
	dirR := makeSubPkg(t, tmp, "r", comp("r", "import \"gsxorder/p\"\n\n", "<p.C />"))
	dirShim := filepath.Join(tmp, "shim")

	m, err := Open(Options{ModuleRoot: tmp, ModulePath: "gsxorder"})
	if err != nil {
		t.Fatal(err)
	}
	spelledD := dirA + string(filepath.Separator) + ".." + string(filepath.Separator) + "d"
	if spelledD == dirD {
		t.Fatal("fixture: spelledD must differ from the clean dir")
	}
	input := []string{spelledD, dirC, dirX, dirY, dirZA, dirZB, dirZC, dirA, dirB, dirR}
	got := planOrder(t, m, input)
	want := []string{dirZA, dirA, dirZB, dirB, spelledD, dirZC, dirC, dirY, dirX, dirR}
	if !slices.Equal(got, want) {
		t.Fatalf("plan order:\n got %v\nwant %v", got, want)
	}

	// The plan behind that order: every uncached package of the closure, the
	// Go-only shim included, in the plan's post-order.
	exit, err := m.enterTask(steps(prologueRefresh | prologueExternal))
	if err != nil {
		t.Fatal(err)
	}
	plan := m.planShipping(input)
	exit()
	if !slices.Equal(plan.order, want) {
		t.Fatalf("plan order:\n got %v\nwant %v", plan.order, want)
	}
	var nodes []string
	for _, node := range plan.nodes {
		nodes = append(nodes, node.dir)
	}
	wantNodes := []string{dirZA, dirA, dirZB, dirShim, dirB, dirD, dirZC, dirC, dirY, dirX, dirQ, dirP, dirR}
	if !slices.Equal(nodes, wantNodes) {
		t.Fatalf("plan nodes:\n got %v\nwant %v", nodes, wantNodes)
	}
	node := func(dir string) planNode { return plan.nodes[plan.byDir[dir]] }
	dirsOf := func(ids []int) []string {
		var out []string
		for _, id := range ids {
			out = append(out, plan.nodes[id].dir)
		}
		return out
	}
	for _, tc := range []struct {
		dir                  string
		root, cyclic, inline bool
		waits                []string
	}{
		{dir: dirShim, waits: []string{dirZB}},
		{dir: dirB, root: true, waits: []string{dirShim}},
		{dir: dirD, root: true, waits: []string{dirA, dirB}},
		// x and y import each other: one cycle of roots, each a task that
		// waits on neither, since the cycle's error names it the same way
		// whichever enters it first.
		{dir: dirY, root: true, cyclic: true},
		{dir: dirX, root: true, cyclic: true},
		// p and q are a cycle no one asked for: never tasks, analyzed inline
		// by r, the first package that imports them.
		{dir: dirQ, cyclic: true, inline: true},
		{dir: dirP, cyclic: true, inline: true},
		{dir: dirR, root: true},
	} {
		got := node(tc.dir)
		if got.root != tc.root || got.cyclic != tc.cyclic || got.inline != tc.inline {
			t.Errorf("%s: root=%v cyclic=%v inline=%v, want %v %v %v",
				filepath.Base(tc.dir), got.root, got.cyclic, got.inline, tc.root, tc.cyclic, tc.inline)
		}
		if !tc.inline && !slices.Equal(dirsOf(got.waits), tc.waits) {
			t.Errorf("%s waits on %v, want %v", filepath.Base(tc.dir), dirsOf(got.waits), tc.waits)
		}
	}
	if tasks := dirsOf(plan.tasks()); slices.Contains(tasks, dirP) || slices.Contains(tasks, dirQ) {
		t.Errorf("tasks %v include an inline cycle member", tasks)
	}

	// Run the plan: re-entering a cycle, rooted (x, y) or not (p, q), is
	// planned work, and the plan is current, so nothing runs unplanned.
	m.Packages(context.Background(), input, nil)
	if c := m.IndexCounters(); c.UnplannedImports != 0 || c.PlannedAnalyses != len(plan.tasks()) {
		t.Errorf("UnplannedImports = %d, PlannedAnalyses = %d; want 0 and %d", c.UnplannedImports, c.PlannedAnalyses, len(plan.tasks()))
	}

	// One distinct dir comes back as given, every spelling kept.
	if got := planOrder(t, m, []string{spelledD, dirD}); !slices.Equal(got, []string{spelledD, dirD}) {
		t.Fatalf("single dir: got %v", got)
	}

	// Warm: once packages are cached the walk stops at them, and every input
	// dir is still returned. x and y form a cycle, so their Generate errors.
	for _, dir := range got {
		_, _, _ = m.Generate(dir)
	}
	warm := planOrder(t, m, input)
	if !slices.Equal(slices.Sorted(slices.Values(warm)), slices.Sorted(slices.Values(input))) {
		t.Fatalf("warm plan order lost or duplicated dirs:\n got %v\ninput %v", warm, input)
	}
}
