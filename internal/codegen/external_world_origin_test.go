package codegen

import (
	"testing"
)

// TestExternalWorldOriginFollowsWholeModuleGraph pins what the world key knows
// about WHERE a project's packages resolve from. The origin used to hash only
// the go.mod lines that named a composed package; the adversarial review probed
// what that misses and found it serves stale types with no signal: bumping a
// DEPENDENCY of a composed package (or swapping its replace target) changes the
// types that package is built from while touching no admitted line, so the
// cached world stayed keyed and stayed fresh — and emitted different .x.go
// bytes depending only on cache warmth. Hashing the whole file makes any
// resolution change re-key, which is the only rule that is right by
// construction rather than by enumeration.
func TestExternalWorldOriginFollowsWholeModuleGraph(t *testing.T) {
	const base = "module example.com/app\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => /elsewhere/gsx\n"
	const composed = base + "\nrequire github.com/jackielii/structpages v1.0.0\n"
	// The transitive dependency of the composed package: no line here names a
	// composed path, which is exactly what the old relevance filter ignored.
	const depBumped = composed + "\nrequire github.com/jackielii/ctxkey v1.0.1 // indirect\n"
	const depBumpedNewer = composed + "\nrequire github.com/jackielii/ctxkey v1.2.0 // indirect\n"

	originOf := func(t *testing.T, gomod, gosum string, vendored bool) string {
		t.Helper()
		root := t.TempDir()
		writeFile(t, root, "go.mod", gomod)
		if gosum != "" {
			writeFile(t, root, "go.sum", gosum)
		}
		return sharedWorldOrigin(root, nil, vendored)
	}

	if originOf(t, depBumped, "", false) == originOf(t, depBumpedNewer, "", false) {
		t.Fatal("bumping a composed package's transitive dependency did not change the world origin")
	}
	if originOf(t, base, "", false) == originOf(t, composed, "", false) {
		t.Fatal("adding a composed require did not change the world origin")
	}
	// go.sum content participates: a same-version re-resolution with different
	// bytes must not reuse a world.
	if originOf(t, composed, "h1:aaa\n", false) == originOf(t, composed, "h1:bbb\n", false) {
		t.Fatal("differing go.sum content did not change the world origin")
	}

	// Vendoring forfeits content hashing entirely: go.mod does not constrain
	// what is in vendor/, so two roots with identical files must not share.
	vendoredA := originOf(t, composed, "", true)
	vendoredB := originOf(t, composed, "", true)
	if vendoredA == vendoredB {
		t.Fatal("two vendored roots with identical go.mod share one world origin: vendor/ contents are not keyed by anything else")
	}
	if vendoredA == originOf(t, composed, "", false) {
		t.Fatal("a vendored root and an unvendored root with identical go.mod share one world origin")
	}
}
