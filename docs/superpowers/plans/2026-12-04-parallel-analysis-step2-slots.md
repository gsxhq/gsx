# Parallel analysis step 2: slots and per-package errors

Spec: `docs/superpowers/specs/2026-12-04-parallel-analysis-design.md`, section 7, step 2. One worker; `analysisMu` stays, and step 3 (gate, plan, scheduler) is out of scope. The structures here are the ones step 3 uses unchanged.

## Decisions (maintainer, 2026-12-04)

1. **Per-package errors are accepted and pinned.** The walk-wide error latch goes away. In failing cases this changes diagnostics:
   - a clean sibling of a failing import is cached instead of poisoned;
   - after a target-only failure, each clean sibling imported later loses its `could not import` line and its `component target could not be resolved` line (a configured-only failure's text is unchanged: the configured resolver's errors never reached the latch);
   - a cached Go analysis carries its own import's error;
   - with two failing siblings, each `could not import` line carries that sibling's own error, not the first one's.

   Clean modules stay byte-identical. Each change is pinned by a fixture row.
2. **The Go double check is fixed first, in its own PR.** The `withInfo` re-check publishes a second `*types.Package` for a Go-only package, which breaks invariant 4.4 #1.
3. **The configured-state prelude is deferred to step 3.** Step 2 only once-guards the configured cells. A prelude can raise `DeclarationPackagesChecked` in requests whose root fails early, and resolving per-dir tables up front needs step 3's plan.

## Corrections to the spec, from the code

- **`AnalysesInFlightMax` does not exist yet.** Step 2 adds it. It is kept per Module, because Module-backed tests run with `-parallel 4`, and `IndexCounters.Add` takes the max.
- **Today's cycle error is the last one detected** (`module_importer.go:222`, assignment), not the first. Each frame records its first source error but its last cycle error, so the error text is unchanged.
- **`pkgResults` has the same identity hazard as the maps in spec section 3** (a `PackageResult`, a shard, a Keyer). It gets a slot (T13).
- **`dirFuncTbls` is missing from the spec too.** It is once-guarded (T11).
- **`configuredDeclTypes` is written without `m.mu`** (`renderer_decls.go:44`, `:184`). That is a latent race, fixed in T9.
- **`targetDeclProvenance` is written by every analysis, private and ephemeral included.** It stays last-writer-wins under step 3's exclusive gate; it can later move into the slot value.
- **The parse cache keeps one live entry per path, with a once-guard on (path, hash, classifier).** Keying by (path, hash) would keep entries across an ephemeral analysis or an undo and lower `GSXParses`. A failed parse restores the previous entry, as today.
- **A slot that ends in a cycle error hands it to its waiters.** The error text names the dir where the owner entered the cycle. Step 3's plan-time cut must keep that unreachable, or waiters must re-join on a cycle error.

## Design

### `walk`

A `walk` is per entry-point call and per goroutine. It is passed down the call chain and never stored on the Module. Fields:

- `shipStack map[string]bool`: today's `moduleImporter.seen`.
- `waitingOn *slotHeader`: guarded by `m.mu`.
- `claims int`.
- `depth int`.

Entry points `defer w.done()`, which panics if a claimed slot leaked.

### Slot primitive (`slot.go`)

Types:

- `slotHeader{done chan struct{}; owner *walk; state}`
- `slot[V]{slotHeader; value V; err error; prev *slot[V]}`
- `slotTable[V]`: always guarded by `m.mu`, created lazily.

`joinLocked` returns one of:

- **filled**;
- **claimed**: compute on the caller's goroutine without `m.mu`;
- **cycle**: the owner is this walk, or `waitCycle` follows `owner.waitingOn` back to this walk;
- **waited**: release `m.mu`, wait on `done`, relock. Unreachable in step 2.

`finishLocked(currentTable, key, s, v, err, keep)` sets the result and closes `done`. If `keep`, the slot becomes filled where it is; a slot detached by invalidation is never republished. If not kept, it restores `prev` or deletes the key, but only while the current table still holds `s`.

Every claim finishes through a `defer` on a named error result. Each universe checks its own stack before joining, exactly where today's `seen` and `loading` checks are, so cycle text is unchanged.

Universe graph (a DAG):

- ship → target, configured, external
- target → target, external
- configured → configured, external

The reviewer verifies that target planning never re-enters the shipping universe.

### Per universe (`keep` = the result is published)

- **Shipping (`pkgTypes`).**
  - The join order is: filled; `shipStack` gives a cycle; in flight by another walk waits; absent runs the inventory checks and then claims.
  - A gsx package fills at today's publish point. A Go-only package is kept only when it has no source error and no type errors.
  - Root entries (`Package`, `Generate`, `typesPackage`) claim the slot when it is absent. Otherwise they run privately, per #242.
  - Ephemeral analysis never claims, and the `pkgTypes` save/restore goes away. The `targetDeclProvenance` save/restore stays.
- **Go analysis (`goPkgAnalyses`).** Every completed check is kept, errors included; cycles and hard errors are not. After the double-check fix (decision 2) there is no upgrade path. The lazy index is built once.
- **Target (`targetDeclTypes`).** Kept only on success. The stack is today's per-root `loading`, root marker included. The filled check comes before the stack check, as today. Provenance is written under the same lock as the fill.
- **Configured (`configuredDeclTypes`).** Joined under `m.mu`. Private resolvers own a private table. Kept only on success.
- **Retained (`pkgResults`).** Kept as today. Diagnostics-only shells and errors are not kept; waiters receive the shell as the value.

