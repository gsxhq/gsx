package codegen

import (
	"fmt"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/mod/modfile"
)

// The external world (external_world.go) owns its OWN FileSet, which is never
// rebuilt: it only grows as packages are typed. That FileSet reserves a Pos
// range far above anything a per-Module FileSet reaches (sharedWorldBase),
// which makes the two ranges disjoint. A Pos therefore identifies its owner
// numerically — see positionResolver — and asking the wrong FileSet yields an
// INVALID position rather than a plausible wrong one, so a mis-routed lookup
// fails loudly in tests instead of corrupting go-to-definition.
const sharedWorldBase = 1 << 40

// fileStamp is a file's identity for freshness checking: the same
// size+modtime pair the launcher digest cache uses, for the same reason (a
// rewrite always moves at least one of them).
type fileStamp struct {
	path  string
	size  int64
	mtime int64
}

// projectLoads counts every packages.Load call issued by this process from
// anywhere in internal/codegen. It is incremented in exactly one place —
// loadPackages, the package's sole caller of packages.Load — so a new load
// site cannot forget it (see loadpackages.go and
// TestProjectLoadsHasOneLoadSite). One counter across every call site because
// the invariant it pins is process-wide: "how many go-list loads did this
// process issue," not which call site issued them.
// Tests use it to pin the go-list call budget of warm edit cycles — a `.go`
// edit must trigger a small, dir-count-independent number of loads, not one
// per directory. See TestWatchSession_EditLoadBudget.
var projectLoads atomic.Uint64

// ProjectLoadCalls returns the process-wide count of packages.Load
// invocations issued by internal/codegen.
func ProjectLoadCalls() uint64 { return projectLoads.Load() }

// sharedWorldOrigin describes WHERE this module root resolves the world's
// packages from. Without it two roots that resolve the same import path to
// different code would share one cache entry, and the second would be served
// the first's types — the entry would even pass sharedWorld.fresh, because the
// stamps it checks belong to the other directory and are genuinely unchanged.
//
// It hashes EVERY resolution directive of go.mod plus the whole go.sum, not
// the lines that mention a composed package. Filtering by relevance was wrong
// in a way only a probe found: a version bump or replace swap of a DEPENDENCY
// of a composed package changes what that package's types are built from while
// touching no line the filter admitted, so the cached world stayed keyed,
// stayed fresh (the old target's files are unchanged), and served types the
// compiler no longer agreed with — including silently different emitted bytes
// when the change altered a filter's arity or a renderer's type. Hashing the
// resolution wholesale is right by construction rather than by enumeration:
// any go.mod edit that can move any dependency re-keys every world for this
// root.
//
// The one directive deliberately EXCLUDED is `module` — the main module's own
// path. A world holds no main-module code (back-edging externals are rejected before typing), so the
// name this root gives itself cannot change what is in one; including it would
// give every project its own private world and give up the cross-root sharing
// that is the whole point (two roots that resolve the gsx runtime identically
// must share its closure — TestExternalClosureLoadsOncePerProcess).
// Filesystem replace targets are resolved to absolute paths, because two roots
// can spell the same relative target and mean different directories.
//
// Two situations forfeit content hashing and bind the key to the module root
// instead — losing cross-root sharing, never correctness:
//
//   - a Go workspace (GOWORK), which redirects resolution in ways go.mod does
//     not record;
//   - vendoring, where packages resolve out of vendor/ and go.mod does not
//     constrain their contents at all. Two worktrees of one vendored project
//     have byte-identical go.mod files and may hold different vendored code —
//     probed on this branch, and it emitted the wrong .x.go bytes. PR #178's
//     commit message claimed this guard; it was never in the tree.
func sharedWorldOrigin(moduleRoot string, buildEnv []string, vendored bool) string {
	if work := environmentValue(buildEnv, "GOWORK"); work != "" && work != "off" {
		return moduleRoot
	}
	if vendored {
		return moduleRoot
	}
	data, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil {
		return moduleRoot
	}
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return moduleRoot
	}
	var b strings.Builder
	if f.Go != nil {
		// The main module's language version participates in module-graph
		// pruning, so it can change the build list.
		fmt.Fprintf(&b, "go\x00%s\n", f.Go.Version)
	}
	if f.Toolchain != nil {
		fmt.Fprintf(&b, "toolchain\x00%s\n", f.Toolchain.Name)
	}
	for _, r := range f.Require {
		if r.Mod.Path != "" {
			fmt.Fprintf(&b, "require\x00%s\x00%s\n", r.Mod.Path, r.Mod.Version)
		}
	}
	for _, r := range f.Replace {
		if r.Old.Path == "" {
			continue
		}
		target := r.New.Path
		if r.New.Version == "" && !filepath.IsAbs(target) {
			// A filesystem replace is relative to the module root: the same
			// line in two roots names two directories.
			target = filepath.Clean(filepath.Join(moduleRoot, target))
		}
		fmt.Fprintf(&b, "replace\x00%s\x00%s\x00%s\x00%s\n", r.Old.Path, r.Old.Version, target, r.New.Version)
	}
	for _, e := range f.Exclude {
		fmt.Fprintf(&b, "exclude\x00%s\x00%s\n", e.Mod.Path, e.Mod.Version)
	}
	// go.sum pins the CONTENT of every versioned module in the graph, so a
	// re-resolution that keeps the version strings but changes the bytes (a
	// republished tag, a different GOPROXY) still re-keys.
	if sum, sumErr := os.ReadFile(filepath.Join(moduleRoot, "go.sum")); sumErr == nil {
		b.WriteString("\x00go.sum\x00")
		b.Write(sum)
	}
	return b.String()
}

