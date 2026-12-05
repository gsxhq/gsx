# Persisted reference shards

Status: draft 2026-12-05; decisions 1 and 2 settled by the maintainer 2026-12-05, 3 and 4 open (section 8). This is the second half of C5 cold: the parallel analysis spec reaches p95 and leaves p50 to persisted shards (`2026-12-04-parallel-analysis-design.md`, sections 1 and 6). It is also the on-disk cache that criteria decision 2 deferred "until the lazy world and index shards land, then decide with measured cold cost" (`2026-12-02-lsp-performance-criteria.md`, section 6). Every number is measured in section 2 unless marked *estimate*.

## 1. Goal, non-goals, verdict

**Goal.** A cold references or rename request reads the shards of unchanged packages from disk instead of analyzing those packages. A shard is a package's symbol graph (`sourceintel.SymbolGraph`). The disk store is exact: a stored shard is used only when its key matches. Moves C5 cold p50 from session two onward.

**Verdict from the probe.**
- On the 231-package module at 8 workers, a cold references walk takes 0.93 s to find its scope, then 2.4–2.7 s to analyze 290 packages into shards. Reading and decoding the same 290 shards from disk takes 55–85 ms.
- **C5 cold p50 (2 s) becomes reachable** for every session after the first: about 1.1–1.3 s *estimate* (section 6). The 0.93 s scope step becomes the floor, so it becomes the next lever.
- **A first-ever session gains nothing**, and neither does a session whose edits since the last one reach a hub package. Deep keys make every importer of an edited package miss (section 4.6).

**Non-goals.**
- Persisted typed data: export data, `types.Package`, `PackageResult`. Shards carry no `types` pointers, which is why they can be persisted without a second type universe (lazy world spec, section 3.8, tier 2).
- workspace/symbol and component-parameter families. They read typed `PackageResult`s (`gen/lsp.go`, `joinComponentParamFamilies`, `ModuleSymbols`), not shards. They would need their own persisted facts.
- Cache eviction. A separate session is drafting it, and it is a prerequisite (section 4.7).
- The generation cache (`.x.go` output) and the `go list` graph cache. Both exist and are unchanged (section 3).

## 2. Measurements

**Method.** A throwaway probe test ran in `gen` on main `6c867ad7`. It opened the module through `lspAnalyzer.moduleForDir` with the graph cache on (`GSXCACHE` pointed at a scratch directory, warmed by one run first). It then ran `ReferenceScope` and `ReferenceShards` for `ds/button`, the references probe of `lspbench`. It encoded each shard with `encoding/gob` and wrote it to a temp dir. Finally it read and decoded every shard back, rebuilding definitions, references and the sorted occurrence tables as `finalize` does. There were three runs at `GSX_ANALYSIS_WORKERS=8`, after one run that warmed the graph cache.

| Step | Time |
|---|---|
| Module open (lazy) | 70 ms |
| `ReferenceScope`, 291 dirs, graph cache hit | 0.91–0.93 s |
| `ReferenceScope`, graph cache miss | 3.0–3.6 s |
| `ReferenceShards`, 290 shards analyzed | 2.43–2.71 s |
| Encode 290 shards (gob) | 146–158 ms |
| Read and decode 290 shards, serial | 214–236 ms |
| Read and decode 290 shards, 8 goroutines | 55–84 ms |
| Read and sha256 every `.go` and `.gsx` of the module (9,857 files, 72 MB, page cache warm) | 212–225 ms |

**Size.** The 290 shards hold 1,134,457 occurrences. The first encoding repeated every key string per occurrence and came to 79 MB. Interning keys per shard (a key table, occurrences by index) brings it to **34.2 MB**: p50 39 KB, p95 442 KB, max 2.9 MB per shard. Paths were still absolute and stored once per file. The scope is 290 of the module's 291 gsx dirs, so 34 MB is roughly the whole module's shards for one source state.

**Where the 0.93 s scope step goes** (CPU profile, graph cache hit): `runPrologue` → `buildSourceInventorySnapshots` → `sourceview.Build` 0.44 s, of which manifest construction is 0.22 s and `.gsx` inspection 0.20 s. The lazy syntax store parses 4,894 project Go files (`ProjectGoFilesParsed`); the reference graph needs only their imports. The metadata graph read is 0.11 s.