### Per-package error frames

- `moduleImporter`, `componentTargetImporter` and `sourceDeclResolver` each become a frame: `{…, walk, sourceErr, cycleErr}`.
- `analyze`, `goPackageAnalysisWith`, `targetDeclarationPackage` and `packageForDir` each create `frame := parent.child()`, use it as the checker's importer, and read only that frame afterwards.
- `Import` records into its own frame: the first source error and the last cycle error.
- `sourceErrLatched` (`go_package_index.go:120–137`) is removed.

### Parse cache

`parseCache` becomes a `slotTable[parseEntry]` keyed by path and validated by hash and classifier:

- On a match, a filled entry is cloned; an entry in flight is waited on.
- On a mismatch, a new slot is claimed with `prev` set to the last filled entry, and `gsxParses++` is counted under `m.mu`. The parse runs without `m.mu`.
- A parse error restores `prev` and hands the error to the waiters.

### Configured once-cells

| Cell | Kept | Dropped |
|---|---|---|
| `funcTbl` | success, error | none |
| `rendererPkgs` | success, error | none |
| `rendererTbl` | success, error | none |
| `classMergers` | success, validation error, no refs | `configuredSourcePackages` error |
| `dirFuncTbls[key]` | success | errors |

Both resets reset these cells. There is no prelude (decision 3).

### `AnalysesInFlightMax`

The gauge is raised when `walk.depth` goes from 0 to 1, at `analyze` entry (private roots included) and on the `goPackageAnalysisWith` compute path. It is exposed in `IndexCounters` and in `gsx/stats`. Nested inline analyses on one walk count once.

### Invalidation and retained counts

- `invalidateScopeLocked` deletes keys, which detaches in-flight slots. Whole-scope invalidation and `rebuildFset` replace the tables.
- These read filled slots only: `Retained`, `retainedLocked`, `retainedDirsLocked`, `retainedShippingLocked`, `cachedDirs`, `DependencyOrder`.

## Tasks

Every task compiles, passes its narrow tests (`-count=1`) and is reviewed before the next one starts.

| # | Task | Narrow tests |
|---|---|---|
| T1 | `slot.go` primitive plus `slot_test.go`; opens no Module | `-race -run TestSlot` |
| T2 | `walk` and shipping frames; latch removed; fixture rows pin unchanged root text and the clean sibling now cached | `TestModuleImporterRejectsImportCycle`, `TestModuleImporterClearsLoadingStackAfterFailedDagImport`, `TestShippingResolverRechecksGoOnlyIntermediaryInOneSourceGraph`, `TestReverseDependencyGoPackageIndex`, `TestDefinitionTargetedPackages`, `TestModulePackageSurfaces`, `TestCachedPackageKeptAcrossEntryPoints` |
| T3 | `AnalysesInFlightMax`, gated at 1 in `TestReferencesCounterGates` and `TestLSPCounterGates` | those two |
| T4 | Target frames | `TestTargetDeclarationImporter`, `TestTargetInvalidationTraversesAlternatingAnalysisGraphs`, `TestComponentTarget`, corpus |
| T5 | Configured frames | `TestRendererDeclResolver`, `TestRendererPackages`, `TestGenerate.*Renderer`, `TestPerDir` |
| T6 | Shipping slots; ephemeral runs privately; test accessors | ephemeral, `DependencyOrder`, invalidation and override tests; `TestReferencesCounterGates` |
| T7 | Go-analysis slots; index built once | `TestReverseDependencyGoPackageIndex`, `TestDefinitionTargetedPackages`, `TestLSPCounterGates` |
| T8 | Target slots | target importer tests |
| T9 | Configured slots and walk plumbing (fixes the race) | renderer and merger tests; full `internal/codegen` once with `-race` |
| T10 | Once-guarded parse cache; a row pins "syntax error then undo" at `GSXParses` delta 0 | `TestReferencesCounterGates`, `TestWatchSession_ColdStartParseWorkIsLinear`, ephemeral |
| T11 | Configured once-cells | filter-cache and renderer tests |
| T12 | Retained slot (`pkgResults`) | snapshot tests, `TestReferencesNavigationMatrix` |
| T13 | Concurrency contract docs (`module.go:131–193`, field comments, `Invalidate` notes), ROADMAP | n/a |

## Gate

1. The corpus and the examples drift check pass without `-update`.
2. Every counter gate passes unchanged, and `AnalysesInFlightMax == 1`.
3. On the 231-package module: `gsx generate` output is byte-identical, diagnostics are identical, and `gsx/stats` counters equal main's after references, rename and workspace/symbol.
4. `make ci`, once, at the end.
5. `-race` passes on `TestSlot`, `TestConcurrentSetOverrideAndPackage` and `TestTryAnalyzeEphemeralContended`.

## For the adversarial reviewer

- Every claimed computation finishes on every early return. Probe each one.
- Cycle text equivalence: ship gsx, ship Go-only, target, configured, ephemeral root, private root.
- Frame rules: compare against main with two failing siblings and with two cycles in one walk.
- Pin the target-only failure diagnostics.
- Ephemeral: a cold ephemeral analysis leaves no slot behind.
- Parse cache: `prev` is restored on a failed parse; `GSXParses` stays exact.
- `m.mu` is never held while computing or waiting.
- Tables replaced during invalidation: `finishLocked` uses the current field.
- No code orders raw `token.Pos` values across packages.
- Hand-built `&Module{}` test literals still work.
