# Parallel package analysis

Status: accepted 2026-12-04 (decisions in section 8); steps 1–5 landed. Step 3, the scheduler, halves the cold LSP walks at 8 workers with identical work (measured in the step 3 plan, "Measured"); steps 4 (cancellation, with progress) and 5 (`generate` and watch on the scheduler) landed together, waiving decision 3's release wait (steps 4–5 plan, "Measured"). The parallel-analysis half of the lazy world spec's open risk ("C5 cold stays unmet", `2026-12-02-lazy-world-loading-design.md`, section 6). Every number is measured in section 2 unless marked *estimate*.

## 1. Goal, non-goals, verdict

**Goal.** Analyses of independent packages run concurrently, dependencies first, on a bounded pool, for every consumer of `codegen.Module`. Moves C5 cold; shortens cold `generate`.

**Verdict from the profile.**
- Analysis is serial today: the mutator uses 1.0 CPU for the whole request (2.3). Parallelism is a correct lever.
- It is not sufficient. The dependency graph allows about 8.5x on the analysis region, but 2.3–2.6 s of load and 0.6 s of scope walk stay serial, and the longest chain is 1.0 s. **C5 cold p95 (5 s) is reachable; p50 (2 s) is not reachable by this spec alone** (section 6).
- The external world is already concurrent and gains almost nothing from it (mean concurrency 1.8), because the serial checker asks for one import at a time. Step 1 fixes that without touching project analysis.

**Non-goals.** Persisted shards (the other half); intra-package parallelism; immutable request snapshots (criteria spec, lesson 4); retention tiers (lazy world step 5); the serial hot spots in 2.5, which are listed for scheduling, not designed here.

## 2. Measurements