**Not measured yet:** computing package keys for the scope's closure (bounded above by the 0.21 s full-module hash, since the manifest already holds every file's bytes), and write throughput under a concurrent walk.

## 3. What is persisted today, and why it does not serve C5

Both live in the user cache dir (`gen/cachestore.go`, `cacheDir`), with a `CACHEDIR.TAG`.

| Cache | Holds | Key | Used by |
|---|---|---|---|
| Generation (`gen/cachestore.go`, `gen/cachekey.go`) | one directory's `.x.go` bytes and warnings | `computeKey`: `codegenIdentity()` (`codegen.Version()` plus a sha256 of the gsx binary), build context, the configuration that feeds codegen, and `CacheProjection.Digest`, which hashes the directory plus every package reachable from its Go imports, `.gsx` imports and configured roots | `generate`, `watch`, `dev` |
| `go list` graph (`gen/graphcache.go`) | the metadata graph, module-relative | query, context fingerprint, overlay, go.mod/go.sum, checked against a witness of the files `go list` read | `generate`, and the LSP's `MetadataGraph` source (`gen/lsp.go:225`) |

The LSP already benefits from the graph cache: it hit in 10 of 11 cold `lspbench` server runs, and a miss costs about 2.1 s of `ReferenceScope` (section 2). The generation cache cannot serve the LSP. The LSP needs types and symbols, not generated text, and module-local gsx packages are analyzed from skeletons, never from on-disk `.x.go` (lazy world spec, section 3.4).

What carries over is the generation cache's **key discipline**: the generator's identity, its configuration, and a digest of the full reachable source. That is what makes the generation cache exact, and the shard key reuses it (4.2).

## 4. Design

### 4.1 What is stored

One entry per package shard:
- the shard's **occurrences**, per file: start, end, kind and key index;
- a **key table**;
- the **source versions** (size, sha256) of the files it indexes.

Definitions and references are rebuilt from occurrences on decode, as the probe did. Paths are stored **module-relative** and rebased onto the opening module's root on load, as the generation cache already does for warnings (`relWarnings`). That keeps entries valid across checkouts and worktrees of one module.

Package-local `#n` keys need nothing special. They are numbered per Keyer and only ever answered from the graph that minted them (`ObjectKey.IsPackageLocal`, `internal/sourceintel/key.go:30`). A stored shard is one graph, so its numbering is internally consistent, and it never meets another Keyer's numbering.

The codec is versioned. A decode error is a miss, and the entry is overwritten on the next build.

### 4.2 Key

`shardKey = sha256(format version, codegenIdentity(), build context, per-dir codegen configuration, package key)`

- **Package key:** the lazy world spec's 3.6 key, the package's local key plus its dependencies' package keys, computed for project packages. The local key covers:
  - import path, name, Go version and sizes;
  - the world identity;
  - the hashes of its compiled Go files and `.gsx` files.

  This is gopls' deep key minus its `typerefs` pruning (section 4.9).
- **`codegenIdentity()`:** every gsx build gets its own entries, as with the generation cache. A codegen change can change skeletons, and so spans and keys.
- **Configuration:** the inputs `computeKey` folds in (filters, aliases, renderers, classifier fingerprint, class merger, minify and serialization flags). Any of them can change a skeleton.

Lazy world step 2 already keys external world entries by a recursive package key (lazy world spec, "Step 2 as built"). Step 1 here extends that to project packages. It needs the metadata graph, which the scope step already holds, the manifest's bytes, and the `.gsx` import edges `buildReferenceGraph` already computes.

**Open buffers.** A package with an open buffer that differs from disk gets its key from the buffer's bytes. Its shard is then built fresh and is not written (4.4). An open buffer equal to disk keys like disk.

### 4.3 Read path

A walk (`ReferenceShards`, and `PackageShard` for the excluded cursor dir) computes shard keys for its scope before planning:
- a **hit** decodes the shard and removes the package from the plan;
- a **miss** stays in the plan and is analyzed as today. Its analysis pulls in whatever dependencies it needs, hit or not, because a hit supplies a shard and never a `types.Package`.

