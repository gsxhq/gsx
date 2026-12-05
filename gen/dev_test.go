//go:build !windows

package gen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gsxhq/gsx/internal/codegen"
)

func TestDevExitsWhenExplicitVitePortIsInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:5173")
	if err != nil {
		t.Skipf("default Vite port unavailable before test: %v", err)
	}
	defer l.Close()

	proj := t.TempDir()
	writeFile(t, proj, "go.mod", "module devdemo\n\ngo 1.24\n")
	writeFile(t, proj, ".env", "VITE_PORT=5173\n")
	// runDev resolves env from os.Environ() before the project .env, so an
	// ambient VITE_PORT (e.g. exported by the developer's shell for another
	// project) would silently override the pinned port under test.
	t.Setenv("VITE_PORT", "5173")

	var stdout, stderr bytes.Buffer
	code := runDev(nil, &stdout, &stderr, config{}, nil, proj)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "VITE_PORT 5173 is already in use") {
		t.Fatalf("stderr = %q, want port-in-use error", stderr.String())
	}
	if strings.Contains(stdout.String(), "watching") {
		t.Fatalf("runDev should exit before watching when VITE_PORT is in use; stdout=%q", stdout.String())
	}
}

// TestDevWritesConfigLogUnderWorkDirNotCwd is the cheapest honest end-to-end
// proof (no gsx binary build, no vite, no server) that a relative [dev].log
// lands under workDir — not the gsx process's cwd — reproducing the
// `gsx dev ./proj` shape from a different directory. proj deliberately has no
// go.mod, so armWatchSession fails fast right after the backend-log block
// (dev.go creates the log file before arming the watch session), giving a
// quick, deterministic exit without needing a live project.
//
// Before the fix, dc.logPath ("tmp/dev.log") flowed unanchored to os.Create,
// which resolves it against the test binary's actual cwd (this package's
// source directory) — not proj — so the file at proj/tmp/dev.log never
// existed.
func TestDevWritesConfigLogUnderWorkDirNotCwd(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir() // workDir: deliberately NOT cwd and has no go.mod.
	if proj == cwd {
		t.Fatalf("proj accidentally equals process cwd %q; test would not catch cwd-anchoring", proj)
	}
	td := &tomlDev{Log: "tmp/dev.log"}

	var stdout, stderr bytes.Buffer
	code := runDev(nil, &stdout, &stderr, config{}, td, proj)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (no go.mod under proj); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "no go.mod found above") {
		t.Fatalf("stderr = %q, want the armWatchSession no-go.mod error (proves we reached the log-file block)", stderr.String())
	}

	want := filepath.Join(proj, "tmp", "dev.log")
	if _, statErr := os.Stat(want); statErr != nil {
		t.Errorf("log file not found at workDir-anchored path %q: %v", want, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(cwd, "tmp", "dev.log")); statErr == nil {
		t.Errorf("log file also (or instead) written under process cwd %q — should only exist under workDir", cwd)
	}
}

// TestDevTeardownAndRestart is a full-stack integration test for `gsx dev`:
//   - builds the gsx binary
//   - scaffolds a minimal go project with a .gsx file and a /healthz endpoint
//   - runs `gsx dev` with a stub front door and synthetic env
//   - asserts the Go server comes up on GO_PORT
//   - touches a .go file → expects a rebuild cycle (server stays healthy)
//   - sends SIGINT to gsx dev's process group → asserts the port is freed (clean teardown)
//
// The test uses group-SIGINT rather than a PTY because gsx dev puts each child
// (Vite, Go server) in its OWN process group via setProcGroup. Sending SIGINT to
// gsx dev's group therefore does NOT reach the children — gsx dev must explicitly
// tear them down. That is exactly the orphan-prevention behavior under test.
func TestDevTeardownAndRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	// 1. Build the gsx binary from the module root (gen/ is one level below it).
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	// 2. Scaffold a minimal module:
	//   - go.mod with a local replace directive for github.com/gsxhq/gsx
	//   - main.go: stdlib-only HTTP server with /healthz, respects GO_PORT
	//   - app.gsx: minimal component so discoverDirs finds a .gsx directory
	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	// 3. Run `gsx dev` with a stub front door so no npm/vite is needed.
	//    The stub front-door keeps running long enough for the test; gsx dev kills
	//    it via killProcGroup on shutdown. GOFLAGS=-mod=mod lets the internal
	//    `go build` update go.sum for the replaced local gsx module as needed.
	// A dynamic port, not a fixed one: a fixed port made the test hostage to
	// whatever else was bound there — an unrelated local server answering
	// /healthz 200 made waitHealthy pass against the WRONG process and the
	// freed-port assertion fail forever.
	goPort := freePort(t)
	cmd := exec.Command(bin, "dev", "--web", "sleep 60")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT="+goPort,
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	// gsx dev must run in its own process group so the group-SIGINT below only
	// reaches gsx dev itself — not the test harness.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Capture stdout (asserted on below); drain stderr so its pipe never blocks.
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = devNullWriter{}
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	// 4. Wait for the Go server to bind GO_PORT. The initial cycle is slow
	//    (cold go/packages.Load + go build), so allow a generous timeout.
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("Go server on GO_PORT=%s never came up after gsx dev start", goPort)
	}

	// 5. Touch a .go file to trigger the dep-dirty rebuild path in gsx dev.
	//    The fsnotify debounce (120ms) fires, regenPending reopens the module,
	//    go build rebuilds the binary, and the server restarts. The old server
	//    keeps running during the build, so the port stays healthy throughout.
	trig := filepath.Join(proj, "zz_trigger.go")
	if err := os.WriteFile(trig, []byte("package main\n\nvar _devtrigger = 1\n"), 0o644); err != nil {
		t.Fatalf("write trigger: %v", err)
	}
	// Brief sleep so the fsnotify debounce fires before we poll again.
	time.Sleep(500 * time.Millisecond)
	// The port must remain healthy through the rebuild. The long timeout covers
	// the full cycle (debounce + reopen + go build + server restart) on slow CI.
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Error("server not healthy after .go file change (rebuild cycle may have failed)")
	}

	// 6. Simulate Ctrl-C: send SIGINT to gsx dev's process GROUP (negative PID).
	//    Because gsx dev put the web stub and Go server into their own groups,
	//    they do NOT receive this signal — gsx dev must explicitly tear them down.
	//    That is the orphan-prevention property under test.
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatalf("SIGINT to gsx dev group: %v", err)
	}

	// 7. Assert GO_PORT is freed within a generous timeout (gsx dev kills the server,
	//    which does a graceful Shutdown releasing the port, then exits).
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !portListening(goPort) {
			// Port is free; reap gsx dev to avoid a zombie.
			_ = cmd.Wait()
			// The front-door-exit notice is for an UNEXPECTED exit (pushes get
			// suspended); vite exiting because shutdown killed it is expected
			// and must not print it.
			if strings.Contains(stdout.String(), "front door exited") {
				t.Errorf("intentional shutdown printed the front-door-exit notice\nstdout:\n%s", stdout.String())
			}
			return // clean teardown ✓
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("GO_PORT=%s still held 15s after group-SIGINT (teardown leaked; server not killed)", goPort)
}

// TestDevEnvPrecedence pins shell-wins-over-.env for the dev loop: the
// project .env sets GO_PORT to one port, the gsx dev child's own environment
// (as the shell would export it) sets GO_PORT to a different port. Before
// mergeDotEnv, dev.go's `append(os.Environ(), loadDotEnv(workDir)...)` put the
// .env value LAST, so the spawned Go server (whose runtime env map is built
// last-entry-wins) bound the .env port while gsx dev's own envPort scan
// (first-match) health-checked the shell's port — the two disagreed and gsx
// dev could report the server down forever. This asserts the server actually
// comes up on the shell's port and the .env port never answers.
func TestDevEnvPrecedence(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	const portA = "7821" // set by the project .env
	const portB = "7823" // set by the gsx dev child's own environment (shell)

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	writeFile(t, proj, ".env", "GO_PORT="+portA+"\n")

	if portListening(portA) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", portA)
	}
	if portListening(portB) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", portB)
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 60")
	cmd.Dir = proj
	// devTestEnv scrubs VITE_PORT/VITE_DEV_URL from the ambient shell env but
	// deliberately NOT GO_PORT — GO_PORT=portB here stands in for the shell's
	// own export, distinct from the .env's portA.
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT="+portB,
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+portB+"/healthz", 120*time.Second) {
		t.Fatalf("Go server never came up on shell GO_PORT=%s (shell should win over .env's %s); output:\n%s", portB, portA, stdout.String())
	}
	if portListening(portA) {
		t.Errorf(".env's GO_PORT=%s is listening — .env overrode the shell's GO_PORT=%s", portA, portB)
	}
}

// stopDevGracefully tears down a gsx dev child: SIGINT first so gsx dev kills
// its OWN children (they live in separate process groups — a bare SIGKILL to
// gsx dev's group would leak the scaffold Go server, which then shadows the
// next run's server on GO_PORT), SIGKILL as a backstop.
func stopDevGracefully(cmd *exec.Cmd) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}

