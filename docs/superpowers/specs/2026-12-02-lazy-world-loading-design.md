# Lazy world loading

Status: accepted 2026-12-03 (decisions in section 6); steps 1–3 landed (notes at the end of section 5), step 4 is next. Step 3 of the LSP performance plan (`2026-12-02-lsp-performance-criteria.md`, lesson 1). No number below is measured unless it cites section 8 of that spec; the rest are estimates that step 1 replaces with counters.

## 1. Goal and non-goals

**Goal.** A `Module`'s first use costs work proportional to the import closure of the queried package, not to `./...` plus every dependency. Moves C4, C6 (cold) and C8; removes the world reload from C3 for `.go` edits; lowers the floor under C5 cold.

**Expected on eos-shape** (231 gsx packages, 256 Go importers, 1,292 external packages):

| Criterion | Today (section 8, p50) | Expected | Reasoning |
|---|---|---|---|
| C4 cold definition | 3.8–4.5 s | 1.5–2 s; under 1 s only on a `go list` graph-cache hit | `go list` alone is about 1.3 s idle on this shape (`2026-10-30-go-list-graph-cache-design.md`). The rest of today's load parses and fully checks about 1,780 packages; the lazy path does that for the closure only, without bodies for externals |
| C6 first diagnostics | 5.1 s | same as C4 `.gsx` | it is the cold load plus 53 gsx analyses |
| C3 definition after `.go` edit | 4.3 s | 0.3–0.7 s | no load; re-check of the declaring closure (9 gsx, 29 Go) remains, so 100/200 ms is not promised |
| C5 cold | 10–13.5 s | 7–10 s | only the load share goes. 230 gsx analyses and 390–490 Go checks remain. **Not met by this spec** |
| C8 RSS | 2.4–2.6 GB cold, 3.3–4.1 GB module-wide | 0.6–1.0 GB for one closure; 1–1.5 GB module-wide with the LRU | scales with the closure. 600 MB steady is plausible, peak is not: bodies are still parsed, then dropped |

The C4 estimate assumes the queried closure reaches a minority of the 1,292 externals. The checker imports every import spec even with bodies ignored, so one hub importing a large SDK pulls that SDK's whole import closure. Step 1 reports the real closure size before any typing change ships.

**Non-goals.** On-disk caches of typed data (criteria spec, decision 2); concurrent snapshots and cancellation (lesson 4); body-less checks of *project* dependencies (decision 3, deferred); `typerefs` pruning; Bundle mode.

## 2. Current design

- `externalImporter` (`internal/codegen/module.go:669`) issues one `packages.Load` with `NeedSyntax|NeedTypes|NeedDeps|…` (`:717`) over the config packages plus `./...` (`:763`), into the Module-lifetime `m.fset`.
- In go/packages that mode parses every dependency from source (`needsrc`, `packages.go:808`, x/tools v0.52.0) and checks every body: `IgnoreFuncBodies: ld.Mode&NeedDeps == 0 && !lpkg.initial` (`:1247`) is false for all of them.
- The project half of that work is discarded. Module-local `*types.Package` values are dropped (`module.go:812–821`) and re-checked on demand by `moduleImporter.Import` (`module_importer.go:211`) through `typesPackageWith` (`:879`), `analyze` (`:1101`) and `goPackageAnalysisWith` (`go_package_index.go:51`). Only syntax is kept (`projectSourcePackage`, `source_inventory.go:26`, with per-file hashes from `parsedSourceHashes.parseFile`, `:76`).
- The shared world (`sharedworld.go`) avoids this only for modules whose external surface is what configuration names. `loadExternalGraph` (`:567`) falls back to the full load on a load path or import outside the config closure and latches the verdict (`markWorldUnservable`, `:736`). eos imports third-party packages, so it always takes the full load.
- Positions: `m.fset` covers everything on the full path (`module.go:170–176`); the shared world has its own never-rebuilt FileSet above `sharedWorldBase = 1<<40` (`sharedworld.go:33`), and `positionResolver` (`:913`) routes numerically. `rebuildFset` (`module.go:1282`) drops ext, both type caches, results and parse cache together.
- A changed `.go` override sets `goSourceReload` and `sourceInventoryDirty` (`module.go:463–466`), so the next analysis rebuilds the fset and reloads the world. Saved `.go` edits already swap syntax in place (`refreshGoSyntaxLocked`, `source_inventory.go:292`).
- `generate`, `watch`, `dev`, `fmt` and the LSP all open the same `codegen.Module` (`gen/resolver.go:204`, `gen/watchsession.go:110`, `gen/fmt.go:388`, `gen/lsp.go:206`).