Lookups and decodes run as tasks on the analysis pool, so they count against `AnalysisWorkers`, report progress, and honour cancellation like any task. A shard read from disk enters the same `shards` slot table a built shard does. From there on the walk cannot tell the two apart.

**Verification.** On load, every file's stored source version is compared with the manifest's bytes. The shard key already implies equality, so a mismatch means a key bug. It counts `ShardDiskMismatches`, which gates at 0, and is treated as a miss.

### 4.4 Write path

A task that builds a shard writes it after publishing it to its slot, off the request's critical path:
- through a bounded writer (one goroutine, queue capped by bytes);
- dropped when the queue is full, never blocking a task;
- atomically, using `writeAtomic`'s temp-plus-rename.

Entries are content-addressed, so two gsx processes writing one key write identical bytes and the rename race is harmless. Shards of open buffers that differ from disk are not written. They would be keyed by unsaved content and rarely read again.

`generate` does not write shards (decision 2).

### 4.5 Errors

A shard is built only from a successful analysis today (`resultShard`, `analysisShard`). Failed analyses are not memoized (parallel spec decision 5), so nothing derived from a failure reaches the disk.

A read error, decode error or mismatch is a miss. The store never fails a request.

### 4.6 Invalidation and write amplification

With deep keys, an edit to a package changes the key of every package that reaches it. Editing a hub such as `ds/button` and reopening misses 290 shards, so the session pays today's cold cost and writes about 34 MB of new entries.

gopls narrows this with `typerefs`: a package's key covers only the packages its declarations can reach through type references (`check.go:1322–1355`, section 4.9). An importer whose declarations do not mention the edited package keeps its key.

This spec uses deep keys (decision 1), which are exact and need no new analysis. Step 4 measures the hit rate across real edit and reopen sequences before any narrowing is designed (decision 1).

### 4.7 Size

The cache has no eviction today: the maintainer's is 9.3 GB in about 90,000 files. Every gsx rebuild abandons every earlier entry, because `codegenIdentity()` hashes the binary.

Shards add about 34 MB per source state of a 231-package module, plus the misses after each hub edit. **This spec does not ship before an eviction policy does.** gopls' `filecache` is the model: a soft 1 GB budget, files older than 5 days since last access deleted, the oldest deleted first when over budget (`filecache.go:324`, `:531`, `:599`).

### 4.8 Concurrency

Reads are pure. A write publishes only via rename. Several gsx processes (two editors, an LSP and a `generate`) share the store safely.

The analysis gate is unchanged. Key computation and lookups happen inside the walk's tasks, which already enter it shared. A mutation that changes a package's bytes changes its key, so a stale lookup cannot be published under the new key.

### 4.9 gopls

| | gopls v0.24.0 | gsx (this spec) |
|---|---|---|
| Persisted per package | `xrefs`, method sets, tests, diagnostics, export data (`check.go:429–449`) | the reference shard only |
| Key | local key plus the local keys of `typerefs`-reachable packages (`check.go:1346–1355`) | local key plus all dependencies' keys (deep) |
| Write | `go storePackageResults` after each check, errors logged (`check.go:421`, `:447`) | bounded background writer after each shard build |
| Store | `filecache.Get`/`Set` by kind and 32-byte key; soft 1 GB budget; 5-day max age (`filecache.go:121`, `:233`, `:324`, `:531`) | the existing cache dir, a `shards` kind; eviction from the separate session |

## 5. What stays as it is

- `generate`, `watch` and `dev` analyze as today and do not write shards (decision 2). Their output never depends on the store.
- Warm requests read in-memory slots and never touch the disk.
- The first open of an editor still pays the scope step. The cursor package is analyzed when its buffer differs from disk.

## 6. Expected numbers (estimates)

Cold references on the 231-package module, second session, sources unchanged, graph cache hit, 8 workers:

| Part | Today | With the store |
|---|---|---|
| Scope step | 0.93 s | 0.93 s |
| Package keys for the closure | — | ≤ 0.2 s (bounded by the full-module hash) |
| Shards | 2.4–2.7 s analyzed | 0.06–0.09 s read and decoded |
| Union and answer | small | small |
| **Total** | **3.2–3.9 s** (parallel steps 4–5 plan, "Measured") | **about 1.1–1.3 s** |

