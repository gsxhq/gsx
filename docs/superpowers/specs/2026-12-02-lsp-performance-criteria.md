# gsx language server: performance criteria

Status: decisions settled 2026-12-02 (section 6). Section 4 holds the original single-run baseline; section 8 holds the first 20-sample re-baseline (decision 11). Ratifying targets C2–C6 against it is the maintainer's call.

## 1. Criteria

Latency thresholds follow gopls' design doc: feedback to continuous actions must be "under 100ms to be imperceptible", "anything above 200ms aggravates the user", and a design that cannot meet this in principle "is the wrong answer" [G1]. Bucket edges match gopls' latency telemetry (10/50/100/200/500 ms, 1 s, 5 s) [G2], so results are comparable.

The scaling rule is the main v0.12 result: memory and work "proportional to the number of open packages and their direct imports", not to module size [G3]. Every criterion states what it may scale with.

"Warm" means the queried package has been analyzed once. "Cold" means the first request after `initialize`. Targets are for eos-shape (about 490 packages) on a developer laptop.

| # | Criterion | Target (p50 / p95) | Why this number | May scale with |
|---|---|---|---|---|
| C1 | Notification handling (`didOpen`/`didChange`/`didClose`) on the dispatch loop, and `null` answers for positions gsx does not own | 2 ms / 10 ms; zero `packages.Load`, zero type-checks | Editors such as LazyVim wait on every attached server; gsx sits beside gopls and must never be the slow one on Go-only code | nothing |
| C2 | Warm position queries: definition, hover, documentSymbol, completion | 50 ms / 100 ms | [G1]; gopls' `completionBudget` default is 100 ms [G4] | open package + direct imports |
| C3 | First position query after an edit in the same package | 100 ms / 200 ms for `.go`; 250 ms / 500 ms for `.gsx` | gopls benchmarks completion "following edit" because edits invalidate type-checked packages [G5]; `.gsx` pays parse, skeleton and type-check | size of the edited package |
| C4 | Cold first query (time to first result) | 1 s / 2 s; never in the `>=5s` bucket | gopls measures the second open because indexing is amortized [G3]; gsx has no persistent cache, so cold is paid every session | import closure of the queried package, not `./...` |
| C5 | Module-wide queries: references, rename, workspace/symbol | warm 200 ms / 500 ms; cold 2 s / 5 s with progress and cancellation | gopls bounds references to one build because all builds are "liable to be too expensive" [G6] | reverse dependencies of the symbol's package |
| C6 | Diagnostics: first after opening a `.gsx`; edit-to-publish | first: 1 s / 2 s cold, 250 / 500 ms warm. Edit: debounce + 250 / 500 ms | gopls' `diagnosticsDelay` defaults to 1 s [G4], the same as gsx's `defaultDebounce`; measure compute with debounce at 0, as gopls bench does [G7] | edited package + affected reverse deps with open buffers |
| C7 | Isolation: time a request waits behind other work; time to honor `$/cancelRequest` | queue wait 10 ms / 50 ms; cancel acknowledged within 100 ms | gopls starts requests in arrival order, then runs them concurrently, and records a "queued" event [G8] | nothing |
| C8 | Memory (RSS) | idle after `initialize` <= 50 MB; steady <= 600 MB; peak <= 1.5x steady | gopls v0.12 steady state: 232 MB at 405 packages, 832 MB at 3,137 [G9]; gsx's budget is additive to gopls on the same machine | open packages + direct imports; flat in module size |

**Enforced in CI** (synthetic module, deterministic):
- Counter budgets for C1, C3, C4, C5: loads, packages type-checked from source, packages invalidated, index shards rebuilt.
- Scaling assertions: the same scenario at size N and 2N must report equal counters.
- `HeapInuse` after forced GC and `TotalAlloc` per scenario, with 15% tolerance (C8).
- C7 as a logical test: a blocked analysis must not delay an unrelated request.

**Tracked, not gating**: wall-clock p50/p95 and RSS on eos and on the synthetic eos-shape module, compared across releases.

## 2. UX criteria

Meeting C4 still leaves seconds of work on a cold module. These criteria govern how that time is presented.