// portListening reports whether anything is accepting TCP connections on
// localhost:port. Used to assert that GO_PORT is released after teardown.
func portListening(port string) bool {
	c, err := net.DialTimeout("tcp", "localhost:"+port, 200*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// idleEventsAfter filters a captured status-event log to "idle" phase posts
// whose lastCycle.at — stamped by cycle() itself at completion, unaffected
// by delivery timing — is strictly after cutoff. This is the only reliable
// way for a test to identify which status posts belong to a specific
// triggered cycle: statusSend's 1-slot latest-wins mailbox means an earlier
// phase (generating/building/starting) can be legitimately SUPERSEDED
// before delivery on a loaded runner (observed on CI: building→starting→
// idle all arrived, but the transient "generating" post did not), so a test
// must never require having observed any particular earlier phase — only
// the terminal idle status of a settled cycle is guaranteed to eventually
// be delivered.
func idleEventsAfter(events []map[string]any, cutoff time.Time) []map[string]any {
	var out []map[string]any
	for _, ev := range events {
		if phase, _ := ev["phase"].(string); phase != "idle" {
			continue
		}
		lc, ok := ev["lastCycle"].(map[string]any)
		if !ok {
			continue
		}
		atRaw, _ := lc["at"].(string)
		at, err := time.Parse(time.RFC3339, atRaw)
		if err != nil || !at.After(cutoff) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// devNullWriter is an io.Writer that discards all output. Used to drain gsx
// dev's stdout/stderr so its internal pipes never block.
type devNullWriter struct{}

func (devNullWriter) Write(p []byte) (int, error) { return len(p), nil }

// devTestMainGo is the source for the minimal Go server scaffolded by
// TestDevTeardownAndRestart. It serves /healthz on GO_PORT and shuts down
// gracefully on SIGTERM (which gsx dev sends via killProcGroup).
const devTestMainGo = `package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	port := os.Getenv("GO_PORT")
	if port == "" {
		port = "7777"
	}
	// Bind BEFORE announcing, and never swallow the error. PORT_FILE has to
	// mean "I am listening here": a caller that waits on the file and then
	// polls /healthz would otherwise sit through its whole timeout on a bind
	// that failed, and report a health timeout for what was really an
	// address-in-use. That matters most on a developer machine where 7777 and
	// its neighbours are often taken.
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "scaffold: listen on :%s: %v\n", port, err)
		os.Exit(1)
	}
	// The port actually bound, which differs from the requested one when the
	// caller asks for :0.
	bound := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if pf := os.Getenv("PORT_FILE"); pf != "" {
		_ = os.WriteFile(pf, []byte(bound), 0o644)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/pid", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%d", os.Getpid())
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
`

// devTestMainGoADDR is a sibling of devTestMainGo that listens on ADDR (e.g.
// ":8890") instead of GO_PORT — used by TestDevUpstreamSingleSource to prove
// gsx dev's health probe/status follow a resolved [dev].upstream ${ADDR}
// reference rather than the GO_PORT default (ADDR is already ":port"-shaped,
// so unlike devTestMainGo it is used as Addr directly, no ":" + port).
const devTestMainGoADDR = `package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":7777"
	}
	// Bind before serving so an address-in-use is a loud, immediate exit
	// rather than a silent process the caller waits on until timeout.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "scaffold: listen on %s: %v\n", addr, err)
		os.Exit(1)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/pid", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%d", os.Getpid())
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
`

// devTestFrontDoorGo stands in for vite in tests that need the front-door port
// to be genuinely BOUND (a `sleep` front door holds nothing, which is why the
// self-conflict bug hid for so long). It binds VITE_PORT — injected into the
// front door's environment by resolveViteDevEnv — appends every request path
// to $FAKE_LOG, and echoes GSX_DEV_TOKEN in x-gsx so gsx dev recognizes it as
// its own child.
const devTestFrontDoorGo = `package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	logPath := os.Getenv("FAKE_LOG")
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(f, r.URL.Path)
			f.Close()
		}
		w.Header().Set("x-gsx", os.Getenv("GSX_DEV_TOKEN"))
		w.WriteHeader(http.StatusNoContent)
	})
	_ = http.ListenAndServe("localhost:"+os.Getenv("VITE_PORT"), nil)
}
`

// buildDevTestFrontDoor compiles devTestFrontDoorGo into its own stdlib-only
// module and returns the binary path.
func buildDevTestFrontDoor(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module fakefrontdoor\n\ngo 1.26.1\n")
	writeFile(t, dir, "main.go", devTestFrontDoorGo)
	bin := filepath.Join(dir, "frontdoor")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake front door: %v\n%s", err, out)
	}
	return bin
}

// TestDevUpstreamSingleSource pins the top-down [dev].upstream design end to
// end: gsx.toml carries "upstream = \"http://localhost${ADDR}\"" and the
// project's .env sets ADDR — GO_PORT appears NOWHERE in this test's env or
// config. It asserts:
//   - the scaffold server (listening on ADDR) is probed healthy at the
//     RESOLVED origin (proving the probe followed [dev].upstream, not the
//     GO_PORT default it would otherwise fall back to);
//   - a status event carries that same origin/port (the panel wire shape);
//   - the front door's spawned env carries GSX_DEV_UPSTREAM=<resolved origin>
//     and GSX_DEV_LOG=<absolute [dev].log path> (the vite-plugin cross-repo
//     contract lines).
func TestDevUpstreamSingleSource(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGoADDR)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	port := freePort(t)
	addr := ":" + port
	writeFile(t, proj, ".env", "ADDR="+addr+"\n")
	writeFile(t, proj, "gsx.toml", "[dev]\nupstream = \"http://localhost${ADDR}\"\nlog = \"tmp/dev.log\"\n")
	// The front door's actual job here is just to prove GSX_DEV_UPSTREAM and
	// GSX_DEV_LOG reach its env — it writes both (one per line) to a marker
	// file rather than serving Vite. Two whitespace-separated argv (no
	// embedded quoting), so the --web flag's splitArgv (strings.Fields)
	// parses it correctly.
	writeFile(t, proj, "webstub.sh", "#!/bin/sh\n{ echo \"$GSX_DEV_UPSTREAM\"; echo \"$GSX_DEV_LOG\"; } > marker.txt\nsleep 600\n")

	if portListening(port) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", port)
	}

	cmd := exec.Command(bin, "dev", "--web", "sh webstub.sh")
	cmd.Dir = proj
	// Deliberately NO GO_PORT anywhere in the child env: proves the probe
	// follows the resolved [dev].upstream, not the GO_PORT default.
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	wantOrigin := "http://localhost:" + port
	if !waitHealthy(context.Background(), wantOrigin+"/healthz", 120*time.Second) {
		t.Fatalf("Go server on ADDR=%s (resolved upstream %s) never came up; output:\n%s", addr, wantOrigin, stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Fake vite plugin bound at the resolved front-door address: long-poll
	// queue (to force a fresh status push once we're listening) + event
	// recorder, same pattern as TestDevPanelCommands.
	cmdQ := make(chan string, 4)
	var statusEvents lockedBuffer
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				select {
				case c := <-cmdQ:
					fmt.Fprintf(w, `{"cmds":[%q]}`, c)
				case <-time.After(2 * time.Second):
					w.WriteHeader(204)
				}
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"event":"status"`) {
					statusEvents.Write(append(body, '\n'))
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// Force a fresh status push now that the fake recorder is listening
	// (the cold startup post race-started before we could bind here).
	cmdQ <- "restart-server"

	wantUpstreamFrag := fmt.Sprintf(`"upstream":"%s"`, wantOrigin)
	wantPortFrag := fmt.Sprintf(`"port":"%s"`, port)
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(statusEvents.String(), wantUpstreamFrag) && strings.Contains(statusEvents.String(), wantPortFrag) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(statusEvents.String(), wantUpstreamFrag) {
		t.Errorf("no status event carried %q; events:\n%s\nstdout:\n%s", wantUpstreamFrag, statusEvents.String(), stdout.String())
	}
	if !strings.Contains(statusEvents.String(), wantPortFrag) {
		t.Errorf("no status event carried %q; events:\n%s", wantPortFrag, statusEvents.String())
	}
	if !strings.Contains(statusEvents.String(), `"healthy":true`) {
		t.Errorf("no healthy status observed; status log:\n%s", statusEvents.String())
	}

	// Assert the front door's spawned env carried GSX_DEV_UPSTREAM and
	// GSX_DEV_LOG.
	markerPath := filepath.Join(proj, "marker.txt")
	var markerContent string
	markerDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(markerDeadline) {
		if b, err := os.ReadFile(markerPath); err == nil {
			markerContent = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	markerLines := strings.Split(markerContent, "\n")
	if markerLines[0] != wantOrigin {
		t.Errorf("GSX_DEV_UPSTREAM in front-door env = %q, want %q", markerLines[0], wantOrigin)
	}
	// GSX_DEV_LOG must be absolute and name the file gsx dev actually
	// writes (TempDir may be behind a symlink on macOS, so compare by
	// stat-ing the env's own path rather than string-equality against proj).
	if len(markerLines) < 2 || markerLines[1] == "" {
		t.Fatalf("GSX_DEV_LOG missing from front-door env; marker=%q", markerContent)
	}
	gotLog := markerLines[1]
	if !filepath.IsAbs(gotLog) {
		t.Errorf("GSX_DEV_LOG = %q, want an absolute path", gotLog)
	}
	if filepath.Base(gotLog) != "dev.log" || filepath.Base(filepath.Dir(gotLog)) != "tmp" {
		t.Errorf("GSX_DEV_LOG = %q, want .../tmp/dev.log", gotLog)
	}
	if _, err := os.Stat(gotLog); err != nil {
		t.Errorf("GSX_DEV_LOG names %q but stat failed: %v (env must point at the file actually written)", gotLog, err)
	}
}

func TestKillProcGroupOwnedReapsViaExternalWaiter(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The monitor goroutine owns Wait, mirroring runDev's front-door monitor.
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	killProcGroupOwned(cmd, done, 5*time.Second)
	select {
	case <-done:
	default:
		t.Fatal("child not reaped after killProcGroupOwned returned")
	}
}

// Once the owning monitor has reaped the child (done closed), its pid may have
// been recycled by the OS to an unrelated process — killProcGroupOwned must not
// signal it. The victim process group stands in for whoever received the
// recycled pid: a Cmd whose recorded Process.Pid now belongs to the victim.
func TestKillProcGroupOwnedSkipsReapedChild(t *testing.T) {
	victim := exec.Command("sleep", "60")
	setProcGroup(victim)
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	victimExited := make(chan struct{})
	go func() { _ = victim.Wait(); close(victimExited) }()
	defer func() {
		_ = syscall.Kill(-victim.Process.Pid, syscall.SIGKILL)
		<-victimExited
	}()

	reaped := &exec.Cmd{Process: &os.Process{Pid: victim.Process.Pid}}
	done := make(chan struct{})
	close(done)
	killProcGroupOwned(reaped, done, 5*time.Second)

	select {
	case <-victimExited:
		t.Fatal("killProcGroupOwned signaled a reaped child's pid: the unrelated process group holding the recycled pid was killed")
	case <-time.After(500 * time.Millisecond):
	}
}

// devTestEnv returns os.Environ() with VITE_PORT / VITE_DEV_URL scrubbed
// (an ambient value from the developer's shell must not leak into the gsx dev
// under test) plus the given overrides.
func devTestEnv(extra ...string) []string {
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "VITE_PORT=") || strings.HasPrefix(e, "VITE_DEV_URL=") {
			continue
		}
		env = append(env, e)
	}
	return append(env, extra...)
}

// devTestEnvNoGoPort is devTestEnv with GO_PORT also scrubbed, for tests that
// exercise the unset-GO_PORT auto-pick path. devTestEnv deliberately keeps
// GO_PORT (TestDevEnvPrecedence needs the shell's value to survive).
func devTestEnvNoGoPort(extra ...string) []string {
	var env []string
	for _, e := range devTestEnv() {
		if strings.HasPrefix(e, "GO_PORT=") {
			continue
		}
		env = append(env, e)
	}
	return append(env, extra...)
}

// skipIfPortRaceLost distinguishes the one failure this test cannot own from a
// real regression: gsx dev probes a port free and the CHILD binds it, so a
// third party can take it in between. That window is a documented, accepted
// limitation of probe-then-bind, and a developer machine running several dev
// servers hits it far more often than CI does.
//
// The scaffold reports the bind failure and exits non-zero (see devTestMainGo),
// which is what makes this distinguishable at all — before that it looked
// identical to a health timeout. On CI, where the port landscape is ours, a lost
// race is still a failure worth seeing.
func skipIfPortRaceLost(t *testing.T, project int, port, output string) {
	t.Helper()
	if !strings.Contains(output, "scaffold: listen on") {
		return // not a bind failure — a real health timeout, let it fail
	}
	if os.Getenv("CI") != "" {
		return
	}
	t.Skipf("project %d lost the probe-then-bind race for port %s to another local "+
		"process; this is the accepted probe-then-bind window, not a regression. "+
		"Runs on CI, where the port landscape is ours.\noutput:\n%s", project, port, output)
}

// TestDevTwoProjectsPickDistinctGoPorts is the reported bug: with GO_PORT
// unset, two gsx dev loops must not fight over 7777. Each scaffold server
// writes the port it actually bound to PORT_FILE, so this asserts the injected
// GO_PORT reached the child, not just that gsx dev picked something.
//
// It deliberately does NOT pin GO_PORT (that is the behaviour under test), so
// it is the one dev test exposed to whatever else holds 7777 locally. The
// scaffold binds before announcing its port, so an occupied 7777 simply pushes
// selection upward and the test still passes; only losing the probe-then-bind
// race is unownable, and skipIfPortRaceLost handles that.
func TestDevTwoProjectsPickDistinctGoPorts(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and two live Go servers")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)

	portFiles := make([]string, 2)
	ports := make([]string, 2)
	for i := range 2 {
		proj := t.TempDir()
		writeFile(t, proj, "go.mod", gomod)
		writeFile(t, proj, "main.go", devTestMainGo)
		writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
		// No .env at all: nothing pins GO_PORT, so both loops auto-pick.
		portFiles[i] = filepath.Join(t.TempDir(), "port")

		cmd := exec.Command(bin, "dev", "--web", "sleep 600")
		cmd.Dir = proj
		cmd.Env = devTestEnvNoGoPort("BROWSER=none", "GOFLAGS=-mod=mod", "PORT_FILE="+portFiles[i])
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		var stdout lockedBuffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer stopDevGracefully(cmd)
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("project %d output:\n%s", i, stdout.String())
			}
		})

		// Serialized on purpose: port selection probes live listeners, so the
		// first loop's server must actually be bound before the second one
		// resolves — otherwise both legitimately see 7777 free and the test
		// would be racing gsx dev's generate+build, not testing it. This is
		// also the shape of the reported bug: a second project started while
		// the first is already running.
		waitFor(t, 180*time.Second, func() bool {
			b, err := os.ReadFile(portFiles[i])
			return err == nil && len(b) > 0
		})
		b, err := os.ReadFile(portFiles[i])
		if err != nil {
			t.Fatalf("read port file %d: %v", i, err)
		}
		ports[i] = string(b)
		if !waitHealthy(context.Background(), "http://localhost:"+ports[i]+"/healthz", 60*time.Second) {
			skipIfPortRaceLost(t, i, ports[i], stdout.String())
			t.Fatalf("project %d server on port %s never became healthy; output:\n%s", i, ports[i], stdout.String())
		}
	}

	if ports[0] == ports[1] {
		t.Fatalf("both dev loops bound port %s — the second must pick a free one", ports[0])
	}
}

// TestDevStopsPostingAfterWebExit reproduces cross-project overlay pollution:
// gsx dev resolves its front-door port once at startup; when the managed front
// door later exits, any other process (typically another project's vite dev
// server) can bind that port, and gsx dev's overlay/reload posts would land in
// a stranger's browser session. After the managed front door exits, gsx dev
// must stop posting.
func TestDevStopsPostingAfterWebExit(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	// A leaked scaffold server from an earlier run would answer /healthz and
	// shadow this run's server (its ListenAndServe error is silent).
	if portListening("7811") {
		t.Fatal("port 7811 already in use (leaked scaffold server from an earlier run?)")
	}

	// The front door exits after 1s — long before the cold first cycle ends.
	cmd := exec.Command(bin, "dev", "--web", "sleep 1")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT=7811",
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderrBuf lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:7811/healthz", 120*time.Second) {
		t.Fatal("Go server on GO_PORT=7811 never came up after gsx dev start")
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Wait until gsx dev's front door has given up: the "sleep 1" front door
	// exits every ~1s, so each respawn (an equally short-lived "sleep 1" that
	// never answers /__gsx/cmd) fails to verify, and after 3 rapid restart
	// attempts the frontDoor manager gives up for good — the gate then stays
	// permanently shut. Then let the startup posts' retry window drain: a push
	// issued while the front door was still alive may legitimately be delivered
	// a few seconds later (postBest retries + client timeout), and must not be
	// counted against the gate.
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(stdout.String(), "giving up after repeated failures") {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "giving up after repeated failures") {
		t.Fatalf("gsx dev's front door never gave up; stdout=%q", stdout.String())
	}
	time.Sleep(4 * time.Second)

	// The front door is dead; bind its port as "another project's vite" and
	// record anything gsx dev still posts there.
	var posts atomic.Int32
	var postLog lockedBuffer
	recorder := &http.Server{
		Addr: net.JoinHostPort("127.0.0.1", u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Add(1)
				body, _ := io.ReadAll(r.Body)
				fmt.Fprintf(&postLog, "%s %s %s\n", time.Now().Format("15:04:05.000"), r.URL.Path, body)
			}
			w.WriteHeader(204)
		}),
	}
	rl, err := net.Listen("tcp", recorder.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", recorder.Addr, err)
	}
	go func() { _ = recorder.Serve(rl) }()
	defer recorder.Close()

	// Change the server source so the completed cycle is observable: the
	// rebuilt+restarted server answers /gen2.
	writeFile(t, proj, "main.go", strings.Replace(devTestMainGo,
		"mux.HandleFunc(\"/healthz\"",
		"mux.HandleFunc(\"/gen2\", func(w http.ResponseWriter, _ *http.Request) {\n\t\tw.WriteHeader(http.StatusOK)\n\t})\n\tmux.HandleFunc(\"/healthz\"", 1))
	// The pre-rebuild server answers /gen2 with 404 (waitHealthy accepts any
	// response, so it cannot detect the swap); only an explicit 200 proves the
	// rebuilt+restarted server is up and the cycle completed.
	gen2OK := false
	cli := &http.Client{Timeout: 500 * time.Millisecond}
	deadline = time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := cli.Get("http://localhost:7811/gen2"); err == nil {
			code := resp.StatusCode
			resp.Body.Close()
			if code == http.StatusOK {
				gen2OK = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !gen2OK {
		onDisk, _ := os.ReadFile(filepath.Join(proj, "main.go"))
		t.Fatalf("rebuilt server never served /gen2 (rebuild cycle did not complete)\nposts=%d rewriteApplied=%v healthz=%v\nposts received:\n%s\ngsx dev stdout:\n%s\nstderr:\n%s",
			posts.Load(), strings.Contains(string(onDisk), "/gen2"),
			waitHealthy(context.Background(), "http://localhost:7811/healthz", time.Second),
			postLog.String(), stdout.String(), stderrBuf.String())
	}

	if n := posts.Load(); n != 0 {
		t.Errorf("gsx dev posted %d event(s) to the re-bound front-door port after its web process exited; want 0\nposts received:\n%s\ngsx dev stdout:\n%s", n, postLog.String(), stdout.String())
	}
}

// lockedBuffer is a mutex-guarded bytes.Buffer usable as an exec.Cmd output.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestDevPanelCommands drives gsx dev through the command channel: the test
// plays the vite plugin (serves /__gsx/cmd from a queue, records /__gsx/event
// posts) and asserts restart-server restarts the Go server and status events
// arrive.
//
// gsx dev resolves its own front-door URL (host from VITE_DEV_URL if given;
// the port from VITE_PORT, else VITE_DEV_URL's own port, else its
// auto-picker — see resolveViteDevEnv). The env here deliberately gives
// VITE_DEV_URL no port, so the fake plugin still can't pre-bind an arbitrary
// port that way: it must learn the real resolved URL from gsx dev's own
// "watching … — open <url>" banner and bind there, exactly like
// TestDevStopsPostingAfterWebExit.
func TestDevPanelCommands(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	if portListening("7813") {
		t.Fatal("port 7813 already in use (leaked scaffold server?)")
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT=7813",
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:7813/healthz", 120*time.Second) {
		t.Fatalf("server never came up; output:\n%s", stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Fake vite plugin bound at the resolved front-door address: long-poll
	// queue + event recorder, x-gsx stamped.
	cmdQ := make(chan string, 4)
	var statusEvents lockedBuffer
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				select {
				case c := <-cmdQ:
					fmt.Fprintf(w, `{"cmds":[%q]}`, c)
				case <-time.After(2 * time.Second):
					w.WriteHeader(204)
				}
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"event":"status"`) {
					statusEvents.Write(append(body, '\n'))
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	pidOf := func() string {
		resp, err := http.Get("http://localhost:7813/pid")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	before := pidOf()
	if before == "" {
		t.Fatal("could not read /pid")
	}

	cmdQ <- "restart-server"
	restartDeadline := time.Now().Add(60 * time.Second)
	restarted := false
	for time.Now().Before(restartDeadline) {
		if p := pidOf(); p != "" && p != before {
			restarted = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !restarted {
		t.Errorf("restart-server did not restart the Go server (pid stayed %s)\noutput:\n%s", before, stdout.String())
	}

	// Status events observed (startup + restart transitions at minimum).
	if !strings.Contains(statusEvents.String(), `"event":"status"`) {
		t.Errorf("no status events posted; output:\n%s", stdout.String())
	}
	if !strings.Contains(statusEvents.String(), `"healthy":true`) {
		t.Errorf("no healthy status observed; status log:\n%s", statusEvents.String())
	}
}

// TestDevPanelRebuildCommand drives gsx dev's panel "rebuild" command through
// the same fake-vite pattern as TestDevPanelCommands: it asserts the log
// gains "gsx dev: panel: rebuild" AND the Go server actually restarts (pid
// change via /pid) even though nothing on disk changed — rebuild forces
// dirty.depDirty so cycle(true) always rebuilds+restarts.
func TestDevPanelRebuildCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	if portListening("7825") {
		t.Fatal("port 7825 already in use (leaked scaffold server?)")
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT=7825",
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:7825/healthz", 120*time.Second) {
		t.Fatalf("server never came up; output:\n%s", stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	cmdQ := make(chan string, 4)
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				select {
				case c := <-cmdQ:
					fmt.Fprintf(w, `{"cmds":[%q]}`, c)
				case <-time.After(2 * time.Second):
					w.WriteHeader(204)
				}
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	pidOf := func() string {
		resp, err := http.Get("http://localhost:7825/pid")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	before := pidOf()
	if before == "" {
		t.Fatal("could not read /pid")
	}

	cmdQ <- "rebuild"
	restartDeadline := time.Now().Add(60 * time.Second)
	restarted := false
	for time.Now().Before(restartDeadline) {
		if p := pidOf(); p != "" && p != before {
			restarted = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !restarted {
		t.Errorf("rebuild did not restart the Go server (pid stayed %s)\noutput:\n%s", before, stdout.String())
	}
	if !strings.Contains(stdout.String(), "gsx dev: panel: rebuild") {
		t.Errorf("log missing %q; output:\n%s", "gsx dev: panel: rebuild", stdout.String())
	}
}

// TestDevRepostsStatusOnFirstFrontDoorContact reproduces the warm-start bug:
// npm/vite can take longer to bind the front-door port than postBest's
// ~1.6s retry window on the startup status post, so a freshly opened dev
// panel's status cache stays empty forever on an idle project (no later
// cycle ever re-posts to fill it in). It proves the fix: pollCommands'
// long-poll against the front door succeeding for the FIRST time — proof
// vite is actually up — makes gsx dev re-post the current status, with no
// panel command sent and no source change.
//
// The managed front door here is "sleep 600": it never listens on the
// resolved URL at all. frontDoor's gate opens immediately on process start
// regardless (first-instance semantics — see frontdoor.go), so pollCommands
// starts polling that URL right away and hits connection-refused, backing
// off, exactly like a real vite that hasn't finished booting yet. Only
// after gsx dev is confirmed healthy AND a few seconds have passed (long
// past the historical startup-post retry window, and enough for pollCommands
// to have backed off at least once) does the test bind the resolved
// front-door port — standing in for vite finally coming up. From that point
// on nothing else happens: no /__gsx/cmd command is queued, nothing on disk
// changes. A status event must still arrive promptly, sourced purely from
// pollCommands' first successful long-poll.
func TestDevRepostsStatusOnFirstFrontDoorContact(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	if portListening("7829") {
		t.Fatal("port 7829 already in use (leaked scaffold server?)")
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT=7829",
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:7829/healthz", 120*time.Second) {
		t.Fatalf("server never came up; output:\n%s", stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line
	// (VITE_DEV_URL above deliberately carries no port, so nothing but gsx
	// dev's own auto-picker determines it — the test cannot pre-bind it).
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate the warm-start delay: gsx dev and its Go server are fully up
	// and healthy, yet nothing is listening at the resolved front-door port
	// for a few more seconds — long past postBest's ~1.6s retry window on the
	// startup status post, and long enough for pollCommands to have hit
	// connection-refused and backed off at least once.
	time.Sleep(3 * time.Second)

	// NOW bind "vite". No /__gsx/cmd command is ever queued and nothing on
	// disk changes from here on — the only thing that can make a status
	// event arrive is pollCommands' long-poll finally succeeding.
	var statusEvents lockedBuffer
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				w.WriteHeader(204) // idle long-poll: no commands queued, ever
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"event":"status"`) {
					statusEvents.Write(append(body, '\n'))
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// pollCommands' connection-refused backoff caps at 5s; give it a generous
	// margin above that on top of the actual poll/round-trip for CI headroom.
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(statusEvents.String(), `"event":"status"`) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(statusEvents.String(), `"event":"status"`) {
		t.Fatalf("no status event posted within 20s of the front door binding (first-contact repost missing); gsx dev stdout:\n%s", stdout.String())
	}
	if !strings.Contains(statusEvents.String(), `"healthy":true`) {
		t.Errorf("no healthy status observed; status log:\n%s", statusEvents.String())
	}
}

// TestDevPostsBuildingPhaseMidCycle pins the phase-transition-posts feature
// (dev-panel build progress, gsx side): a rebuild cycle must post its
// "building" phase to the panel WHILE the build is running, not just the
// terminal "idle" once it's done — an open panel showing stale "idle" all the
// way through a slow rebuild is exactly the gap this feature closes.
//
// The fixture's [dev].build deliberately sleeps 2s before compiling (via
// `sh -c`), so:
//   - a mid-cycle "building" status is wide open to observe, not a race, and
//   - the terminal idle status's lastCycle.durationMs is provably >= 2000,
//     pinning that cycle() timed itself rather than reporting a zero/bogus
//     duration.
//
// "generating" is the discriminator that makes this test robust against the
// cold-start cycle's OWN building/starting/idle posts (added by this same
// feature) landing on the same recorder, possibly interleaved by network
// retry timing: only cycle() (never the initial-build path) ever posts phase
// "generating", so anchoring the search on the first generating event and
// only accepting later building/idle events guarantees they belong to the
// write-triggered cycle under test, not the cold-start one.
func TestDevPostsBuildingPhaseMidCycle(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	// [dev].build sleeps 2s before compiling — both the cold start and the
	// write-triggered cycle under test go through this slow path, which is
	// exactly what makes the mid-cycle "building" status observable instead
	// of racing a near-instant `go build`. run points at the same relative
	// path build writes to (resolved against devServer's cmd.Dir = proj).
	writeFile(t, proj, "gsx.toml", "[dev]\nbuild = [\"sh\", \"-c\", \"sleep 2 && go build -o tmp/srv .\"]\nrun = [\"tmp/srv\"]\n")

	goPort := freePort(t)
	if portListening(goPort) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", goPort)
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT="+goPort,
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	// The cold start goes through the same slow [dev].build; allow a
	// generous timeout.
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("Go server on GO_PORT=%s never came up after gsx dev start; output:\n%s", goPort, stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Fake vite plugin: records every {"event":"status"} POST body, decoded,
	// in arrival order.
	var mu sync.Mutex
	var statusEvents []map[string]any
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				w.WriteHeader(204)
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				var ev map[string]any
				if json.Unmarshal(body, &ev) == nil && ev["event"] == "status" {
					mu.Lock()
					statusEvents = append(statusEvents, ev)
					mu.Unlock()
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// Touch a .go file to trigger the dep-dirty rebuild path: generating →
	// building (slow: sleep 2 + go build) → starting → idle.
	trig := filepath.Join(proj, "zz_trigger.go")
	if err := os.WriteFile(trig, []byte("package main\n\nvar _devtrigger = 1\n"), 0o644); err != nil {
		t.Fatalf("write trigger: %v", err)
	}

	// Poll until the write-triggered cycle's full transition sequence has
	// been recorded: a "generating" event, a later "building" event, and a
	// later still terminal "idle" event whose lastCycle.durationMs >= 2000
	// (the fixture's build always sleeps 2s, so this pins it to a REAL
	// cycle() timing, not a zero/placeholder value).
	var generatingEvent, buildingEvent, idleEvent map[string]any
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		events := append([]map[string]any(nil), statusEvents...)
		mu.Unlock()

		generatingEvent, buildingEvent, idleEvent = nil, nil, nil
		for _, ev := range events {
			phase, _ := ev["phase"].(string)
			switch {
			case phase == "generating" && generatingEvent == nil:
				generatingEvent = ev
			case phase == "building" && generatingEvent != nil && buildingEvent == nil:
				buildingEvent = ev
			case phase == "idle" && buildingEvent != nil && idleEvent == nil:
				if lc, ok := ev["lastCycle"].(map[string]any); ok {
					if d, ok := lc["durationMs"].(float64); ok && d >= 2000 {
						idleEvent = ev
					}
				}
			}
		}
		if idleEvent != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if generatingEvent == nil {
		mu.Lock()
		snap := statusEvents
		mu.Unlock()
		t.Fatalf("no %q status observed; events:\n%v\nstdout:\n%s", "generating", snap, stdout.String())
	}
	if buildingEvent == nil {
		mu.Lock()
		snap := statusEvents
		mu.Unlock()
		t.Fatalf("no %q status observed after %q (mid-cycle posts missing — this is the bug this test pins); events:\n%v\nstdout:\n%s", "building", "generating", snap, stdout.String())
	}
	if idleEvent == nil {
		mu.Lock()
		snap := statusEvents
		mu.Unlock()
		t.Fatalf("no terminal %q status (lastCycle.durationMs >= 2000) observed after %q; events:\n%v\nstdout:\n%s", "idle", "building", snap, stdout.String())
	}

	genSinceRaw, _ := generatingEvent["phaseSince"].(string)
	buildSinceRaw, _ := buildingEvent["phaseSince"].(string)
	genSince, err := time.Parse(time.RFC3339, genSinceRaw)
	if err != nil {
		t.Fatalf("generating phaseSince = %q, not RFC3339: %v", genSinceRaw, err)
	}
	buildSince, err := time.Parse(time.RFC3339, buildSinceRaw)
	if err != nil {
		t.Fatalf("building phaseSince = %q, not RFC3339: %v", buildSinceRaw, err)
	}
	if !buildSince.After(genSince) {
		t.Errorf("building phaseSince (%s) is not after generating phaseSince (%s) — not monotonic", buildSince, genSince)
	}

	lc := idleEvent["lastCycle"].(map[string]any)
	if d, _ := lc["durationMs"].(float64); d < 2000 {
		t.Errorf("terminal idle lastCycle.durationMs = %v, want >= 2000 (fixture build sleeps 2s)", lc["durationMs"])
	}
}

// TestDevTerminalIdleStatusIsSinglePostWithSettledFields is the final-review
// I1(b) pinning test: every terminal branch must settle every other status
// field (here, both Server.Healthy and LastCycle — the build-failure branch
// in cycle()) BEFORE the terminal setPhase("idle"), so there is only ever
// ONE post carrying a given terminal outcome. Before this fix, every
// terminal branch posted phase "idle" TWICE per cycle with TWO DIFFERENT
// payloads: once from setPhase's own post (stale LastCycle/Healthy) and once
// from a trailing postStatus() carrying the corrected values (see 883bb5c2,
// which only generalized this for Server.Healthy, and the final review's
// I1, which found the two-post design itself unordered and thus unsound).
//
// This test drives a real build failure and asserts every "idle" status
// whose lastCycle.at postdates the triggering edit (see idleEventsAfter —
// keyed on the guaranteed-delivered terminal status, not on having observed
// any earlier phase post) carries the SAME, already-settled values
// (Server.Healthy=false, LastCycle.OK=false/Errors=1) — i.e. no STALE
// variant is ever observed. It does not assert exactly one delivery: the
// contactCh first-contact repost (gen/dev.go) can legitimately race
// setPhase's own post through Go's select and redeliver the identical
// CURRENT status a moment later — a harmless, already-reviewed duplicate
// (see the final review, "First-contact × setPhase interplay": "at most one
// duplicate payload, which the client handles idempotently"), distinct from
// the STALE-payload bug this test guards against.
func TestDevTerminalIdleStatusIsSinglePostWithSettledFields(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	// [dev].build succeeds until the trigger file below exists and fails
	// from then on — deterministically reaching cycle()'s rebuild-failure
	// branch on the write-triggered cycle without relying on an incidental
	// source error that gsx's own regen/type-check might catch first (which
	// would take a different, earlier branch that never touches
	// Server.Healthy). It keys on the trigger, not on an invocation count: a
	// cold start that writes .x.go also runs a cancelled speculative build.
	writeFile(t, proj, "gsx.toml", "[dev]\nbuild = [\"sh\", \"-c\", \"if [ -f zz_trigger.go ]; then exit 1; fi; go build -o tmp/srv .\"]\nrun = [\"tmp/srv\"]\n")

	goPort := freePort(t)
	if portListening(goPort) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", goPort)
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT="+goPort,
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("Go server on GO_PORT=%s never came up after gsx dev start; output:\n%s", goPort, stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Fake vite plugin: records every {"event":"status"} POST body, decoded,
	// in arrival order.
	var mu sync.Mutex
	var statusEvents []map[string]any
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				w.WriteHeader(204)
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				var ev map[string]any
				if json.Unmarshal(body, &ev) == nil && ev["event"] == "status" {
					mu.Lock()
					statusEvents = append(statusEvents, ev)
					mu.Unlock()
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// Touch a benign, valid .go file to trigger the dep-dirty rebuild path
	// (regen succeeds; [dev].build above is what fails, deterministically,
	// once the trigger exists). triggerTime anchors "this cycle" via
	// idleEventsAfter (lastCycle.at, not phase-post observation — see its
	// doc: a "generating" post is NOT a guaranteed delivery).
	triggerTime := time.Now()
	trig := filepath.Join(proj, "zz_trigger.go")
	if err := os.WriteFile(trig, []byte("package main\n\nvar _devtrigger = 1\n"), 0o644); err != nil {
		t.Fatalf("write trigger: %v", err)
	}

	var idleEvents []map[string]any
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		events := append([]map[string]any(nil), statusEvents...)
		mu.Unlock()

		idleEvents = idleEventsAfter(events, triggerTime)
		if len(idleEvents) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(idleEvents) == 0 {
		mu.Lock()
		snap := statusEvents
		mu.Unlock()
		t.Fatalf("no idle status with lastCycle.at after the triggering edit observed; events:\n%v\nstdout:\n%s", snap, stdout.String())
	}

	// Give the (legitimate) contactCh repost a moment to arrive before
	// asserting — a bug REINTRODUCING the stale-then-corrected double post
	// would show up as a second, DIFFERING "idle" here well within this
	// margin.
	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	events := append([]map[string]any(nil), statusEvents...)
	mu.Unlock()
	idleEvents = idleEventsAfter(events, triggerTime)
	if len(idleEvents) == 0 {
		t.Fatalf("no idle status posts after the triggering edit; full log:\n%v", events)
	}

	for i, idleEvent := range idleEvents {
		srv, _ := idleEvent["server"].(map[string]any)
		if srv == nil || srv["healthy"] != false {
			t.Errorf("idle status[%d] server.healthy = %v, want false (settled before every post — no stale variant)", i, srv)
		}
		lc, _ := idleEvent["lastCycle"].(map[string]any)
		if lc == nil {
			t.Fatalf("idle status[%d] missing lastCycle: %v", i, idleEvent)
		}
		if lc["ok"] != false {
			t.Errorf("idle status[%d] lastCycle.ok = %v, want false", i, lc["ok"])
		}
		if errs, _ := lc["errors"].(float64); errs != 1 {
			t.Errorf("idle status[%d] lastCycle.errors = %v, want 1", i, lc["errors"])
		}
		// zz_trigger.go lands in the same dir as app.gsx, so this cycle's
		// refresh detects a genuine authored-Go-source diff — lastCycle.reload
		// must carry that reason through the rebuild-failure branch too
		// (cycleStat.Reload's doc: "omitted when the cycle stayed warm", not
		// "omitted when not OK").
		reload, _ := lc["reload"].(string)
		if reload == "" {
			t.Errorf("idle status[%d] lastCycle.reload is empty, want the zz_trigger.go reload reason", i)
		} else if !strings.Contains(reload, "Go source") {
			t.Errorf("idle status[%d] lastCycle.reload = %q, want it to contain %q", i, reload, "Go source")
		}
	}
}

// TestDevStatusOmitsReloadForWarmCycle is the counterpart negative case to
// TestDevTerminalIdleStatusIsSinglePostWithSettledFields's lastCycle.reload
// assertion above: an ordinary body-only .gsx edit touches no authored Go
// source and no membership/import surface, so no codegen.RefreshVerdict is
// ever pending for the cycle — lastCycle.reload must be the omitempty zero
// value (the JSON key absent entirely), never a rendered empty string.
func TestDevStatusOmitsReloadForWarmCycle(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>v1</span>\n}\n")

	goPort := freePort(t)
	if portListening(goPort) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", goPort)
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnv(
		"BROWSER=none",
		"GO_PORT="+goPort,
		"VITE_DEV_URL=http://127.0.0.1",
		"GOFLAGS=-mod=mod",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatalf("gsx dev start: %v", err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("Go server on GO_PORT=%s never came up after gsx dev start; output:\n%s", goPort, stdout.String())
	}

	// Learn the resolved front-door URL from the "watching … — open <url>" line.
	var viteURL string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if m := regexp.MustCompile(`open (http://\S+)`).FindStringSubmatch(stdout.String()); m != nil {
			viteURL = m[1]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if viteURL == "" {
		t.Fatalf("front-door URL not printed; stdout=%q", stdout.String())
	}
	u, err := url.Parse(viteURL)
	if err != nil {
		t.Fatal(err)
	}

	// Fake vite plugin: records every {"event":"status"} POST body, decoded,
	// in arrival order.
	var mu sync.Mutex
	var statusEvents []map[string]any
	fake := &http.Server{
		Addr: net.JoinHostPort(u.Hostname(), u.Port()),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/cmd":
				w.WriteHeader(204)
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				var ev map[string]any
				if json.Unmarshal(body, &ev) == nil && ev["event"] == "status" {
					mu.Lock()
					statusEvents = append(statusEvents, ev)
					mu.Unlock()
				}
				w.WriteHeader(204)
			default:
				w.WriteHeader(204)
			}
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// Body-only .gsx edit — no authored Go source, no membership/import
	// change: this cycle must never have a RefreshVerdict pending.
	// triggerTime anchors "this cycle" via idleEventsAfter (lastCycle.at,
	// not phase-post observation): statusSend's 1-slot latest-wins mailbox
	// means a transient "generating" post is NOT a guaranteed delivery — on
	// a loaded runner it can be superseded by "building" before it ever
	// reaches the fake front door, which is exactly the flake this test hit
	// on CI (building→starting→idle all arrived; "generating" did not).
	triggerTime := time.Now()
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>v2</span>\n}\n")

	var idleEvents []map[string]any
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		events := append([]map[string]any(nil), statusEvents...)
		mu.Unlock()

		idleEvents = idleEventsAfter(events, triggerTime)
		if len(idleEvents) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(idleEvents) == 0 {
		mu.Lock()
		snap := statusEvents
		mu.Unlock()
		t.Fatalf("no idle status with lastCycle.at after the triggering edit observed; events:\n%v\nstdout:\n%s", snap, stdout.String())
	}

	// The last-delivered matching idle status is this cycle's final settled
	// outcome (a legitimate contactCh repost can redeliver the identical
	// CURRENT status afterward — see the sibling test — so take the latest,
	// not the first).
	idleEvent := idleEvents[len(idleEvents)-1]
	lc := idleEvent["lastCycle"].(map[string]any)
	if lc["ok"] != true {
		t.Fatalf("lastCycle.ok = %v, want true — a body-only .gsx edit must not fail: %v", lc["ok"], idleEvent)
	}
	if reload, has := lc["reload"]; has {
		t.Errorf("lastCycle.reload = %v (key present), want it omitted entirely for a warm cycle", reload)
	}

	// Belt and suspenders: no status post observed at any point (any phase,
	// not just the matched idle ones) may carry a reload note — a warm .gsx
	// edit never has a pending RefreshVerdict, cold start included.
	mu.Lock()
	allEvents := append([]map[string]any(nil), statusEvents...)
	mu.Unlock()
	for i, ev := range allEvents {
		lc, ok := ev["lastCycle"].(map[string]any)
		if !ok {
			continue
		}
		if reload, has := lc["reload"]; has {
			t.Errorf("status[%d] (phase=%v) lastCycle.reload = %v (key present), want it omitted entirely for this session", i, ev["phase"], reload)
		}
	}
}

// TestDevEnvErrorPostsOverlay is the final-review fix-round-1 regression test
// for the envErr branch of the .env-fire path (gen/dev.go): a resolveViteDevEnv
// failure (e.g. an .env edit that sets VITE_PORT to a port already in use)
// must post an error event to the browser overlay, exactly like the sibling
// resolveUpstream (upErr) branch just below it — before this fix, envErr only
// logged to the terminal.
//
// It also guards a bug the naive fix would otherwise reintroduce: the .env-fire
// code assigns resolveViteDevEnv's four return values directly into the
// function-scoped env/viteURL variables (`env, viteURL, envWarning, envErr =
// resolveViteDevEnv(...)`); on error those returns are the zero values, so a
// naive "just add post()" would clobber viteURL to "" first — and post()'s
// underlying postBest() treats an empty base URL as a same-origin path and
// no-ops, silently defeating the fix it was meant to implement. This test
// pins that the overlay post actually reaches the front door AND that a
// subsequent, successful .env edit still reaches it too (proving env/viteURL
// survive an intervening error untouched).
func TestDevEnvErrorPostsOverlay(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	goPort := freePort(t)
	vitePort := freePort(t)
	// Held for the whole test so VITE_PORT=blockedPort deterministically fails
	// resolveViteDevEnv's portAvailable check — this is the "already in use"
	// .env edit under test, not a transient race.
	blockedPort := freePort(t)
	bl, err := net.Listen("tcp", "127.0.0.1:"+blockedPort)
	if err != nil {
		t.Fatalf("hold blocked port %s: %v", blockedPort, err)
	}
	defer bl.Close()

	goodEnv := "GO_PORT=" + goPort + "\nVITE_PORT=" + vitePort + "\n"
	writeFile(t, proj, ".env", goodEnv)

	if portListening(goPort) {
		t.Fatalf("port %s already in use (leaked scaffold server?)", goPort)
	}

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	// No VITE_DEV_URL/VITE_PORT in the shell env: VITE_PORT is pinned via .env
	// alone so every env recompute (startup and every later .env fire) resolves
	// to the SAME port deterministically — no auto-pick variance to guard against.
	cmd.Env = devTestEnv("BROWSER=none", "GOFLAGS=-mod=mod")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("server never came up; output:\n%s", stdout.String())
	}

	wantViteURL := "http://localhost:" + vitePort
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(stdout.String(), "open "+wantViteURL) {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(stdout.String(), "open "+wantViteURL) {
		t.Fatalf("front-door URL %q not printed (VITE_PORT pinning failed?); output:\n%s", wantViteURL, stdout.String())
	}

	// Fake vite plugin bound at the pinned front-door address: records every
	// /__gsx/event POST body and every /__reload hit.
	var events lockedBuffer
	var reloads atomic.Int32
	fake := &http.Server{
		Addr: net.JoinHostPort("localhost", vitePort),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-gsx", "1")
			switch r.URL.Path {
			case "/__gsx/event":
				body, _ := io.ReadAll(r.Body)
				events.Write(append(body, '\n'))
			case "/__reload":
				reloads.Add(1)
			case "/__gsx/cmd":
				time.Sleep(50 * time.Millisecond)
			}
			w.WriteHeader(204)
		}),
	}
	fl, err := net.Listen("tcp", fake.Addr)
	if err != nil {
		t.Fatalf("bind resolved front-door port %s: %v", fake.Addr, err)
	}
	go func() { _ = fake.Serve(fl) }()
	defer fake.Close()

	// The .env edit under test: VITE_PORT now points at the held blockedPort —
	// resolveViteDevEnv must fail with "already in use", and the failure must
	// be posted to the browser overlay (not just logged).
	writeFile(t, proj, ".env", "GO_PORT="+goPort+"\nVITE_PORT="+blockedPort+"\n")

	wantErrFrag := "VITE_PORT " + blockedPort + " is already in use"
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(events.String(), wantErrFrag) {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(events.String(), wantErrFrag) {
		t.Fatalf("no error event posted for the broken VITE_PORT edit (want %q); events:\n%s\nstdout:\n%s",
			wantErrFrag, events.String(), stdout.String())
	}
	if !strings.Contains(events.String(), `"ok":false`) {
		t.Errorf("posted error event should be ok:false (buildErrorEvent shape); events:\n%s", events.String())
	}

	// Recovery: revert .env to the original, valid VITE_PORT. If envErr's
	// failed resolveViteDevEnv had clobbered the shared env/viteURL variables,
	// this cycle's reload() would silently target an empty/wrong base URL and
	// the fake listener (still bound at the ORIGINAL vitePort) would never see
	// it — proving env/viteURL survived the intervening error untouched.
	//
	// Zero the counter first, or the assertion below is a no-op: the STARTUP
	// reload's postBest retries (10 × 150ms) are still in flight when the fake
	// listener binds above, so one of them lands on it and satisfies
	// reloads != 0 before the recovery fire has even run. Settle those
	// stragglers, then reset, so what we observe can only have been caused by
	// THIS write.
	time.Sleep(2 * time.Second)
	reloads.Store(0)
	writeFile(t, proj, ".env", goodEnv)

	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && reloads.Load() == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if reloads.Load() == 0 {
		t.Fatalf("no /__reload after reverting .env to a valid VITE_PORT — env/viteURL likely corrupted by the prior error; stdout:\n%s", stdout.String())
	}
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 30*time.Second) {
		t.Fatalf("server not healthy after recovery; output:\n%s", stdout.String())
	}
	// The plugin replays its current error to every page the reload opens, so
	// recovery must replace the .env error with the real state (here: ok).
	after := events.String()[strings.LastIndex(events.String(), wantErrFrag):]
	if !strings.Contains(after, `"event":"generated","ok":true`) {
		t.Fatalf("no ok event after the .env recovery; the plugin keeps replaying the fixed .env error; events after the error:\n%s", after)
	}

	// A codegen error that is still current must survive a valid .env edit.
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>{ undefinedName }</span>\n}\n")
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(events.String(), "undefinedName") {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(events.String(), "undefinedName") {
		t.Fatalf("no codegen error event for the broken app.gsx; events:\n%s", events.String())
	}
	mark := len(events.String())
	reloads.Store(0)
	writeFile(t, proj, ".env", goodEnv+"# touched\n")
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && reloads.Load() == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if reloads.Load() == 0 {
		t.Fatalf("no /__reload after a valid .env edit; stdout:\n%s", stdout.String())
	}
	if since := events.String()[mark:]; strings.Contains(since, `"ok":true`) {
		t.Fatalf("a valid .env edit cleared a current codegen error; events since:\n%s", since)
	}
}

// TestDevEnvEditKeepsBoundFrontDoorPort pins the held-port exemption end to
// end: with an explicit VITE_DEV_URL port that the managed front door actually
// binds, an .env edit must restart-and-reload. Before portFree, re-resolution
// probed the port, found OUR OWN front door on it, and failed the whole
// .env-fire path with "already in use" — one-learning (VITE_DEV_URL pinned to
// http://mstudio:4000) hit this on every .env edit.
func TestDevEnvEditKeepsBoundFrontDoorPort(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}
	frontDoor := buildDevTestFrontDoor(t)

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	goPort := freePort(t)
	vitePort := freePort(t)
	goodEnv := "GO_PORT=" + goPort + "\nVITE_DEV_URL=http://localhost:" + vitePort + "\n"
	writeFile(t, proj, ".env", goodEnv)

	fakeLog := filepath.Join(t.TempDir(), "frontdoor.log")
	cmd := exec.Command(bin, "dev", "--web", frontDoor)
	cmd.Dir = proj
	cmd.Env = devTestEnv("BROWSER=none", "GOFLAGS=-mod=mod", "FAKE_LOG="+fakeLog)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("server never came up; output:\n%s", stdout.String())
	}
	// Wait for the STARTUP reload specifically (not just any hit — the poll
	// loop hits the front door within milliseconds, well before the startup
	// build+health+reload cycle finishes, so "any hit" truncates too early
	// and lets the startup reload leak past the truncation, masking a broken
	// .env-edit path with a false pass).
	waitFor(t, 30*time.Second, func() bool {
		b, _ := os.ReadFile(fakeLog)
		return strings.Contains(string(b), "/__reload")
	})
	if err := os.Truncate(fakeLog, 0); err != nil {
		t.Fatal(err)
	}

	// The edit under test: any change at all, with both ports unchanged.
	writeFile(t, proj, ".env", goodEnv+"FOO=bar\n")

	waitFor(t, 30*time.Second, func() bool {
		b, _ := os.ReadFile(fakeLog)
		return strings.Contains(string(b), "/__reload")
	})
	if strings.Contains(stdout.String(), "already in use") {
		t.Fatalf("gsx dev reported its own front door's port as in use after an .env edit; output:\n%s", stdout.String())
	}
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 30*time.Second) {
		t.Fatalf("server not healthy after the .env edit; output:\n%s", stdout.String())
	}
}

// TestDevEnvEditKeepsPinnedGoPort is the Go-side twin of
// TestDevEnvEditKeepsBoundFrontDoorPort, and the dedicated canary for heldGo:
// resolveGoPort probes an explicit GO_PORT on EVERY .env fire, so without the
// held-port exemption the re-resolution finds OUR OWN server sitting on the
// pinned port and fails the whole fire path with "already in use" — the server
// is never restarted and the .env edit silently does nothing.
//
// The signal is the server's pid changing: the fire path reaches
// srv.restartNoBuild() only after resolveViteDevEnv, resolveGoPort AND
// resolveUpstream have all succeeded, so a new pid is proof the whole chain
// got through. No front door is needed (the edit's effect is on the Go side),
// so --web is a no-op sleep.
func TestDevEnvEditKeepsPinnedGoPort(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")

	goPort := freePort(t)
	goodEnv := "GO_PORT=" + goPort + "\n"
	writeFile(t, proj, ".env", goodEnv)

	cmd := exec.Command(bin, "dev", "--web", "sleep 600")
	cmd.Dir = proj
	cmd.Env = devTestEnvNoGoPort("BROWSER=none", "GOFLAGS=-mod=mod")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)

	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 120*time.Second) {
		t.Fatalf("server never came up on pinned GO_PORT=%s; output:\n%s", goPort, stdout.String())
	}
	pidOf := func() string {
		resp, err := http.Get("http://localhost:" + goPort + "/pid")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	before := pidOf()
	if before == "" {
		t.Fatalf("could not read /pid; output:\n%s", stdout.String())
	}

	// The edit under test: an unrelated key, GO_PORT deliberately unchanged and
	// still bound by the server we just health-checked.
	writeFile(t, proj, ".env", goodEnv+"FOO=bar\n")

	restarted := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if p := pidOf(); p != "" && p != before {
			restarted = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !restarted {
		t.Fatalf("the .env edit did not restart the Go server (pid stayed %s) — the fire path likely rejected our own pinned GO_PORT; output:\n%s", before, stdout.String())
	}
	if strings.Contains(stdout.String(), "already in use") {
		t.Errorf("gsx dev reported its own server's GO_PORT as in use after an .env edit; output:\n%s", stdout.String())
	}
}

// devOpenURLRe matches the front-door URL gsx dev prints at startup
// ("gsx dev: watching <dir> — open http://localhost:5173"), the only place the
// auto-picked Vite port is externally observable.
var devOpenURLRe = regexp.MustCompile(`open http://[^:\s]+:(\d+)`)

// TestDevEnvEditKeepsAutoPickedPorts is the auto-pick twin of
// TestDevEnvEditKeepsPinnedGoPort and TestDevEnvEditKeepsBoundFrontDoorPort:
// nothing here pins GO_PORT or VITE_PORT/VITE_DEV_URL, so BOTH ports come from
// the auto-picker, and an .env edit must leave both exactly where they are.
//
// This is the drift the held-port fix exists to prevent, and neither existing
// test can see it — both pin their ports, where the failure mode is a hard
// "already in use" error. The .env-fire path re-resolves from a FRESH
// environment (os.Environ() + .env), in which GO_PORT/VITE_PORT are absent
// again; without heldGo/heldVite the picker walks past our own bound children
// (7777→7778, 5173→5174) with no error at all, silently moving the restarted
// server, the health probe and the reload target off the ports the browser and
// the running front door are on.
//
// Two independent signals, each specific:
//   - Go side: PORT_FILE is deleted before the edit, so any content afterwards
//     was written by the RESTARTED server — its presence proves the fire path
//     got all the way through restartNoBuild, and its value must equal the
//     original port.
//   - Vite side: the fake front door is bound to the ORIGINAL auto-picked port
//     and logs every request, so a /__reload landing there after the edit
//     proves viteURL never drifted (a drifted URL points at a port nothing
//     listens on, and postBest fails silently). Waiting for "/__reload"
//     specifically — not for any front-door hit — matters: the command
//     long-poll hits the front door continuously.
func TestDevEnvEditKeepsAutoPickedPorts(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test: requires building gsx and a live Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	gsxRoot := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "gsx")
	buildCmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	buildCmd.Dir = gsxRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build gsx: %v\n%s", err, out)
	}
	frontDoor := buildDevTestFrontDoor(t)

	proj := t.TempDir()
	gomod := fmt.Sprintf(
		"module devdemo\n\ngo 1.26.1\n\nrequire github.com/gsxhq/gsx v0.0.0\n\nreplace github.com/gsxhq/gsx => %s\n",
		gsxRoot,
	)
	writeFile(t, proj, "go.mod", gomod)
	writeFile(t, proj, "main.go", devTestMainGo)
	writeFile(t, proj, "app.gsx", "package main\n\ncomponent Dummy() {\n\t<span>ok</span>\n}\n")
	// A real .env (the fire path only runs for a watched .env) that pins no
	// port at all — both ports must come from the auto-picker.
	baseEnv := "APP_NAME=devdemo\n"
	writeFile(t, proj, ".env", baseEnv)

	portFile := filepath.Join(t.TempDir(), "port")
	fakeLog := filepath.Join(t.TempDir(), "frontdoor.log")
	cmd := exec.Command(bin, "dev", "--web", frontDoor)
	cmd.Dir = proj
	// devTestEnvNoGoPort: an ambient shell GO_PORT would pin the Go side and
	// turn this back into TestDevEnvEditKeepsPinnedGoPort.
	cmd.Env = devTestEnvNoGoPort("BROWSER=none", "GOFLAGS=-mod=mod", "PORT_FILE="+portFile, "FAKE_LOG="+fakeLog)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout lockedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopDevGracefully(cmd)
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(portFile)
			log, _ := os.ReadFile(fakeLog)
			t.Logf("PORT_FILE=%q front-door log:\n%s\ngsx dev output:\n%s", b, log, stdout.String())
		}
	})

	// The Go port the CHILD actually bound (not just what gsx dev intended).
	waitFor(t, 180*time.Second, func() bool {
		b, err := os.ReadFile(portFile)
		return err == nil && len(b) > 0
	})
	b, err := os.ReadFile(portFile)
	if err != nil {
		t.Fatalf("read port file: %v", err)
	}
	goPort := strings.TrimSpace(string(b))
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 60*time.Second) {
		t.Fatalf("auto-picked Go server on port %s never became healthy", goPort)
	}

	// The front-door port gsx dev auto-picked and handed to the fake vite.
	var vitePort string
	waitFor(t, 30*time.Second, func() bool {
		m := devOpenURLRe.FindStringSubmatch(stdout.String())
		if m == nil {
			return false
		}
		vitePort = m[1]
		return true
	})
	if !portListening(vitePort) {
		t.Fatalf("nothing is listening on the announced front-door port %s", vitePort)
	}

	pidOf := func() string {
		resp, err := http.Get("http://localhost:" + goPort + "/pid")
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		p, _ := io.ReadAll(resp.Body)
		return string(p)
	}
	before := pidOf()
	if before == "" {
		t.Fatal("could not read /pid before the .env edit")
	}

	// Wait for the STARTUP reload specifically before truncating, so the
	// post-edit assertion cannot be satisfied by a leftover startup hit.
	waitFor(t, 60*time.Second, func() bool {
		b, _ := os.ReadFile(fakeLog)
		return strings.Contains(string(b), "/__reload")
	})
	if err := os.Truncate(fakeLog, 0); err != nil {
		t.Fatal(err)
	}
	// Deleted, not truncated: only a freshly started server recreates it.
	if err := os.Remove(portFile); err != nil {
		t.Fatal(err)
	}

	// The edit under test: an unrelated key, nothing port-related touched.
	writeFile(t, proj, ".env", baseEnv+"FOO=bar\n")

	// Go side: the restarted server rewrote PORT_FILE — with the SAME port.
	waitFor(t, 60*time.Second, func() bool {
		b, err := os.ReadFile(portFile)
		return err == nil && len(strings.TrimSpace(string(b))) > 0
	})
	b, err = os.ReadFile(portFile)
	if err != nil {
		t.Fatalf("read port file after the .env edit: %v", err)
	}
	if got := strings.TrimSpace(string(b)); got != goPort {
		t.Fatalf("Go port drifted across an .env edit: %s → %s (the auto-picker walked past our own server)", goPort, got)
	}
	after := pidOf()
	if after == "" || after == before {
		t.Fatalf("the .env edit did not restart the Go server (pid %q → %q)", before, after)
	}

	// Vite side: the reload landed on the ORIGINAL front-door port.
	waitFor(t, 60*time.Second, func() bool {
		b, _ := os.ReadFile(fakeLog)
		return strings.Contains(string(b), "/__reload")
	})
	if m := devOpenURLRe.FindAllStringSubmatch(stdout.String(), -1); len(m) > 0 && m[len(m)-1][1] != vitePort {
		t.Errorf("front-door port drifted across an .env edit: %s → %s", vitePort, m[len(m)-1][1])
	}
	if strings.Contains(stdout.String(), "already in use") {
		t.Errorf("gsx dev reported one of its own children's ports as in use after an .env edit")
	}
	if !waitHealthy(context.Background(), "http://localhost:"+goPort+"/healthz", 30*time.Second) {
		t.Fatalf("server not healthy on the original Go port %s after the .env edit", goPort)
	}
}

// devSpecMainGo is the server TestDevSpeculativeBuild builds. It appends the
// values it was built from — the goStamp constant and the rendered Stamp
// component — to $DEV_SPEC_STARTED once it is listening, so a test can tell
// exactly which sources the served binary came from.
const devSpecMainGo = `package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	var b bytes.Buffer
	_ = Stamp().Render(context.Background(), &b)
	ln, err := net.Listen("tcp", ":"+os.Getenv("GO_PORT"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "scaffold: listen on :%s: %v\n", os.Getenv("GO_PORT"), err)
		os.Exit(1)
	}
	if f, err := os.OpenFile(os.Getenv("DEV_SPEC_STARTED"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintf(f, "%s %s\n", goStamp, b.String())
		f.Close()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	_ = srv.Close()
}
`

// devSpecBuildSh is the fixture's [dev].build. Every invocation logs to
// $DEV_SPEC_BUILDS: "start <pid>" first ("overlap <pid>" before it when the
// previous build is still alive), "built"/"done" once it compiled and
// finished. Hooks, all driven by files and env, never by timing:
//   - DEV_SPEC_HOLD_UNLESS: a build that starts while app.x.go lacks this
//     text logs "stale" and blocks forever in a child shell (whose command
//     line carries this script's path, for pgrep), so only cancellation ends
//     it;
//   - DEV_SPEC_READY: every build waits for the fake front door to be
//     listening, so whatever gsx dev posts about it is delivered;
//   - DEV_SPEC_FAIL: the build fails after that wait;
//   - DEV_SPEC_HOLD_ONCE: if this file exists, the build removes it after
//     compiling and blocks until DEV_SPEC_RELEASE exists.
const devSpecBuildSh = `log="$DEV_SPEC_BUILDS"
prev=$(sed -n 's/^start //p' "$log" 2>/dev/null | tail -n 1)
if [ -n "$prev" ] && kill -0 "$prev" 2>/dev/null; then echo "overlap $$" >> "$log"; fi
echo "start $$" >> "$log"
if [ -n "$DEV_SPEC_HOLD_UNLESS" ] && ! grep -q "$DEV_SPEC_HOLD_UNLESS" app.x.go; then
	echo "stale $$" >> "$log"
	sh -c 'while :; do sleep 0.02; done' "$0-hold"
fi
while [ ! -f "$DEV_SPEC_READY" ]; do sleep 0.02; done
if [ -n "$DEV_SPEC_FAIL" ]; then echo "spec-boom: build failed" >&2; exit 1; fi
go build -o tmp/srv . || exit 1
echo "built $$" >> "$log"
if [ -f "$DEV_SPEC_HOLD_ONCE" ]; then
	rm -f "$DEV_SPEC_HOLD_ONCE"
	while [ ! -f "$DEV_SPEC_RELEASE" ]; do sleep 0.02; done
fi
echo "done $$" >> "$log"
`

// devSpecFrontDoorGo is the fake front door: it binds VITE_PORT, then creates
// $DEV_SPEC_READY, and appends every /__gsx/event body to $DEV_SPEC_EVENTS,
// one per line, and {"event":"reload"} for every /__reload. /__gsx/cmd
// long-polls with nothing queued.
const devSpecFrontDoorGo = `package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

func main() {
	ln, err := net.Listen("tcp", "localhost:"+os.Getenv("VITE_PORT"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(os.Getenv("DEV_SPEC_READY"), nil, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var mu sync.Mutex
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-gsx", os.Getenv("GSX_DEV_TOKEN"))
		switch r.URL.Path {
		case "/__gsx/cmd":
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		case "/__gsx/event", "/__reload":
			b, _ := io.ReadAll(r.Body)
			if r.URL.Path == "/__reload" {
				b = []byte(` + "`" + `{"event":"reload"}` + "`" + `)
			}
			mu.Lock()
			if f, err := os.OpenFile(os.Getenv("DEV_SPEC_EVENTS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				f.Write(append(b, '\n'))
				f.Close()
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}
`

// devSpecRun is one in-process gsx dev session of TestDevSpeculativeBuild.
type devSpecRun struct {
	proj, builds, started, events, ready string
	cancel                               context.CancelFunc
	done                                 chan int
	exited                               chan struct{} // closed once runDevContext returned
	mu                                   sync.Mutex
	stdout, stderr                       bytes.Buffer

	// The background warm-up: warmupStarted and warmupDone close at its start
	// and end, warmupUses records devSpecWorldUses at its start, and it waits
	// for warmupRelease, which start closes unless DEV_SPEC_WARMUP_HOLD=1.
	warmupStarted, warmupDone, warmupRelease chan struct{}
	releaseOnce                              sync.Once
	warmupUses                               atomic.Int64
	// abandoned, under mu, makes a warm-up that starts after the row's
	// cleanup block forever instead of generating into a removed project.
	abandoned bool
	// The loop's side: loopWaiting closes when a loop path starts waiting for
	// the warm-up, and absorbed receives the verdict once the loop absorbed
	// its results, with the overlay/reload posts enqueued by then.
	loopWaiting chan struct{}
	waitingOnce sync.Once
	absorbed    chan devSpecAbsorbed
	enqueued    atomic.Int64 // overlay and reload posts enqueued
}

// devSpecAbsorbed is the loop's verdict on the warm-up's results.
type devSpecAbsorbed struct {
	wrote    bool
	enqueued int64
}

// awaitAbsorbed waits for the loop to absorb the warm-up's results.
func (r *devSpecRun) awaitAbsorbed(t *testing.T) devSpecAbsorbed {
	t.Helper()
	select {
	case a := <-r.absorbed:
		return a
	case <-time.After(90 * time.Second):
		stdout, stderr := r.output()
		t.Fatalf("timed out waiting for the loop to absorb the warm-up\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		return devSpecAbsorbed{}
	}
}

// releaseWarmup lets a held warm-up run.
func (r *devSpecRun) releaseWarmup() { r.releaseOnce.Do(func() { close(r.warmupRelease) }) }

// awaitWarmup waits for what of the warm-up closes ch (warmupStarted or
// warmupDone).
func (r *devSpecRun) awaitWarmup(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(90 * time.Second):
		stdout, stderr := r.output()
		t.Fatalf("timed out waiting for the warm-up to %s\nstdout:\n%s\nstderr:\n%s", what, stdout, stderr)
	}
}

// devSpecWorldUses counts shared-world lookups: a startup restored entirely
// from the cache uses none.
func devSpecWorldUses() int64 { return codegen.ExternalWorldLoads() + codegen.ExternalWorldHits() }

func (r *devSpecRun) output() (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stdout.String(), r.stderr.String()
}

// lines returns path's lines with the given first field.
func devSpecLines(path, kind string) []string {
	b, _ := os.ReadFile(path)
	var out []string
	for l := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if f := strings.Fields(l); len(f) > 0 && (kind == "" || f[0] == kind) {
			out = append(out, l)
		}
	}
	return out
}

