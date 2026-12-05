package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Request dispatch follows gopls' handler stack, CancelHandler(AsyncHandler(h))
// (docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md, section 5
// item 4): notifications are applied in arrival order on the Run goroutine,
// and requests start in arrival order — each captures a snapshot of server
// state there — and then run concurrently on their own goroutines.
//
// Unlike gopls' AsyncHandler, the number of running requests is bounded
// (maxInFlightRequests); a request arriving past the bound waits in a FIFO
// queue on the Run goroutine, which never blocks on it.

// maxInFlightRequests bounds request goroutines. Analysis inside one Module is
// serialized by its own lock, so a running request is mostly waiting; the
// bound exists so a misbehaving client cannot grow goroutines without limit,
// and it is far above the handful of requests an editor keeps outstanding.
const maxInFlightRequests = 32

// warmUpAnswerBudget is how long a budgeted request waits for its module's
// warm-up before answering (criterion U4): a .go buffer answers null, a .gsx
// completion an empty incomplete list. gopls owns the primary answer for .go,
// and editors that wait on every attached server must not hang on gsx.
const warmUpAnswerBudget = 200 * time.Millisecond

// codeRequestCancelled is LSP's RequestCancelled error code.
const codeRequestCancelled = -32800

// asyncRequestMethods are the requests that run on their own goroutine
// against a snapshot. Everything else (initialize, shutdown, gsx/stats) is
// answered on the Run goroutine.
var asyncRequestMethods = map[string]bool{
	"textDocument/definition":     true,
	"textDocument/references":     true,
	"textDocument/prepareRename":  true,
	"textDocument/rename":         true,
	"textDocument/hover":          true,
	"textDocument/completion":     true,
	"completionItem/resolve":      true,
	"textDocument/formatting":     true,
	"textDocument/codeAction":     true,
	"textDocument/documentSymbol": true,
	"workspace/symbol":            true,
}

// moduleRequestMethods are the requests whose answer needs their module's
// analysis. They wait for the module's warm-up (U4) and answer at once when
// the warm-up failed (U6). Formatting, document symbols and completion
// resolution read only buffers and retained packages; they never load.
var moduleRequestMethods = map[string]bool{
	"textDocument/definition":    true,
	"textDocument/references":    true,
	"textDocument/prepareRename": true,
	"textDocument/rename":        true,
	"textDocument/hover":         true,
	"textDocument/completion":    true,
	"textDocument/codeAction":    true,
}

// request is one client request from dispatch to reply.
//
// The Run goroutine sets every field except err before the request's
// goroutine starts; the goroutine then reads them, writes err, and hands the
// request back to Run (finishRequest), which reads err. replied is the only
// field both sides touch concurrently.
type request struct {
	f      frame
	key    string // canonical JSON id
	ctx    context.Context
	cancel context.CancelFunc
	snap   *snapshot
	conn   *conn
	path   string     // the textDocument path, "" when the request names none
	future *pkgFuture // in-flight analysis of path's package at dispatch
	// warms are the warm-ups running at dispatch that the request needs:
	// its path's module, or every module for workspace/symbol.
	warms  []*warmUp
	failed error // path's module warm-up failed (U6); answered at once

	releaseOnce sync.Once // releases future's waiter count exactly once
	// dispatched is when the request got its goroutine; queue wait (C7) is
	// measured from the frame's arrival to here.
	dispatched time.Time
	err        error // a write failure; fatal to the server

	replied atomic.Bool

	// progress posts a walk's progress to the request's work; set at
	// dispatch, called from the request's goroutine.
	progress Progress

	// Run-goroutine state.
	queued    bool
	cancelled bool
	work      *work
}

