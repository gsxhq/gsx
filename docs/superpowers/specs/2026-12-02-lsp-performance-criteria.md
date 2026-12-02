# gsx language server: performance criteria

Status: decisions settled 2026-12-02 (section 6); targets C2–C6 pending re-baseline. Baseline numbers are single runs on eos (v0.5.0 and #282, merged as 79f19020); no p50/p95 distribution exists yet.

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
