package lsp

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These are the deterministic transcript gates for criteria C7 and U1–U6
// (docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md, section 2).
// A fake analyzer blocks where the test says, and a fake clock replaces the
// server's schedule, so every assertion is about message order and counts,
// never about elapsed time.

// fakeClock is an injectable Server.schedule. Timers fire only when the test
// calls fire.
type fakeClock struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped bool
}

func (c *fakeClock) schedule(d time.Duration, f func()) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeTimer{d: d, f: f}
	c.timers = append(c.timers, timer)
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		timer.stopped = true
	}
}

// fire runs every armed, unstopped timer of duration d, once, and reports how
// many fired.
func (c *fakeClock) fire(d time.Duration) int {
	c.mu.Lock()
	var due []*fakeTimer
	for _, timer := range c.timers {
		if timer.d == d && !timer.stopped {
			timer.stopped = true
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.f()
	}
	return len(due)
}

// gateAnalyzer blocks WarmUp, Analyze and AnalyzeEphemeral on gates the test
// opens, and counts every call.
type gateAnalyzer struct {
	nilAnalyzer
	mu sync.Mutex

	warmGate chan struct{} // WarmUp blocks until closed; nil: no block
	warmErr  error
	warmIn   chan string // receives each WarmUp's path on entry

	ephGate chan struct{} // AnalyzeEphemeral blocks until closed; nil: no block
	ephIn   chan struct{} // signalled on each AnalyzeEphemeral entry

	warmCalls, analyzeCalls, ephCalls int
	analyzed                          []map[string][]byte
}

func (a *gateAnalyzer) WarmUp(path string) error {
	a.mu.Lock()
	a.warmCalls++
	gate, in := a.warmGate, a.warmIn
	err := a.warmErr
	a.mu.Unlock()
	if in != nil {
		in <- path
	}
	if gate != nil {
		<-gate
	}
	return err
}

func (a *gateAnalyzer) Analyze(_ string, override map[string][]byte) (*Package, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.analyzeCalls++
	a.analyzed = append(a.analyzed, override)
	return &Package{}, nil
}

func (a *gateAnalyzer) AnalyzeEphemeral(string, string, []byte) (*Package, error) {
	a.mu.Lock()
	a.ephCalls++
	gate, in := a.ephGate, a.ephIn
	a.mu.Unlock()
	if in != nil {
		in <- struct{}{}
	}
	if gate != nil {
		<-gate
	}
	return nil, nil
}

func (a *gateAnalyzer) RefreshDisk([]string) ([]string, error) { return nil, nil }

func (a *gateAnalyzer) counts() (warm, analyze, eph int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.warmCalls, a.analyzeCalls, a.ephCalls
}

type message map[string]json.RawMessage

func (m message) method() string {
	var method string
	_ = json.Unmarshal(m["method"], &method)
	return method
}

func (m message) id() string { return string(m["id"]) }

// isReply reports whether m answers the client request id.
func (m message) isReply(id string) bool { return m.method() == "" && m.id() == id }

func (m message) errorCode() int {
	var e struct {
		Code int `json:"code"`
	}
	_ = json.Unmarshal(m["error"], &e)
	return e.Code
}

// harness drives a running Server over pipes and records every message it
// sends.
type harness struct {
	t      *testing.T
	in     *io.PipeWriter
	msgs   chan message
	clock  *fakeClock
	srv    *Server
	runErr chan error
	log    []message
	root   string
}

// newHarness starts a server over a in a temporary module (go.mod at root)
// and initializes it. progress sets the client's window.workDoneProgress.
func newHarness(t *testing.T, a Analyzer, progress bool) *harness {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/m\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := NewServer(inR, outW, a)
	clock := &fakeClock{}
	srv.schedule = clock.schedule
	h := &harness{t: t, in: inW, msgs: make(chan message, 1024), clock: clock, srv: srv, runErr: make(chan error, 1), root: root}
	go func() {
		err := srv.Run()
		outW.Close()
		h.runErr <- err
	}()
	go func() {
		reader := newConn(outR, io.Discard)
		for {
			f, err := reader.read()
			if err != nil {
				close(h.msgs)
				return
			}
			raw, _ := json.Marshal(f)
			var m message
			_ = json.Unmarshal(raw, &m)
			h.msgs <- m
		}
	}()
	h.send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"rootUri":      pathToURI(root),
		"capabilities": map[string]any{"window": map[string]any{"workDoneProgress": progress}},
	}})
	h.await(func(m message) bool { return m.isReply("1") })
	return h
}

