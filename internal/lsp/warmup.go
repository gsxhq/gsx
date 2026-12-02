package lsp

import (
	"path/filepath"
	"slices"
	"strings"
)

// WarmUpper is the optional Analyzer capability behind criteria U2 and U3:
// loading a module in the background on the first open in it, instead of
// inside the first request.
type WarmUpper interface {
	// WarmUp prepares what the first request from the buffer at path needs:
	// the module load and the analysis of path's package. A module that holds
	// no .gsx returns nil without loading anything. It blocks; the server
	// calls it on a worker goroutine, at most once per module at a time, and
	// never cancels it (decision 10). An error means the module cannot be
	// analyzed until its go.mod, go.work or gsx.toml changes (U6).
	WarmUp(path string) error
}

// warmUp is one module's background load. The worker goroutine sets err and
// then closes done; requests wait on done. The other fields belong to the
// Run goroutine.
type warmUp struct {
	root string
	path string // the buffer whose open started it
	done chan struct{}
	err  error

	finished bool
	failed   error // err once finished, until a metadata change retries
	stale    bool  // a metadata change arrived while it ran: restart when it ends
	retry    bool  // started by a metadata change: re-analyze the open documents when it succeeds
	work     *work
}

// warmUpFor returns the latest warm-up of path's module, or nil.
func (s *Server) warmUpFor(path string) *warmUp {
	root := workspaceModuleForPath(s.workspaceModules, path)
	if root == "" {
		return nil
	}
	return s.warm[root]
}

// runningWarmUpFor returns the warm-up of path's module while it runs.
func (s *Server) runningWarmUpFor(path string) *warmUp {
	if w := s.warmUpFor(path); w != nil && !w.finished {
		return w
	}
	return nil
}

// failedWarmUpFor returns the failed warm-up of path's module, or nil.
func (s *Server) failedWarmUpFor(path string) *warmUp {
	if w := s.warmUpFor(path); w != nil && w.failed != nil {
		return w
	}
	return nil
}

// maybeWarmUp starts the background load of path's module on the first open
// in it (U3). Run goroutine only.
func (s *Server) maybeWarmUp(path string) {
	if _, ok := s.analyzer.(WarmUpper); !ok {
		return
	}
	root := workspaceModuleForPath(s.workspaceModules, path)
	if root == "" || s.warm[root] != nil {
		return
	}
	s.startWarmUp(root, path)
}

func (s *Server) startWarmUp(root, path string) {
	warmer := s.analyzer.(WarmUpper)
	w := &warmUp{root: root, path: path, done: make(chan struct{})}
	s.warm[root] = w
	s.warmUpsInFlight++
	w.work = s.beginWork("loading packages", root, nil)
	go func() {
		w.err = warmer.WarmUp(path)
		close(w.done)
		s.post(func() error { return s.finishWarmUp(w) })
	}()
}

// finishWarmUp records a warm-up's outcome. A failure is reported once, with
// one showMessage, and published on the module's open .gsx documents; later
// requests in the module answer at once instead of retrying the load (U6).
func (s *Server) finishWarmUp(w *warmUp) error {
	s.warmUpsInFlight--
	w.finished = true
	failure := ""
	if w.err != nil {
		failure = w.err.Error()
	}
	if err := s.endWork(w.work, failure); err != nil {
		return err
	}
	if s.warm[w.root] != w {
		return nil
	}
	if w.stale {
		delete(s.warm, w.root)
		return s.restartWarmUp(w.root)
	}
	if w.err == nil {
		if w.retry {
			// Analyses skipped or failed while the module could not load
			// are owed now (U6).
			return s.analyzeDirsNow(s.openDirsUnder(w.root))
		}
		return nil
	}
	w.failed = w.err
	if err := s.notify("window/showMessage", messageParams{
		Type:    messageError,
		Message: "gsx: loading " + w.root + " failed: " + failure + " (gsx retries when go.mod, go.work or gsx.toml changes)",
	}); err != nil {
		return err
	}
	for _, dir := range s.openDirsUnder(w.root) {
		if err := s.publishLoadFailure(dir, w); err != nil {
			return err
		}
	}
	return nil
}

// resetWarmUps retries the loads that changed metadata can affect (U6): the
// module rooted at a changed go.mod, every module under a changed go.work,
// and every module containing or under a changed gsx.toml. A running warm-up
// cannot be cancelled; it restarts when it finishes. Run goroutine only.
func (s *Server) resetWarmUps(paths []string) error {
	var roots []string
	for root, w := range s.warm {
		for _, path := range paths {
			switch filepath.Base(path) {
			case "go.mod", "go.work", "gsx.toml":
			default:
				continue
			}
			dir := filepath.Dir(sourcePath(path))
			if pathWithin(dir, root) || pathWithin(root, dir) {
				if w.finished {
					roots = append(roots, root)
				} else {
					w.stale = true
				}
				break
			}
		}
	}
	slices.Sort(roots)
	for _, root := range roots {
		delete(s.warm, root)
		if err := s.restartWarmUp(root); err != nil {
			return err
		}
	}
	return nil
}

// restartWarmUp warms root again from one of its open buffers, if any.
func (s *Server) restartWarmUp(root string) error {
	paths := s.docs.paths()
	slices.Sort(paths)
	for _, path := range paths {
		if workspaceModuleForPath(s.workspaceModules, path) == root {
			s.startWarmUp(root, path)
			s.warm[root].retry = true
			return nil
		}
	}
	return nil
}

// openDirsUnder returns the sorted directories with open documents in root's
// module.
func (s *Server) openDirsUnder(root string) []string {
	var dirs []string
	for dir := range s.docs.byDirSnapshot() {
		if workspaceModuleForPath(s.workspaceModules, dir) == root {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// publishLoadFailure shows a failed module load on dir's open .gsx documents,
// in place of analysis that cannot run.
func (s *Server) publishLoadFailure(dir string, w *warmUp) error {
	delete(s.pkgs, dir)
	snap := s.docs.snapshotDir(dir)
	paths := make([]string, 0, len(snap))
	for path := range snap {
		if strings.HasSuffix(path, ".gsx") {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	for _, path := range paths {
		if err := s.publishDiags(pathToURI(path), snap, []Diagnostic{{
			Severity: 1,
			Source:   "gsx",
			Message:  "loading module " + w.root + " failed: " + w.err.Error(),
		}}); err != nil {
			return err
		}
	}
	return nil
}