**What gopls does** (on eos, measured with a driver advertising `window.workDoneProgress`: `begin` "Setting up workspace / Loading packages..." at 0.1 s, `end` at 3.6 s, then definition in 2 ms at 4.4 GB RSS):
- **Start.** `Initialize` only queues folders. The load starts in `Initialized`, eagerly, and that handler waits for the load but not for diagnosis [G22].
- **Progress.** One work-done item per folder. If the client lacks the capability, gopls sends a single `showMessage` at log level, because incremental messages would be "far too spammy" [G23]. Slow analysis gets its own item only after 5 s (`ReportAnalysisProgressAfter`) [G24].
- **Requests during the load.** They wait: `awaitLoaded` blocks on the initial load and returns `ctx.Err()`, so the wait is cancellable [G15]. They do not degrade to empty.
- **Cancellation.** The first load "must be allowed to run to completion without being cancelled"; later reloads may be cancelled and retried [G25]. Cancelling the analysis item stops analysis until the next change [G18].
- **Failure.** One `showMessage` at error level ("Error loading workspace folders ..."), the progress item ends with the error, and go command errors become diagnostics. A failed load is retried only when `go.mod` changes [G22][G25].

gsx v0.5.0 and #282 send no progress (`internal/lsp` has no work-done code). The 6–9 s load runs inside the first request, usually definition from a `.go` file, on the serial dispatch loop.

| # | Criterion | Target | Reason |
|---|---|---|---|
| U1 | No silent work | Any load or analysis still running at 500 ms has sent `$/progress begin`; every `begin` gets an `end`. Report packages done / total as a percentage when the total is known. Without client support: one `window/logMessage` at start and one at end | gopls begins at 0.1 s; 500 ms avoids flicker on warm paths, which C2/C3 keep under it |
| U2 | Warm-up never runs on the dispatch loop | Module load runs on a worker; C1 and C7 hold while it runs | gopls blocks only `Initialized`, never a user request |
| U3 | Warm-up trigger | Proposed: first `didOpen` in a module that contains `.gsx`, in the background. Not at `initialize`, and not for a workspace with no `.gsx` | Eager load today costs 2.5 GB beside gopls' 4.4 GB for a user who may never navigate. After the lazy world lands, a metadata-only tier (target <= 100 MB) can start at `initialized` |
| U4 | Requests during warm-up | `.gsx` buffer: wait with progress, cancellable. `.go` buffer: wait at most 200 ms, then answer `null`. Completion: partial list with `isIncomplete: true`. Never an empty reply from lock contention | gsx is the only server for `.gsx`, so waiting is correct there. On `.go`, gopls owns the primary answer and editors that wait on all servers must not hang |
| U5 | Cancellation | `$/cancelRequest` on a waiting request replies -32800 within 100 ms and leaves the shared warm-up running. A `didChange` cancels in-flight analysis of that package. Progress is `cancellable` only for work that can be restarted | Matches gopls: first load is not cancellable, later work is |
| U6 | Failure | One `window/showMessage` error per failed load, progress ends with the error text, positioned errors become diagnostics. Later requests answer fast; retry only when `go.mod`, `go.work` or `gsx.toml` changes | Avoids a multi-second retry on every request |

**CI gates** (deterministic, using a blocking fake analyzer and the injectable `schedule` clock already in `Server`):
- a blocked load emits `begin` before any reply, and an unrelated request is answered meanwhile;
- every `begin` has a matching `end`, including on error;
- no `$/progress` when the capability is absent;
- a cancelled waiter gets -32800 and the warm-up still completes;
- a failed load produces exactly one `showMessage` and no reload on the next request.

## 3. Measurement

### Workloads

1. **Synthetic generator, committed** (`gsx-lspbench gen`, seeded and deterministic). Parameters:
   - gsx packages and Go-only packages importing them (eos: 231 and 256);
   - `.gsx` files per package (eos: about 3.5);
   - import fan-in, with a few hub component packages and a long tail;
   - DAG depth;
   - a `node_modules`-style noise tree (eos: about 37k non-source files), to prove walks do not descend into it.

   Presets: `S` (20+20) and `2S` for CI scaling assertions, `M` (eos-shape) for tracking, `L` (4x) to expose superlinear behaviour.
2. **eos**, pinned to a commit, as the tracked external benchmark. gopls does the same: nine pinned repos, a `-short` subset tracked on perf.golang.org, and `-<repo>_dir` to reuse a checkout [G10].

### Scenarios

Modeled on gopls' bench files (iwl, didchange, definition, hover, references, rename, completion, workspace_symbols) [G10]:

- open a `.go` file in a Go-only package;
- cold and warm definition, `.go`→`.gsx` and `.gsx`→`.gsx`;
- definition after an edit;
- hover and completion after an edit;
- diagnose-change with debounce 0;
- references, rename and workspace/symbol, cold and warm;
- a mixed stream where a slow query is in flight while fast ones arrive.

Practices to copy:
- Run the server as a real subprocess, so RSS and profiles belong to it [G11].
- Issue one untimed pre-warm query before a warm loop [G12].
- Make each edit textually unique "to ensure cache misses" [G7].
- Report `cpu_seconds/op` from a profile of the critical section [G11].
- Report `HeapAlloc`, `HeapInuse` and `TotalAlloc` through a stats request [G13].