func (h *harness) send(v map[string]any) {
	h.t.Helper()
	v["jsonrpc"] = "2.0"
	if _, err := io.WriteString(h.in, jsonFrame(v)); err != nil {
		h.t.Fatal(err)
	}
}

// await reads messages until one satisfies pred and returns it. The timeout
// only stops a hung test; no assertion depends on it.
func (h *harness) await(pred func(message) bool) message {
	h.t.Helper()
	for {
		select {
		case m, ok := <-h.msgs:
			if !ok {
				h.t.Fatalf("server output closed; transcript: %v", h.methods())
			}
			h.log = append(h.log, m)
			if pred(m) {
				return m
			}
		case <-time.After(30 * time.Second):
			h.t.Fatalf("no matching message; transcript: %v", h.methods())
		}
	}
}

// reply returns the reply to request id, received earlier or next: requests
// run concurrently, so replies arrive in any order.
func (h *harness) reply(id string) message {
	h.t.Helper()
	for _, m := range h.log {
		if m.isReply(id) {
			return m
		}
	}
	return h.await(func(m message) bool { return m.isReply(id) })
}

// barrier waits until every earlier message's work has finished
// (gsx/stats settle).
func (h *harness) barrier(id int) StatsReport {
	h.t.Helper()
	h.send(map[string]any{"id": id, "method": statsMethod, "params": map[string]any{"settle": true}})
	var report StatsReport
	if err := json.Unmarshal(h.reply(jsonID(id))["result"], &report); err != nil {
		h.t.Fatal(err)
	}
	return report
}

// stats reads gsx/stats without waiting for in-flight work.
func (h *harness) stats(id int) StatsReport {
	h.t.Helper()
	h.send(map[string]any{"id": id, "method": statsMethod})
	var report StatsReport
	if err := json.Unmarshal(h.reply(jsonID(id))["result"], &report); err != nil {
		h.t.Fatal(err)
	}
	return report
}

func (h *harness) open(name, text string) string {
	h.t.Helper()
	uri := pathToURI(filepath.Join(h.root, name))
	h.send(map[string]any{"method": "textDocument/didOpen", "params": map[string]any{
		"textDocument": map[string]any{"uri": uri, "version": 1, "text": text}}})
	return uri
}