## 3. Proposed design

### 3.1 Metadata-only load

Replace the typed load with one metadata query for the same patterns: names, `CompiledGoFiles`, imports, module, errors. No `NeedSyntax`, no `NeedTypes`. This is gopls' load: no syntax, types or export bits, and `Fset: nil // we do our own parsing` [L1]. The result is an immutable graph with forward and reverse edges, as in `metadata.Graph` [L2].

- It must carry what `typeCheckEnvironment` (sizes, per-module Go version), `projectSourcePackages`, `externalBackedgePackages` and the source manifest read today. Back-edges are rejected from the graph before any typing.
- Source it through the existing graph cache (`gen/cache_pipeline.go:176`), so a session after a `generate` skips `go list`. That cache is exact by design; it is not a new on-disk cache.
- `-compiled` still runs cgo, as today.

### 3.2 Project packages: parse and check on demand

Project packages are already checked on demand. Their syntax is now also parsed on first use, per package, into `m.fset`, with the parse mode and hash recording `parsedSourceHashes` uses today. `sourcePackages[dir].syntaxByFile` becomes a lazily filled store keyed by path and content hash. `companionGoSources`, the index provenance check and `refreshGoSyntaxLocked` read it unchanged.

### 3.3 Typing external packages

| | `go list -export` + `gcexportdata` | Self-encoded shallow export data (gopls) | Body-less source check |
|---|---|---|---|
| Cold cost | compiles every dependency on a cold build cache; action-ID hashing when warm | zero on a hit, but a hit needs a persistent cache | parse + declaration check of the import closure |
| Closure | deep, self-contained | API-reachable packages only [L3] | full import closure |
| Positions | posbase, line, column after `//line`; no physical offsets (`cmd/compile/internal/noder/writer.go`) | byte offsets with synthetic line tables; "Only the lines of needed positions are saved faithfully" [L4] | real files, exact |
| Failure | a dependency that does not compile yields nothing | falls back to a body-less check | partial types, errors reported |
| Coupling | reader supports "only the last two Go releases plus tip", and compiler-format support is slated for removal in Go 1.29 [L5] | private format, versioned with the binary | none beyond `go/types` |

**Recommendation: body-less source checks, and only that.**