### Counters

Exposed through one custom request (`gsx/stats`) and logged at shutdown. The first three exist today in `internal/codegen` (`ProjectLoadCalls`, `SharedWorldLoads`, `SharedWorldHits`).

- `packages.Load` calls and shared-world loads/hits.
- Packages type-checked from source versus imported.
- gsx packages analyzed (skeleton builds).
- Packages invalidated per mutation.
- Index shards built or reused; whole-module walks.
- Per-method latency histogram in gopls' buckets, excluding cancelled requests as gopls does [G2].
- Queue-wait histogram; cancellations honored.
- Degraded-to-empty replies (the TryLock declines).
- Retained `Package` count; `HeapInuse`.

### Implementation

- **`gsx/stats`** (`internal/lsp/stats.go`): `{Counters, Server, Memory, Latency, QueueWait}`; params `{"gc": true}` forces a collection before reading the heap. Logged to stderr at shutdown. Counters are monotonic, so callers read deltas. Names ending `Retained` are gauges.
  - Process-wide, because no single Module owns the work: `ProjectLoadCalls`, `ExternalWorldLoads`/`Hits` (`packages.Load` and the external world; `SharedWorld*` until lazy world step 2), and the walks.
  - Process-wide, for the lazy world (`2026-12-02-lazy-world-loading-design.md`, step 1): `MetadataLoads` (metadata-only graphs acquired beside the typed load) and `MetadataCacheHits` (the subset the graph cache served without `go list`); `TypedLoads` (`packages.Load` calls with `NeedTypes`); `ExternalPackagesChecked` (non-main-module packages those loads type-checked, summed); `GoFilesParsed` (`.go` files parsed by loads, the external world, the main-module syntax store and in-place syntax swaps, not skeletons) and its main-module part `ProjectGoFilesParsed` (step 3: packages parsed on first use, and swaps).
  - Per Module (`codegen.IndexCounters`), summed over every Module the server has held; a Module replaced by a `go.mod`, `go.work` or config change keeps its work in the totals:
    - `GSXPackagesAnalyzed` (every `analyze`: parse, skeleton, type-check, for any purpose) and `IndexedPackageAnalyses` (the subset that builds a retained index);
    - `GoPackagesChecked` (Go-only packages from source) and `DeclarationPackagesChecked` (component-target and renderer declaration checks);
    - `ShardBuilds` (index shards built), `ImportGraphBuilds`, `GSXParses`;
    - `Invalidations`, `PackagesInvalidated`, `PackagesInvalidatedMax`: retained packages evicted, including the fset rebuild;
    - `EphemeralLockDeclines`: the TryLock declines that can degrade a reply.
  - `ManifestWalks` + `GSXDirWalks` = `ModuleWalks`.
  - `PackageResultsRetained`, `GoAnalysesRetained`, `TypesPackagesRetained`, `ExternalPackagesRetained`; `Server.RetainedPackages`; `Memory.HeapInuse`.
  - `ExternalClosureSize`, a gauge summed over the warm Modules: the external packages (unsafe excluded) in the import closure of the configured packages and of every main-module package type-checked since the Module's world loaded, from the metadata graph. It is what a lazy world would check for the same requests.
  - Histograms count every client message. Queue wait starts when the reader decodes a frame; the reader hands frames over an unbuffered channel, so a backlog still in the pipe is invisible server-side (the harness measures it client-side). For a concurrent request, queue wait ends when it gets its goroutine, and latency runs from there to its end; cancelled requests are left out, as gopls does. `Server.CancelRequests` counts `$/cancelRequest` notifications and `Server.CancelsHonored` the requests answered -32800. `RequestsInFlight` and `WarmUpsInFlight` are gauges.
  - `{"settle": true}` makes the request a barrier: it answers once no request, analysis or warm-up is in flight, and no later message is read until then. Counter gates and transcript tests use it between steps; the harness uses it to read counters after background work.
