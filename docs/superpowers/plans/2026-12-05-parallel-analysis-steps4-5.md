# Parallel analysis steps 4 and 5: cancellation, progress, generate and watch

Spec: `docs/superpowers/specs/2026-12-04-parallel-analysis-design.md`, sections 4.7 and 4.8, steps 4 and 5. Built on step 3 (#300): the LSP walks run their packages as tasks on a pool of 8 workers.

**One plan, one PR (maintainer, 2026-12-05).** The rest of the spec lands together:
- step 4, cancellation;
- progress as tasks done over tasks planned (spec 4.8, U1), which no step owned;
- step 5, `generate` and watch on the scheduler.

That waives spec decision 3's "one release after the LSP". The gate is the same at both worker counts as for step 3: byte-identical `generate` output and identical counters.

**Goal.** A cancelled module-wide request stops using the pool. Today `$/cancelRequest` answers the request at once (U5), but its walk keeps every worker busy until it has analyzed the whole scope, and every request behind it waits for those workers (C7). After step 4 the walk starts no new task once its request is cancelled. Its running tasks finish, so the cores come back within one package's analysis.

**In scope:**
- A `context.Context` through the walk entry points:
  - codegen: `Module.Packages` and `Module.ReferenceShards`;
  - the LSP `Analyzer`: `ReferenceShards`, `ComponentParamFamilies` and `ModuleSymbols`;
  - the handlers that call them: references, rename and workspace/symbol, which pass their request's context.
- The `AnalysesNotStarted` counter (spec section 7).

**Out of scope:**
- **Interrupting a running analysis** (spec decision 4: `analyze` stays context-free). A half-checked package has no result to publish.
- **Single-package entry points** (`Package`, hover, definition, completion) stay context-free (spec 4.7). Each is one task, and cancelling it would save at most that task.
- **The warm-up** is never cancelled (lsp decision 10).
- **U5's "a `didChange` cancels in-flight analysis of that package":** it needs an interruptible `analyze`, so it stays out for the same reason as the first item.

## Design

### codegen

- `Packages(ctx, dirs)` and `ReferenceShards(ctx, exclude, importPath, gsxOnly)`. `runWalk`, `runPlan` and `referenceShardsOf` take the context through.
- **The check.** `runPlan` checks `ctx.Err()` where it already checks staleness and a pending mutation: before it starts each task. Once the context is done it starts nothing more, drains the running tasks, and returns. Tasks already running finish and publish their slots as usual, so nothing they computed is lost.
- **No re-plan once cancelled.** `runWalk` stops re-planning stale plans when the context is done.
- **Outcomes.**
  - A root that finished keeps its result.
  - A root that never started reports `ctx.Err()` as its outcome's `Err`, and is never left as a silent nil.
  - The callers handle per-root errors already:
    - references skips them (partial answers are tolerated);
    - rename fails on any error;
    - workspace/symbol skips them.

  The request has been answered `RequestCancelled` by then, so its handler's result is discarded anyway.
- **What is not interrupted.**
  - A running task, including one waiting on a slot that another walk owns: it is part of the task, and the owner finishes.
  - The planning prologue (a mutation, possibly the external load): it is shared state, and it is what the next request needs.
- **`AnalysesNotStarted`** counts the planned tasks a cancelled walk dropped: the tasks still unstarted when `runPlan` returns because of cancellation. It is reported in `IndexCounters` and in `gsx/stats`.

### LSP

- The `Analyzer` interface gains `ctx context.Context` as the first parameter of `ReferenceShards`, `ComponentParamFamilies` and `ModuleSymbols`.
- **Handlers pass `s.req.ctx`.** That is the request's own context, which `cancelRequest` already cancels (`dispatch.go:445`, `:624`).
- **`gen.lspAnalyzer`** passes the context to `m.ReferenceShards` and `m.Packages`.
- **Test fakes:** the about ten fake analyzers in `internal/lsp/*_test.go` gain the parameter.

### Progress

- **What is reported.** A walk reports `(done, planned)` after it plans and after each task finishes:
  - `planned` counts the plan's tasks;
  - when a stale plan is made again, `planned` becomes the tasks already done plus the new plan's;
  - a cancelled walk reports nothing more.

  The report is made by the scheduler's driver goroutine, so it needs no lock.
- **codegen API.** `Packages` and `ReferenceShards` take a `progress func(done, planned int)`, which may be nil.
- **LSP API.** The three walk methods of `Analyzer` take a `Progress` (`func(done, planned int)`) after the context.
- **What the client sees.** The handler's progress posts the percentage to the request's `work` on the Run goroutine. Once the work has begun with a token, a change of whole percent sends `$/progress` `report` with `percentage`. A begin sent after the walk has reported carries the current percentage. Work without a token (log-message clients) sends nothing more.
- **Workspace/symbol over several modules.** Each module's walk reports its own percentage. The progress message names the module.

### `generate` and watch (step 5)

- **`Module.GenerateAll(dirs)`** generates dirs on the scheduler, through `runWalk` with a `generateOn(dir, w)` root: `Generate`'s body on the task's walk. It returns one outcome per dir: files, diagnostics, error. It takes no context, since nothing cancels `generate`.
- **`GenerateDirs` calls it.**
  - Results are unchanged, keyed by the dirs given.
  - **A hard error** (not diagnostics) is now the error of the earliest failing dir in the plan's order (as built: `GenerateAll`'s returned order), reported after the walk. The serial loop stopped at that same dir. The walk instead runs the rest, so the error stays the same whatever the interleaving. Hard errors are internal or configuration failures, so the extra work is on a failure path only.