// buildErrorEvents returns the posted build-error overlay events.
func (r *devSpecRun) buildErrorEvents() []string {
	var out []string
	for _, l := range devSpecLines(r.events, "") {
		var ev struct {
			Event       string `json:"event"`
			Diagnostics []struct {
				File string `json:"file"`
			} `json:"diagnostics"`
		}
		if json.Unmarshal([]byte(l), &ev) == nil && ev.Event == "generated" && len(ev.Diagnostics) == 1 && ev.Diagnostics[0].File == "build" {
			out = append(out, l)
		}
	}
	return out
}

// idleStatusPosted reports whether the startup's terminal idle status (the one
// carrying lastCycle) reached the front door.
func (r *devSpecRun) idleStatusPosted() bool {
	for _, l := range devSpecLines(r.events, "") {
		var ev map[string]any
		if json.Unmarshal([]byte(l), &ev) == nil && ev["event"] == "status" && ev["phase"] == "idle" && ev["lastCycle"] != nil {
			return true
		}
	}
	return false
}

// idleStatuses counts the terminal idle statuses (the ones carrying
// lastCycle) that reached the front door: one per finished cycle.
func (r *devSpecRun) idleStatuses() int {
	n := 0
	for _, l := range devSpecLines(r.events, "") {
		var ev map[string]any
		if json.Unmarshal([]byte(l), &ev) == nil && ev["event"] == "status" && ev["phase"] == "idle" && ev["lastCycle"] != nil {
			n++
		}
	}
	return n
}