Main `1e685ef2`, Go 1.27.3, a private 231-package module (231 gsx packages, 1,103 external packages in the scope's closure), 32-core Apple Silicon shared with other sessions. `gsx-lspbench run`, a fresh process per sample. The profiled binary is the same tree plus a throwaway hook (pprof, `runtime/metrics`, `getrusage`, a span around each analysis); on references it measured 11.24 s against the clean binary's 11.41 s.

### 2.1 Baseline (clean binary, n=5, load average 8.1–9.8)

| Scenario | p50 / p95 | peak RSS | gsx analyzed · Go checked · decl checked · external checked |
|---|---|---|---|
| references cold | 11.41 / 12.76 s | 2.6–2.8 GB | 234 · 494 · 764 · 1,103 |
| rename cold | 10.04 / 10.28 s | 2.3–2.4 GB | 233 · 389 · 763 · 1,103 |
| workspace/symbol cold | 10.24 / 10.35 s | 2.2–2.4 GB | 295 · 389 · 809 · 1,103 |

`MetadataCacheHits` was 0 in every sample: each paid `go list`.

### 2.2 Where the wall time goes (references cold, 11.2 s, one of 3 profiled samples, load average 8.2–9.1)

Exclusive wall time on the one goroutine that does the work:

| Part | Wall | Notes |
|---|---|---|
| Load: metadata query | 1.78 s | `go list`, a child process |
| Load: inventory, world setup | 0.55 s | |
| gsx `analyze` (234) | 4.37 s | median 3.5 ms, p90 40 ms, max 466 ms; the 10 largest are 45% |
| Blocked on external checks | 1.29 s | 1,181 check calls, 2.30 s of worker time in 1.27 s of wall |
| Shard builds (288) | 0.90 s | |
| Scope walk's own time | 0.64 s | scope, `DependencyOrder`, 288 entry-point prologues |
| Declaration-universe checks (558) | 0.53 s | |
| Go package checks (494) and indexes | 0.65 s | 105 are re-checks of a package already checked without `Info` |
| `Package` after `analyze` (emit for diagnostics, param facts) | 0.45 s | |

Rename spends 7.75 s and workspace/symbol 7.12 s in their equivalent walks; workspace/symbol's warm-up is longer (4.26 s) and it analyzes 60 gsx packages twice (type-only, then retained).

### 2.3 Wall against CPU

| Run (references cold, n=3 each, load average 6–13) | Wall | Process CPU | GC CPU | Mutator CPU |
|---|---|---|---|---|
| default (32 procs) | 11.1–11.3 s | 28.1–29.1 s | 17.3–18.2 s (5.0 dedicated, 13.1 idle-priority, 0.01 assist) | 11.1–12.2 s |
| `GOGC=off` | 11.7–13.2 s | 11.5–12.7 s | 0 | 11.5–12.7 s |
| `GOMAXPROCS=8` | 11.3–11.9 s | 19.1–19.5 s | 7.3–7.6 s | 11.3–11.5 s |
| `GOMAXPROCS=4` | 11.4–12.5 s | 17.4–18.8 s | 6.1–6.6 s | 10.5–12.3 s |

- **Mutator CPU over wall is 0.96–1.08.** Four cores give the same latency as 32.
- GC is 63% of process CPU and costs no wall time today: it runs on idle cores, and with it off the run is no faster. It allocates 13.8 GB to retain 2.1–2.4 GB. On 4–8 cores GC still needs 6–7 CPU-s, which parallel workers will compete with.

### 2.4 CPU samples (pprof, 22.8 s sampled of 28.9 s; macOS under-samples)

| Share | Category |
|---|---|
| 48.5% | GC mark (35.7% idle workers, 12.6% dedicated) |
| 12.8% | gsx `analyze`: go/types 1.31 s, allocation 0.60 s, go/parser 0.25 s, sourceintel 0.16 s |
| 10.1% | span allocation in `madvise` (an upper bound: `getrusage` reports 1.5 s of system time in all) |
| 6.2% | external checks: file reads 0.46 s, go/types 0.39 s, allocation 0.30 s, parser 0.17 s |
| 6.1% | scheduler |
| 3.0% | load, in process (`go list` itself is outside this profile) |
| 2.9% | shard builds |
| 1.8% / 1.3% / 1.1% | Go package checks / declaration checks / `Package` post-processing |
| 6.2% | GC sweep, LSP, other |

Inside `analyze` (3.35 s sampled): `discoverComponentTargets` 0.97 s, `planComponentPositionalCalls` 0.81 s, `checkSkeletonPackage` 0.50 s, `allocateDirectComponentHelpers` 0.27 s.

### 2.5 Critical path

Node weight: a package's exclusive wall time over all its analyses and its shard. Edges: `go list -deps` on the module.

| Scenario | Schedulable work | Critical path | Work / path |
|---|---|---|---|
| references | 9.19 s (6.89 project, 2.30 external) | 1.04 s over 20 packages (7 project, 13 external) | 8.8x |
| rename | 8.15 s | 0.98 s | 8.3x |
| workspace/symbol | 8.73 s | 1.00 s | 8.7x |

- Three project packages carry 0.96 s of the path: 0.58, 0.21 and 0.17 s. The first has 21 `.gsx` files, 480 KB. External checks alone have a 0.26–0.29 s path.
- List scheduling of the measured weights, references: 4.62 s at 2 workers, 2.45 s at 4, 1.39 s at 8, 1.10 s at 16, 1.06 s at 32. No contention is modeled.

**Serial costs the profile found, outside this design:** `invalidSemanticTypeSeen` (`component_signature.go:382`) is 1.08 s of samples, a fresh transitive type walk per signature; 105 Go packages are checked twice (`go_package_index.go:45–46`); 558 packages are checked again body-less in the declaration universe; the graph cache never hit on this module.

## 3. Where analysis is serialized today

- **`analysisMu`** (`module.go:275`, contract at `:135–151`). Every entry point takes it for one package: `Package` (`:1331`), `Generate` (`:1610`), `AnalyzeEphemeral` (`:1490`, `TryLock` at `:1512`), `typesPackage` (`module_importer.go:866`), `DependencyOrder` (`dependency_order.go:36`), `ReferenceScope` (`reference_scope.go:154`), `goPackageIndexAnalysis` (`go_package_index.go:180`), and the refresh, merger, import and export paths (`source_inventory.go:140`, `:199`, `:234`; `classmerger.go:46`; `add_imports.go:267`; `export_symbols.go:77`).
- **Recursive importers.** `moduleImporter.Import` (`module_importer.go:211`) starts a dependency's analysis from inside `types.Checker`, through `typesPackageWith` (`:879`) into `analyze` (`:1101`) or `goPackageAnalysisWith` (`go_package_index.go:51`). Dependencies are discovered on the call stack, so they cannot be started early.
- **Check-then-compute maps under `m.mu`** (`module.go:274`), with no in-flight marker: `pkgTypes` (`module_importer.go:881`, published `:1620–1626`, `:931`), `goPkgAnalyses` (`go_package_index.go:53`, `:147`), `targetDeclTypes` (`component_target_importer.go:72`, `:202`), `parseCache` (`module_importer.go:1922`, `:1957`), and the done-flag memos `funcTbl`, `rendererPkgs`, `rendererTbl`, `classMergers` (`module.go:229–242`, `:859`, `:887`). Two workers would compute the same entry twice and publish two identities.
- **Per-walk mutable state**: `moduleImporter.seen`, `cycleErr`, `sourceErr` (`module_importer.go:116–122`); `componentTargetImporter.loading` (`component_target_importer.go:22`, `:82`). `sourceErr` latches the first error of the whole walk (`go_package_index.go:120–137`), so its value depends on visit order.
- **`m.ephemeral`** (`module.go:201`) and the `pkgTypes[dir]` save and restore around it (`:1538–1551`) assume no other analysis runs.
- **External world: concurrent already.** Slots are once-guarded (`external_world.go:81–85`, `:126`), `ensure` starts a goroutine per planned package (`:288–312`), bounded by `externalCheckLimit` at `GOMAXPROCS` (`:509`). Only its caller is serial.
- **Project syntax**: once per package, files parsed concurrently (`project_syntax.go:86–98`, `:135–145`).
- **LSP walks.** `ReferenceShards` loops `PackageShard` over `DependencyOrder` (`reference_scope.go:189–204`); `cachedShard` holds `shardMu` (`:118–128`); rename and workspace/symbol loop `Package` in `packagesInDependencyOrder` (`gen/lsp.go:803–810`, callers `:912`, `:1027`). Requests run concurrently, but "a running request is mostly waiting" (`internal/lsp/dispatch.go:25–29`).
- **generate and watch** loop `Generate` over `DependencyOrder` (`generate_dirs.go:48`, `gen/watchsession.go:882`).

## 4. Design

### 4.1 Slots

Each check-then-compute map becomes a map of **slots**: one per (universe, dir), created under `m.mu`, filled once, with a `done` channel and a (value, error) result. The universes are the ones that exist today: shipping (`pkgTypes`, with the Go analysis or gsx `analyzed` that produced it), target declaration (`targetDeclTypes`), configured declaration, and external (unchanged). The `.gsx` parse cache becomes once-guarded per file and content hash.

- An importer's `Import` is a **join**: return a filled slot, wait on a claimed one, or claim an empty one and compute it on the calling goroutine. This is `externalView.fill` and `externalWorld.acquire` generalized.
- A slot memoizes exactly what its map memoizes today. A computation that today returns without caching (a cycle, a source error) hands its error to current waiters and removes the slot, as `externalWorld.fill` does for an unhealthy package (`external_world.go:140–151`).
- Module-wide configured state (func tables, renderer packages and table, merger validation) is resolved once before the first task, on the caller's goroutine.

### 4.2 Plan and scheduler

A scope entry point (`ReferenceShards`, a new `Module.Packages(ctx, dirs)` behind `packagesInDependencyOrder`, `GenerateDirs`, the watch batch) builds a **plan** before any check: the uncached part of the scope's closure, from the edges `referenceImportDirs` already computes without parsing `.gsx` (`reference_scope.go:335`), plus the external closure from the metadata graph.

- Nodes are slots. `ship(d)` depends on `ship` and `decl` of d's imports; `decl(d)` on `decl` of its imports; each on its external imports. A dir requested as a root and reached as a dependency is one node with the root's purpose, so its retained analysis is the one importers bind to (today's `DependencyOrder` guarantee).
- Cycles are cut at plan time, as `planLocked` does (`external_world.go:317`), and reported with today's text.
- A task starts when its dependencies are done, then takes a **CPU token**, then runs. Tokens are taken only after dependencies finish, the rule gopls states for starvation [P1]. The shard is built by the task that analyzed the package.
- An import the plan did not contain still joins (4.1), so a plan gap costs parallelism, never correctness. It is counted (`UnplannedImports`), and CI gates it at 0. A join that would wait on a slot whose owner is waiting on the joiner is a cycle: the wait-for chain is walked before blocking.
- Single-package entry points (`Package`, `Generate`) are a plan of one closure.

### 4.3 Analysis gate

`analysisMu` becomes a gate with two modes. A **task** enters shared. A **mutation** (`applyDirty`, `maybeRebuildFset`, `settleGoOverrides`, refresh, invalidation, `AnalyzeEphemeral`) is exclusive.

- A pending mutation stops new tasks from starting; running ones finish, including dependencies they compute inline. The wait is bounded by the longest single analysis (0.47 s measured), as a mutation today waits for one package.
- A plain `RWMutex` is wrong here: a running task that joins a dependency would need a second read lock behind a waiting writer.
- The scheduler does not hold the gate across a batch. A scope walk interleaves with edits at package boundaries, exactly as the serial loop does, and a hover's analysis runs beside a references walk instead of between two of its packages. No new snapshot semantics.

### 4.4 Identity invariants

1. Between two invalidations, at most one `*types.Package` per import path is published per universe: the slot.
2. An importer only ever receives published slot values. A retained or generation analysis of a dir whose shipping slot is already filled keeps its own package private (`module_importer.go:1610–1626`, #242).
3. Slots are dropped only by a mutation, reverse-closed (`invalidateScopeLocked`, `module_importer.go:402`).
4. A finished `types.Package` is read concurrently by many checkers. go/types documents completed interfaces as safe for concurrent use and guards `Named`'s lazy state with a mutex (`go/types/interface.go:138`, `named.go:116`); gopls depends on this by sharing persistent import packages across goroutines [P1].

### 4.5 FileSets

- `token.FileSet` is safe for concurrent `AddFile`; the world FileSet already takes it from many goroutines.
- Bases in `m.fset` become schedule-dependent. Files of one package keep their relative order, since one task parses them. No code may order positions of different packages by raw `token.Pos`; the reviewer's probe checks this (section 7).
- Growth accounting is unchanged: `Base() - fsetBaseline - firstParsed()` (`module.go:1231–1240`) is read only by a mutation, when no task runs. The per-file once on the parse cache keeps a file from being parsed, and counted, twice.
- `rebuildFset` is a mutation. The world FileSet is never rebuilt.

### 4.6 Determinism

- **Diagnostics.** A bag belongs to one package and one task; `Bag.Sorted` orders by file, line and column over a stable insertion order (`internal/diag/diag.go:98`). Callers read results by dir in their own order.
- **First error.** A slot's result carries the source error observed across its own check, in its own import order; a dependent propagates its first failing import's. For a cold walk this equals the serial latch. `go_package_index.go:120–137` already needs this attribution and approximates it.
- **`#n` ObjectKeys.** Numbered per Keyer in occurrence order (`internal/sourceintel/key.go:72–76`), and that order already iterates a map (`index.go:290`). They are stable only within one shard instance, which is the existing rule (`reference_scope.go:96–98`). One task builds one shard with its own Keyer, so nothing changes.
- **Shard contents.** Spans and foreign keys are functions of the package's source and its dependencies' declarations, not of positions or order. Unions are sorted (`SortSpans`).
- **`generate` output.** One package's bytes come from its own AST and its dependencies' published types. The gates are corpus, examples and byte identity on the 231-package module, at more than one worker count.

### 4.7 Errors and cancellation

codegen takes no context today, and a running `analyze` stays uninterruptible: a half-checked package has no publishable result. Scope entry points gain a `context.Context`, checked between tasks only. On cancellation no new task starts; running tasks finish and their slots stay valid. Single-package entry points stay context-free. A task's error is its slot's result; one failed package does not abort a batch whose callers tolerate partial answers (`reference_scope.go:187–188`).

### 4.8 LSP

- `$/cancelRequest` is already answered at once (`internal/lsp/dispatch.go:621`). The request's context (`:445`) now reaches the scope walk, so the cores are released within one package's analysis instead of at the end of the walk.
- A request's snapshot holds the server state it started with (`dispatch.go:164`); the analyzer state it reads stays shared, as today. Diagnostics futures (`pkgFuture`, `:137`) are unchanged: superseded analyses that have not started are still skipped.
- Progress (U1) reports tasks done over tasks planned.
- `TryAnalyzeEphemeral` declines when any task is in flight, as it declines today when the lock is held.

### 4.9 Memory

- Today's 2.2–2.8 GB cold peak is retention (2.1–2.4 GB of heap in use at exit), not concurrency. Lazy world step 5 owns it.
- N workers add up to N in-flight transients (parsed `.gsx`, skeleton ASTs, `types.Info`). **Unmeasured.** The GC then shares cores with mutators, so the heap overshoots more than it does today.
- C8's cold single-closure ceiling is re-measured at every step, per release, on the machine it was set on. Re-set at step 3 (decision 6) from 564 MB to **495 MB**. The cold walks peak at 2.06–2.46 GB at 8 workers, 0–8% below serial: the extra in-flight transients do not show.

### 4.10 gopls

`typeCheckBatch` [P1] is the model, with four differences.

| | gopls | gsx (this design) |
|---|---|---|
| Dependencies | handed to each checker as a complete map, built before the check | the same, from the plan; the importer stays as a join for plan gaps |
| Work sharing | `futureCache`: cancellable, retryable futures; imports persistent, syntax packages transient [P1][P2] | slots; a started task always finishes; retention per the lazy world tiers |
| Bound | `cpulimit` of `GOMAXPROCS`; 4 parsers per import check [P1] | one process-wide token pool (section 5) |
| Identity | types from different batches are "incommensurable" [P1] | one identity per universe for the Module's life between invalidations; importers pin it |

## 5. generate, watch and dev; pool size

**The same scheduler, for every consumer.** The lazy world spec's argument holds: two analysis paths are two type universes, and the corpus only runs `generate`. `watch` and `dev` re-analyze the edited package and its reverse closure, the shape that benefits. Cold `generate` on the 231-package module is **not profiled here**; step 5 starts with that profile.

**Pool: one process-wide token pool of `GOMAXPROCS(0)`, shared by project tasks and external checks** (it replaces `externalCheckLimit`).

- CLAUDE.md's `-parallel 4` result (292 s and 1,443 s of system time at 32, 232 s and 636 s at 4, `Makefile:9–20`) is `go list` processes each saturating the machine. Tasks spawn no process: `go list` runs once per load, before any task.
- The pool must be process-wide, or four parallel test Modules would each run `GOMAXPROCS` workers.
- Returns flatten past 8 workers (2.5). A fixed cap is decision 2.
- A test that opens a Module pays the same loads; no new `packages.Load`.

## 6. Expected numbers (all estimates)

References cold on the 231-package module is prelude + parallel region + scope tail.

- Prelude: 2.3–2.6 s measured, unchanged. About 1.3 s less on a graph-cache hit (lazy world, step 3 as built), which these samples never got.
- Scope tail: 0.6 s measured, unchanged.
- Parallel region: the simulated time (2.5) times a contention factor of 1.0–1.5. The factor is a guess: GC needs 6–7 CPU-s on 4–8 cores, and allocator and kernel contention are unmeasured.

| Workers | Region | References cold | With a graph-cache hit |
|---|---|---|---|
| 1 (today) | 8.2 s | 11.2 s (measured) | about 9.9 s |
| 4 | 2.5–3.7 s | 5.4–6.9 s | 4.1–5.6 s |
| 8 | 1.4–2.1 s | 4.3–5.3 s | 3.0–4.0 s |
| 16 or more | 1.1–1.6 s | 4.0–4.8 s | 2.7–3.5 s |
| unbounded | 1.04 s | 3.9–4.2 s | 2.6–2.9 s |

Rename and workspace/symbol have the same shape (2.5) and should land within 0.5 s of these. Step 1 alone removes at most the 1.3 s blocked on external checks. **p95 5 s: plausible at 8 workers. p50 2 s: not reachable**; the floor is 2.6–2.9 s, and reaching 2 s needs a shorter prelude, a cheaper largest package, or persisted shards.

## 7. Migration plan

Each step ships alone. Byte identity for every step: `go test ./internal/corpus -run TestCorpus` and the examples drift check without `-update`, `make ci`, and `gsx generate` over the 231-package module with an empty `git diff` and an identical diagnostic list. From step 3 that run is repeated at 1 worker and at `GOMAXPROCS`, and the suite runs under `-race`.

New counters: `AnalysesInFlightMax` and `ExternalChecksInFlightMax` (high-water gauges), `PlannedAnalyses`, `UnplannedImports`, `AnalysesNotStarted` (planned tasks dropped by cancellation), `SchedulerYields` (starts held for a mutation).

CI cannot observe concurrency by timing. The gates use a **rendezvous hook**: a test hook at task entry blocks until K tasks have entered, on a fixture with at least K independent packages. A serial scheduler never reaches K and fails the gauge assertion; the repo already gates with a blocking fake analyzer and with `beforeListGraph` (`gen/cache_pipeline.go:166–168`).

| Step | Change | Moves | Counter gates |
|---|---|---|---|
| 0 | Counters and gauges; `-cpuprofile` and `cpu_seconds/op` in `gsx-lspbench` | nothing; makes sections 2 and 6 repeatable | `AnalysesInFlightMax` = 1 on every existing gate |
| 1 | Scope entry points pre-plan the external closure and `ensure` all its roots at once | C5 cold, at most 1.3 s (estimate); C4 unmeasured | `ExternalPackagesChecked` unchanged (equal to the closure, lazy world step 2's gate); `ExternalChecksInFlightMax` = K under rendezvous; equal at S and 2S |
| 2 | Slots, per-package errors, once-guarded parse cache, prelude for configured state. One worker | nothing; removes the identity hazard | every existing counter equal to step 1's; `AnalysesInFlightMax` = 1 |
| 3 | Gate, plan and scheduler for the LSP walks and warm-up; shards built in tasks | C5 cold | `AnalysesInFlightMax` = K under rendezvous, equal at S and 2S; `GSXPackagesAnalyzed`, `GoPackagesChecked`, `DeclarationPackagesChecked`, `ShardBuilds`, `GSXParses`, `ProjectGoFilesParsed` not above step 2's; `UnplannedImports` = 0; an edit during a blocked walk: `SchedulerYields` = 1 and the edit's analysis runs before the walk resumes |
| 4 | Context through scope entry points; `$/cancelRequest` stops new tasks | C7, U5 | cancel with K of P tasks entered: `AnalysesNotStarted` = P − K, K slots filled, the next identical request analyzes exactly P − K |
| 5 | `GenerateDirs` and the watch batch on the scheduler, after a `generate` profile | cold `generate`, watch after a shared-package edit | byte identity at both worker counts; counters equal to serial `generate` |

**Probe for step 3 (throwaway, by the adversarial reviewer).** Run every corpus case, the examples and the 231-package module under a scheduler that picks ready tasks in a seeded random order, at several seeds: generated bytes, diagnostics and every reference answer of the navigation matrix must be identical; `-race` must be clean; a grep-backed audit must show no ordering by raw `token.Pos` across packages.

## 8. Risks and open decisions

**Risks.**
- **p50 stays unmet.** Section 6's floor is above the target.
- **Contention is a guess.** The 1.0–1.5 factor has no measurement behind it; step 1 gives the first real point.
- **A hidden order dependency.** Any state the serial order made deterministic by accident (the error latch was one) surfaces only under a shuffled schedule.
- **Memory.** Peak RSS with N workers is unmeasured, and GC stops being free once workers use the idle cores.
- **Plan drift.** A new import source the plan does not know costs parallelism silently in production; only the `UnplannedImports` gate sees it.

**Decisions** (settled by the maintainer, 2026-12-04).
1. **C5 target:** re-set after step 3 is measured; persisted shards stay deferred with the on-disk cache.
2. **Pool:** one process-wide pool capped at 8 workers, with an environment override.
3. **generate, watch, dev:** one release after the LSP runs on the scheduler.
   Waived 2026-12-05: the bugs a soak would catch are rare and slow to show, so steps 4 and 5 shipped in one PR and field reports drive fixes (steps 4–5 plan, decision 2).
4. **Cancellation:** at package boundaries; `analyze` stays context-free.
5. **Failed analyses:** not memoized, exactly as today.
6. **C8:** measured at step 3 and re-set then, as after lazy world step 2. Done: 495 MB (step 3 plan, "Measured").
7. **Serial fixes first:** `invalidSemanticTypeSeen`, the double Go checks and the declaration-universe re-check land before step 3. The graph-cache miss is fixed (#295: an excluded cgo file no longer disables the cache).
   Amended 2026-12-04: the declaration-universe re-check is inherent to the two universes and is revisited with step 3's profile instead (step 3 plan, decision 1).
8. **Tests:** Module-backed tests default to one worker; concurrency tests opt in.
9. **Intra-package parallelism:** not now; revisit if the largest package still dominates after step 3.

## Sources

- [P1] https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cache/check.go : `typeCheckBatch` (`:56–75`), `newTypeCheckBatch` (`:260–270`), `getPackage` and the CPU token rule (`:365–413`), `checkPackageForImport` (`:592–615`), "incommensurable" (`:100–101`)
- [P2] https://github.com/golang/tools/blob/gopls/v0.24.0/gopls/internal/cache/future.go (`:12–31`)
- go/types concurrency: `go/types/interface.go:138`, `go/types/named.go:116` (Go 1.27.3)
- Criteria and baselines: `2026-12-02-lsp-performance-criteria.md`; lazy world: `2026-12-02-lazy-world-loading-design.md`