// reply sends the request's one response. Whichever of the handler and a
// cancellation replies first wins; the other is dropped.
func (r *request) reply(result any) error {
	if !r.replied.CompareAndSwap(false, true) {
		return nil
	}
	return r.conn.writeMessage(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", r.f.ID, result})
}

// releaseFuture stops counting r as waiting on its analysis, so a superseded
// analysis that nobody waits for any longer can still be skipped.
func (r *request) releaseFuture() {
	if r.future != nil {
		r.releaseOnce.Do(func() { r.future.waiters.Add(-1) })
	}
}

func (r *request) replyError(code int, msg string) error {
	if !r.replied.CompareAndSwap(false, true) {
		return nil
	}
	return writeError(r.conn, r.f.ID, code, msg)
}

// pkgFuture is one launched diagnostics analysis. A request that starts while
// its document's package is being analyzed waits for this result rather than
// answering from a package that is not there yet (decision 3).
type pkgFuture struct {
	dir  string
	gen  int
	done chan struct{} // closed once pkg and err are set
	// superseded is set when a newer edit invalidates the analysis. A
	// superseded analysis that has not started yet, and that no request
	// waits for, is skipped (U5: a didChange cancels in-flight analysis of
	// that package). A request that started before the edit still needs the
	// analysis of what it saw.
	superseded atomic.Bool
	waiters    atomic.Int32
	pkg        *Package
	err        error
	// work is the analysis' progress item. Run goroutine only: it starts
	// when the analysis does, after any warm-up it waited for, so a cold load
	// shows one item at a time.
	work *work
}

// snapshot is the view of server state one request runs against: what the
// Run goroutine held when the request started, after every earlier
// notification and before any later one. Request handlers are methods on
// snapshot, so they cannot reach the Run goroutine's mutable state.
//
// The analyzer is shared and mutable: an analyzer call made by a request sees
// every buffer transition applied before the call, including ones that
// arrived after the request started.
type snapshot struct {
	req      *request
	conn     *conn
	analyzer Analyzer
	enc      encoding

	snippetSupport            bool
	labelDetailsSupport       bool
	renamePrepareSupport      bool
	watchDynamicRegistration  bool
	watchRegistrationActive   bool
	renameDynamicRegistration bool
	renameRegistrationActive  bool
	diskViewValid             bool
	workspaceViewValid        bool

	docs                  *docStore           // frozen copy of the open documents
	pkgs                  map[string]*Package // copy of the retained packages
	workspaceModules      []string
	workspaceModuleOwners map[string]string
	workspaceModulePaths  map[string]string

	depDocs  *depDocCache
	indexes  *moduleIndexes
	indexGen indexStamp // what the snapshot saw of indexes' generations

	// failedModules are the workspace modules whose load failed (U6):
	// module-wide requests skip them instead of retrying the load.
	failedModules map[string]bool

	// params are the rename families this request loaded (loadComponentParams).
	params []ComponentParamRenameFact
}

// reply and replyError answer the snapshot's request: a snapshot taken for a
// request answers exactly that request, whatever id is passed. A snapshot
// taken outside dispatch (tests, benchmarks) answers id.
func (s *snapshot) reply(id json.RawMessage, result any) error {
	if s.req == nil {
		return writeResult(s.conn, id, result)
	}
	return s.req.reply(result)
}

func (s *snapshot) replyError(id json.RawMessage, code int, msg string) error {
	if s.req == nil {
		return writeError(s.conn, id, code, msg)
	}
	return s.req.replyError(code, msg)
}

// handle runs one request handler.
func (s *snapshot) handle(f frame) error {
	switch f.Method {
	case "textDocument/definition":
		return s.handleDefinition(f)
	case "textDocument/references":
		return s.handleReferences(f)
	case "textDocument/prepareRename":
		return s.handlePrepareRename(f)
	case "textDocument/rename":
		return s.handleRename(f)
	case "textDocument/hover":
		return s.handleHover(f)
	case "textDocument/completion":
		return s.handleCompletion(f)
	case "completionItem/resolve":
		return s.handleCompletionResolve(f)
	case "textDocument/formatting":
		return s.handleFormatting(f)
	case "textDocument/codeAction":
		return s.handleCodeAction(f)
	case "textDocument/documentSymbol":
		return s.handleDocumentSymbol(f)
	case "workspace/symbol":
		return s.handleWorkspaceSymbol(f)
	}
	return s.replyError(f.ID, -32601, "method not found: "+f.Method)
}

// moduleIndexes holds the lazily built module-wide indexes that requests
// share: rename's component parameter families and workspace symbols. The
// Run goroutine invalidates them on mutations. Every entry is stamped with the
// generations it was built at (indexStamp): a request stores only if nothing
// it depends on was invalidated since its snapshot was taken, and reads only
// an entry built at the generations its snapshot saw. So no request caches a
// result of superseded state, and none answers from state newer than its
// snapshot (one that started before an edit never reads what a request after
// the edit built).
type moduleIndexes struct {
	mu sync.Mutex

	params       []ComponentParamRenameFact // complete GSX parameter families (rename)
	paramsValid  bool
	paramsCursor string // "path#offset" of the rename cursor the families answer
	paramsGen    uint64 // advanced whenever the families are dropped

	syms     map[string]moduleSymbolCache // normalized module root → workspace-symbol index
	symGen   map[string]uint64            // module → advanced whenever its index is dropped
	symEpoch uint64                       // advanced whenever every index is dropped or the module set changes
}

// indexStamp is what a snapshot saw of moduleIndexes' generations.
type indexStamp struct {
	params   uint64
	symEpoch uint64
	symGen   map[string]uint64
}

func newModuleIndexes() *moduleIndexes {
	return &moduleIndexes{syms: map[string]moduleSymbolCache{}, symGen: map[string]uint64{}}
}

func (x *moduleIndexes) stamp() indexStamp {
	x.mu.Lock()
	defer x.mu.Unlock()
	return indexStamp{params: x.paramsGen, symEpoch: x.symEpoch, symGen: maps.Clone(x.symGen)}
}

func (x *moduleIndexes) dropParamsLocked() {
	x.params = nil
	x.paramsValid = false
	x.paramsCursor = ""
	x.paramsGen++
}

// invalidateAll drops every index.
func (x *moduleIndexes) invalidateAll() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dropParamsLocked()
	clear(x.syms)
	x.symEpoch++
}