// moduleIsVendored reports whether this module may resolve packages from
// vendor/. In production the answer always comes from the frozen
// GoCommandContext, which every non-Bundle Open captures, and whose rule is the
// EXISTENCE OF A vendor/ DIRECTORY (moduleVendorDir) — deliberately broader
// than cmd/go's own activation rule, which additionally wants vendor/modules.txt
// and go >= 1.14. The modules.txt stat below is the no-goContext fallback and is
// unreachable for any Module that keys an external world: only Bundle
// Modules have a nil goContext, and a Bundle short-circuits externalImporter
// before any world is keyed.
//
// The two tests disagree on a root that has vendor/ without modules.txt, and
// that is fine in both directions: a true answer binds the origin to the module
// root, which costs cross-root sharing and can never alias; a false answer
// content-hashes go.mod, which is exactly right when cmd/go is not in vendor
// mode. Both err toward binding or toward the correct key, never toward
// serving one root another root's types.
func (m *Module) moduleIsVendored() bool {
	if m.goContext != nil {
		return m.goContext.vendorDir
	}
	_, err := os.Stat(filepath.Join(m.opts.ModuleRoot, "vendor", "modules.txt"))
	return err == nil
}

// positionResolver builds a resolver over an IMMUTABLE pair of FileSets. The
// two reserve disjoint Pos ranges (see sharedWorldBase), so the owner is
// decided numerically — no package lookup, and no way to silently read one
// FileSet's Pos as the other's.
//
// The resolver must always be a closure over fsets captured at one instant,
// never a live read of Module fields: a retained resolver (the LSP keeps
// PackageResult snapshots across analyses) racing rebuildFset would otherwise
// read a REPLACED fset and return a plausible-looking position in the wrong
// file — the adversarial review demonstrated exactly that, in both Pos ranges.
func positionResolver(skel, shared *token.FileSet) func(token.Pos) token.Position {
	return func(pos token.Pos) token.Position {
		if pos >= token.Pos(sharedWorldBase) {
			if shared != nil {
				return shared.Position(pos)
			}
			return token.Position{}
		}
		if skel != nil {
			return skel.Position(pos)
		}
		return token.Position{}
	}
}

// positionResolverPhysical is positionResolver without //line adjustment —
// PositionFor(pos, false) — for consumers that need the physical file (the
// LSP's generated-output fallback).
func positionResolverPhysical(skel, shared *token.FileSet) func(token.Pos) token.Position {
	return func(pos token.Pos) token.Position {
		if pos >= token.Pos(sharedWorldBase) {
			if shared != nil {
				return shared.PositionFor(pos, false)
			}
			return token.Position{}
		}
		if skel != nil {
			return skel.PositionFor(pos, false)
		}
		return token.Position{}
	}
}

// snapshotSharedFset reads the external world FileSet under m.mu for capture
// into a result snapshot.
func (m *Module) snapshotSharedFset() *token.FileSet {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.worldFset
}

// positionFor is the during-analysis resolver (filter harvest and friends run
// in a task, where m.fset is stable: only a mutation replaces it). Both fields are read under m.mu;
// snapshots published to callers that outlive the analysis must use
// positionResolver instead.
func (m *Module) positionFor(pos token.Pos) token.Position {
	m.mu.Lock()
	skel, shared := m.fset, m.worldFset
	m.mu.Unlock()
	return positionResolver(skel, shared)(pos)
}