// reloads counts the browser reloads gsx dev pushed.
func (r *devSpecRun) reloads() int {
	n := 0
	for _, l := range devSpecLines(r.events, "") {
		if l == `{"event":"reload"}` {
			n++
		}
	}
	return n
}

// buildProcesses lists live processes running this fixture's build script.
func (r *devSpecRun) buildProcesses() string {
	out, _ := exec.Command("pgrep", "-fl", filepath.Join(r.proj, "build.sh")).Output()
	return strings.TrimSpace(string(out))
}

func (r *devSpecRun) waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !cond() {
		select {
		case code := <-r.done:
			stdout, stderr := r.output()
			t.Fatalf("gsx dev exited (%d) before %s\nstdout:\n%s\nstderr:\n%s\nbuilds:\n%v", code, what, stdout, stderr, devSpecLines(r.builds, ""))
		default:
		}
		if time.Now().After(deadline) {
			stdout, stderr := r.output()
			t.Fatalf("timed out waiting for %s\nstdout:\n%s\nstderr:\n%s\nbuilds:\n%v", what, stdout, stderr, devSpecLines(r.builds, ""))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stop cancels the session as Ctrl-C would and returns its exit code.
func (r *devSpecRun) stop(t *testing.T) int {
	t.Helper()
	r.cancel()
	select {
	case code := <-r.done:
		return code
	case <-time.After(15 * time.Second):
		t.Fatal("gsx dev did not exit within 15s of cancel")
		return -1
	}
}

// devSpecStampGsx is the dev-spec fixture's app.gsx, with its rendered text.
const devSpecStampGsx = "package main\n\ncomponent Stamp() {\n\t<b>%s</b>\n}\n"

// devSpecSetup builds the fake front door and returns the dev-spec fixture's
// helpers: fixture scaffolds a project, warm stores it to the persistent
// cache, and start runs gsx dev on it in-process. It skips without the tools
// the fixture needs. Callers are serial (t.Setenv).
func devSpecSetup(t *testing.T) (
	fixture func(t *testing.T, tomlTop string) string,
	warm func(t *testing.T, proj string),
	start func(t *testing.T, proj string, env ...string) *devSpecRun,
) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test: builds and runs a Go server")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	for _, tool := range []string{"sh", "pgrep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	fdDir := t.TempDir()
	writeFile(t, fdDir, "go.mod", "module fakefrontdoor\n\ngo 1.26.1\n")
	writeFile(t, fdDir, "main.go", devSpecFrontDoorGo)
	frontDoor := filepath.Join(fdDir, "frontdoor")
	fdBuild := exec.Command("go", "build", "-o", frontDoor, ".")
	fdBuild.Dir = fdDir
	if out, err := fdBuild.CombinedOutput(); err != nil {
		t.Fatalf("build fake front door: %v\n%s", err, out)
	}
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("VITE_DEV_URL", "")
	t.Setenv("GSXCACHE", t.TempDir())
	// fixture scaffolds a project; tomlTop is prepended to its gsx.toml.
	fixture = func(t *testing.T, tomlTop string) string {
		proj := newModule(t, "devspec")
		writeFile(t, proj, "main.go", devSpecMainGo)
		writeFile(t, proj, "stamp.go", "package main\n\nconst goStamp = \"go1\"\n")
		writeFile(t, proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx1"))
		writeFile(t, proj, "build.sh", devSpecBuildSh)
		writeFile(t, proj, "gsx.toml", tomlTop+fmt.Sprintf("[dev]\nbuild = [\"sh\", %q]\nrun = [\"tmp/srv\"]\n", filepath.Join(proj, "build.sh")))
		return proj
	}
	// warm runs `gsx generate`, storing every dir to the persistent cache, so
	// gsx dev's initial generate restores them and writes nothing.
	warm = func(t *testing.T, proj string) {
		var out, errb bytes.Buffer
		if code := run([]string{"-C", proj, "-q", "generate"}, &out, &errb); code != 0 {
			t.Fatalf("warm generate exited %d: %s%s", code, out.String(), errb.String())
		}
	}
	start = func(t *testing.T, proj string, env ...string) *devSpecRun {
		hooks := t.TempDir()
		r := &devSpecRun{
			proj:    proj,
			builds:  filepath.Join(hooks, "builds"),
			started: filepath.Join(hooks, "started"),
			events:  filepath.Join(hooks, "events"),
			ready:   filepath.Join(hooks, "ready"),
			done:    make(chan int, 1),
			exited:  make(chan struct{}),

			warmupStarted: make(chan struct{}),
			warmupDone:    make(chan struct{}),
			warmupRelease: make(chan struct{}),
			loopWaiting:   make(chan struct{}),
			absorbed:      make(chan devSpecAbsorbed, 1),
		}
		t.Setenv("GO_PORT", freePort(t))
		t.Setenv("VITE_PORT", freePort(t))
		t.Setenv("DEV_SPEC_BUILDS", r.builds)
		t.Setenv("DEV_SPEC_STARTED", r.started)
		t.Setenv("DEV_SPEC_EVENTS", r.events)
		t.Setenv("DEV_SPEC_READY", r.ready)
		for _, k := range []string{"DEV_SPEC_HOLD_UNLESS", "DEV_SPEC_FAIL", "DEV_SPEC_HOLD_ONCE", "DEV_SPEC_RELEASE"} {
			t.Setenv(k, "")
		}
		holdWarmup := false
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if k == "DEV_SPEC_WARMUP_HOLD" {
				holdWarmup = v == "1"
				continue
			}
			t.Setenv(k, v)
		}
		if !holdWarmup {
			r.releaseWarmup()
		}
		warmupHook = func() {
			r.mu.Lock()
			if r.abandoned {
				r.mu.Unlock()
				select {}
			}
			r.warmupUses.Store(devSpecWorldUses())
			close(r.warmupStarted)
			r.mu.Unlock()
			<-r.warmupRelease
		}
		warmupDoneHook = func() { close(r.warmupDone) }
		warmupWaitHook = func() { r.waitingOnce.Do(func() { close(r.loopWaiting) }) }
		warmupAbsorbedHook = func(wrote bool) { r.absorbed <- devSpecAbsorbed{wrote, r.enqueued.Load()} }
		postEnqueuedHook = func(string) { r.enqueued.Add(1) }
		_, configPath, err := resolveConfig(config{}, proj)
		if err != nil {
			t.Fatalf("resolveConfig: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		t.Cleanup(func() {
			cancel()
			// A failed row must not leak a blocked build into later tests.
			_ = exec.Command("pkill", "-f", filepath.Join(proj, "build.sh")).Run()
			// Nor a warm-up still generating into the project this row's
			// TempDir cleanup is about to remove.
			<-r.exited
			r.mu.Lock()
			started := false
			select {
			case <-r.warmupStarted:
				started = true
			default:
				r.abandoned = true
			}
			r.mu.Unlock()
			if started {
				r.releaseWarmup()
				<-r.warmupDone
			}
			warmupHook, warmupDoneHook, warmupWaitHook, warmupAbsorbedHook, postEnqueuedHook = nil, nil, nil, nil, nil
		})
		lockedWrite := func(buf *bytes.Buffer) writerFunc {
			return func(p []byte) (int, error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				return buf.Write(p)
			}
		}
		go func() {
			defer close(r.exited)
			r.done <- runDevContext(ctx, []string{"--web", frontDoor}, lockedWrite(&r.stdout), lockedWrite(&r.stderr), config{}, devTomlFor(configPath), proj)
		}()
		return r
	}
	return fixture, warm, start
}

// TestDevSpeculativeBuild pins gsx dev's startup build: the configured build
// starts right after the watch session is armed, concurrently with the initial
// generate, and its result is used only when that generate wrote and removed
// nothing. Each row runs gsx dev in-process against its own fixture, with a
// fake front door that records every posted event and a build script that
// logs its invocations (see devSpecBuildSh).
//
// Serial (t.Setenv): gsx dev reads its ports and the hooks from the process
// environment.
func TestDevSpeculativeBuild(t *testing.T) {
	fixture, warm, start := devSpecSetup(t)
	worldUses := devSpecWorldUses

	// (a) Up-to-date tree: one build, and the server starts from it.
	t.Run("up_to_date", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		uses := worldUses()
		r := start(t, proj)
		r.waitFor(t, "the server to start", func() bool { return len(devSpecLines(r.started, "")) > 0 })
		// The background warm-up uses the world once startup is over.
		r.awaitWarmup(t, r.warmupStarted, "start")
		if n := r.warmupUses.Load() - uses; n != 0 {
			t.Fatalf("startup used the Module's world %d times, want 0 (all cache hits)", n)
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := devSpecLines(r.builds, ""); len(got) != 3 || len(devSpecLines(r.builds, "start")) != 1 || len(devSpecLines(r.builds, "done")) != 1 {
			t.Fatalf("builds = %q, want exactly one start/built/done", got)
		}
		if got := devSpecLines(r.started, ""); len(got) != 1 || got[0] != "go1 <b>gsx1</b>" {
			t.Fatalf("started = %q, want one server built from the tree", got)
		}
	})

	// (b) A .gsx edited after the cache was warmed: the initial generate (a
	// miss) writes, so the speculative build (waiting for the front door,
	// which starts only after the generate) is cancelled and exactly one
	// later build completes and is served.
	t.Run("startup_writes", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		writeFile(t, proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		uses := worldUses()
		r := start(t, proj)
		r.waitFor(t, "the server to start", func() bool { return len(devSpecLines(r.started, "")) > 0 })
		if worldUses() == uses {
			t.Fatal("the edited dir did not go through the Module (cache hit?)")
		}
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("cancelled build still running after startup:\n%s", p)
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		builds := devSpecLines(r.builds, "")
		if starts := devSpecLines(r.builds, "start"); len(starts) != 2 {
			t.Fatalf("builds = %q, want 2 starts (speculative + rebuild)", builds)
		}
		if len(devSpecLines(r.builds, "done")) != 1 || len(devSpecLines(r.builds, "overlap")) != 0 {
			t.Fatalf("builds = %q, want the speculative build cancelled and one non-overlapping rebuild done", builds)
		}
		if got := devSpecLines(r.started, ""); len(got) != 1 || got[0] != "go1 <b>gsx2</b>" {
			t.Fatalf("started = %q, want one server built from the regenerated .x.go", got)
		}
	})

	// (c) A codegen error at startup: no build is used, the server never
	// starts, and no build error replaces the codegen overlay.
	t.Run("codegen_error", func(t *testing.T) {
		proj := fixture(t, "")
		writeFile(t, proj, "app.gsx", "package main\n\ncomponent Stamp() {\n\t<b>{undefinedStamp}</b>\n}\n")
		// The speculative build blocks until cancelled.
		r := start(t, proj, "DEV_SPEC_HOLD_UNLESS=never-generated")
		r.waitFor(t, "the startup idle status", r.idleStatusPosted)
		// The speculative build was cancelled and reaped before startup went on.
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("speculative build still running after startup:\n%s", p)
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := r.buildErrorEvents(); len(got) != 0 {
			t.Fatalf("build error posted over a codegen error: %q", got)
		}
		if got := devSpecLines(r.builds, "built"); len(got) != 0 {
			t.Fatalf("a build ran to completion: %q", devSpecLines(r.builds, ""))
		}
		if got := devSpecLines(r.started, ""); len(got) != 0 {
			t.Fatalf("server started: %q", got)
		}
		if stdout, _ := r.output(); strings.Contains(stdout, "error build") {
			t.Fatalf("build failure printed:\n%s", stdout)
		}
	})

	// (c2) A codegen error whose poison output is already on disk: startup
	// fails and writes nothing, the speculative build is still discarded, no
	// build error is posted, and the server never starts.
	t.Run("codegen_error_no_writes", func(t *testing.T) {
		proj := fixture(t, "")
		writeFile(t, proj, "app.gsx", "package main\n\ncomponent Stamp() {\n\t<b>{undefinedStamp}</b>\n}\n")
		var out, errb bytes.Buffer
		if code := run([]string{"-C", proj, "-q", "generate"}, &out, &errb); code == 0 {
			t.Fatalf("generate of a codegen error exited 0: %s", out.String())
		}
		xgo := filepath.Join(proj, "app.x.go")
		before, err := statSnapshot([]string{xgo})
		if err != nil || !before[0].exists {
			t.Fatalf("no poison output to start from: %v", err)
		}
		r := start(t, proj, "DEV_SPEC_HOLD_UNLESS=never-generated")
		r.waitFor(t, "the startup idle status", r.idleStatusPosted)
		if after, _ := statSnapshot([]string{xgo}); after[0] != before[0] {
			t.Fatal("startup rewrote the poison output; this row needs a startup that writes nothing")
		}
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("speculative build still running after startup:\n%s", p)
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := r.buildErrorEvents(); len(got) != 0 {
			t.Fatalf("build error posted over a codegen error: %q", got)
		}
		if got := devSpecLines(r.started, ""); len(got) != 0 {
			t.Fatalf("server started: %q", got)
		}
	})

	// (h) A paired .x.go rewritten from outside (bytes the generate would
	// produce, so it writes nothing) while the speculative build runs: the
	// watcher does not see it, so the stat identities recorded at the build's
	// start do; the build is discarded and a second one is served.
	t.Run("external_output_rewrite", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		hooks := t.TempDir()
		release := filepath.Join(hooks, "release")
		writeFile(t, hooks, "hold", "")
		r := start(t, proj, "DEV_SPEC_HOLD_ONCE="+filepath.Join(hooks, "hold"), "DEV_SPEC_RELEASE="+release)
		r.waitFor(t, "the speculative build to compile", func() bool { return len(devSpecLines(r.builds, "built")) == 1 })
		xgo := filepath.Join(proj, "app.x.go")
		b, err := os.ReadFile(xgo)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(xgo, b, 0o644); err != nil {
			t.Fatal(err)
		}
		writeFile(t, hooks, "release", "")
		r.waitFor(t, "the server to start", func() bool { return len(devSpecLines(r.started, "")) > 0 })
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		builds := devSpecLines(r.builds, "")
		if len(devSpecLines(r.builds, "start")) != 2 || len(devSpecLines(r.builds, "done")) != 2 || len(devSpecLines(r.builds, "overlap")) != 0 {
			t.Fatalf("builds = %q, want the speculative build discarded and a second, non-overlapping build", builds)
		}
		if got := devSpecLines(r.started, ""); len(got) != 1 {
			t.Fatalf("started = %q, want one server, from the second build", got)
		}
	})

	// (d) The build fails on an up-to-date tree: the speculative build's
	// failure is reported once, with no second build.
	t.Run("build_fails", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		r := start(t, proj, "DEV_SPEC_FAIL=1")
		r.waitFor(t, "the startup idle status", r.idleStatusPosted)
		r.waitFor(t, "the build error event", func() bool { return len(r.buildErrorEvents()) > 0 })
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := r.buildErrorEvents(); len(got) != 1 || !strings.Contains(got[0], "spec-boom") {
			t.Fatalf("build error events = %q, want exactly one carrying the build output", got)
		}
		if got := devSpecLines(r.builds, "start"); len(got) != 1 {
			t.Fatalf("builds = %q, want exactly one", devSpecLines(r.builds, ""))
		}
		if stdout, _ := r.output(); strings.Count(stdout, "error build") != 1 {
			t.Fatalf("want the build failure printed once:\n%s", stdout)
		}
		if got := devSpecLines(r.started, ""); len(got) != 0 {
			t.Fatalf("server started: %q", got)
		}
	})

	// (e) A bad class merger: exit 1 with the signature error, and the
	// server's run command never starts.
	t.Run("bad_merger", func(t *testing.T) {
		proj := fixture(t, "class_merger = \"devspec/mrg.Merge\"\n\n")
		writeFile(t, filepath.Join(proj, "mrg"), "mrg.go", "package mrg\n\nfunc Merge(t []string) int { return 0 }\n")
		r := start(t, proj)
		var code int
		select {
		case code = <-r.done:
		case <-time.After(90 * time.Second):
			t.Fatal("gsx dev did not exit on a bad merger")
		}
		_, stderr := r.output()
		if code != 1 || !strings.Contains(stderr, "gsx dev: ") || !strings.Contains(stderr, "func([]string) string") {
			t.Fatalf("exit = %d stderr = %q, want 1 with the signature error", code, stderr)
		}
		if got := devSpecLines(r.started, ""); len(got) != 0 {
			t.Fatalf("server started: %q", got)
		}
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("speculative build outlived gsx dev:\n%s", p)
		}
	})

	// (f) A .go edit written after the speculative build compiled, before it
	// finished: the stale binary may be served, but the edit, observed since
	// arming, triggers a rebuild cycle that serves it.
	t.Run("go_edit_during_build", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		hooks := t.TempDir()
		holdOnce, release := filepath.Join(hooks, "hold"), filepath.Join(hooks, "release")
		writeFile(t, hooks, "hold", "")
		r := start(t, proj, "DEV_SPEC_HOLD_ONCE="+holdOnce, "DEV_SPEC_RELEASE="+release)
		r.waitFor(t, "the speculative build to compile", func() bool { return len(devSpecLines(r.builds, "built")) == 1 })
		writeFile(t, proj, "stamp.go", "package main\n\nconst goStamp = \"go2\"\n")
		writeFile(t, hooks, "release", "")
		r.waitFor(t, "a server with the edit", func() bool {
			got := devSpecLines(r.started, "")
			return len(got) > 0 && got[len(got)-1] == "go2 <b>gsx1</b>"
		})
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := devSpecLines(r.builds, "overlap"); len(got) != 0 {
			t.Fatalf("builds overlapped: %q", devSpecLines(r.builds, ""))
		}
	})

	// (g) Ctrl-C during the speculative build exits promptly, prints no build
	// failure, and leaves no build process behind.
	t.Run("ctrl_c_during_build", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		r := start(t, proj, "DEV_SPEC_HOLD_UNLESS=never-generated")
		r.waitFor(t, "the build to block", func() bool { return len(devSpecLines(r.builds, "stale")) == 1 })
		var pid int
		fmt.Sscanf(devSpecLines(r.builds, "start")[0], "start %d", &pid)
		begin := time.Now()
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if d := time.Since(begin); d > 5*time.Second {
			t.Fatalf("shutdown took %v", d)
		}
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("build left processes behind:\n%s", p)
		}
		if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
			t.Fatalf("build process group %d still has members (kill: %v)", pid, err)
		}
		if stdout, _ := r.output(); strings.Contains(stdout, "error build") {
			t.Fatalf("cancelled build's failure printed:\n%s", stdout)
		}
		if got := devSpecLines(r.started, ""); len(got) != 0 {
			t.Fatalf("server started: %q", got)
		}
	})
}