// invalidateModule drops rename's families and module's symbol index; other
// modules' symbol indexes stay warm. module may be "".
func (x *moduleIndexes) invalidateModule(module string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dropParamsLocked()
	if module != "" {
		delete(x.syms, module)
		x.symGen[module]++
	}
}

// replaceModules keeps the symbol indexes keep selects across a change of the
// workspace's module set and drops everything else.
func (x *moduleIndexes) replaceModules(keep func(module string) bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dropParamsLocked()
	x.symEpoch++
	for module, cached := range x.syms {
		if !keep(module) {
			delete(x.syms, module)
			continue
		}
		// Unchanged by the new module set: valid in the new view too.
		if cached.epoch == x.symEpoch-1 {
			cached.epoch = x.symEpoch
			x.syms[module] = cached
		} else {
			delete(x.syms, module)
		}
	}
}

// cachedParams returns the cached families when they answer cursor and were
// built at the generation the reader's snapshot saw.
func (x *moduleIndexes) cachedParams(seen indexStamp, cursor string) ([]ComponentParamRenameFact, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.paramsValid && x.paramsCursor == cursor && x.paramsGen == seen.params {
		return x.params, true
	}
	return nil, false
}

// storeParams caches families built against a snapshot stamped seen.
func (x *moduleIndexes) storeParams(seen indexStamp, cursor string, facts []ComponentParamRenameFact) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.paramsGen != seen.params {
		return
	}
	x.params = facts
	x.paramsValid = true
	x.paramsCursor = cursor
}

// cachedSymbols returns module's symbols when they were built at the
// generations the reader's snapshot saw.
func (x *moduleIndexes) cachedSymbols(seen indexStamp, module string) (moduleSymbolCache, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	cached, ok := x.syms[module]
	if !ok || cached.epoch != seen.symEpoch || cached.gen != seen.symGen[module] {
		return moduleSymbolCache{}, false
	}
	return cached, true
}

// storeSymbols caches module's symbols built against a snapshot stamped seen.
func (x *moduleIndexes) storeSymbols(seen indexStamp, module string, cached moduleSymbolCache) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.symEpoch != seen.symEpoch || x.symGen[module] != seen.symGen[module] {
		return
	}
	cached.epoch, cached.gen = seen.symEpoch, seen.symGen[module]
	x.syms[module] = cached
}

// ctx is the request's context, done once the request is cancelled; a
// snapshot built without a request (tests) is never cancelled.
func (s *snapshot) ctx() context.Context {
	if s.req == nil {
		return context.Background()
	}
	return s.req.ctx
}

// progress reports a module-wide walk's progress to the request's work, or
// nowhere for a snapshot built without a request.
func (s *snapshot) progress() Progress {
	if s.req == nil {
		return nil
	}
	return s.req.progress
}

// newSnapshot captures the state a request runs against. Run goroutine only.
func (s *Server) newSnapshot(r *request) *snapshot {
	return &snapshot{
		req:                       r,
		conn:                      s.conn,
		analyzer:                  s.analyzer,
		enc:                       s.enc,
		snippetSupport:            s.snippetSupport,
		labelDetailsSupport:       s.labelDetailsSupport,
		renamePrepareSupport:      s.renamePrepareSupport,
		watchDynamicRegistration:  s.watchDynamicRegistration,
		watchRegistrationActive:   s.watchRegistrationActive,
		renameDynamicRegistration: s.renameDynamicRegistration,
		renameRegistrationActive:  s.renameRegistrationActive,
		diskViewValid:             s.diskViewValid,
		workspaceViewValid:        s.workspaceViewValid,
		docs:                      s.docs.clone(),
		pkgs:                      maps.Clone(s.pkgs),
		// The workspace slices and maps are replaced wholesale, never
		// mutated in place (applyPreparedWorkspace), so sharing them is a
		// snapshot.
		workspaceModules:      s.workspaceModules,
		workspaceModuleOwners: s.workspaceModuleOwners,
		workspaceModulePaths:  s.workspaceModulePaths,
		depDocs:               s.depDocs,
		indexes:               s.indexes,
		indexGen:              s.indexes.stamp(),
		failedModules:         map[string]bool{},
	}
}

