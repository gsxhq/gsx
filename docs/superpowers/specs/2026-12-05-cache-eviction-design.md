# Persistent cache eviction

**Date:** 2026-12-05
**Status:** implemented (`gen/cachetrim.go`); see *Implementation results*
**Scope:** `gen/cachestore.go`, `gen/graphcache.go`, `gen/cache_pipeline.go`, `gen/main.go` (`gsx clean`)

## Problem

`gsx generate` and the LSP keep two caches under `cacheDir()`
(`$GSXCACHE`, else `os.UserCacheDir()/gsx`):

- **Generation entries** at `<root>/<2-hex>/<key>`: one directory's `.x.go`
  bytes plus warnings, keyed by `computeKey`.
- **Graph entries** at `<root>/graph/<2-hex>/<key>`: a `go list` graph, up to
  `graphMaxVariants` (4) witness variants per key.

Nothing ever deletes either. Both keys fold in `codegenIdentity()`
(`codegen.Version()` plus the sha256 of the running binary), so every rebuilt
`gsx` (every worktree, every dev rebuild, every `go run ./cmd/gsx` after a
source change) starts a fresh set of keys and leaves the old set behind for
good. That `selfHash` is right: it is the backstop against stale output after
an emit change. The leak is that nobody cleans up after it.

## Measurements (maintainer's machine, 2026-12-05)

Cache created 2026-11-05 (CACHEDIR.TAG mtime). So this is **one month**.

| | files | bytes | distinct contents (sha256 of entry file) |
|---|---|---|---|
| generation | 89,098 | 8.12 GB | 4,260 blobs, 1.38 GB |
| graph | 521 | 1.69 GB | 459 blobs, 1.67 GB |
| **total** | **89,619** | **9.81 GB** (`du`: 9.3 GiB) | |

- Generation entries are 83% of the bytes. Entry sizes: p50 39 KB, p90 179 KB,
  p99 1.0 MB, max 3.8 MB. Graph entries average 3.2 MB.
- Write rate: entries were written on 26 of 31 days, about 330 MB/day on
  average, peaking at 1.06 GB on 2026-11-30.
- No `tmp-*` leftovers from crashed writes (0 files).

**Binary identities.** The identity is hashed into the key, not stored, so
the exact count can't be read back. A proxy: the same `.x.go` output stored
under different keys. Keys contain no checkout path, so a duplicate means a
different binary identity or a different dependency input that produced the
same bytes. 95% of generation entries are such duplicates (89,098 entries,
4,260 distinct outputs). The most duplicated output is stored **749 times**,
written on 25 of the 26 active days. So the cache holds hundreds of
identities, well beyond the 24 commits on `main` in that window: dev
rebuilds and worktrees, not releases, cause the churn. Graph entries barely
repeat (521 → 459) because the witness and overlay change with the sources.

**What an age cutoff would remove today.** Entry mtimes today are write
times. Nothing marks use yet, so this slightly overstates what a use-based
trim would remove:

| cutoff | removed | kept |
|---|---|---|
| > 1 day | 87,851 files, 9.52 GB | 1,768 files, 0.29 GB |
| > 3 days | 81,410 files, 8.93 GB | 8,209 files, 0.88 GB |
| **> 5 days** | **65,636 files, 6.84 GB** | **23,983 files, 2.97 GB** |
| > 7 days | 64,536 files, 6.68 GB | 25,083 files, 3.13 GB |
| > 14 days | 56,606 files, 4.68 GB | 33,013 files, 5.13 GB |

The last five days were the heaviest of the month (11-30 and 12-01 each wrote
about 1 GB), so 2.97 GB is close to the worst case for a five-day window.
Inside that window the generation entries are still 2.26 GB holding only
0.39 GB of distinct output (see *Follow-up* below).

**atime is useless here.** APFS updates atime lazily, like relatime: reading
an entry whose atime is already past its mtime leaves atime unchanged
(checked with `cat` + `stat`). Last use has to be recorded on purpose, as Go
does.

**Trim cost** (throwaway program in the session scratchpad: `ReadDir` per
shard plus `DirEntry.Info`, the same walk as Go's `trimSubdir`; Apple
Silicon, APFS, warm page cache, 3 runs each):

| operation | time |
|---|---|
| walk the current cache, 89,619 files, nothing deleted | 229–317 ms |
| walk and delete the > 5 day set, 65,636 files (APFS clone of the cache) | 3.2 s, one time |
| walk the trimmed cache, 23,983 files (steady state) | 79–88 ms |
| `os.Stat` on an entry | 1.1 µs |
| `os.Chtimes` on an entry | 4.3 µs |