- **The watch batch** (`watchSession.regenDirs`) splits `generateDir` around `Generate`, per module:
  1. Refresh, as today.
  2. Sweep every dir's orphans before the walk, so no generation reads a stale `.x.go`.
  3. Run `GenerateAll` over the dirs that refreshed.
  4. Poison and write each dir's files serially, in the plan's order, as today.

  `DurMs` becomes the dir's own task time plus its write.
- **What stays serial:** `cache_pipeline`'s cache and writes, and the corpus harness. Both only call `GenerateDirs`.

## Tasks

| Task | Change | Test |
|---|---|---|
| T1 | codegen: the context through `Packages`, `ReferenceShards`, `runWalk`, `runPlan` and `referenceShardsOf`; the check before each start; no re-plan once cancelled; `ctx.Err()` outcomes for unstarted roots; the `AnalysesNotStarted` counter in stats, `IndexCounters` and `gsx/stats` | T2 |
| T2 | codegen gate test (extends `schedulerFixture`, so no new Module per case beyond its runs): at K workers, the hook holds K of P tasks; the walk's context is cancelled; the hook releases | `AnalysesNotStarted` = P − K; the K entered packages are retained; the unstarted roots report `context.Canceled`; the same walk again on a fresh context analyzes exactly P − K packages (`PackageAnalyses` delta) |
| T3 | LSP: `Analyzer` interface, the three handlers, the test fakes | a transcript test: a fake analyzer's `ReferenceShards` blocks until its context is done; `$/cancelRequest` answers -32800 and the context is done within 100 ms (C7, U5) |
| T4 | gen: `lspAnalyzer` passes the context | existing reference, rename and workspace/symbol tests pass unchanged |
| T5 | Measure on the 231-package module, step 3 against step 4: a new `gsx-lspbench` scenario cancels a cold references walk after 1 s, then sends a cold definition `.gsx` → `.gsx` and times it | the definition no longer waits for the walk; `GSXPackagesAnalyzed` stops growing within one package's analysis of the cancel |
| T6 | codegen progress: `(done, planned)` from `runPlan`, re-planning included | a scheduler test: the reports are monotonic, end at `(P, P)`, and re-planning raises `planned` |
| T7 | LSP progress: `Progress` in the three `Analyzer` methods; `report` with `percentage` | a transcript test: a fake walk reports 1..N; the client sees begin, monotonic `report` percentages ending at 100, then end; a log-message client sees only its two messages |
| T8 | `GenerateAll`, and `GenerateDirs` on it; hard error = earliest in plan order | a test: two dirs fail hard, and the earlier one's error is returned at 1 and 4 workers; the corpus and examples drift pass unchanged |
| T9 | Watch batch on `GenerateAll` | the existing watch tests pass at 1 and 4 workers; a test pins that orphans are swept before generation |
| T10 | Measure `generate`: cold on the 231-package module at 1 and 8 workers against main, wall and CPU (the spec's "after a `generate` profile"); byte identity of files and diagnostics at both | n/a |
| T11 | Docs: the concurrency contract (`module.go`), ROADMAP, spec status, the plan's as-built section | n/a |

## Gate

- T2 and T3 pass. Every existing scheduler, reference, rename and workspace/symbol test passes unchanged at 1 and 4 workers, codegen under `-race`.
- An uncancelled walk is unchanged: the step 3 counters on the 231-package module are identical, and `AnalysesNotStarted` is 0.
- `gsx generate` over the 231-package module at 1 and 8 workers: output files and diagnostics byte-identical to main, and `go test ./internal/corpus` plus the examples drift without `-update`.
- `make ci` and `make lint`.
- An independent adversarial reviewer before merge. It probes cancellation racing an edit (a stale plan), a pending mutation, a task panic and a second walk that joins the cancelled walk's slots.

## Decided

1. **Progress is in this plan** (maintainer, 2026-12-05: one plan, one PR).
2. **Step 5 is in this plan**, waiving spec decision 3's release wait.
3. **No release soak** (maintainer, 2026-12-05): the bugs a soak would catch (nondeterministic output, races between tasks) are rare and slow to surface, so one release would likely show nothing. Ship and fix from field reports.

## As built

- **A cancelled walk returns `ctx.Err()`**, never a partial answer (adversarial review). Otherwise workspace/symbol could cache a cancelled walk's symbols as complete.
- **A task that gets its pool token after its walk was cancelled does not run** (review). Tasks keep waiting for tokens across a cancel, so the check after `acquire` is the one that bounds the work. `TestCancelledTaskWaitingForTokenDoesNotRun` holds every token to pin it; it fails with the check removed.
- **The LSP percentage only rises** (review): a walk planned again with more work keeps the percentage where it was instead of going back.
- **The dev server's `generated` event reports the batch's wall time** (review): dirs now generate side by side, so the sum of their own times overstates the batch.
- **`DependencyOrder` is removed.** It had no production caller once `GenerateAll` returned the plan's order; its tests pin that order through `planWalk`.
- **T5's scenario measures time to idle, not a following request.** `cancel-walk/cold` cancels a cold references walk 3.5 s in (past the 2.5 s module load, inside the walk at one worker) and times from the cancel until the server is idle (a settled `gsx/stats`). That is what C7 and U5 ask, and it does not depend on which request comes next.
- **T9's orphan-sweep test was not written.** The sweep now runs before `GenerateAll` for every dir; the existing watch tests that delete a `.gsx` and expect its `.x.go` gone cover it at 1 and 4 workers.
- **Review finding 6 is left as is**: cached roots keep input order rather than plan order in `runPlan`'s result. It predates this plan and changes no output.

## Measured (T5, T10, 2026-12-05)

The same 231-package module and machine as step 3. Main is `79a4039c`; the branch is built from `b609f0ef`.

**Cancellation, at `GSX_ANALYSIS_WORKERS=1`** (`gsx-lspbench -scenarios cancel-walk,references -count 5`):

| Scenario | main p50 | branch p50 | branch p95 |
|---|---|---|---|
| cancel-walk/cold (cancel → idle) | 3.97 s | 17 ms | 168 ms |
| references/cold | 7.44 s | 7.46 s | 7.55 s |
| references/warm | 11 ms | 12 ms | 12 ms |

- After a cancel, main finishes the walk: 234 `.gsx` packages analyzed, 2.8 GB RSS. The branch stops after about 124, at 1.5 GB RSS.
- Uncancelled walks do identical work (234 / 496 / 764 / 291 analyzed, Go-checked, declaration-checked, shards). `AnalysesNotStarted` is 0 in every uncancelled run and 390–728 in the cancelled ones.

**`gsx generate`, cold**, 5 rounds interleaved (wall, user CPU, peak RSS; medians):

| Variant | wall | user | RSS |
|---|---|---|---|
| main | 8.96 s | 26.6 s | 1576 MB |
| branch, 1 worker | 8.83 s | 26.6 s | 1560 MB |
| branch, 8 workers | 4.68 s | 28.0 s | 1656 MB |

Output files and diagnostics are byte-identical to main at both worker counts. At 8 workers, `generate` takes half the wall time for 5% more CPU and 5% more peak memory.