func (h *harness) request(id int, method, uri string) {
	h.t.Helper()
	h.send(map[string]any{"id": id, "method": method, "params": map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": map[string]any{"line": 0, "character": 0}}})
}

// shutdown exits the server, drains its output, and returns the complete
// transcript.
func (h *harness) shutdown() []message {
	h.t.Helper()
	h.send(map[string]any{"method": "exit"})
	h.in.Close()
	for m := range h.msgs {
		h.log = append(h.log, m)
	}
	if err := <-h.runErr; err != nil {
		h.t.Fatal(err)
	}
	return h.log
}

func (h *harness) methods() []string {
	var out []string
	for _, m := range h.log {
		if method := m.method(); method != "" {
			out = append(out, method)
		} else {
			out = append(out, "reply:"+m.id())
		}
	}
	return out
}

func jsonID(id int) string { b, _ := json.Marshal(id); return string(b) }

// progressKinds returns the $/progress kinds per token, in order.
func progressKinds(log []message) map[string][]string {
	kinds := map[string][]string{}
	for _, m := range log {
		if m.method() != "$/progress" {
			continue
		}
		var p struct {
			Token string `json:"token"`
			Value struct {
				Kind string `json:"kind"`
			} `json:"value"`
		}
		_ = json.Unmarshal(m["params"], &p)
		kinds[p.Token] = append(kinds[p.Token], p.Value.Kind)
	}
	return kinds
}

// answerProgressCreate replies to the server's window/workDoneProgress/create
// request and returns its token.
func (h *harness) answerProgressCreate() string {
	h.t.Helper()
	create := h.await(func(m message) bool { return m.method() == "window/workDoneProgress/create" })
	var p workDoneProgressCreateParams
	if err := json.Unmarshal(create["params"], &p); err != nil {
		h.t.Fatal(err)
	}
	h.in.Write([]byte(jsonFrame(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(create["id"]), "result": nil})))
	return p.Token
}

// TestWarmUpRunsOffTheDispatchLoopWithProgress is the U1/U2/C7 gate: a
// blocked module load starts in the background on the first open (U3), emits
// $/progress begin before any request waiting on it is answered, unrelated
// requests are answered meanwhile, and every begin gets an end.
func TestWarmUpRunsOffTheDispatchLoopWithProgress(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	h := newHarness(t, a, true)
	uri := h.open("page.gsx", "package page\n")
	if got := <-a.warmIn; got != filepath.Join(h.root, "page.gsx") {
		t.Fatalf("warm-up path = %s", got)
	}

	// A .gsx hover waits for the warm-up.
	h.request(10, "textDocument/hover", uri)
	// Requests that need nothing from the loading module are answered while
	// the load is blocked (C7, U2): documents outside it, and the server's own
	// stats. (workspace/symbol is module-wide, so it waits for the load.)
	elsewhere := pathToURI(filepath.Join(t.TempDir(), "elsewhere.gsx"))
	h.request(11, "textDocument/documentSymbol", elsewhere)
	h.reply("11")
	h.send(map[string]any{"id": 12, "method": "textDocument/formatting", "params": map[string]any{
		"textDocument": map[string]any{"uri": elsewhere}, "options": map[string]any{"tabSize": 4, "insertSpaces": false}}})
	h.reply("12")
	if report := h.stats(13); report.Server.WarmUpsInFlight != 1 {
		t.Fatalf("in flight = %+v, want the warm-up still running", report.Server)
	}

	// 500 ms of work: progress begins, before the waiting hover is answered.
	if n := h.clock.fire(progressDelay); n == 0 {
		t.Fatal("no progress timer armed for the warm-up")
	}
	token := h.answerProgressCreate()
	h.await(func(m message) bool { return m.method() == "$/progress" })

	close(a.warmGate)
	h.reply("10")
	h.barrier(14)
	log := h.shutdown()

	// One item at a time: the open's analysis waited for the load, so its own
	// progress could not start alongside the load's.
	creates := 0
	for _, m := range log {
		if m.method() == "window/workDoneProgress/create" {
			creates++
		}
	}
	if creates != 1 {
		t.Fatalf("progress items created = %d, want only the load's: %v", creates, h.methods())
	}
	kinds := progressKinds(log)
	if !slices.Equal(kinds[token], []string{"begin", "end"}) {
		t.Fatalf("progress for %s = %v, want begin then end; all: %v", token, kinds[token], kinds)
	}
	for tok, k := range kinds {
		if len(k) != 2 || k[0] != "begin" || k[1] != "end" {
			t.Fatalf("progress %s = %v, want exactly begin, end", tok, k)
		}
	}
	begin, hover := -1, -1
	for i, m := range log {
		if begin < 0 && m.method() == "$/progress" {
			begin = i
		}
		if m.isReply("10") {
			hover = i
		}
	}
	if begin < 0 || hover < begin {
		t.Fatalf("progress begin at %d, waiting hover answered at %d; want begin first: %v", begin, hover, h.methods())
	}
	if warm, _, _ := a.counts(); warm != 1 {
		t.Fatalf("WarmUp calls = %d, want 1", warm)
	}
}

// TestCancelledWaiterGetsRequestCancelledWhileWarmUpCompletes is the U5 gate:
// cancelling a request that waits on the warm-up answers it -32800 at once,
// and the shared warm-up keeps running to completion.
func TestCancelledWaiterGetsRequestCancelledWhileWarmUpCompletes(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	h := newHarness(t, a, true)
	uri := h.open("page.gsx", "package page\n")
	<-a.warmIn

	h.request(20, "textDocument/definition", uri)
	h.send(map[string]any{"method": "$/cancelRequest", "params": map[string]any{"id": 20}})
	if code := h.reply("20").errorCode(); code != codeRequestCancelled {
		t.Fatalf("cancelled request answered with code %d, want %d", code, codeRequestCancelled)
	}
	if report := h.stats(21); report.Server.WarmUpsInFlight != 1 || report.Server.CancelsHonored != 1 {
		t.Fatalf("after cancel: %+v, want the warm-up still running and one cancel honored", report.Server)
	}

	close(a.warmGate)
	report := h.barrier(22)
	if report.Server.WarmUpsInFlight != 0 || report.Server.RequestsInFlight != 0 {
		t.Fatalf("after release: %+v, want the warm-up finished", report.Server)
	}
	// The completed warm-up serves later requests without loading again.
	h.request(23, "textDocument/definition", uri)
	if m := h.reply("23"); m.errorCode() != 0 {
		t.Fatalf("definition after warm-up = %s", m["error"])
	}
	log := h.shutdown()
	replies := 0
	for _, m := range log {
		if m.isReply("20") {
			replies++
		}
	}
	if replies != 1 {
		t.Fatalf("cancelled request got %d replies, want exactly 1", replies)
	}
	if warm, _, _ := a.counts(); warm != 1 {
		t.Fatalf("WarmUp calls = %d, want 1", warm)
	}
}

// TestRequestsDuringWarmUpAnswerWithinBudget is the U4 gate: during the
// warm-up a .go request answers null and a .gsx completion an empty
// incomplete list once the 200 ms budget elapses; neither waits for the load.
func TestRequestsDuringWarmUpAnswerWithinBudget(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	h := newHarness(t, a, true)
	goURI := h.open("handler.go", "package page\n")
	<-a.warmIn
	gsxURI := h.open("page.gsx", "package page\n")

	h.request(30, "textDocument/definition", goURI)
	h.request(31, "textDocument/completion", gsxURI)
	h.request(32, "textDocument/hover", gsxURI) // .gsx: waits for the load
	h.stats(33)                                 // every request above is dispatched
	if n := h.clock.fire(warmUpAnswerBudget); n != 2 {
		t.Fatalf("budget timers fired = %d, want 2 (the .go request and the completion)", n)
	}
	if got := string(h.reply("30")["result"]); got != "null" {
		t.Fatalf(".go definition during warm-up = %s, want null", got)
	}
	var list CompletionList
	if err := json.Unmarshal(h.reply("31")["result"], &list); err != nil || !list.IsIncomplete || len(list.Items) != 0 {
		t.Fatalf("completion during warm-up = %+v (%v), want an empty incomplete list", list, err)
	}
	// Both answered while the load is still blocked.
	if warm, _, _ := a.counts(); warm != 1 {
		t.Fatalf("WarmUp calls = %d, want 1", warm)
	}
	close(a.warmGate)
	h.reply("32")
	h.shutdown()
}

// TestNoProgressWithoutCapability is the U1 fallback gate: a client without
// window.workDoneProgress gets no $/progress and no create request, only one
// logMessage when slow work starts and one when it ends.
func TestNoProgressWithoutCapability(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	h := newHarness(t, a, false)
	h.open("page.gsx", "package page\n")
	<-a.warmIn
	h.stats(40)
	h.clock.fire(progressDelay)
	h.await(func(m message) bool {
		return m.method() == "window/logMessage" && strings.Contains(string(m["params"]), "loading packages")
	})
	close(a.warmGate)
	h.barrier(41)
	log := h.shutdown()
	var started, ended int
	for _, m := range log {
		switch m.method() {
		case "$/progress", "window/workDoneProgress/create":
			t.Fatalf("progress sent without the client capability: %v", h.methods())
		case "window/logMessage":
			params := string(m["params"])
			if strings.Contains(params, "loading packages") {
				if strings.Contains(params, " done") {
					ended++
				} else {
					started++
				}
			}
		}
	}
	if started != 1 || ended != 1 {
		t.Fatalf("loading logMessages: %d started, %d ended; want one each", started, ended)
	}
}

// TestFailedLoadShowsOneMessageAndDoesNotRetry is the U6 gate: a failed load
// produces exactly one showMessage, later requests answer at once without
// touching the analyzer, edits do not reload, and a go.mod change retries.
func TestFailedLoadShowsOneMessageAndDoesNotRetry(t *testing.T) {
	a := &gateAnalyzer{warmErr: errors.New("go list failed")}
	h := newHarness(t, a, true)
	uri := h.open("page.gsx", "package page\n")
	h.barrier(50)

	h.request(51, "textDocument/hover", uri)
	if got := string(h.reply("51")["result"]); got != "null" {
		t.Fatalf("hover after failed load = %s, want null", got)
	}
	h.send(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": "package page\n// edited\n"}}}})
	h.stats(52)
	h.clock.fire(defaultDebounce)
	h.barrier(53)
	if warm, analyze, eph := a.counts(); warm != 1 || analyze != 0 || eph != 0 {
		t.Fatalf("after a failed load: WarmUp %d, Analyze %d, AnalyzeEphemeral %d; want 1, 0, 0", warm, analyze, eph)
	}

	h.send(map[string]any{"method": "workspace/didChangeWatchedFiles", "params": map[string]any{
		"changes": []map[string]any{{"uri": pathToURI(filepath.Join(h.root, "go.mod")), "type": 2}}}})
	h.barrier(54)
	log := h.shutdown()
	if warm, _, _ := a.counts(); warm != 2 {
		t.Fatalf("WarmUp calls after go.mod changed = %d, want a retry", warm)
	}
	shown, failures := 0, 0
	for _, m := range log {
		switch m.method() {
		case "window/showMessage":
			shown++
		case "textDocument/publishDiagnostics":
			if strings.Contains(string(m["params"]), "go list failed") {
				failures++
			}
		}
	}
	// One per failed load: the first, and the retry after go.mod changed.
	if shown != 2 {
		t.Fatalf("showMessage count = %d, want one per failed load (2): %v", shown, h.methods())
	}
	if failures == 0 {
		t.Fatal("the load failure was not published on the open .gsx document")
	}
}

// TestBusyAnalysisWaitsAndUnrelatedRequestsProceed pins decision 3 and the C7
// logical gate: a request whose analysis is busy waits for it instead of
// answering empty, and an unrelated request is answered meanwhile.
func TestBusyAnalysisWaitsAndUnrelatedRequestsProceed(t *testing.T) {
	a := &gateAnalyzer{ephGate: make(chan struct{}), ephIn: make(chan struct{}, 4)}
	h := newHarness(t, a, true)
	busy := h.open("page.gsx", "package page\ncomponent Page() { <div/> }\n")
	other := h.open("other/other.gsx", "package other\n")
	h.barrier(60)

	h.request(61, "textDocument/hover", busy)
	<-a.ephIn // the hover is inside the busy analysis
	h.request(62, "textDocument/documentSymbol", other)
	h.reply("62")
	h.request(63, "textDocument/formatting", other)
	h.reply("63")
	close(a.ephGate)
	h.reply("61")
	log := h.shutdown()
	hover, unrelated := -1, -1
	for i, m := range log {
		switch {
		case m.isReply("61"):
			hover = i
		case m.isReply("63"):
			unrelated = i
		}
	}
	if hover < unrelated {
		t.Fatalf("hover answered at %d before the unrelated request at %d: it did not wait", hover, unrelated)
	}
}

// TestEditSupersedesAnalysisWaitingToStart pins U5's "a didChange cancels
// in-flight analysis of that package": an analysis that has not started when
// an edit supersedes it never runs.
func TestEditSupersedesAnalysisWaitingToStart(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	h := newHarness(t, a, true)
	uri := h.open("page.gsx", "package page\n") // its analysis waits for the warm-up
	<-a.warmIn
	h.send(map[string]any{"method": "textDocument/didChange", "params": map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": 2},
		"contentChanges": []map[string]any{{"text": "package page\n// v2\n"}}}})
	h.stats(70)
	h.clock.fire(defaultDebounce)
	close(a.warmGate)
	h.barrier(71)
	log := h.shutdown()
	if _, analyze, _ := a.counts(); analyze != 1 {
		t.Fatalf("Analyze calls = %d, want 1: the superseded analysis must not run", analyze)
	}
	if got := string(a.analyzed[0][filepath.Join(h.root, "page.gsx")]); got != "package page\n// v2\n" {
		t.Fatalf("analyzed %q, want the edited buffer", got)
	}
	for _, m := range log {
		if m.method() == "textDocument/publishDiagnostics" && strings.Contains(string(m["params"]), `"version":1`) {
			t.Fatalf("published diagnostics for the superseded version: %s", m["params"])
		}
	}
}

func (a *gateAnalyzer) setWarm(gate chan struct{}, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.warmGate, a.warmErr = gate, err
}

// lastDiagnostics returns the params of the last publishDiagnostics for uri.
func lastDiagnostics(log []message, uri string) string {
	last := ""
	for _, m := range log {
		if m.method() == "textDocument/publishDiagnostics" && strings.Contains(string(m["params"]), uri) {
			last = string(m["params"])
		}
	}
	return last
}

// TestFailedLoadStaysPublished pins U6's "positioned errors become
// diagnostics": the open's own analysis, which waited for the failed load,
// must not overwrite the failure with empty diagnostics.
func TestFailedLoadStaysPublished(t *testing.T) {
	for range 20 {
		a := &gateAnalyzer{warmErr: errors.New("go list failed")}
		h := newHarness(t, a, true)
		uri := h.open("page.gsx", "package page\n")
		h.barrier(80)
		log := h.shutdown()
		if last := lastDiagnostics(log, uri); !strings.Contains(last, "go list failed") {
			t.Fatalf("last diagnostics after a failed load = %s, want the failure", last)
		}
	}
}

// TestRetriedLoadReanalyzesOpenDocuments pins U6 recovery: once a go.mod
// change lets the load succeed, the open documents are analyzed again and
// the failure is cleared — whether the change arrives after the failed load
// or while it is still running.
func TestRetriedLoadReanalyzesOpenDocuments(t *testing.T) {
	for _, whileRunning := range []bool{false, true} {
		a := &gateAnalyzer{warmErr: errors.New("go list failed"), warmIn: make(chan string, 4)}
		if whileRunning {
			a.warmGate = make(chan struct{})
		}
		h := newHarness(t, a, true)
		uri := h.open("page.gsx", "package page\n")
		<-a.warmIn
		goMod := map[string]any{"method": "workspace/didChangeWatchedFiles", "params": map[string]any{
			"changes": []map[string]any{{"uri": pathToURI(filepath.Join(h.root, "go.mod")), "type": 2}}}}
		if whileRunning {
			h.send(goMod) // the failing load is still running: it restarts when it ends
			h.stats(81)
			gate := a.warmGate
			a.setWarm(nil, nil)
			close(gate)
		} else {
			h.barrier(81)
			a.setWarm(nil, nil)
			h.send(goMod)
		}
		h.barrier(82)
		log := h.shutdown()
		warm, analyze, _ := a.counts()
		if warm != 2 || analyze == 0 {
			t.Fatalf("whileRunning=%v: WarmUp %d, Analyze %d; want the retry and a fresh analysis", whileRunning, warm, analyze)
		}
		if last := lastDiagnostics(log, uri); strings.Contains(last, "go list failed") {
			t.Fatalf("whileRunning=%v: failure still published after the retry succeeded: %s", whileRunning, last)
		}
	}
}

// TestExitDoesNotWaitForAWarmUp pins decision 10's consequence: a load
// cannot be cancelled and may never end, so at the exit deadline the server
// answers the requests waiting on it and returns without it.
func TestExitDoesNotWaitForAWarmUp(t *testing.T) {
	a := &gateAnalyzer{warmGate: make(chan struct{}), warmIn: make(chan string, 4)}
	defer close(a.warmGate)
	h := newHarness(t, a, true)
	uri := h.open("page.gsx", "package page\n")
	<-a.warmIn
	h.request(90, "textDocument/hover", uri)
	h.stats(91)
	done := make(chan []message)
	go func() { done <- h.shutdown() }()
	// Exit waits for the warm-up until its deadline; fire it once armed.
	for h.clock.fire(exitDrainLimit) == 0 {
		time.Sleep(time.Millisecond)
	}
	select {
	case log := <-done:
		for _, m := range log {
			if m.isReply("90") && m.errorCode() != codeRequestCancelled {
				t.Fatalf("waiting hover at exit = %s %s, want RequestCancelled", m["result"], m["error"])
			}
		}
	case <-time.After(30 * time.Second): // only stops a hung test
		t.Fatal("Run did not return on exit while a warm-up was blocked")
	}
}