// TestDevWarmupIsSilent pins that the background warm-up posts nothing when it
// writes nothing: the loop finds nothing to cycle, and no overlay or reload is
// enqueued between the warm-up's start and the loop absorbing its results, so
// a startup codegen-error overlay survives it and the poison .x.go is left
// alone.
//
// Serial (t.Setenv), like TestDevSpeculativeBuild.
func TestDevWarmupIsSilent(t *testing.T) {
	fixture, warm, start := devSpecSetup(t)
	// silent runs r's held warm-up and asserts the loop absorbed it silently.
	silent := func(t *testing.T, r *devSpecRun) {
		t.Helper()
		r.awaitWarmup(t, r.warmupStarted, "start")
		// Startup enqueued all its posts on the loop before it started the
		// warm-up.
		before := r.enqueued.Load()
		r.releaseWarmup()
		got := r.awaitAbsorbed(t)
		if got.wrote {
			t.Fatal("the warm-up wrote on a tree startup restored")
		}
		if got.enqueued != before {
			t.Fatalf("%d overlay/reload posts enqueued during the warm-up, want 0", got.enqueued-before)
		}
	}

	t.Run("up_to_date", func(t *testing.T) {
		proj := fixture(t, "")
		warm(t, proj)
		r := start(t, proj, "DEV_SPEC_WARMUP_HOLD=1")
		silent(t, r)
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})

	t.Run("startup_codegen_error", func(t *testing.T) {
		proj := fixture(t, "")
		writeFile(t, filepath.Join(proj, "widgets"), "w.gsx", "package widgets\n\ncomponent W() {\n\t<i>w</i>\n}\n")
		writeFile(t, proj, "app.gsx", "package main\n\ncomponent Stamp() {\n\t<b>{undefinedStamp}</b>\n}\n")
		// Stores widgets; the failing dir is never stored.
		var out, errb bytes.Buffer
		if code := run([]string{"-C", proj, "-q", "generate"}, &out, &errb); code == 0 {
			t.Fatalf("generate of a codegen error exited 0: %s", out.String())
		}
		r := start(t, proj, "DEV_SPEC_WARMUP_HOLD=1")
		r.awaitWarmup(t, r.warmupStarted, "start")
		xgo := filepath.Join(proj, "app.x.go")
		before, err := statSnapshot([]string{xgo})
		if err != nil || !before[0].exists {
			t.Fatalf("no poison output after startup: %v", err)
		}
		silent(t, r)
		if after, _ := statSnapshot([]string{xgo}); after[0] != before[0] {
			t.Fatal("the warm-up rewrote the poison output")
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	})
}

// TestDevCtrlCDuringWarmup pins that shutdown never waits for the background
// warm-up, even with an edit cycle waiting on it.
//
// Serial (t.Setenv), like TestDevSpeculativeBuild.
func TestDevCtrlCDuringWarmup(t *testing.T) {
	fixture, warm, start := devSpecSetup(t)
	proj := fixture(t, "")
	warm(t, proj)
	r := start(t, proj, "DEV_SPEC_WARMUP_HOLD=1")
	r.awaitWarmup(t, r.warmupStarted, "start")
	// An edit whose cycle waits for the held warm-up.
	writeFile(t, proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
	select {
	case <-r.loopWaiting:
	case <-time.After(90 * time.Second):
		t.Fatal("the edit cycle never waited for the warm-up")
	}
	begin := time.Now()
	r.cancel()
	select {
	case code := <-r.done:
		if code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gsx dev did not exit within 2s of Ctrl-C during the warm-up")
	}
	t.Logf("exited %v after Ctrl-C", time.Since(begin))
	select {
	case <-r.warmupDone:
		t.Fatal("the warm-up finished while held")
	default:
	}
}

// TestDevEditsDuringBuild pins the edits-during-rebuild design: a loop
// build runs off the event loop, a newer change cancels it, and the browser
// is never reloaded onto output newer changes superseded. Each row runs gsx
// dev in-process against the dev-spec fixture; its build script holds a
// build whose app.x.go lacks DEV_SPEC_HOLD_UNLESS, standing in for a slow
// build, until gsx dev kills it.
//
// Serial (t.Setenv): gsx dev reads its ports and the hooks from the process
// environment.
func TestDevEditsDuringBuild(t *testing.T) {
	fixture, warm, start := devSpecSetup(t)
	// startServed starts gsx dev on a warmed fixture and waits until the
	// startup's server runs and its reload was pushed.
	startServed := func(t *testing.T, env ...string) *devSpecRun {
		proj := fixture(t, "")
		warm(t, proj)
		r := start(t, proj, env...)
		r.waitFor(t, "the startup server", func() bool { return len(devSpecLines(r.started, "")) == 1 })
		r.waitFor(t, "the startup reload", func() bool { return r.reloads() == 1 })
		r.waitFor(t, "the startup idle status", r.idleStatusPosted)
		return r
	}
	noOverlap := func(t *testing.T, r *devSpecRun) {
		t.Helper()
		if got := devSpecLines(r.builds, "overlap"); len(got) != 0 {
			t.Fatalf("two builds ran at once: %q", devSpecLines(r.builds, ""))
		}
	}

	// (a) An edit while a stale build runs cancels it: the stale build never
	// finishes, never reports, and the server and browser go straight to the
	// newer edit, with one reload.
	t.Run("edit_cancels_stale_build", func(t *testing.T) {
		r := startServed(t, "DEV_SPEC_HOLD_UNLESS=gsx[13]")
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		r.waitFor(t, "the gsx2 build to hold", func() bool { return len(devSpecLines(r.builds, "stale")) == 1 })
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx3"))
		r.waitFor(t, "the gsx3 server", func() bool { return len(devSpecLines(r.started, "")) == 2 })
		r.waitFor(t, "the gsx3 reload", func() bool { return r.reloads() == 2 })
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("the superseded build is still running:\n%s", p)
		}
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := devSpecLines(r.started, ""); got[1] != "go1 <b>gsx3</b>" {
			t.Fatalf("started = %q, want the startup server then gsx3", got)
		}
		if got := devSpecLines(r.builds, "done"); len(got) != 2 {
			t.Fatalf("builds = %q, want 2 done (startup, gsx3)", devSpecLines(r.builds, ""))
		}
		if got := r.buildErrorEvents(); len(got) != 0 {
			t.Fatalf("the cancelled build posted an error: %q", got)
		}
		if n := r.reloads(); n != 2 {
			t.Fatalf("reloads = %d, want 2 (startup, gsx3)", n)
		}
		if stdout, _ := r.output(); !strings.Contains(stdout, "build superseded by newer changes") {
			t.Fatalf("no superseded notice:\n%s", stdout)
		}
		noOverlap(t, r)
	})

	// (b) A build that a change cancels is still owed: a following cycle that
	// writes nothing (a .env edit) builds again, and the server ends on it.
	t.Run("cancelled_build_is_owed", func(t *testing.T) {
		hold := filepath.Join(t.TempDir(), "hold")
		release := filepath.Join(t.TempDir(), "release")
		r := startServed(t, "DEV_SPEC_HOLD_ONCE="+hold, "DEV_SPEC_RELEASE="+release)
		writeFile(t, filepath.Dir(hold), "hold", "")
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		r.waitFor(t, "the gsx2 build to hold", func() bool { return len(devSpecLines(r.builds, "built")) == 2 })
		writeFile(t, r.proj, ".env", "DEV_SPEC_UNUSED=1\n")
		r.waitFor(t, "the owed build", func() bool { return len(devSpecLines(r.builds, "done")) == 2 })
		r.waitFor(t, "the server on the owed build", func() bool {
			got := devSpecLines(r.started, "")
			return len(got) >= 3 && got[len(got)-1] == "go1 <b>gsx2</b>"
		})
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := devSpecLines(r.builds, "start"); len(got) != 3 {
			t.Fatalf("builds = %q, want 3 starts (startup, cancelled, owed)", devSpecLines(r.builds, ""))
		}
		noOverlap(t, r)
	})

	// (c) A build that exits while a newer edit's fire is pending: the
	// server restarts onto it, but the browser is not reloaded onto it; the
	// newer edit's cycle builds and reloads once. The debounce (read when the
	// loop starts) is widened to 2 s so the edit is read, and its fire still
	// pending, when the held build is released.
	t.Run("superseded_build_does_not_reload", func(t *testing.T) {
		devDebounce = 2 * time.Second
		t.Cleanup(func() { devDebounce = 120 * time.Millisecond })
		hold := filepath.Join(t.TempDir(), "hold")
		release := filepath.Join(t.TempDir(), "release")
		r := startServed(t, "DEV_SPEC_HOLD_ONCE="+hold, "DEV_SPEC_RELEASE="+release)
		writeFile(t, filepath.Dir(hold), "hold", "")
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		r.waitFor(t, "the gsx2 build to hold", func() bool { return len(devSpecLines(r.builds, "built")) == 2 })
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx3"))
		time.Sleep(300 * time.Millisecond) // the loop reads the edit; its fire is pending
		idle := r.idleStatuses()
		writeFile(t, filepath.Dir(release), "release", "")
		r.waitFor(t, "the server on the superseded gsx2 build", func() bool { return len(devSpecLines(r.started, "")) == 2 })
		r.waitFor(t, "the superseded build's cycle to finish", func() bool { return r.idleStatuses() > idle })
		if n := r.reloads(); n != 1 {
			t.Fatalf("reloads = %d after the superseded build, want 1 (startup only)", n)
		}
		r.waitFor(t, "the gsx3 server", func() bool { return len(devSpecLines(r.started, "")) == 3 })
		r.waitFor(t, "the gsx3 reload", func() bool { return r.reloads() == 2 })
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if got := devSpecLines(r.started, ""); got[1] != "go1 <b>gsx2</b>" || got[2] != "go1 <b>gsx3</b>" {
			t.Fatalf("started = %q, want startup, gsx2, gsx3", got)
		}
		if n := r.reloads(); n != 2 {
			t.Fatalf("reloads = %d, want 2 (startup, gsx3)", n)
		}
		noOverlap(t, r)
	})

	// (d) A broken .env save during a build cancels the build, reports the
	// error and changes nothing else, and the cancelled build is still redone:
	// the server ends on it. The process environment's GO_PORT, which beats
	// .env, is made invalid only for the .env fire; the build's own
	// environment is the server's, which the broken edit leaves alone.
	t.Run("broken_env_during_build_still_builds", func(t *testing.T) {
		hold := filepath.Join(t.TempDir(), "hold")
		release := filepath.Join(t.TempDir(), "release")
		r := startServed(t, "DEV_SPEC_HOLD_ONCE="+hold, "DEV_SPEC_RELEASE="+release)
		writeFile(t, filepath.Dir(hold), "hold", "")
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		r.waitFor(t, "the gsx2 build to hold", func() bool { return len(devSpecLines(r.builds, "built")) == 2 })
		t.Setenv("GO_PORT", "notaport")
		writeFile(t, r.proj, ".env", "DEV_SPEC_UNUSED=1\n")
		r.waitFor(t, "the cancelled build redone", func() bool { return len(devSpecLines(r.builds, "done")) == 2 })
		r.waitFor(t, "the server on the redone build", func() bool {
			got := devSpecLines(r.started, "")
			return len(got) == 2 && got[1] == "go1 <b>gsx2</b>"
		})
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if _, stderr := r.output(); !strings.Contains(stderr, "notaport") {
			t.Fatalf("the broken .env edit was not reported:\n%s", stderr)
		}
		noOverlap(t, r)
	})

	// (e) Ctrl-C while a loop build runs: gsx dev exits 0 and no build
	// process outlives it.
	t.Run("ctrl_c_during_build", func(t *testing.T) {
		r := startServed(t, "DEV_SPEC_HOLD_UNLESS=gsx1")
		writeFile(t, r.proj, "app.gsx", fmt.Sprintf(devSpecStampGsx, "gsx2"))
		r.waitFor(t, "the gsx2 build to hold", func() bool { return len(devSpecLines(r.builds, "stale")) == 1 })
		if code := r.stop(t); code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		if p := r.buildProcesses(); p != "" {
			t.Fatalf("a build outlived gsx dev:\n%s", p)
		}
		if got := r.buildErrorEvents(); len(got) != 0 {
			t.Fatalf("the cut-short build posted an error: %q", got)
		}
		noOverlap(t, r)
	})
}