1. It is the only option that keeps the position invariant without new machinery. `objectSourceLocation` (`internal/lsp/definition.go:520–537`) needs both the `//line`-adjusted position (authored `.gsx` beside a dependency's `.x.go`) and the physical one. Compiler export data cannot give the second.
2. Export data is only faster than a body-less check when it is already on disk, and the criteria spec's decision 2 defers that. gopls itself uses exactly this path on a cache miss: `checkPackageForImport` sets `IgnoreFuncBodies`, parses with `SkipObjectResolution`, and "type-check[s] as fast as possible" [L3].
3. `go list -export` moves the cost into a compile the user did not ask for and ties gsx to a reader x/tools is deprecating. gopls never consumes it: its decoder "cannot import data from cmd/compile" [L4].

If the deferred on-disk cache (criteria spec, decision 2) lands later, it caches this path's output. It is not a second way of typing.

**Mechanics.** An external package is parsed (comments kept, object resolution skipped) and checked with `IgnoreFuncBodies` the first time `moduleImporter` delegates its path, dependencies first, from the metadata graph. The AST is dropped after the check; the `types.Package` and the FileSet entries stay. `go/types` skips the unused-import check when bodies are ignored, so declaration-level results match the full check.

**Exception, required for parity.** Configured packages (filters, aliases, renderers, class merger, `LoadPkgs`) are requested packages and are checked **with** bodies. `extErrs` exists so that "filter packages must not be silently partial" (`module.go:210`), and `checkRendererPkg` rejects a broken renderer; a body-less check would silently admit a body error there.

### 3.4 gsx packages

Module-local gsx packages keep coming from skeletons through `analyze`, never from on-disk `.x.go`. Nothing changes except that their Go companions are parsed lazily. An *external* gsx dependency is an ordinary external: its shipped `.x.go` is parsed for real, so its `//line` directives survive.

### 3.5 FileSet and position invariant

Generalize the shared world into the **external world**: one per resolution context, holding the metadata graph's external half, a per-path once-guarded slot for each typed package, and its own never-rebuilt FileSet above `sharedWorldBase`.

- Every external position lives in the world FileSet; every project position in `m.fset`. `positionResolver` is unchanged, and so is go-to-definition into dependencies.
- The world FileSet only grows. A retained `PackageResult` captured the pointer, and the pointer never changes, so the capture rule (`sharedworld.go:902–912`) still holds.
- `rebuildFset` stops dropping external types. It becomes a project-only reset.
- One `types.Package` per import path per world; every Module on that world shares it.

**World identity** is today's key minus the path set: build env, toolchain, and the origin hash of go.mod resolution plus go.sum (`sharedWorldOrigin`). A package enters when imported, and its content is fixed by (origin, path). That differs from the descoped extension tier, whose key was the project's import set (`2026-08-13-project-shared-world-design.md`, "Extension tier, descoped"). Vendoring and workspaces still bind the world to the module root. Mutable sources (replace targets, workspace members, a development GOROOT) keep file and directory stamps; a stale stamp drops the whole world, because importers pin package identity. Unhealthy packages are served but not cached, as now.

This deletes the config-closure composition, the coverage fallback and the `sharedWorldUnservable` latch. Every module rides the world.

### 3.6 Content-keyed invalidation

gopls keys a package by "the hash of the local key of this package, and the local key of all reachable packages" [L3], and reloads metadata only when a header changes: package name, or "a new, potentially valid import was added" [L6].

- **Local key**: import path, name, Go version, sizes, world identity, hashes of the compiled Go files and `.gsx` files, and for gsx packages the gsx version and the per-dir config that feeds codegen.
- **Package key**: local key plus direct dependencies' package keys.
- Reverse-edge eviction (`invalidateScopeLocked`) stays the invalidation mechanism. It is exact and already gated. Keys are the *identity of derived artifacts*: an index shard or parsed file is valid if and only if its key matches. That is what lets a shard outlive its typed package (3.8).
- **Metadata** is reloaded only when a file's package clause, import set, build constraints or directory membership changes (`equalBuildConstraints` and `parsedImportPaths` already exist, `source_inventory.go:445`, `:462`), or go.mod, go.work or gsx.toml changes. A body edit never runs `go list`.

### 3.7 In-place `.go` syntax swaps

The override swap being built in the other session is the transition this design needs; this spec adds no second one. The contract between them:
- a swap replaces one entry of the lazy syntax store (3.2), or records the new hash if the file was never parsed;
- it is legal exactly when the metadata predicate in 3.6 says nothing changed;
- otherwise it requests a metadata reload, which no longer discards the external world.

### 3.8 Retention

| Tier | Holds | Evicted |
|---|---|---|
| 0 Metadata | graph, file hashes | on metadata reload |
| 1 External types | `types.Package`, FileSet lines; no AST, no `Info` | whole world only |
| 2 Index | per-package shard (`sourceintel.SymbolGraph`: keys and spans, no `types` pointers), keyed by package key | key mismatch |
| 3 Typed project package | `pkgTypes`, `goPkgAnalyses` | LRU |
| 4 Full `PackageResult` | skeleton, `Info`, parsed `.gsx` | LRU; pinned for open buffers |

- An eviction is always reverse-closed: evicting a package evicts its retained importers, exactly as an invalidation does. Otherwise a re-check would mint a second identity under live importers. The LRU evicts packages with no retained importer first.
- Module-wide queries build a shard and then release tiers 3–4 for packages no open buffer needs. That is what bounds the 3.3–4.1 GB peak.
- gopls does the same: "don't persist syntax packages", and typed data is cached only for open packages [L3].

## 4. Shared `Module` or an LSP-only loader

**Recommendation: one `Module`, one loader, for every consumer.**

An LSP-only loader gives the editor and `generate` two type universes. Any difference in what a dependency exports, or in which errors are observed, becomes a diagnostic one tool shows and the other does not, and nothing in the corpus would notice, because the corpus runs `generate`.

Where the shared design could still change `generate`, and how each is closed:

| Divergence | Closed by |
|---|---|
| Body errors in dependencies no longer seen | no generate path reads them; `extErrs` is consulted for configured packages, which keep full checks (3.3) |
| Errors in packages outside the closure are not seen | they were per-package and unread; whole-load failures still come from the metadata query |
| Declaration types differ with bodies ignored | they do not, by `go/types` construction; proven by the probe in step 2 |
| Position of filter and renderer declarations in diagnostics | same real files; corpus goldens pin the text |

`generate` gains too: a cold run on a cache miss stops type-checking the world.

## 5. Migration plan

Each step ships alone. Byte-identity for every step: `go test ./internal/corpus -run TestCorpus` and the examples drift check without `-update`, then `make ci`, then `gsx generate` over eos with an empty `git diff` and an identical diagnostic list.

| Step | Change | Moves | Counter gates |
|---|---|---|---|
| 1 | Metadata graph beside the existing load. New counters: `MetadataLoads`, `TypedLoads`, `ExternalPackagesChecked`, `GoFilesParsed`, `ExternalClosureSize`. Add a third-party-closure parameter to the generator (section 8 asks for it) | nothing; makes the closure measurable | counters reported; generator S and 2S both contain externals outside the probe's closure |
| 2 | External world with body-less checks; delete composition, coverage fallback and latch | C4, C6 cold, C8 | cold definition: 1 metadata load, 0 typed loads, `ExternalPackagesChecked` equal to the closure size the test computes from the graph; equal at S and 2S in **fresh processes** (the world is process-wide, section 3 caveat) |
| 3 | Lazy project parsing | C4, C8 | `GoFilesParsed` equals the files of the local closure; opening a Go-only `.go` file still reports 0 loads and 0 parses (C1) |
| 4 | Metadata-versus-content split, on top of the override swap | C3 `.go` | body edit: 0 metadata loads, 0 external checks, `PackagesInvalidated` equal to the reverse closure; import edit: exactly 1 metadata load, 0 external re-checks |
| 5 | Package keys, index tier, LRU, streamed shard builds | C8, C5 warm after eviction | references after evicting a typed package: 0 analyses when keys match; `HeapInuse` after forced GC within 15% of budget; retained-package gauge bounded at 2N as at N |

**Step 2 probe (throwaway, by the adversarial reviewer).** For every external package reachable from the corpus, the examples and eos, compare the full-load and body-less `types.Package`: every package-level object's `types.ObjectString`, method sets, and adjusted and physical positions. Any difference blocks the step.

**Step 2 as built.** Two choices go beyond the text above; neither changes a decision.
- World entries are keyed by a recursive package key (3.6's shape: metadata, compiled files, Go version, dependencies' keys) rather than by import path alone. The world's own identity is as in 3.5; the key makes an entry impossible to bind to dependencies of other content, which a path key would only avoid by the origin hash. Contents under the module cache, the build cache and a release GOROOT are fixed by the key; other files are stamped.
- Decision 2 needed the graph cache check itself to accept open buffers: a manifest with overrides stays witnessable (the witness already reads overlaid headers and embed lines; an overlay entry in a directory no listing describes is unwitnessable), and the graph key leaves authored Go buffers' bytes to the witness.

**Step 3 as built.** Three choices go beyond 3.2 and 3.7; none changes a decision.
- A never-parsed file's bytes come from the load's manifest snapshot, not from a disk read at first use. The manifest already holds every authored Go file's bytes as the load saw them, so a late parse cannot read a file written after the load (a generated `.x.go`, an edit not yet refreshed). Compiled files outside the module, cmd/go's cgo outputs in the build cache, are read at load, since a cache trim could remove them before first use.
- A swap on a package nothing has parsed records the new bytes and does not parse them, so a parse error in them is reported by the package's first parse, as a fresh load reports it, instead of forcing a reload. cmd/go's errors on the package still refuse the swap.
- Measured on eos-shape (10 fresh processes per scenario, p50): cold definition `.go` → `.gsx` 1.65 s and `.gsx` → `.gsx` 2.35 s with the graph cache warm (2.94 s and 3.74 s off), against step 2's 1.72 s and 2.53 s in the same session; first diagnostics 2.37 s. Go files parsed 6,952 → 2,697 and 8,208 → 4,374; the rest is the external closure. The cold-session C8 ceiling (decision 5) is now **564 MB**, from 878 MB.
- `ProjectGoFilesParsed` is the gated counter: `GoFilesParsed` also counts the external world's parses since step 2. First parses after the load do not spend the FileSet growth budget, which counts re-parses.

## 6. Risks and open decisions

**Risks.**
- **The closure is most of the world.** If hubs import heavy SDKs, C4 lands near 3 s, not 1.5 s. Step 1 answers this before the design is committed.
- **C4 at 1 s depends on a graph-cache hit.** A cold `go list` is 1.3 s on its own. A first-ever session cannot meet the p50.
- **C5 cold stays unmet.** It needs parallel analysis or persisted shards; both are outside this spec.
- **World lifetime.** One world per resolution context, with no partial eviction.

**Decisions** (settled by the maintainer, 2026-12-03).
1. **Typing: body-less source checks only.** External packages are typed from source with `IgnoreFuncBodies`; configured packages (filters, aliases, renderers, class merger, `LoadPkgs`) keep full checks (3.3). No export-data path.
2. **The LSP reads the `generate` graph cache.** It holds metadata only and is exact, so it is not the deferred typed-data cache. C4 keeps its 1 s / 2 s target, met on a cache hit; a first-ever session pays the cold `go list`.
3. **Body-less checks for project dependencies: deferred.** Revisit with step 2's measured cold cost; the identity ruling (evict importers or a second `types.Package`) is made then.
4. **LRU budget: decided at step 5.** CI gates only counters, so the budget mechanism must be gateable as a count; step 5's `HeapInuse` gate conflicts with that and is settled with the budget.
5. **C8 is set twice.** After step 2, the cold-session RSS on eos-shape becomes a ceiling; after step 5, the real target. Both stay per-release manual checks, not CI gates (criteria spec, decisions 1 and 4).

## Sources

- [L1] https://github.com/golang/tools/blob/master/gopls/internal/cache/load.go
- [L2] https://github.com/golang/tools/blob/master/gopls/internal/cache/metadata/graph.go
- [L3] https://github.com/golang/tools/blob/master/gopls/internal/cache/check.go
- [L4] https://github.com/golang/tools/blob/master/internal/exportdata/iexport.go and `iimport.go` (in gopls v0.24.0: `internal/gcimporter`, `IExportShallow` / `IImportShallow`)
- [L5] https://github.com/golang/tools/blob/master/go/gcexportdata/gcexportdata.go
- [L6] https://github.com/golang/tools/blob/master/gopls/internal/cache/snapshot.go
- gopls v0.12 results: https://github.com/golang/tools/releases/tag/gopls%2Fv0.12.0 and https://go.dev/blog/gopls-scalability