// requestKey canonicalizes a JSON-RPC id so `$/cancelRequest` finds the
// request whatever whitespace the client used.
func requestKey(id json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, id); err != nil {
		return string(id)
	}
	return buf.String()
}

// requestDocumentPath returns the local path of a request's
// params.textDocument.uri, or "" when there is none.
func requestDocumentPath(params json.RawMessage) string {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	if len(params) == 0 || json.Unmarshal(params, &p) != nil || p.TextDocument.URI == "" {
		return ""
	}
	path, err := localFileURIPath(p.TextDocument.URI)
	if err != nil {
		return ""
	}
	return path
}

// startRequest dispatches a request: it captures the request's snapshot and
// what it must wait for, then runs it or queues it. Run goroutine only.
func (s *Server) startRequest(f frame) error {
	r := &request{f: f, key: requestKey(f.ID), conn: s.conn}
	if _, dup := s.inflight[r.key]; dup {
		return writeError(s.conn, f.ID, -32600, "duplicate request id "+r.key)
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.progress = func(done, planned int) {
		s.post(func() error { return s.reportWork(r.work, done, planned) })
	}
	r.path = requestDocumentPath(f.Params)
	if r.path != "" {
		dir := filepath.Dir(r.path)
		if future := s.pending[dir]; future != nil && future.gen == s.gen[dir] {
			future.waiters.Add(1)
			r.future = future
		}
		if moduleRequestMethods[f.Method] {
			if w := s.warmUpFor(r.path); w != nil {
				switch {
				case w.failed != nil:
					r.failed = w.failed
				case !w.finished:
					r.warms = []*warmUp{w}
				}
			}
		}
	}
	r.snap = s.newSnapshot(r)
	if f.Method == "workspace/symbol" {
		// Module-wide: wait for every running load, skip every failed one.
		for _, root := range slices.Sorted(maps.Keys(s.warm)) {
			switch w := s.warm[root]; {
			case w.failed != nil:
				r.snap.failedModules[root] = true
			case !w.finished:
				r.warms = append(r.warms, w)
			}
		}
	}
	s.inflight[r.key] = r
	if s.running >= maxInFlightRequests {
		r.queued = true
		s.queued = append(s.queued, r)
		return nil
	}
	s.runRequest(r)
	return nil
}

// runRequest gives a dispatched request its goroutine. Run goroutine only.
func (s *Server) runRequest(r *request) {
	r.queued = false
	r.dispatched = time.Now()
	s.running++
	go s.serveRequest(r)
}

// serveRequest is a request's goroutine: wait for what the request depends
// on, cancellably, then run its handler against the snapshot.
func (s *Server) serveRequest(r *request) {
	defer s.post(func() error { return s.finishRequest(r) })
	if r.failed != nil {
		r.err = r.reply(nil)
		return
	}
	if len(r.warms) != 0 && !s.awaitWarmUps(r) {
		r.releaseFuture()
		return
	}
	if r.future != nil {
		select {
		case <-r.future.done:
			r.releaseFuture()
			if r.future.err == nil && r.future.pkg != nil {
				r.snap.pkgs[r.future.dir] = r.future.pkg
			}
		case <-r.ctx.Done():
			r.releaseFuture()
			return
		}
	}
	if r.ctx.Err() != nil {
		return
	}
	// Waiting on a warm-up or analysis shows that work's own progress; the
	// request's progress starts only once its handler runs.
	s.post(func() error {
		if !r.replied.Load() && !r.cancelled {
			r.work = s.beginWork(workTitle(r.f.Method), "", r)
		}
		return nil
	})
	r.err = r.snap.handle(r.f)
}

// awaitWarmUps waits for the warm-ups the request needs (U4). A .go buffer,
// and completion anywhere, wait at most warmUpAnswerBudget and then answer
// null or an empty incomplete list. Everything else waits. Every wait ends at
// once when the request is cancelled (U5), and when the server abandons
// warm-ups at the exit deadline (abandonC). A failed load answers a
// document request null; a module-wide request skips the module. It reports
// whether the handler should run.
func (s *Server) awaitWarmUps(r *request) bool {
	var expired chan struct{}
	if strings.HasSuffix(r.path, ".go") || r.f.Method == "textDocument/completion" {
		expired = make(chan struct{})
		var once sync.Once
		stop := s.schedule(warmUpAnswerBudget, func() { once.Do(func() { close(expired) }) })
		defer stop()
	}
	for _, w := range r.warms {
		select {
		case <-w.done:
			if w.err == nil {
				continue
			}
			if r.path == "" {
				r.snap.failedModules[w.root] = true
				continue
			}
			r.err = r.reply(nil)
			return false
		case <-expired:
			if r.f.Method == "textDocument/completion" {
				r.err = r.reply(CompletionList{IsIncomplete: true, Items: []CompletionItem{}})
			} else {
				r.err = r.reply(nil)
			}
			return false
		case <-r.ctx.Done():
			return false
		case <-s.abandonC:
			r.err = r.replyError(codeRequestCancelled, "server is exiting")
			return false
		}
	}
	return true
}

// finishRequest retires a request whose goroutine has returned and starts
// queued requests in its place. Run goroutine only.
func (s *Server) finishRequest(r *request) error {
	s.running--
	r.cancel()
	if s.inflight[r.key] == r {
		delete(s.inflight, r.key)
	}
	workErr := s.endWork(r.work, "")
	if !r.cancelled {
		s.observeRequest(r, time.Now())
	}
	if r.err != nil {
		return r.err
	}
	if workErr != nil {
		return workErr
	}
	for s.running < maxInFlightRequests && len(s.queued) > 0 {
		next := s.queued[0]
		s.queued = s.queued[1:]
		s.runRequest(next)
	}
	return nil
}

// handleCancelRequest honors `$/cancelRequest` (U5): the request is answered
// RequestCancelled at once, from here, whatever its goroutine is waiting on.
// Shared work it was waiting for (a warm-up, an analysis) keeps running.
func (s *Server) handleCancelRequest(f frame) error {
	var p struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(f.Params, &p); err != nil || len(p.ID) == 0 {
		return nil
	}
	r := s.inflight[requestKey(p.ID)]
	if r == nil {
		return nil
	}
	return s.cancelRequest(r)
}

// cancelRequest answers r RequestCancelled and releases its waits. Run
// goroutine only.
func (s *Server) cancelRequest(r *request) error {
	if r.cancelled {
		return nil
	}
	r.cancelled = true
	r.cancel()
	r.releaseFuture()
	if !r.replied.Load() {
		s.stats.cancelsHonored++
	}
	if r.queued {
		s.queued = slices.DeleteFunc(s.queued, func(q *request) bool { return q == r })
		delete(s.inflight, r.key)
	}
	if err := s.endWork(r.work, "cancelled"); err != nil {
		return err
	}
	return r.replyError(codeRequestCancelled, "request cancelled")
}

// post runs fn on the Run goroutine. Goroutines and timer callbacks use it to
// hand results back; it returns without running fn once Run has returned.
func (s *Server) post(fn func() error) {
	select {
	case s.loopC <- fn:
	case <-s.doneC:
	}
}

// idle reports whether no request, analysis or warm-up is in flight. A
// settling gsx/stats answers, and exit or end of input returns, when idle.
func (s *Server) idle() bool {
	return s.drained() && s.warmUpsInFlight == 0
}

// drained reports whether no request or analysis is in flight.
func (s *Server) drained() bool {
	return s.running == 0 && len(s.queued) == 0 && s.analysesInFlight == 0
}

// exitDrainLimit bounds how long exit waits for warm-ups. A load cannot be
// cancelled (decision 10) and a hung go list may never end, so past this
// deadline exit stops waiting: abandonC answers the requests waiting on a
// warm-up RequestCancelled, releases the analyses chained after one, and Run
// returns once those have drained.
const exitDrainLimit = 10 * time.Second

// abandonWarmUps is the exit deadline firing. Run goroutine only.
func (s *Server) abandonWarmUps() {
	if !s.abandoned {
		s.abandoned = true
		close(s.abandonC)
	}
}

func writeResult(c *conn, id json.RawMessage, result any) error {
	return c.writeMessage(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
}

func writeError(c *conn, id json.RawMessage, code int, msg string) error {
	type rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	return c.writeMessage(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{"2.0", id, rpcError{code, msg}})
}

func writeNotification(c *conn, method string, params any) error {
	return c.writeMessage(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{"2.0", method, params})
}
