# Parallel analysis step 3: gate, plan and scheduler

Spec: `docs/superpowers/specs/2026-12-04-parallel-analysis-design.md`, sections 4.2–4.6, 5 and 7, step 3. Built on step 2 (#299): every per-package result is already published once through a slot, and every package's errors are its own imports'.

**In scope:** the LSP walks run on a bounded pool.
- `ReferenceShards`.
- The rename walk and `ModuleSymbols`, both via `packagesInDependencyOrder`.
- Single-package entry points run as tasks under a shared gate, so a hover's analysis runs beside a walk.

**Out of scope:**
- Cancellation (step 4).
- `generate`, `watch` and `dev` (step 5; spec decision 3). `GenerateDirs` and the watch batch keep their serial loop. Their entry points still move to the gate, so they are safe beside a concurrent LSP walk.

## Decisions (maintainer, 2026-12-04)

1. **The declaration-universe re-check (spec decision 7).**
   - Of the serial fixes due before step 3, three have landed:
     - `invalidSemanticTypeSeen` (#296);
     - the double Go check (#298);
     - the graph-cache miss (#295).
   - **Open:** 558 packages are checked again, body-less, in the declaration universes.
   - This is inherent to there being two universes, not a bug: target declarations need exact signatures, and the configured universe needs declaration skeletons. Each is a separate `*types.Package` identity by design.
   - On a pool it costs CPU, not wall time.
   - **Decided:** off the pre-step-3 list; revisit with step 3's profile.
2. **Configured-state prelude (deferred from step 2).**
   - The configured caches are once-cells since step 2's T11: the first task computes each, and concurrent tasks wait on it with their token released.
   - A prelude would raise `DeclarationPackagesChecked` when a request's root fails early.
   - **Decided:** no prelude.
3. **What the plan contains.**
   - Spec 4.2 plans shipping and declaration nodes alike. But the declaration checks an analysis asks for depend on which imports carry component call sites, which only the analysis knows. Planning them up front would check packages serial analysis never checks, and break the "`DeclarationPackagesChecked` not above step 2's" gate.
   - **Decided:** plan the shipping universe only. Declaration checks stay joins inside the task that needs them, with the token released while waiting.
   - `UnplannedImports` counts shipping claims only. A new `DeclarationJoinWaits` counter shows whether declaration checks land on the critical path; plan them in a later step only if the profile says so.
4. **Pool.**
   - Spec 5 has one process-wide pool replacing `externalCheckLimit`. A project task, though, waits on external checks from inside `types.Checker`, through `externalView.Import`, which knows nothing of the task. So a shared pool deadlocks once every token is held by a task waiting on an external check, unless every external wait learns to release its caller's token.
   - Since step 1, a walk's external closure is prefetched before its first task, so most of these checks finish before analysis starts.
   - **Decided:** a process-wide **project** pool, capped at 8 workers (spec decision 2), overridable with `GSX_ANALYSIS_WORKERS`. `externalCheckLimit` stays as it is. Unify the two only if the profile shows CPU oversubscription.

## Corrections to the spec, from the code (main `19f619af`)

- **Workspace/symbol's walk is `ModuleSymbols`** (`gen/lsp.go:1030`). Rename's is the parameter-family walk (`gen/lsp.go:915`). Both go through `packagesInDependencyOrder`.
- **`shardMu` serializes every shard build in the Module** (`module.go:274`, `reference_scope.go:125`), not one per package. It becomes a once per result (T3).
- **Cycle text depends on which member of a cycle the walk enters first.** The plan keeps each strongly connected component as one task, entered at the member today's visit order reaches first. Cycle text stays exactly as it is: no cycle is cut at plan time, and none is reported twice.
- **`externalCheckLimit` is already process-wide** (`external_world.go:541`).
- **Other `analysisMu` users:**
  - `ReferenceScope`;
  - `DependencyOrder`;
  - `buildPackageSkeletons` (`unused_imports_syntactic.go:106`);
  - `ExportedSymbols`/export (`export_symbols.go:77`, `:187`);
  - `add_imports.go:267`;
  - `ValidateConfiguredMergers` (`classmerger.go:46`, `:72`);
  - the refreshes (`source_inventory.go:140`, `:199`, `:234`).

  Step 3 classifies each of them (T2).

## Design

### Gate (`gate.go`)

`analysisMu` becomes `analysisGate`, a counter with a writer preference.
- **Tasks** enter shared.
- **Mutations** enter exclusive.
- A pending mutation stops new tasks; running ones finish, inline joins included.
- Not reentrant: a join inside a task never enters the gate.
- `tryMutation` fails when anything holds the gate; it backs `TryAnalyzeEphemeral`.

Each entry point's prologue (`maybeRebuildFset`, `applyDirty`, `settleGoOverrides`, the external importer's first load) runs as a mutation **only when one is needed**. `needsMutationLocked` checks the dirty set, the growth threshold, pending Go overrides, and whether the importer is unloaded, all under `m.mu`. A warm hover therefore never stalls a walk.

| Entry point | Mode |
|---|---|
| `Package`, `PackageShard`, `Generate`, `typesPackage`, `GoPackageIndex`, scheduler tasks | task |
| `AnalyzeEphemeral` / `TryAnalyzeEphemeral` (installs `m.ephemeral`) | mutation |
| refreshes, `ValidateConfiguredMergers` before the first analysis | mutation |
| `ReferenceScope`, `DependencyOrder`, the planner | task: reads the graph under `m.mu` once the prologue has run |
| `buildPackageSkeletons`, export, add-imports | mutation in step 3 (no change); move later with a measurement |

### Plan (`plan.go`)

`planShipping(roots)` makes one walk over the uncached shipping closure, through `shippingImports`, as `DependencyOrder` does today.
- It produces nodes, dependency edges, the SCCs (Tarjan), and the external roots for `prefetchExternal`.
- **Node kinds:**
  - a retained root (`Package`, plus its shard for `ReferenceShards`);
  - a type-only gsx dependency (`typesPackageWith`);
  - a Go-only dependency (`goPackageAnalysisWith` through `typesPackageWith`).
- **Root merging:** a root that is also a dependency is one node with the root's purpose, so importers bind to its retained analysis (today's guarantee).
- **Cycles:** an SCC is one task, entered at its first member in today's visit order.
- **Order:** every node gets its index in today's `DependencyOrder` output, which is the scheduler's priority. **At one worker the execution order is exactly today's**, which is the byte-identity argument for the one-worker gate.

### Scheduler (`scheduler.go`)

- Ready tasks wait in a priority queue. A task becomes ready when its dependencies' slots are filled or have failed, then takes a token, enters the gate shared and runs on a walk of its own.
- **Waiting:** a task blocked in `waitLocked` releases its token and takes one again after the wait. The `walk` carries the token handle.
- **Yields:** before starting a task, if a mutation is pending, the scheduler waits for running tasks, lets the mutation run, then re-plans the walk's unfinished roots. Each yield counts `SchedulerYields`.
- **Failures:** a failed node fails only its result. Dependents still run and join, and see the dependency's error exactly as serial analysis does.
- **Results** are keyed by dir; callers read them in their own order.
- `packagesInDependencyOrder` becomes `Module.Packages(dirs)`, and `ReferenceShards` runs on the scheduler. The shard of each root is built inside its task.

### Pool and test policy

- `Options.AnalysisWorkers`: 0 means `GSX_ANALYSIS_WORKERS`, else 8. The pool is process-wide and sized by the largest Module asking; a test opening 4 Modules shares it.
- `TestMain` in `internal/codegen` and `gen` sets `GSX_ANALYSIS_WORKERS=1` (spec decision 8). Concurrency tests set `Options.AnalysisWorkers` explicitly.

### Counters

| Counter | Meaning |
|---|---|
| `PlannedAnalyses` | the nodes of the walk's plan |
| `UnplannedImports` | shipping claims made inside a task for a dir that is neither its node nor its SCC's |
| `SchedulerYields` | task starts held back for a mutation |
| `DeclarationJoinWaits` | declaration joins that waited on another task's claim |

They are added to `IndexCounters` and `gsx/stats`. `AnalysesInFlightMax` already exists.

## Tasks

Every task compiles, passes its narrow tests and is reviewed before the next one. T1–T6 change nothing observable at one worker.

| # | Task | Narrow tests |
|---|---|---|
| T1 | `gate.go` plus unit test, opening no Module: writer preference, `tryMutation`, no starvation of a waiting mutation | `-race -run TestAnalysisGate` |
| T2 | Every `analysisMu` user moves to the gate per the table; prologue as a conditional mutation | counter gates, `TestTryAnalyzeEphemeralContended`, `TestConcurrentSetOverrideAndPackage` |
| T3 | Shard once per result (a slot on `PackageResult` and `goPackageAnalysis`); `shardMu` goes | reference matrix, counter gates |
| T4 | `planShipping` plus SCC tasks; `DependencyOrder` becomes a projection of the plan | order equality with today's `DependencyOrder` on every matrix fixture; cycle text rows |
| T5 | Scheduler and process pool; `Module.Packages`; `ReferenceShards` on it; token released in `waitLocked` | the whole gen LSP cluster at 1 worker: all counters equal step 2's |
| T6 | Counters: `PlannedAnalyses`, `UnplannedImports`, `SchedulerYields`, `DeclarationJoinWaits` | `UnplannedImports == 0` on every gate |
| T7 | Workers from Options/env; `TestMain` pins 1; rendezvous hook `beforeAnalysisTask` | rendezvous gate: `AnalysesInFlightMax == K` at K=4 on a fixture with 4 independent packages, equal at S and 2S; counters not above step 2's |
| T8 | Edit during a blocked walk | `SchedulerYields == 1`, and the edit's analysis runs before the walk resumes |
| T9 | Measure on the 231-package module at 1 and 8 workers: cold and warm references, rename, workspace/symbol, p50/p95, peak RSS (spec decision 6: C8 is re-set here), CPU seconds | n/a |
| T10 | Concurrency contract docs, ROADMAP, spec status | n/a |

## Gate

1. The corpus and the examples drift check pass without `-update`.
2. On the 231-package module, at 1 worker and at 8:
   - `gsx generate` output is byte-identical and the diagnostics are identical (generate stays serial, but runs beside nothing);
   - `gsx/stats` counters after references, rename and workspace/symbol equal step 2's, except the new counters and the gauge.
3. Every counter gate passes at 1 worker. The rendezvous gate passes at K.
4. `-race`: the full `internal/codegen` suite and the gen LSP cluster at 1 worker, and the concurrency tests at K.
5. `make ci` and `make lint`, once, at the end.

## For the adversarial reviewer

- **Seeded random scheduler (spec 7):** run the corpus, the examples, the navigation matrix and the 231-package module under a scheduler that picks ready tasks in seeded random order, at several seeds. Generated bytes, diagnostics and every reference answer must be identical, and `-race` must be clean.
- **Deadlock probes:**
  - every token held, every holder waiting (on a slot, on a declaration join, on an external check);
  - a mutation pending while tasks join each other;
  - `TryAnalyzeEphemeral` racing a walk.
- **Ordering audit:** a grep-backed audit showing nothing orders raw `token.Pos` across packages.
- **Hidden order dependencies:** state the serial order made deterministic by accident: the import graph's recorded edges, `targetDeclProvenance` (last writer wins), and the `refGraph` rebuild.
- **One worker equals today:** the plan's projection equals today's `DependencyOrder` on random fixtures with cycles.

## As built (2026-12-04)

T1–T8 landed as planned, with these departures, each found while building:

1. **Cycles are not one task per SCC, and their error is named canonically.** A cycle's error is not kept (`analyze`), so every analysis that reaches a cycle enters it again. It used to name the member it entered first, which across concurrent walks depends on their interleaving. As built:
   - The error names the smallest dir of the cycle's strongly connected component in the source import graph (`importCycleMember`), in both universes. The name no longer depends on the entry point or on scheduling. It can differ from the name serial order gave before, for a walk that entered a cycle elsewhere than at its smallest member.
   - A cycle member that is not a root is never a task (`planNode.inline`): its task would compute an error no one keeps, which its importers compute again. The first analysis that imports it analyzes it inline.
   - A first build ran every task that reaches a cycle one at a time, in plan order, to reproduce the entry-order name within a walk. The adversarial review showed that did not cover concurrent walks, and the canonical name made it unnecessary, so it was removed.
2. **A task keeps its token while it waits on a slot.** Releasing it is only deadlock-free if *every* wait releases. But the Module-wide once-cells (merger validation, the filter table, the reference graph, shards) wait on walks of their own, which hold no token. Keeping the token is provably deadlock-free: every token is held by a task that is running or waiting on a slot, and a chain of slot waits ends at a running owner that needs no new token. The cost is an idle worker per wait, which `DeclarationJoinWaits` measures.
3. **The walk's planning prologue validates the mergers** when a root is a gsx package. Otherwise the first gsx task validates them as a mutation, which waits for every task already running. In production that stalls the walk's first tasks; the rendezvous test turned it into a deadlock.
4. **`mutationPending` covers a running mutation too.** A mutation that has just entered no longer waits, so the scheduler could miss it, start a task that then blocks behind it, and count no yield.
5. **Other once-cells:** the reference graph and each result's shard are once-cells, so concurrent scopes build them once. `GenerateDirs` validates its mergers through the gated `ValidateConfiguredMergers`, so the external load runs only in a mutation.
6. **Tests:** `TestMain` pins one worker unless `GSX_ANALYSIS_WORKERS` is set, so the whole suite can be rerun at K. The rendezvous test is sequential, because it holds K pool tokens until all K tasks arrive. The two LSP tests that pinned `AnalysesInFlightMax == 1` now allow independent requests to overlap.

The adversarial review (seeded random scheduler, `-race`, the `token.Pos` audit) found three more, fixed before merge:

7. **`token.FileSet` bases were not atomic.** Every parse called `fset.AddFile(name, fset.Base(), size)`, and two concurrent parses could read the same base, so `AddFile` panicked. All 23 call sites (parser, printer, `goexprshape`, codegen) now pass `-1`, which takes the base atomically. `TestParseFileConcurrentFileSet` panics on the old code.
8. **A plan made stale by a mutation was not noticed** when the mutation evicted nothing, for example an edit that adds an import between packages no one had analyzed yet. A plan records the gate's mutation count; a task that enters on a stale plan does not run, and the walk re-plans its unfinished roots.
9. **`UnplannedImports` counted cycle members** re-entered by the tasks that reach them. That is planned work and no longer counted.

## Measured (T9, 2026-12-04)

On the 231-package module, on the machine every earlier step was measured on: step 2 (main `19f619af`) against this branch at 1 and 8 workers. Runs are interleaved per round, so drift hits all three alike. Medians, with benchstat's n=6 for the walks and n=9 for the single-closure scenarios.

| Scenario | step 2 | step 3, 1 worker | step 3, 8 workers |
|---|---|---|---|
| references, cold | 7.34 s (±52%) | 7.49 s | **3.43 s** (−53%) |
| rename, cold | 6.28 s | 6.41 s (+2%) | **3.18 s** (−49%) |
| workspace/symbol, cold | 6.82 s | 6.86 s | **3.93 s** (−42%) |
| references, warm | 9.7 ms | 10.8 ms (+11%) | 10.4 ms (+7%) |
| rename, warm | 19.5 ms | 19.8 ms | 19.8 ms |
| workspace/symbol, warm | 15.0 ms | 15.1 ms | 14.9 ms |
| definition `.go` → `.gsx`, cold | 1.14 s | 1.16 s | 1.17 s |
| definition `.gsx` → `.gsx`, cold | 1.90 s | 1.88 s | 1.91 s |
| hover, completion, definition, warm | no change | no change | no change |

- **Work is identical** at both worker counts: GSX packages analyzed, Go packages checked, declaration checks and shards match step 2 in every scenario. `UnplannedImports` is 0 and `SchedulerYields` 0 in every run. `DeclarationJoinWaits` is 20–26 per cold walk at 8 workers.
- **CPU:** 662 s user for the whole 8-worker run against 652 s for step 2 (+1.5%), in half the wall time (96 s against 188 s).
- **Peak RSS of the cold walks:** 2.06–2.46 GB at 8 workers, 0–8% below step 2. The extra in-flight transients (spec 4.9) do not show.
- **C8 (spec decision 6):** the cold single-closure session (definition `.gsx` → `.gsx`) peaks at **495 MB** at 8 workers, and 494 MB in step 2. The ceiling is re-set from 564 MB to 495 MB. The drop came from steps 1 and 2: a single request runs no walk, so step 3 leaves it unchanged.
- **C5 cold:** the walks are now 3.2–3.9 s, inside the 5 s p95 and still above the 2 s p50, as the spec predicted (section 6). Re-setting the target is spec decision 1, the maintainer's.
- **Warm references costs 0.7 ms more** at both worker counts (p=0.002). A warm references walk runs about 288 tasks that each find their shard already built. 0.7 ms over 288 is about 2.5 µs per task, consistent with the goroutine, gate entry and channel hand-off each task now pays, but not profiled. Rename and workspace/symbol warm, with fewer roots, show no change. Recorded, not optimized: a fast path for cached roots would need its own measurement.
- **`gsx generate`** over the module at 1 and 8 workers: output files and the diagnostics list are byte-identical to main.