For scale, a fully cached `gsx generate .` on gsxui (1,252 `.gsx` files, 83
cache entries) takes 0.39–0.40 s (5 runs, after one warm-up; cold run 3.2 s).
So a steady-state trim run serially would add about 20% to the one generate
per day that triggers it. The first trim on today's cache costs about 3.5 s
once. Deleting from a clone may be cheaper than deleting real files, since
clone extents are shared: treat 3.2 s as a lower bound for that one-time cost.

## Options considered

1. **Age-based trim on last use (Go's build cache).** `cmd/go/internal/cache`:
   on each hit, `markUsed` stats the file and calls `Chtimes` if its mtime is
   more than `mtimeInterval` (1 h) old. `Trim` runs at most once per
   `trimInterval` (24 h), gated by a timestamp in `trim.txt` that is written
   *before* the walk so concurrent processes don't all trim (#76314). It
   removes entries unused for `trimLimit` (5 days) + 1 h. The 5 days came from
   a month of Go developers' usage (golang.org/issue/22990): almost all reuse
   happened within 5 days of the previous use. There is no size cap.
   `go clean -cache` removes everything.
2. **Size cap (LRU down to N GB).** This needs a global sort by mtime on every
   trim and a number to pick. Our data says the bytes are orphaned identities,
   not a working set that is too big, and age already reaches them. A cap
   would also evict live entries on a machine with one huge project. Rejected
   as the primary policy.
3. **Evict by identity.** Store the identity in the entry, or shard the
   directory by identity, and delete every identity except the running one.
   This is wrong when several binaries are in live use (an installed `gsx`, the
   editor's LSP, a worktree's `go run`): they would keep evicting each other.
   It also changes the on-disk layout for no gain over (1).
4. **Drop `selfHash` from the key.** This removes the churn at its source, but
   it gives up the stale-output backstop documented in `selfHash`. Rejected.
5. **Content-addressed outputs** (Go's action ID → output ID split). This
   doesn't evict anything, but it would store 4,260 blobs instead of 89,098
   entries: 1.38 GB instead of 8.12 GB this month. It complements (1); see
   *Follow-up*.

## Decision: Go-style age trim

### Policy

- **Mark use on hit.** In `storeGet` and `lookupGraph`, after a successful
  read and decode, call `markUsed(path)`: `os.Stat`, and if the mtime is at
  least 1 h old, `os.Chtimes(path, now, now)`. Best effort, errors ignored. On
  gsxui that is 83 stats per generate (about 0.1 ms) and at most 83 `Chtimes`
  per hour (about 0.4 ms), against a 400 ms run. A freshly written entry
  already has a current mtime.
- **Trim at most once per 24 h.** `<root>/trim.txt` holds the Unix time of the
  last trim started. Skip if it is less than 24 h old and not more than 1 h in
  the future (a clock that jumped). Otherwise write the new time first with
  `writeAtomic`, then walk.
- **Cutoff:** last use more than 5 days + 1 h ago. Same numbers as Go. We have
  no gsx reuse data of our own that argues for a different window, and
  matching Go means `gsx` and `go build` caches age together in a user's
  head. The constants live next to `graphMaxVariants`, with no env knob until
  someone needs one.
- **What the walk removes.** Under `<root>/<2-hex>/` and `<root>/graph/<2-hex>/`:
  files whose names look like keys (64 hex characters) and `tmp-*` files
  (crashed writes), when older than the cutoff. It never touches anything
  else, including `CACHEDIR.TAG` and `trim.txt`. It does not trim a root
  without `CACHEDIR.TAG`, the same guard as `gsx clean --cache`: `GSXCACHE`
  can point anywhere. Empty shard directories are kept.
- **Concurrency.** There is no lock; the runtime and tooling have no
  `lockedfile`. Two processes that both pass the `trim.txt` check do the same
  idempotent deletes. A reader that loses its file to a trim sees `NotExist`
  and treats it as a miss, which is already handled. A trim can't delete a
  fresh write, because its mtime is new. A `Chtimes` that hits a deleted file
  is ignored.

### When it runs: at the end of a command

The trim runs synchronously when a command finishes, the way the go command
trims in its cache's `Close`. By then every hit of the run has refreshed its
entry, so the trim can't delete an entry the same run is about to read.

The draft ran it in a goroutine alongside generation instead. The
adversarial review showed that was wrong. After a break of more than 5 days,
the day's first run trimmed the project's own entries while it was looking
them up. In the probe, 3,000 stale entries were looked up during a trim:
2,538 hit, then 2,900 were deleted anyway, because the trim read the old
mtime before `markUsed` refreshed it. The next run went cold. Trimming at
exit costs the daily run the walk time (measured below) and removes the
race.

- **`gsx generate` (one-shot and `--watch`):** `defer trimPersistentCache()`
  in `runGenerate`, after the summary is printed. `--no-cache` and
  `GSXCACHE=off` never trim.
- **`gsx dev`:** the same, in `runDev`. It is deferred before the signal
  handler's `stop`, so a second Ctrl-C during a trim still ends the process.
- **`gsx lsp`:** the same, in `runLSP`, when the server exits. If the editor
  kills the server first, nothing is lost: the next command trims.
- **Not trimming:** `gsx fmt` reads graph entries but doesn't trim. It is
  short and frequent, and the commands above cover anyone who generates.
- Another process's hit can still race a trim: it refreshes an entry between
  the trim's stat and its remove. The go command has the same window. The
  cost is one cold rebuild of that entry; correctness is unaffected.
- **Not in tests.** Every test either runs with `GSXCACHE=off` (`gen`
  `TestMain`) or uses a temp dir, so the trim never reaches the user's cache
  from tests. Trim tests use an injected clock and a temp root.

### `gsx clean`

`gsx clean --cache` already exists (`gen/main.go` `runClean`, documented in
`docs/guide/cli.md`). It removes the whole root, guarded by `CACHEDIR.TAG`.
That is the equivalent of `go clean -cache`, and no new command is needed.
Docs: add a sentence under `## gsx clean` and in `performance.md` saying
entries unused for five days are removed automatically.

## Tests (for the implementation plan)

Unit tests in `gen`, no `codegen.Module`, so no `packages.Load` cost:

- `markUsed` touches an entry only when its mtime is at least 1 h old.
- A trim with an injected `now` removes stale generation entries, graph
  entries and `tmp-*` files, keeps fresh ones, and leaves `CACHEDIR.TAG`,
  `trim.txt` and unrelated names alone.
- `trim.txt` gating: fresh → skip; 25 h old → trim; far future → trim;
  unparsable → trim.
- A root without `CACHEDIR.TAG` is never trimmed.
- A hit refreshes the mtime, so the next trim keeps that entry
  (`storeGet` → trim → `storeGet` hits).

## Rollout

The first trim on an existing cache is the expensive one (about 2.9 s on a
copy of the maintainer's 9.3 GB cache). It happens when the first generate,
dev or LSP session after the upgrade exits. That is acceptable for a one-time event. The alternative is telling
users to run `gsx clean --cache` once; the release note can mention either.

## Follow-up (not in this change)

**Content-addressed generation outputs.** Split each entry into an index
(key → output hash, plus warnings) and a blob (`.x.go` bytes, named by its
sha256), the way Go splits action and output entries. Measured, this would
cut this month's generation bytes from 8.12 GB to 1.38 GB, and the five-day
window from 2.26 GB to 0.39 GB. It changes the entry format (a version bump,
one-time invalidation) and adds a second read per hit, so it needs its own
spec and hit-path numbers. Graph entries would barely benefit (521 → 459).

## Implementation results

Code: `gen/cachetrim.go` (`markUsed`, `trimCache`, `trimPersistentCache`),
called from `storeGet`, `lookupGraph`, `runGenerate`, `runDev` and `runLSP`.
The trim never follows a shard that is a symlink: it checks each shard with
`Lstat`. The review found that the trim followed them. Tests are in
`gen/cachetrim_test.go`; they use temp dirs only and open no `codegen.Module`.

Benchmark: cached `gsx generate .` on a clone of gsxui (1,252 `.gsx` files).
The base binary is built from main at 6c867ad7. The cache is a synthetic copy
of the measured one: the same 89,619 names, sizes and mtimes, plus both
binaries' gsxui entries. The original had been cleared with
`gsx clean --cache` by then. Wall times in ms, median of 15 runs after a
warm-up, measured twice:

| scenario | run 1 | run 2 |
|---|---|---|
| base binary, no trim code | 433 | 415 |
| new binary, trim skipped (fresh `trim.txt`, every run but one a day) | 416 | 412 |
| new binary, trim at exit on the steady-state cache (24k files, nothing to delete) | 493 | 484 |

- **Use marking:** lost in run-to-run noise.
- **Daily steady-state trim:** about +70 ms on the one run a day that does
  it, in line with the 80 ms walk measured above.
- **One-time trim of the full cache** (89,784 files; 65k files, 6.6 GB
  deleted): 3,254–3,531 ms against 425–449 ms for the base binary, 3 runs
  each, so about +2.9 s once.