Rename has the same shape. After an edit to a hub package the next session is today's cold, plus the background writes.

## 7. Migration plan

Each step ships alone with counter gates. Byte-identity of `generate` is untouched throughout, because nothing on its path reads the store.

| Step | Change | Counter gates |
|---|---|---|
| 1 | Package keys for project packages (lazy world 3.6, pulled forward from its step 5); a `PackageKeysComputed` counter | a key changes exactly when a file of the package or of a dependency changes, or the codegen configuration does; keys are equal across two checkouts of one module |
| 2 | Shard codec and the `shards` store kind: module-relative paths, interned keys, versioned format | round-trip equality over every corpus case and the examples, built shard against decoded shard (`At`, `Definitions`, `References` over every occurrence); a fuzzed decoder never panics |
| 3 | Walks read and write the store (4.3, 4.4): `ShardDiskHits`, `ShardDiskMisses`, `ShardDiskWrites`, `ShardDiskMismatches`, `ShardDiskBytesRead` | cold references in a fresh process over a warm store: `ShardBuilds` = 0, `PackageAnalyses` = 0 outside the cursor package, `ShardDiskHits` = scope size, `ShardDiskMismatches` = 0; after a declaring-package edit: misses equal exactly that package's reverse closure; every reference answer of the navigation matrix is identical with the store warm, cold and disabled |
| 4 | Measure on the 231-package module: cold references and rename, second session, n = 10, against step 3 off; then a recorded week of edit and reopen sequences for the hit rate (decision 1) | n/a |

The adversarial reviewer probes:
- a corrupted, truncated and foreign-version entry;
- two processes writing one key;
- a checkout moved after writing;
- an edit racing a walk's lookups;
- a store on a read-only filesystem.

## 8. Risks and open decisions

**Risks.**
- **The scope step becomes the floor.** At 0.93 s it is most of the remaining request. Its parse of 4,894 project Go files where the reference graph needs only imports is a separate lever, not designed here.
- **Hit rate in practice.** A `git pull` that touches a hub turns the next session cold. Step 4 measures it before more is built.
- **Disk use before eviction lands** (4.7). Hence the ordering.
- **A key bug serves wrong references silently.** Verification against source versions (4.3) catches a file mismatch but not a wrong dependency key. Step 1's gate and the reviewer's edit probes are the defence.

**Decisions** (1 and 2 settled by the maintainer, 2026-12-05; 3 and 4 open).
1. **Key granularity: deep keys first.** `typerefs`-narrowed keys need a declaration reference graph that gsx does not have; step 4's hit-rate measurement decides whether to build one.
2. **Does `generate` write shards?** It analyzes every package, so writing shards would make the first LSP session after a `generate` warm. The cost is building shards it does not need: 0.90 s for 288 shards in the parallel spec's profile (section 2.2), plus 34 MB of writes. **Settled: no in step 3**; revisited with step 4's numbers.
3. **Persisted facts for workspace/symbol and parameter families.** Out of scope here. They need typed results today.
4. **C5 target.** Re-set after step 4, as after parallel step 3.

## Sources

- gopls v0.24.0, `gopls/internal/cache/check.go`: `storePackageResults` (`:421–449`), package key from the local key and `typerefs`-reachable local keys (`:1322–1355`), export data from the file cache (`:327`).
- gopls v0.24.0, `gopls/internal/filecache/filecache.go`: `Get` (`:121`), `Set` (`:233`), the 1 GB budget (`:324`), the 5-day max age (`:531`), oldest-first deletion over budget (`:599`).
- gsx: `internal/sourceintel/graph.go` (`SymbolGraph`, `NewPackageShard`), `internal/sourceintel/key.go` (`ObjectKey`), `internal/codegen/reference_scope.go` (`ReferenceScope`, `ReferenceShards`, `cachedShard`), `gen/cachekey.go` (`computeKey`), `gen/cachestore.go`, `gen/graphcache.go`.
- Criteria: `2026-12-02-lsp-performance-criteria.md`; lazy world: `2026-12-02-lazy-world-loading-design.md`; parallel analysis: `2026-12-04-parallel-analysis-design.md`.