- **Generator** (`internal/lspbench/synth.go`, `gsx-lspbench gen`): presets `S` (20+20, 4 third-party modules of 4 packages), `2S` (8 third-party modules), `M` (231+256, 3.5 files, 8 hubs, depth 8, one 40-file package, 37k noise files), `L` (4x M). Writes `lspbench.json` probe positions. M's packages import fewer packages than eos's, so its import closures are shallower (11 gsx packages for the edit probe against 53 on eos). Third-party modules are nested modules under `third_party/`, required through directory replacements; module *i* is imported only by Go importer `g`*i*, so only module 0 is in the `.go` probes' closure. M and L have none yet, which keeps them comparable with the section 8 baselines; directory replacements also make a module's graph uncacheable.
- **Harness** (`internal/lspbench`, `cmd/gsx-lspbench`, `make bench-lsp`): one subprocess per cold sample (RSS is `ru_maxrss`), one per warm scenario after an untimed pre-warm. Cold samples time `didOpen` plus the query. Warm after-edit samples park the debounce, so they measure the query alone; diagnostics are measured with debounce 0. Output: benchstat lines with counter deltas per op, and a p50/p95 table. External modules take a probe file in the same format.
- **Counter gates** (`gen/lsp_counter_gate_test.go`): U3 (the first open, a Go-only `.go` file, warms the module in the background with two project loads, the shared world's project half and the full load its coverage check falls back to because the module imports third-party code, one metadata load and two module walks), C1 (a later `.go` open: zero work), and C3 for `.gsx` and `.go` body edits, equal at S and 2S except the warm-up's type-checks, which follow the opened package; a `.go` import edit must still reload. It also checks the generator for the lazy world: the cold-definition `ExternalClosureSize` is equal at S and 2S and smaller than the typed load's external world, by more at 2S. Since lazy world step 3 it also gates `ProjectGoFilesParsed`: the cold open parses exactly the Go files of the probe's main-module closure as `go list` reports it, C1 and the `.gsx` edit parse none, and the `.go` body edit parses the one swapped file. C5 is gated by `TestReferencesCounterGates` (#285).
- **Transcript gates** (`internal/lsp/server_concurrency_test.go`, fake analyzer, fake clock): the section 2 gates, plus: a busy analysis makes a request wait instead of answering empty while an unrelated request is answered (C7), and an edit skips a superseded analysis that has not started.
- **What the S-vs-2S check proves.** The shared world is process-wide, so the 2S run inherits S's warm world: 2S reports fewer shared-world loads than a fresh process would, and a regression that scales with the world rather than the module can match at both sizes. The equality catches work that scales with the gsx module; the absolute budgets are what catch regressions.

### Failing CI without flakiness

- **Hard gate: counters only.** "Open a Go-only `.go` file: 0 loads." "Definition after an edit: at most 1 package re-analyzed, 0 module walks." These are exact and machine-independent, and the repo already does this with `TestWatchSession_EditLoadBudget`.
- **Soft gate: allocation.** `TotalAlloc` and post-GC `HeapInuse` are close to deterministic; fail above 15% over a committed budget.
- **No wall-clock asserts.** Timings run on a schedule: `benchstat` against the previous release, 10 or more samples, flagged only on a significant regression above 20%.
- **Test cost.** Each `codegen.Module` open is about 0.3 s forever (CLAUDE.md). Counter gates extend existing Module-backed fixtures. The subprocess harness lives behind `make bench-lsp`, outside `go test ./...`.

## 4. Baseline on eos

| Criterion | v0.5.0 | #282 | Target | Gap after #282 |
|---|---|---|---|---|
| C1 open `.go` in Go-only package | 6.5 s; 18 MB → 2.4 GB | instant; 19 MB | <= 10 ms, 0 loads | met; needs a counter gate |
| C2 warm definition | not isolated | ~80 ms (14 ms `.go`→`.gsx` component) | 50 / 100 ms | marginal; no distribution |
| C3 definition after edit | 3.4 s | ~71 ms | 100 / 200 ms | met for definition; hover and completion unmeasured |
| C4 cold first definition | 16–19 s | 6–9 s (4.4 s `.go`→`.gsx`) | 1 / 2 s | 3–9x over; this is the `./...` load |
| C5 references, rename, symbols | whole-module graph, rebuilt after every edit | unchanged | 200 / 500 ms warm | scoped shards (#285; eos, main vs PR interleaved, p50, load avg 14–74): references cold 3.7–10.8 s (main 11–12.8 s), after an unrelated `.gsx` edit 4–1000 ms (main 1.7–2.6 s), after a declaring-package edit 87 ms–6.8 s (main 1.7–7.4 s), warm 1–18 ms (main 0.2–11 ms); rename cold 3.8 s (main 8.3 s), warm 0.2 ms (main 7.9 ms). A `.go` edit still reloads the world. Workspace symbols: 12 s cold, 84 ms after an edit |
| C6 diagnostics | unmeasured | unmeasured | see C6 | unknown |
| C7 queue wait | up to 19 s | up to 6–9 s | 10 / 50 ms | unbounded; serial loop, no cancellation |
| C8 RSS idle / peak | 18 MB / 3.2 GB | 19 MB / 2.5 GB | 50 MB / 600 MB steady | about 4x; nothing is evicted |
| U1 progress during load | none | none | `begin` within 500 ms | absent; gopls begins at 0.1 s |
| U2/U4 load placement | inside `didOpen` | inside the first request | background worker | first definition hangs 6–9 s with no feedback |
| U5 cancellation | none | none | -32800 within 100 ms | absent |

## 5. gopls lessons, by expected payoff

**1. Lazy world, export data for dependencies (C4, C8).**
- Copy: gopls type-checks from syntax only what is requested; dependencies come from export data, or are "type-checked for import only", which "skips function bodies and does not record syntax information" [G14].
- Result: kubernetes fell from 3,090 MB to 832 MB [G9].
- gsx difference: a gsx dependency's export data must come from its skeleton, never from on-disk `.x.go`, and its key must include gsx config and version.
- Cheap first step: the import-only check without bodies.

**2. Per-package index shards (C3, C5).**
- Copy: gopls builds a per-package index of declaration and reference locations and method sets; global queries union the shards of reverse dependencies [G3].
- #282 already did this for definition. References, rename and workspace symbols should become three views of one shard set.
- gsx difference: shards store positions already mapped through the sourcemap.

**3. Content-keyed invalidation (C3).**
- Copy: gopls keys a package by "the hash of the local key of this package, and the local key of all reachable packages" [G14]. Metadata is invalidated only when a change affects package metadata; a body edit keeps the graph [G15].
- An unsaved `.go` override then becomes a package invalidation, not a world reload.
- Skip for now: `typerefs` pruning. It is precise but intricate [G16]; shards plus hash keys get most of the benefit.

**4. Concurrent requests on immutable snapshots, with cancellation (C7).**
- Copy the handler stack `CancelHandler(AsyncHandler(MustReplyHandler(h)))` [G17]: notifications apply in order, requests start in order and then run concurrently, and each request holds a refcounted snapshot [G15].
- A cancelled request replies `RequestCancelled` (-32800).
- This replaces TryLock-and-return-empty, which hides load as wrong answers.
- Pitfalls: `AsyncHandler` has "unbounded goroutines" [G8]; a soft budget is not a deadline (item 7).

**5. Bounded retention (C8).**
- Copy: gopls persists imports but not syntax packages, and keeps typed packages only for open files [G14].
- For gsx: full `Package` for open buffers, index-only tier for the rest, behind an LRU.

**6. On-disk cache (C4 across restarts): defer.**
- gopls reversed its original position that disk caches are "very expensive to maintain" [G1]. The costs it then paid:
  - v0.12 operations were "around 50% slower due to additional I/O ... and time spent decoding indexes", repaired in v0.13 [G18];
  - quadratic encode/decode cost on large APIs [G18];
  - a GC loop that used about 15% of a core while idle;
  - a 1 GB budget, 5-day max age, executable-hash versioning, and slow macOS filesystem operations [G19].
- Decide after items 1–2 show the remaining cold cost.

**7. Benchmark the cold path and treat budgets as deadlines.**
- Pitfall: gopls shipped a 20x cold-completion regression (102 ms → 2 s) for months. Benchmarks covered only warm paths, and a cancellation check had been dropped from the module-cache scan for unimported completion. The maintainer called it "a perfect example of where telemetry would have highlighted the regression" [G20].
- gsx's auto-import completion has the same shape.
- Very large single packages remain a weak spot in gopls [G21]; the generator should include one.

**Does not transfer.**
- `go/analysis` facts driver: gsx lints are not modular cross-package analyzers.
- Multi-build views: each build multiplies cost [G6].
- Telemetry upload: local stats only.
- Sharing gopls' cache: private format, keyed by its executable hash [G19].

## 6. Decisions

Settled by the maintainer on 2026-12-02:

1. **Memory (C8).** 600 MB steady on eos is a stretch goal, not a gate. Track RSS per release. Set the gating number once the lazy world (lesson 1) shows what is reachable.
2. **On-disk cache.** Defer until the lazy world and index shards land, then decide with measured cold cost.
3. **Busy analysis.** Requests wait on the current snapshot and honor `$/cancelRequest` (-32800). Never reply empty because analysis is busy.
4. **Stats and timing runs.** A hidden `gsx/stats` request exposes the counters. CI gates on counters only. Wall-clock benchmarks run manually per release on a developer machine against eos.
5. **References, rename, workspace symbols.** Scope to the declaring package and its reverse dependencies, served from per-package shards, with progress when cold.
6. **Debounce.** Keep 1 s.
7. **Warm-up trigger (U3).** Background load on the first open in a module that contains `.gsx`.
8. **`.go` requests during warm-up (U4).** Wait at most 200 ms, then answer `null`.
9. **Progress threshold (U1).** `begin` after 500 ms of work.
10. **Cancelling warm-up.** Not cancellable, as in gopls. A cancelled waiting request still replies -32800 within 100 ms.
11. **Ratification.** Targets C2–C6 are ratified only after a re-baseline with 20 or more samples, and with the unmeasured rows filled in.

## 7. Test coverage

Every criterion ships with a test that fails when it regresses. Every navigation feature is covered from both buffer kinds.

- **Counter gates** (C1, C3, C4, C5). Examples:
  - open a Go-only `.go` file: 0 loads;
  - definition after an edit: at most 1 package re-analyzed, 0 module walks;
  - references from a `.go` cursor: only the declaring package and its reverse dependencies are analyzed;
  - the same scenario at N and 2N packages reports equal counters.
- **Navigation matrix.** Definition, references, hover and rename, from a `.go` cursor and from a `.gsx` cursor. Symbol kinds: component, component parameter, type, method, field, embedded field, anonymous-struct field (a `#n` key), and a build-tag variant family. Packages: same package, a gsx package, and a Go-only package. Each cell asserts the exact location set; a cursor in `.go` returns `.gsx` locations only.
- **UX transcripts** (U1, U4, U5, U6), as listed in section 2.
- **Cost.** Extend existing Module-backed fixtures. The subprocess benchmark stays behind `make bench-lsp`.

## 8. Re-baseline 2026-12-02

First distribution run (decision 11), taken with `gsx-lspbench run -count 20`. Every scenario has 20 samples; the p50 and p95 are nearest-rank values.

**Setup.**
- Binary: commit aa14fcc3. It was built from that tree 19 s before the commit, so its build info reads `fca51af2+dirty`. The later commits change lint style and docs only.
- eos (private module: 231 gsx packages, 256 Go importers), at a pinned commit, using its own gsx.toml.
- Synthetic: preset M, generator version 2.
- Machine: Apple Silicon laptop, shared with other sessions. The load average was 10–40 during the runs, so p95 values are inflated; read the p50 values and the counters.
- Counters are the median delta per operation and were identical across samples unless noted.
- The C5 rows were re-run after #285 merged, at commit d95a6bbe (20 samples each, same probes). The load average reached 54 during the eos run, so its p95 values, and the workspace/symbol p50, which #285 did not touch, are noisier than the rest. The other rows are from aa14fcc3, before #285.

**eos probes**, described by shape:
- `.go`→`.gsx`: a Go-only package's route handler calling a component from a gsx package.
- `.gsx`→`.gsx`, edit, hover and completion: a feature page in a gsx package whose import closure holds 53 gsx packages; definition targets the shared button component.
- references and rename: a hub component (1,867 call sites across the module) and its first parameter.
- workspace symbol: a common word that matches symbols in many packages.

| # | Scenario | eos p50 / p95 | M p50 / p95 | Target | eos counters (loads · gsx analyzed · Go checked · walks) | Verdict |
|---|---|---|---|---|---|---|
| C1 | open `.go` in a Go-only package (`didOpen` + one round trip) | 86 / 89 ms | 82 / 84 ms | 2 / 10 ms, 0 loads | 0 · 0 · 0 · 0 | counters met and gated. Latency not met: the server-side histogram puts about 82 ms inside `didOpen`, likely the first-open `codegen.Open` of the warm Module; a second open is unmeasured |
| C2 | definition `.go`→`.gsx`, warm | 2.0 / 2.3 ms | 0.9 / 1.2 ms | 50 / 100 ms | 0 · 0 · 0 · 0 | met |
| C2 | definition `.gsx`→`.gsx`, warm | 0.2 / 0.2 ms | 0.2 / 0.4 ms | 50 / 100 ms | 0 | met |
| C2 | hover, warm | 0.2 / 0.2 ms | 0.1 / 0.1 ms | 50 / 100 ms | 0 | met |
| C2 | completion, warm | 118 / 150 ms | 1.1 / 1.2 ms | 50 / 100 ms | 0 · 1 · 0 · 0 | not met on eos: each completion re-analyzes the package |
| C3 | definition after `.gsx` edit | 171 / 195 ms | 1.6 / 1.7 ms | 250 / 500 ms | 0 · 1 · 0 · 0 | met and gated |
| C3 | hover after `.gsx` edit | 183 / 241 ms | 1.5 / 1.7 ms | 250 / 500 ms | 0 · 1 · 0 · 0 | met |
| C3 | completion after `.gsx` edit | 126 / 172 ms | 1.3 / 1.4 ms | 250 / 500 ms | 0 · 1 · 0 · 0 | met |
| C3 | definition after `.go` edit | 4.30 / 7.65 s; **20 / 24 ms** after the in-place swap | 726 ms / 1.10 s; **11 / 13 ms** after | 100 / 200 ms | before 1 · 9 · 29 · 0, 37 invalidated; after 0 · 0 · 1 · 0, 1 invalidated | **met and gated** (see "`.go` edits in place" below). Before, every authored `.go` edit reloaded the project (`packages.Load`) and re-checked the declaring package's closure. Section 4's "~71 ms" was a `.gsx` edit |
| C4 | cold definition `.go`→`.gsx` | 3.84 / 4.38 s | 1.23 / 1.28 s | 1 / 2 s | 1 · 9 · 29 · 1 | not met |
| C4 | cold definition `.gsx`→`.gsx` | 4.50 / 5.25 s | 1.24 / 1.79 s | 1 / 2 s | 1 · 53 · 54 · 1 | not met |
| C5 | references cold / warm (after #285) | 11.2 / 13.6 s · 11 / 12 ms | 1.77 / 2.60 s · 6.4 / 7.4 ms | warm 200 / 500 ms; cold 2 / 5 s | cold 1 · 230 · 492 · 1; 284 shards | warm met; cold not met. Before #285: 13.8 / 22.2 s, 1 · 231 · 720 · 2 |
| C5 | rename cold / warm (after #285) | 10.1 / 17.1 s · 27 / 31 ms | 1.71 / 1.92 s · 6.7 / 7.4 ms | same | cold 1 · 229 · 389 · 1 | warm met; cold not met. Before #285: 11.0 / 18.8 s · 38 / 64 ms, 2 walks |
| C5 | workspace/symbol cold / warm (after #285) | 13.5 / 28.9 s · 25 / 29 ms | 1.74 / 1.89 s · 16 / 17 ms | same | cold 1 · 283 · 389 · 2 | warm met; cold not met; #285 did not change it. Before #285: 11.5 / 14.9 s |
| C6 | first diagnostics, cold (debounce 0) | 5.09 / 9.94 s | 1.16 / 1.22 s | 1 / 2 s | 1 · 53 · 54 · 1 | not met (it is the cold load) |
| C6 | edit to publish (debounce 0) | 217 / 244 ms | 1.8 / 2.6 ms | 250 / 500 ms | 0 · 1 · 0 · 0 | met |
| C7 | hover issued while cold references runs | 2.36 / 2.69 s | 96 / 101 ms | queue wait 10 / 50 ms | — | **not met**: serial dispatch. Re-measured after concurrent dispatch: see "C7 and UX" below |
| C8 | peak RSS, cold first query / during module-wide queries | 2.4–2.6 GB / 3.3 GB; 4.1 GB in the mixed stream | 150 MB / 200–250 MB | 600 MB steady | 1,292 external packages retained | not met (decision 1: tracked, not gated) |

**`.go` edits in place.** An unsaved `.go` edit is settled at the next analysis: when the bytes go/build reads (leading comments, package clause, imports) are unchanged and the file imports neither `C` nor `embed`, its syntax is swapped into the retained package and only the edited package and its reverse closure are evicted. Any other edit reloads, as before. Measured on the same probe, main (eeef8136) against the change, run back to back with the same binary harness, 20 samples each, load average 12–17:

| Scenario | eos p50 / p95 | M p50 / p95 | counters (loads · gsx analyzed · Go checked · decl checked; invalidated) |
|---|---|---|---|
| definition after `.go` edit, main | 3.57 / 3.84 s | 997 ms / 2.71 s | eos 1 · 9 · 29 · 28; 37. M 1 · 15 · 1 · 23; 15 |
| definition after `.go` edit, in place | 20 / 24 ms | 11 / 13 ms | 0 · 0 · 1 · 0; 1 (both) |

An edit that passes through a parse error still reloads twice (into the error, then out of it): the retained package carries the load-time `ParseError`, and the swap refuses a package with load errors.

**What M does and does not stand in for.** M matches eos's package counts. Its cold cost is about 3x lower because it has 85 external packages against eos's 1,292, and its packages import fewer packages (a closure of 11 against 53 for the edit probe). Scaling and counter regressions show on M; absolute cold latency and RSS need eos. A third-party dependency closure would be a generator parameter, if M should track eos's cold cost.

**C7 and UX after concurrent dispatch** (2026-12-02, `gsx-lspbench run -count 20`, same eos commit and probes, load average 6–11). Requests now start in arrival order on snapshots and run concurrently; the module loads in the background on the first open (U3). The harness reads counters after a settling `gsx/stats`, so cold rows include the warm-up.

| # | Scenario | eos p50 / p95 | M p50 / p95 (3 samples) | Target | Verdict |
|---|---|---|---|---|---|
| C7 | hover issued while references runs (mixed): client-observed | 141 / 152 ms (was 2.36 / 2.69 s) | 1.6 / 1.6 ms | — | the hover follows a `.gsx` edit, so this is its own after-edit analysis (hover-after-edit alone: 183 / 241 ms above), plus waiting for the Module lock between two of the references' per-package analyses |
| C7 | same, server-side queue wait (frame read to dispatch) | all 21 hovers < 10 ms bucket; max 0.07 ms | — | 10 / 50 ms | **met** |
| C7 / U5 | `$/cancelRequest` on a definition waiting for the cold warm-up, to its -32800 | 64 / 66 ms | — | 100 ms | **met**. Nearly all of it is the preceding `didOpen`, still about 60 ms on the dispatch loop (C1, first-open `codegen.Open`); the cancel itself is answered on arrival |
| U1 | cold open of a `.gsx` until the client sees `$/progress` begin | 566 / 570 ms | 566 / 567 ms | begin by 500 ms of work | **met**: 500 ms delay plus the `window/workDoneProgress/create` round trip |
| U4 | first `.go`→`.gsx` definition right after a cold open: first reply | 265 / 269 ms (`null`) | 265 / 265 ms | `null` after 200 ms | **met**: gopls answers the Go side meanwhile |
| U4 | first `.gsx`→`.gsx` definition right after a cold open | 3.90 / 3.96 s, progress shown from 0.57 s | 1.08 / 1.10 s | wait with progress | met; the wait is the load (C4) |
| C4 | cold `.go`→`.gsx` definition, time to first result (open, warm-up, query) | 3.55 / 3.59 s | 1.11 / 1.14 s | 1 / 2 s | not met (the load); was 3.84 / 4.38 s with the load inside the request |
| C1 | open `.go` in a Go-only package (first open; the warm-up it starts is untimed) | 63 / 68 ms | 64 / 160 ms | 2 / 10 ms | latency not met, as before |

What the user sees on the first query, on eos: opening a `.gsx` shows "gsx: loading packages" at about 0.57 s, and a `.gsx` query waits for it, answering after about 3.9 s. From a `.go` file the first gsx answer is `null` within about 0.27 s, while gopls answers the Go side; a `.go`→`.gsx` definition issued after the progress ends answers in under 1 ms. Unrelated requests are answered throughout, and a cancelled waiter is answered at once.

**Unmeasured, still open.** The C1 split between first open and later opens. A running analysis cannot be interrupted: codegen takes no context, so cancellation releases the waiting request and skips a superseded analysis that has not started, but a running one finishes and its result is discarded. Requests share the analyzer's mutable state rather than a snapshot of it: a request that started before a notification may see the analyzer after it (the server-side state it reads is snapshotted). A watched-file event during a load still blocks the dispatch loop, because `RefreshDisk` takes the Module's analysis lock. `exit` drains in-flight work but waits at most 10 s for a warm-up (the load cannot be cancelled); past that, requests waiting on it are answered -32800 and the process exits without it. `workspace/symbol` waits for running loads and skips modules whose load failed.

## Sources

- [G1] https://github.com/golang/tools/blob/master/gopls/doc/design/design.md
- [G2] https://github.com/golang/tools/blob/master/gopls/internal/telemetry/latency.go
- [G3] https://go.dev/blog/gopls-scalability
- [G4] https://github.com/golang/tools/blob/master/gopls/doc/settings.md
- [G5] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/completion_test.go
- [G6] https://github.com/golang/tools/releases/tag/gopls%2Fv0.15.0
- [G7] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/didchange_test.go
- [G8] https://github.com/golang/tools/blob/master/internal/jsonrpc2/handler.go
- [G9] https://github.com/golang/tools/releases/tag/gopls%2Fv0.12.0
- [G10] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/repo_test.go and `doc.go` in the same directory
- [G11] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/bench_test.go
- [G12] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/references_test.go
- [G13] https://github.com/golang/tools/blob/master/gopls/internal/test/integration/bench/iwl_test.go
- [G14] https://github.com/golang/tools/blob/master/gopls/internal/cache/check.go
- [G15] https://github.com/golang/tools/blob/master/gopls/internal/cache/snapshot.go
- [G16] https://github.com/golang/tools/blob/master/gopls/internal/cache/typerefs/doc.go
- [G17] https://github.com/golang/tools/blob/master/gopls/internal/protocol/protocol.go
- [G18] https://github.com/golang/tools/releases/tag/gopls%2Fv0.13.0
- [G19] https://github.com/golang/tools/blob/master/gopls/internal/filecache/filecache.go
- [G20] https://github.com/golang/go/issues/62665
- [G21] https://github.com/golang/go/issues/61207
- [G22] https://github.com/golang/tools/blob/master/gopls/internal/server/general.go
- [G23] https://github.com/golang/tools/blob/master/gopls/internal/progress/progress.go
- [G24] https://github.com/golang/tools/blob/master/gopls/internal/settings/default.go
- [G25] https://github.com/golang/tools/blob/master/gopls/internal/cache/view.go
