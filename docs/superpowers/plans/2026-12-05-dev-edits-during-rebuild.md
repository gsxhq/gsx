# Edits during an in-flight rebuild: plan

Implements `docs/superpowers/specs/2026-07-24-dev-edits-during-rebuild-design.md` (both layers) and its secondary defect. Line references are to main `858bff46`.

## Decided (measured 2026-12-05)

1. **No minimum-progress guard.** The design asked whether cancelling on every save could starve a slow build forever. It cannot: a cancelled `go build` keeps every finished compile in the build cache, so the restarted build resumes. The server build of the 231-package module (`go build -tags devtools ./cmd/eos`, fresh `GOCACHE`) took 35.8 s uninterrupted. Rerun after killing its process group at 10 s it took 12 s; at 18 s, 3.9 s; at 29 s, 0.7 s. No compile process survived the kill. Each cancel loses only the actions in flight.
2. **`gsx dev` only, plus the timer fix in both loops.** `gsx generate --watch` runs no build; its cycle is a warm regenerate. Both loops share the stale-token defect.
3. **The timer fix is the timer itself, not a drain.** Both loops send an `AfterFunc` token into a capacity-1 channel that `Stop` never drains. The module declares `go 1.26`, so `time.Timer` has the Go 1.23 semantics: after `Stop` or `Reset` returns, no stale value is received from `C`. The loops use one `time.Timer` and read `timer.C`. A drain would still race with an `AfterFunc` goroutine already running.

## Design

**What stays on the loop goroutine:**
- the regenerate (`dirty.regenerate`), which is fast and is the only writer of `dirty` and of the session's Module;
- the restart and health wait. The design scopes cancellation to generate and build, because a stopped old server with no new one is indeterminate.

**What moves off it:** only the build. It runs through `srv.startBuild(ctx)`: a cancellable `pendingBuild` whose `runBuild` kills the whole process group, the mechanism startup's speculative build already uses.

**Loop state (all on the loop goroutine):**
- `inflight *cycleBuild`: the running build plus the cycle state its completion needs (cycle start, results, `doReload`). `nil` when none.
- `buildOwed`: a committed regeneration whose binary has not been built successfully. It is set when a cycle starts a build and cleared only when a build succeeds. A cancelled or failed build leaves it set, so the next cycle rebuilds even if it writes nothing.
- `reloadOwed`: the server was restarted on a binary that newer edits had already superseded, so the browser was not reloaded. The next cycle that finishes reloads.

**`cycle(force)`:**
- runs when the dirty set is non-empty or `buildOwed` is set;
- regenerates as today when dirty; failures behave as today;
- needs a build when `goChanged || wrote || force || buildOwed`. Then it starts one, sets `inflight` and `buildOwed`, posts the `building` phase and returns to the loop;
- otherwise it finishes as today, reloading on `doReload || reloadOwed`.

**Build completion** (a new select case on `inflight.done`):
- **Failure:** reported as today. `buildOwed` stays set.
- **Success:** `buildOwed` is cleared, then restart and health wait as today. If the dirty set is non-empty at this point (an edit arrived inside the debounce window), the reload is suppressed and `reloadOwed` is set. The server runs the newest built binary, but the browser is not told that superseded output is current.

**Anything that restarts the server or re-runs work first cancels the in-flight build and waits for it to exit:** the debounced fire, the panel's `rebuild`, the panel's `restart-server`. The fire path then proceeds as today, and `buildOwed` makes its cycle build again. The panel's `restart-server` runs the owed cycle after its restart. A build is never running while the binary is exec'd.

**Shutdown:** cancelling `ctx` cancels the build (its context is a child). The loop waits for it before stopping the server.

With saves at 2 s and 8 s of a 20 s build:
- the 2 s save cancels the build at about 2.1 s, regenerates, and rebuilds from the cache;
- the 8 s save does the same.

The last edit lands about one build after the last save. Today it lands at about two builds, after a misleading reload.

## Tasks

| Task | Change | Test |
|---|---|---|
| T1 | Timer fix: `time.Timer` + `Reset`, reading `timer.C`, in `gen/dev.go` and `gen/watch.go` | the existing dev and watch tests pass; a test drives `schedule` across a fired-but-unread timer and sees exactly one fire |
| T2 | Off-loop build, `inflight`, `buildOwed`, `reloadOwed`, cancellation on fire and on panel commands, shutdown wait | T3 |
| T3 | `devSpecSetup` rows (in-process, fake build script): **(a)** an edit during a held stale build: the stale build is killed, not reported, never restarted onto, and the browser is not reloaded with its output; the next build carries the edit, and exactly one reload follows. **(b)** an edit during a build that then fails: no error overlay for the superseded build. **(c)** a cancelled build followed by a cycle that writes nothing still builds (`buildOwed`). **(d)** Ctrl-C during a build: no build process outlives `gsx dev`. **(e)** no build overlap ever (the script's `overlap` marker) | as listed |
| T4 | Docs: the design's status, ROADMAP entry checked off, `docs/guide/dev-loop.md` if it describes the old behaviour | n/a |

## Gate

- T3 rows pass at `-race`. Every existing `gen` dev and watch test passes unchanged.
- `make ci` and `make lint`.
- An adversarial reviewer probes:
  - a burst of saves during a build;
  - an `.env` edit during a build;
  - a panel `restart-server` during a build;
  - a build that ignores SIGTERM (`runBuild` kills the group at once);
  - shutdown during the health wait.

## As built

The adversarial review probed:
- bursts of saves;
- an `.env` save, a panel restart and shutdown during a build;
- a build that ignores SIGTERM;
- races, under `-race`.

What it found, and what was done:

- **Fixed (regression): a broken `.env` save during a build left the build cancelled and never redone.** The panel was left on "building". The `.env` restart is now a closure that returns on a resolution error, and the fire's cycle always runs. The cycle redoes the owed build, and source edits in the same fire are no longer deferred to the next event. Row `broken_env_during_build_still_builds` fails without the fix.
- **Fixed: a held-back reload could go stale.** Every reload now goes through `reloadNow`, which settles `reloadOwed`. That includes the `.env` restart and the panel's `restart-server`.
- **Fixed: a failed startup build is owed.** `buildOwed` starts as `buildErr != nil`, matching the rule that a failed build is built again by the next cycle.
- **Accepted: a failed build is retried by the next unrelated fire** (an `.env` save, `restart-server`). It is what `buildOwed` means: the server is not on the current source.
- **Known: a build child that escapes the process group delays a cancel by up to 2 s.** `runBuild` kills the whole group at once, but a child that left the group (`setpgrp`) and holds the output pipe keeps `Wait` until `WaitDelay` (2 s). That is `runBuild`'s existing bound, now also on the cancel path. Builds that detach children are not supported for cancellation beyond that bound.
- **Wording: the binary is not always the old one.** A build cancelled after it wrote the binary leaves the new binary in place, so a restart in between (`.env`, `restart-server`) runs it. The owed build follows either way.

The `superseded_build_does_not_reload` row widens the debounce through `devDebounce`, read once when the loop starts, so the newer edit's fire is reliably pending when the held build exits. It catches the mutant that removes the suppression.
