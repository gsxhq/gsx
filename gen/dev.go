package gen

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/fsnotify/fsnotify"

	"github.com/gsxhq/gsx/internal/diag"
)

// genDevToken returns a random 16-byte value hex-encoded (32 chars). runDev
// generates one per process and passes it to its managed vite child via
// GSX_DEV_TOKEN so front-door respawn verification (see verifyFrontDoor) can
// tell "our vite" apart from another gsx project's vite racing onto the same
// freed port during backoff.
func genDevToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating dev token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// runDev owns the dev loop: it generates (warm Module), builds+runs the Go
// server, supervises Vite, watches sources + .env, and drives the browser. It
// returns 0 on clean shutdown (SIGINT/SIGTERM), 1 on a fatal startup error.
// runDev is the production entry: the session ends on SIGINT/SIGTERM.
func runDev(args []string, stdout, stderr io.Writer, optCfg config, td *tomlDev, workDir string) int {
	// Deferred first so it runs after stop: a second Ctrl-C during the trim
	// still ends the process.
	defer trimPersistentCache()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDevContext(ctx, args, stdout, stderr, optCfg, td, workDir)
}

// runDevContext is runDev with the session lifetime supplied by the caller:
// cancel ctx and the loop shuts down exactly as a SIGINT would. The seam
// exists so the dev loop can be driven (and torn down) in-process. optCfg is
// the compiled-in option layer; each module the session spans resolves its own
// gsx.toml under it (discoveredModuleConfig).
func runDevContext(ctx context.Context, args []string, stdout, stderr io.Writer, optCfg config, td *tomlDev, workDir string) int {
	// --- flags ---
	fs := flag.NewFlagSet("dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		webFlag, buildFlag, runFlag, logFileFlag string
		logFlag, noWeb, noLog                    bool
	)
	fs.StringVar(&webFlag, "web", "", "front-door command (default: npx vite)")
	fs.BoolVar(&noWeb, "no-web", false, "don't run the front door; manage only the Go side")
	fs.StringVar(&buildFlag, "build", "", "server build command (default: go build -o <cache>/server .)")
	fs.StringVar(&runFlag, "run", "", "server run command (default: <cache>/server)")
	fs.BoolVar(&logFlag, "log", false, "enable the backend log at the cache-dir default path")
	fs.StringVar(&logFileFlag, "log-file", "", "enable the backend log at `path`")
	fs.BoolVar(&noLog, "no-log", false, "disable the backend log (overrides gsx.toml [dev].log)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	dc := resolveDevConfig(workDir, td, devFlagsFromValues(webFlag, buildFlag, runFlag, logFileFlag, logFlag, noWeb, noLog))

	// --- env + ports ---
	env := mergeDotEnv(os.Environ(), loadDotEnv(workDir))
	env, viteURL, warning, err := resolveViteDevEnv(env, dc.host, "")
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}
	// heldVite is the last resolved front-door port; every later re-resolution
	// passes it so our own running child is not mistaken for a foreign
	// listener (see portFree).
	heldVite := envPort(env, "VITE_PORT", "")
	if warning != "" {
		fmt.Fprintf(stderr, "gsx dev: %s\n", warning)
	}
	var tdUpstream, tdHealth string
	if td != nil {
		tdUpstream, tdHealth = td.Upstream, td.Health
	}
	// bindPort is the port the Go server child listens on (empty when
	// [dev].upstream places the backend); goPort below stays the
	// upstream-derived port the panel reports, which may carry a foreign host's
	// port or none at all.
	env, bindPort, err := resolveGoPort(env, tdUpstream != "", "")
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}
	heldGo := bindPort
	origin, healthURL, goPort, err := resolveUpstream(tdUpstream, tdHealth, env, bindPort)
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}

	var termMu sync.Mutex
	mkWriter := func(name string) io.Writer { return &prefixWriter{name: name, w: stdout, mu: &termMu} }

	// --- backend log (opt-in) ---
	gsxOut := mkWriter("gsx")
	serverOut := mkWriter("server")
	if dc.logPath != "" {
		_ = os.MkdirAll(filepath.Dir(dc.logPath), 0o755)
		if lf, err := os.Create(dc.logPath); err == nil { // truncate once at startup
			defer lf.Close()
			serverOut = io.MultiWriter(serverOut, lf)
			fmt.Fprintf(stderr, "gsx dev: backend log → %s\n", dc.logPath)
		}
	}

	// --- warm watch session: arm observation before the initial snapshot ---
	wcfg := watchConfig{
		paths: []string{workDir}, stdout: stdout, stderr: stderr,
		moduleConfig: discoveredModuleConfig(optCfg, false),
	}
	armed, err := armWatchSession(wcfg)
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}
	defer armed.Close()
	sess := armed.session
	w := armed.watcher
	sources := armed.sources

	// --- speculative build: alongside the initial generate ---
	// Usually startup writes nothing, so the build can run while gsx works. It
	// starts only now: observation is armed, so an edit to anything it reads
	// from here on reaches the loop as an event. Its result is used only if
	// the initial generate writes and removes nothing, and no paired .x.go
	// (which the watcher does not observe) changed while it ran.
	srv := &devServer{dir: workDir, buildArgv: dc.build, run: dc.run, env: env, out: serverOut, buildOut: gsxOut, healthURL: healthURL}
	outputs := sess.snapshotOutputs()
	buildStart := time.Now()
	spec := srv.startBuild(ctx)
	defer spec.discard()

	dirty := newWatchDirtySet()
	startupStart := time.Now()
	startup, err := sess.initialGenerate()
	startupWall := time.Since(startupStart)
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}
	dirty.retainOperational(startup)
	startOK, startWrote := true, false
	for _, r := range startup {
		startOK = startOK && r.OK
		startWrote = startWrote || len(r.Written) > 0 || len(r.Removed) > 0
	}
	// A failed generate skips the initial build (below); one that wrote or
	// removed files, or found outputs rewritten, rebuilds. Either way the
	// speculative build is stale.
	useSpec := startOK && !startWrote && !outputs.changed()
	if !useSpec {
		spec.discard()
	}
	// Drive the overlay from the cold generate (e.g. a pre-existing codegen
	// error). A mixed operational failure has not committed its filesystem
	// transaction, so only its errors/diagnostics are publishable at this point.
	// post/reload gate every browser push on the managed front door being up
	// (see frontDoor). With --no-web the front door is externally managed and
	// pushes always go out.
	// fd is assigned when the front door spawns, while the startup posts'
	// goroutines may already be checking webUp; they read it through gate.
	var (
		fd   *frontDoor
		gate atomic.Pointer[frontDoor]
	)
	webUp := func() bool {
		g := gate.Load()
		return g == nil || g.up()
	}
	posts := newPoster(ctx)
	defer posts.drain()
	// lastOverlay is the latest codegen/build overlay event. A .env resolution
	// error is posted outside it (postEnvError); once .env resolves again,
	// re-posting lastOverlay puts the overlay back to the real state, clearing
	// the .env error or keeping a codegen error that is still current.
	var (
		lastOverlay []byte
		envOverlay  bool
	)
	post := func(body []byte) {
		lastOverlay, envOverlay = body, false
		posts.postEvent(viteURL, body, webUp)
	}
	postEnvError := func(err error) {
		envOverlay = true
		posts.postEvent(viteURL, buildErrorEvent(err.Error()), webUp)
	}
	reload := func() { posts.postReload(viteURL, webUp) }

	// Status posts are the one kind of push that must never be delivered out
	// of order: statuses are snapshots where the latest always wins, but
	// postBest's per-post goroutine has no ordering guarantee at all (Go's
	// scheduler runs the most-recently-spawned goroutine first), so two
	// status posts fired back to back land inverted far more often than not
	// — see the dev-panel-progress final review (I1). statusSender serializes
	// them through one goroutine with a 1-slot latest-wins mailbox. Overlay
	// (post, above) and reload keep their existing fire-and-forget path.
	statusSend := newStatusSender(ctx)
	defer statusSend.drain()

	status := devStatus{Phase: "idle", PhaseSince: time.Now(), Server: serverStat{Port: goPort, Upstream: origin}, FrontDoor: frontStat{State: "external"}}
	if dc.web != nil {
		status.FrontDoor.State = "up"
	}
	// postStatus deposits the CURRENT status into statusSend's mailbox — see
	// above. Every call site settles every field it wants delivered on
	// status BEFORE calling postStatus/setPhase, never after: a post already
	// in flight (or superseded in the mailbox) never gets a follow-up
	// correction, so a terminal branch is exactly one postStatus call.
	postStatus := func() { statusSend.deposit(viteURL+"/__gsx/event", statusEvent(status), webUp) }
	// setPhase transitions status.Phase and stamps PhaseSince to now, then
	// posts immediately — every transition (save → generating → building →
	// starting → idle) is observable by an open panel, not just cycle ends.
	// Every OTHER status field (LastCycle, Server.Healthy) must already be
	// settled before this call at every terminal branch — there is no
	// trailing postStatus() anywhere in this file.
	setPhase := func(phase string) {
		status.Phase = phase
		status.PhaseSince = time.Now()
		postStatus()
	}

	publishedStartup := publishableStartupResults(startup)
	post(aggregateEvent(publishedStartup, startupWall))
	reportHardErrors(gsxOut, publishedStartup)

	// --- Vite (front door), unless --no-web ---
	// devToken pairs gsx dev with the vite it spawns: only the vite child's
	// env carries it (the Go server's env/srv.env is untouched — it has no
	// use for it, keeping the separation tidy). --no-web / externally-run
	// vite never receives it, so pollCommands sending the header below is
	// harmless there too (an untokened plugin ignores the request header and
	// keeps stamping "1").
	devToken, err := genDevToken()
	if err != nil {
		fmt.Fprintf(stderr, "gsx dev: %v\n", err)
		return 1
	}
	fdCh := make(chan frontStat, 8)
	if dc.web != nil {
		// The backend log's location rides the same env bus as the upstream
		// origin (GSX_DEV_UPSTREAM): resolved once, absolute, so the plugin
		// never guesses paths relative to a cwd it doesn't share. Absent when
		// logging is off — the plugin treats that as "no log to read".
		// filepath.Abs matches os.Create's resolution of the same value at
		// startup: a [dev].log config value already arrives workDir-anchored
		// (see resolveDevConfig), so Abs is a no-op there; a --log-file/default
		// value is still resolved against this process's cwd, same as os.Create
		// — either way the env names the file actually being written.
		childEnv := append(slices.Clone(env), "GSX_DEV_TOKEN="+devToken, "GSX_DEV_UPSTREAM="+origin)
		if dc.logPath != "" {
			if abs, aerr := filepath.Abs(dc.logPath); aerr == nil {
				childEnv = append(childEnv, "GSX_DEV_LOG="+abs)
			}
		}
		spawn := func() (*exec.Cmd, error) {
			c := exec.Command(dc.web[0], dc.web[1:]...)
			c.Dir, c.Stdout, c.Stderr = workDir, mkWriter("vite"), mkWriter("vite")
			c.Env = slices.Clone(childEnv)
			setProcGroup(c)
			return c, c.Start()
		}
		fd = newFrontDoor(spawn, viteURL, devToken, func(s frontStat) {
			select {
			case fdCh <- s:
			default: // never block the monitor on a full channel
			}
		}, stdout)
		gate.Store(fd)
		if err := fd.start(); err != nil {
			fmt.Fprintf(stderr, "gsx dev: starting front door: %v\n", err)
			return 1
		}
	}

	cmds := make(chan string, 8)
	// contactCh fires exactly once, the moment pollCommands' first successful
	// response proves the front door is actually serving our plugin (its gate
	// opens optimistically on process start — see frontDoor — well before
	// vite/npm has finished booting on a warm start). The status-cache-driven
	// dev panel would otherwise wait forever for a cycle that may never come
	// on an idle project; this re-posts the CURRENT status once contact is
	// made, deliberately fresh rather than a longer retry of the possibly-stale
	// startup post.
	contactCh := make(chan struct{}, 1)
	onContact := func() {
		select {
		case contactCh <- struct{}{}:
		default: // already signaled; onContact only ever fires once anyway
		}
	}
	go pollCommands(ctx, viteURL, devToken, webUp, cmds, onContact)

	// --- Go server: initial build + run ---
	// A failed cold generate wrote poison .x.go — the build cannot succeed, and
	// its buildErrorEvent would replace the rich gsx overlay already posted
	// above. Skip the initial build; the first successful cycle rebuilds and
	// starts the server (poison→good always changes bytes, so `wrote` fires).
	initCycleStart := time.Now()
	var (
		buildOutput string
		buildErr    error
	)
	if startOK {
		if useSpec {
			// The phase has been "building" since the speculative build started.
			status.Phase, status.PhaseSince = "building", buildStart
			postStatus()
			buildOutput, buildErr = spec.result()
			// An output rewritten while the build ran makes its result stale too.
			useSpec = !outputs.changed()
			if useSpec && buildErr != nil && ctx.Err() == nil {
				srv.reportBuildFailure(buildOutput, buildErr)
			}
		} else {
			setPhase("building")
		}
		if !useSpec && ctx.Err() == nil {
			buildOutput, buildErr = srv.build(ctx)
		}
	}
	// A bad class merger is fatal before the server runs or the loop uses the
	// Module. Shutdown does not wait for it.
	if ctx.Err() == nil {
		if err := sess.awaitMergerValidation(); err != nil {
			if fd != nil {
				fd.shutdown(5 * time.Second)
			}
			fmt.Fprintf(stderr, "gsx dev: %v\n", err)
			return 1
		}
	}
	if startOK {
		switch {
		case ctx.Err() != nil:
			// Shutting down: a build it cut short is not a build error, and
			// nothing starts.
			startOK = false
		case buildErr != nil:
			post(buildErrorEvent(buildFailureMessage(buildOutput, buildErr)))
			startOK = false
		default:
			if err := srv.restartNoBuild(); err != nil {
				post(buildErrorEvent(buildFailureMessage("", err)))
				startOK = false
				break
			}
			setPhase("starting")
			if waitHealthy(ctx, healthURL, 10*time.Second) {
				status.Server.Healthy = true
				reload()
			}
		}
	}
	// Startup is over: warm the Module up for the loop's cycles (see
	// startWarmup). Shutdown needs no Module.
	if ctx.Err() == nil {
		sess.startWarmup()
	}
	// LastCycle (and Server.Healthy, set above in the branches that reach
	// here) must be settled before the terminal setPhase("idle") — it is the
	// one post the panel needs to see, and there is no second chance: an
	// interim post has either already landed or been superseded in
	// statusSend's mailbox by the time this one lands.
	status.LastCycle = &cycleStat{OK: startOK, At: time.Now(), DurationMs: time.Since(initCycleStart).Milliseconds(), Reload: firstReload(startup)}
	setPhase("idle")
	// overlayUp: a codegen or build error overlay is currently shown in the
	// browser (a .env error is envOverlay). A later successful cycle must reload
	// to clear it even when nothing was written.
	overlayUp := !startOK

	// Observation has been armed since before initialGenerate, so source and
	// .env events that arrived during startup are already queued on w.
	if dc.web != nil {
		fmt.Fprintf(stdout, "gsx dev: watching %s — open %s\n", workDir, viteURL)
	} else {
		fmt.Fprintf(stdout, "gsx dev: managing Go side only (no front door) — watching %s\n", workDir)
	}
	shutdownProcesses := func() {
		srv.stop()
		if fd != nil {
			fd.shutdown(5 * time.Second)
		}
	}

	var (
		envDirty bool
		debounce = newDebouncer(devDebounce)
		// firePending: a debounced fire is scheduled and not yet handled, so
		// a cycle over newer changes is coming.
		firePending bool
	)
	schedule := func() {
		firePending = true
		debounce.schedule()
	}

	// A cycle's build runs off the loop goroutine, so events keep draining
	// while it runs and a newer change can cancel it (edits-during-rebuild
	// design). Everything else, the regenerate, the restart and the health
	// wait, stays on the loop goroutine.
	type cycleBuild struct {
		*pendingBuild
		start    time.Time
		results  []cycleResult
		doReload bool
	}
	var (
		// inflight is the running build, nil when none.
		inflight *cycleBuild
		// buildOwed: a committed regeneration has not been built
		// successfully. Set when a cycle starts a build, cleared when one
		// succeeds, so a cancelled or failed build is built again by the
		// next cycle even when it writes nothing. A failed startup build
		// is owed too.
		buildOwed = buildErr != nil
		// reloadOwed: the server was restarted on a build that newer changes
		// had already superseded, so the browser was not reloaded onto it.
		// The next cycle to finish reloads.
		reloadOwed bool
	)
	// reloadNow reloads the browser onto the running server, which settles
	// an owed reload too.
	reloadNow := func() {
		reload()
		reloadOwed = false
	}
	buildDone := func() <-chan struct{} {
		if inflight == nil {
			return nil
		}
		return inflight.done
	}
	// cancelBuild stops the in-flight build and waits for its process group
	// to exit, so nothing writes the binary once it returns. buildOwed stays
	// set. Called before anything that restarts the server or cycles again.
	cancelBuild := func() {
		if inflight == nil {
			return
		}
		inflight.cancel()
		<-inflight.done
		inflight = nil
		fmt.Fprintln(stdout, "gsx dev: build superseded by newer changes")
	}

	// cycle runs one generate→build→reload pass over the current dirty set,
	// and over a build still owed by an earlier cycle. force (set by the
	// panel's "rebuild" command) rebuilds+reloads even when nothing is dirty
	// on disk. A build is started here and finished by finishBuild when it
	// exits. Every terminal path threads status/postStatus so the panel
	// always reflects the outcome of the cycle it triggered.
	cycle := func(force bool) {
		if dirty.empty() && !buildOwed {
			return
		}
		cycleStart := time.Now()
		// Overlay state from before this cycle. A cycle's event replaces a
		// shown .env error, so note it first: the browser still has to reload
		// to drop it.
		envShown := envOverlay
		var results []cycleResult
		goChanged, wrote := false, false
		if !dirty.empty() {
			setPhase("generating")
			var rerr error
			results, goChanged, rerr = dirty.regenerate(sess.regenPending)
			if rerr != nil {
				fmt.Fprintf(serverOut, "regen failed: %v\n", rerr)
				post(buildErrorEvent("regen failed: " + rerr.Error()))
				overlayUp = true
				// LastCycle settles before the terminal setPhase("idle") — see
				// postStatus's declaration: exactly one post per terminal branch.
				// No Reload here: dirty.regenerate returns a nil results slice on
				// this path (see watchDirtySet.regenerate's rerr branch), so
				// firstReload would always be "" — nothing to thread.
				status.LastCycle = &cycleStat{OK: false, Errors: 1, At: time.Now(), DurationMs: time.Since(cycleStart).Milliseconds()}
				setPhase("idle")
				return // retained dirty state is retried on the next relevant event
			}
			post(aggregateEvent(results, time.Since(cycleStart)))
			reportHardErrors(gsxOut, results)
			ok := true
			errs := 0
			for _, r := range results {
				ok = ok && r.OK
				wrote = wrote || len(r.Written) > 0 || len(r.Removed) > 0
				for _, d := range r.Diags {
					if d.Severity == diag.Error {
						errs++
					}
				}
			}
			if !ok {
				overlayUp = true
				// LastCycle settles before the terminal setPhase("idle") — see
				// postStatus's declaration: exactly one post per terminal branch.
				// Reload is threaded here too: cycleStat.Reload documents "omitted
				// when the cycle stayed warm", not "omitted when not OK" — a
				// failing reload cycle is exactly when "why was this slow/why did
				// this reload" matters most to a developer watching the panel.
				status.LastCycle = &cycleStat{OK: false, Errors: errs, At: time.Now(), DurationMs: time.Since(cycleStart).Milliseconds(), Reload: firstReload(results)}
				setPhase("idle")
				return // keep last-good server up; overlay shows the error
			}
		}
		// Successful regeneration. Build when code changed, the panel forced
		// it, or an earlier build is owed; reload the browser if we rebuilt OR
		// we're recovering from a shown error overlay — the latter must clear
		// even when nothing was written (fixed .gsx → identical .x.go).
		doReload := overlayUp || envShown || force || reloadOwed
		if goChanged || wrote || force || buildOwed {
			setPhase("building")
			buildOwed = true
			inflight = &cycleBuild{pendingBuild: srv.startBuild(ctx), start: cycleStart, results: results, doReload: doReload}
			return
		}
		if doReload {
			reloadNow()
		}
		overlayUp = false
		// LastCycle settles before the terminal setPhase("idle") — see
		// postStatus's declaration: exactly one post per terminal branch.
		status.LastCycle = &cycleStat{OK: true, Errors: 0, At: time.Now(), DurationMs: time.Since(cycleStart).Milliseconds(), Reload: firstReload(results)}
		setPhase("idle")
	}

	// finishBuild finishes the cycle whose build just exited: it reports a
	// failure, or restarts the server onto the new binary and reloads. A
	// build that newer changes superseded while it ran (their fire is still
	// pending) restarts the server but does not reload the browser onto it.
	finishBuild := func() {
		b := inflight
		inflight = nil
		if ctx.Err() != nil {
			return // shutting down: a build it cut short is not a build error
		}
		fail := func(msg string) {
			post(buildErrorEvent(msg))
			overlayUp = true
			// Healthy and LastCycle both settle BEFORE the terminal
			// setPhase("idle") — see postStatus's declaration: exactly one
			// post per terminal branch. b.results is already committed by
			// dirty.regenerate, so its reload note (if any) still describes
			// why this build was triggered.
			status.Server.Healthy = false
			status.LastCycle = &cycleStat{OK: false, Errors: 1, At: time.Now(), DurationMs: time.Since(b.start).Milliseconds(), Reload: firstReload(b.results)}
			setPhase("idle")
		}
		if b.err != nil {
			srv.reportBuildFailure(b.out, b.err)
			fail(buildFailureMessage(b.out, b.err))
			return
		}
		buildOwed = false
		if err := srv.restartNoBuild(); err != nil {
			fail(buildFailureMessage("", err))
			return
		}
		doReload := b.doReload
		setPhase("starting")
		if waitHealthy(ctx, healthURL, 10*time.Second) {
			doReload = true
			status.Server.Healthy = true
		} else {
			status.Server.Healthy = false
		}
		if firePending {
			reloadOwed = reloadOwed || doReload
			doReload = false
		}
		if doReload {
			reloadNow()
		}
		overlayUp = false
		// LastCycle settles before the terminal setPhase("idle") — see
		// postStatus's declaration: exactly one post per terminal branch.
		status.LastCycle = &cycleStat{OK: true, Errors: 0, At: time.Now(), DurationMs: time.Since(b.start).Milliseconds(), Reload: firstReload(b.results)}
		setPhase("idle")
	}

	// warmed waits for the warm-up before a path that uses the session's
	// Module, absorbing its results into dirty, and reports false when shutdown
	// came first: the loop then shuts down without it.
	warmed := func() bool {
		if pending := sess.warmupPending(); pending != nil {
			if warmupWaitHook != nil {
				warmupWaitHook()
			}
			select {
			case <-pending:
			case <-ctx.Done():
				return false
			}
		}
		sess.consumeWarmup(dirty)
		return true
	}

	// restartOnEnvChange applies a .env change: it restarts the server with
	// fresh env (no rebuild) and reloads. A broken edit is reported and
	// changes nothing; the fire's cycle runs either way, so a build the fire
	// cancelled is still redone.
	restartOnEnvChange := func() {
		newEnv := mergeDotEnv(os.Environ(), loadDotEnv(workDir))
		resolvedEnv, newViteURL, envWarning, envErr := resolveViteDevEnv(newEnv, dc.host, heldVite)
		if envErr != nil {
			// A broken .env edit (e.g. an explicit VITE_PORT that's now
			// in use) must not crash a running dev loop OR corrupt
			// env/viteURL: resolveViteDevEnv's failure return is the
			// zero value for both, and env/viteURL are read by every
			// later post()/reload()/pollCommands call in this
			// function — assigning them here would silently and
			// permanently break every future post (postBest treats an
			// empty base URL as a same-origin path and no-ops). Keep
			// both exactly as they were, log + overlay the error
			// (mirrors the upErr handling just below: both are
			// resolution failures from the same .env-fire path, and
			// the browser should learn of either from the overlay,
			// not just the terminal), and let the developer retry.
			fmt.Fprintf(stderr, "gsx dev: %v\n", envErr)
			postEnvError(envErr)
			return
		}
		goEnv, newBind, goErr := resolveGoPort(resolvedEnv, tdUpstream != "", heldGo)
		if goErr != nil {
			// Same treatment as envErr/upErr: a broken GO_PORT edit
			// must not crash the loop or corrupt the last-known-good
			// env — log, overlay, keep everything as it was.
			fmt.Fprintf(stderr, "gsx dev: %v\n", goErr)
			postEnvError(goErr)
			return
		}
		newOrigin, newHealthURL, newPort, upErr := resolveUpstream(tdUpstream, tdHealth, goEnv, newBind)
		if upErr != nil {
			// A broken [dev].upstream (e.g. a now-unset ${VAR}, or an
			// env edit that produces a bare trailing ":") must not crash
			// a running dev loop or corrupt the last-known-good probe
			// target: log + overlay it and keep everything (server env,
			// healthURL, status) exactly as it was — mirrors the
			// envErr handling just above.
			fmt.Fprintf(stderr, "gsx dev: %v\n", upErr)
			postEnvError(upErr)
			return
		}
		env, viteURL = goEnv, newViteURL
		heldVite = envPort(env, "VITE_PORT", "")
		heldGo = newBind
		if envWarning != "" {
			fmt.Fprintf(stderr, "gsx dev: %s\n", envWarning)
		}
		origin, healthURL, goPort = newOrigin, newHealthURL, newPort
		// Vite reads .env itself (loadEnv + native .env watch), so only the Go server is restarted here.
		srv.env = env
		status.Server.Port = goPort
		status.Server.Upstream = origin
		srv.healthURL = healthURL
		if envOverlay {
			post(lastOverlay)
		}
		if err := srv.restartNoBuild(); err == nil && waitHealthy(ctx, healthURL, 10*time.Second) {
			reloadNow()
		}
	}

	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(stdout, "\ngsx dev: shutting down…")
			debounce.stop()
			if inflight != nil {
				// Its context is a child of ctx: the build is already being
				// killed. Wait so no build outlives gsx dev.
				<-inflight.done
			}
			shutdownProcesses()
			return 0

		case c := <-cmds:
			switch c {
			case "rebuild":
				fmt.Fprintln(stdout, "gsx dev: panel: rebuild")
				if !warmed() {
					continue
				}
				cancelBuild()
				dirty.depDirty = true
				cycle(true)
			case "restart-server":
				fmt.Fprintln(stdout, "gsx dev: panel: restart-server")
				// Server.Healthy settles fully BEFORE the terminal
				// setPhase("idle") below — see postStatus's declaration:
				// exactly one post per terminal branch (no LastCycle here,
				// unlike cycle()'s terminal paths).
				// The binary is never exec'd while a build may write it: the
				// build is cancelled, and the cycle that owes it is scheduled.
				cancelBuild()
				setPhase("starting")
				if err := srv.restartNoBuild(); err == nil && waitHealthy(ctx, healthURL, 10*time.Second) {
					status.Server.Healthy = true
					reloadNow()
				} else {
					status.Server.Healthy = false
				}
				setPhase("idle")
				if buildOwed {
					schedule()
				}
			default:
				fmt.Fprintf(stderr, "gsx dev: unknown panel command %q\n", c)
			}

		case <-buildDone():
			finishBuild()

		case fs := <-fdCh:
			status.FrontDoor = fs
			postStatus()

		case <-sess.warmupPending():
			// The warm-up finished with no cycle waiting for it. If it wrote,
			// a cycle reports and rebuilds that like an edit.
			if sess.consumeWarmup(dirty) {
				schedule()
			}

		case <-contactCh:
			// First proof the front door is actually serving our plugin
			// (see contactCh's declaration above): re-post the current
			// status so a panel that opened before any cycle ran no longer
			// waits forever on an idle project.
			postStatus()

		case ev, ok := <-w.Events:
			if !ok {
				fmt.Fprintf(stderr, "gsx dev: watch error: %v\n", fsnotify.ErrClosed)
				shutdownProcesses()
				return 1
			}
			// Parent sentinels exist only to observe recreation of an explicitly
			// selected root. Ignore sibling files before special-casing .env.
			if !sources.observed(ev.Name) {
				continue
			}
			if isEnvFile(ev.Name) {
				envDirty = true
				schedule()
				continue
			}
			changed, eventErr := applyWatchEvent(w, ev, sources, dirty)
			if eventErr != nil {
				fmt.Fprintf(stderr, "gsx dev: watch event: %v\n", eventErr)
				shutdownProcesses()
				return 1
			}
			if changed {
				schedule()
			}

		case <-debounce.C():
			firePending = false
			// The .env restart and the cycle both wait for the warm-up: the
			// server must not restart onto a binary the warm-up is outdating.
			if !warmed() {
				continue
			}
			// Newer changes supersede a running build: stop it before the
			// .env restart execs the binary and before the cycle builds again.
			cancelBuild()
			if envDirty {
				envDirty = false
				restartOnEnvChange()
			}
			cycle(false)

		case werr, ok := <-w.Errors:
			if !ok || errors.Is(werr, fsnotify.ErrClosed) {
				if werr == nil {
					werr = fsnotify.ErrClosed
				}
				fmt.Fprintf(stderr, "gsx dev: watch error: %v\n", werr)
				shutdownProcesses()
				return 1
			}
			fmt.Fprintf(stderr, "gsx dev: watch error: %v\n", werr)
			changed, reconcileErr := reconcileWatchState(w, sess, sources, dirty)
			if reconcileErr != nil {
				fmt.Fprintf(stderr, "gsx dev: reconcile after watch error: %v\n", reconcileErr)
				shutdownProcesses()
				return 1
			}
			if changed {
				schedule()
			}
		}
	}
}

// devDebounce is gsx dev's quiet period before a cycle. A test widens it to
// hold a cycle's fire pending while a build exits.
var devDebounce = 120 * time.Millisecond

// devTomlFor re-reads the [dev] table from the discovered gsx.toml. The codegen
// config path (loadConfig) deliberately ignores [dev]; runDev needs it, so we
// decode the file once more here. Returns nil when there's no config or no [dev].
func devTomlFor(configPath string) *tomlDev {
	if configPath == "" {
		return nil
	}
	var tc tomlConfig
	if _, err := toml.DecodeFile(configPath, &tc); err != nil {
		return nil
	}
	return tc.Dev
}

// isEnvFile reports whether path is the .env file we read+restart on. Other
// .env.* variants are Vite's domain (it reads + watches them itself).
func isEnvFile(path string) bool { return filepath.Base(path) == ".env" }

// splitArgv splits a flag value into argv on whitespace (the common case; use
// the gsx.toml [dev] array form for exact quoting). Empty ⇒ nil (not set).
func splitArgv(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Fields(s)
}

// devFlagsFromValues builds the CLI-flag layer for resolveDevConfig from the
// parsed gsx dev flag values. A web/build/run string is whitespace-split via
// splitArgv (nil when empty = "flag not given"). Logging precedence among the
// flags is resolved by resolveDevConfig via logSet/noLog/log; here we only
// translate which flags were set.
func devFlagsFromValues(web, build, run, logFile string, logCache, noWeb, noLog bool) devFlags {
	var logArg []string
	if logFile != "" {
		logArg = []string{logFile}
	}
	return devFlags{
		web:    splitArgv(web),
		build:  splitArgv(build),
		run:    splitArgv(run),
		log:    logArg,
		noWeb:  noWeb,
		noLog:  noLog,
		logSet: logCache || logFile != "" || noLog,
	}
}
