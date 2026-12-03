package codegen

import (
	goast "go/ast"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/gsxhq/gsx/internal/sourceview"
	"golang.org/x/tools/go/packages"
)

// Main-module Go syntax is parsed per package, the first time a consumer asks
// for it (docs/superpowers/specs/2026-12-02-lazy-world-loading-design.md,
// 3.2), instead of for the whole module at load. A cold query then parses the
// files of the packages it reaches, not the module's.

// projectSyntax is one package's parsed compiled files: what the eager load
// produced per package before syntax became lazy.
type projectSyntax struct {
	// syntaxByFile holds the retained syntax of every compiled file that
	// parsed, keyed by logical path; manifest sentinels are left out.
	syntaxByFile map[string]retainedGoSource
	// metadataErrors are cmd/go's errors for the package followed by every
	// read or parse error, in cmd/go's compiled-file order: go/packages'
	// order for a source package.
	metadataErrors []packages.Error
	// invariantErrors name compiled files with no syntax when no error
	// explains the gap.
	invariantErrors []string
}

// projectSyntaxSource is the load-wide input every package's parse reads:
// the FileSet and hash recorder of the load, the overlay cmd/go was given,
// and the manifest whose bytes that load saw.
type projectSyntaxSource struct {
	fset          *token.FileSet
	hashes        *parsedSourceHashes
	overlay       map[string][]byte
	manifest      *sourceview.Manifest
	excludedFiles map[string]bool
	moduleRoot    string
	physicalRoot  string
	// firstParseBytes is the FileSet space the packages' first parses
	// took: the Module's growth budget (maybeRebuildFset) counts re-parses
	// since the load, and a first parse is part of the load, done late.
	firstParseBytes atomic.Int64
}

// projectSyntaxStore is one package's lazily filled syntax store. The first
// parsed() parses every compiled file into the load's FileSet with the mode,
// content resolution, error kinds and order, and hash recording of a
// go/packages source package; later calls return that result until a swap
// replaces an entry. A store is shared by every copy of its
// projectSourcePackage and dropped with the inventory (rebuildFset).
type projectSyntaxStore struct {
	source *projectSyntaxSource
	// filenames are the compiled files as cmd/go listed them (physical or
	// logical spelling), in its order: the parser's file names and the
	// order of parse errors.
	filenames []string
	// compiledGoFiles is projectSourcePackage.compiledGoFiles, which the
	// invariant check reads.
	compiledGoFiles []string
	listErrors      []packages.Error
	// outside holds, read at load, the compiled files outside the module
	// that the overlay does not supply: cmd/go's cgo outputs in the build
	// cache. The manifest holds no bytes for them and a cache trim may
	// remove them before the package is first parsed.
	outside map[string]loadRead

	mu     sync.Mutex
	done   bool
	result projectSyntax
	// pending holds, by logical path, the bytes an in-place swap recorded
	// for a file of a package not parsed yet: the parse reads them instead
	// of the load's.
	pending map[string][]byte
}

// parsed returns the package's syntax, parsing it on first use.
func (s *projectSyntaxStore) parsed() projectSyntax {
	if s == nil {
		return projectSyntax{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.done {
		s.result = s.parseLocked()
		s.done = true
		s.pending = nil
	}
	return s.result
}

// loadRead is one file's content, or the error reading it, at load.
type loadRead struct {
	content []byte
	err     error
}

// readOutside reads filenames' compiled files that lie outside the module
// and are not in the overlay (projectSyntaxStore.outside); nil when none do.
func (src *projectSyntaxSource) readOutside(filenames []string) map[string]loadRead {
	var out map[string]loadRead
	for _, filename := range filenames {
		if _, owned := logicalProjectPath(filepath.Clean(filename), src.moduleRoot, src.physicalRoot); owned {
			continue
		}
		if _, ok := src.overlay[filename]; ok {
			continue
		}
		if out == nil {
			out = map[string]loadRead{}
		}
		content, err := os.ReadFile(filename)
		out[filename] = loadRead{content: content, err: err}
	}
	return out
}

// parseLocked parses the compiled files concurrently into the load's
// FileSet. Content is a swap's pending bytes, else the overlay entry, else the
// load manifest's snapshot of the file, else the disk: the manifest holds the
// bytes of every authored Go file as the load saw them, so a file written
// after the load (a generated .x.go, an unrefreshed edit) cannot enter a
// package cmd/go described from other bytes. A file outside the module (a cgo
// output in the build cache) was read at load (outside). A module file the
// manifest does not hold readable (one that became unreadable) is read from
// disk, which reproduces go/packages' read error exactly.
func (s *projectSyntaxStore) parseLocked() projectSyntax {
	src := s.source
	type result struct {
		file *goast.File
		errs []packages.Error
	}
	results := make([]result, len(s.filenames))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), max(len(s.filenames), 1)) {
		wg.Go(func() {
			for i := range work {
				filename := s.filenames[i]
				goFilesParsed.Add(1)
				projectGoFilesParsed.Add(1)
				content, err := s.contentLocked(filename)
				if err != nil {
					results[i].errs = parseErrors(err)
					continue
				}
				// parser.ParseFile adds the file to the FileSet with its
				// source's length, which advances Base by that plus one.
				src.firstParseBytes.Add(int64(len(content)) + 1)
				file, err := src.hashes.parseFile(src.fset, filename, content)
				results[i].file = file
				if err != nil {
					results[i].errs = parseErrors(err)
				}
			}
		})
	}
	for i := range s.filenames {
		work <- i
	}
	close(work)
	wg.Wait()

	out := projectSyntax{
		syntaxByFile:   make(map[string]retainedGoSource, len(s.filenames)),
		metadataErrors: append([]packages.Error(nil), s.listErrors...),
	}
	for i, filename := range s.filenames {
		r := results[i]
		out.metadataErrors = append(out.metadataErrors, r.errs...)
		if r.file == nil {
			continue
		}
		// tokenName is the name the parser stamped on this file's
		// token.File: the path cmd/go listed, and the key the parse-time
		// hash was recorded under. It is retained so a later consumer can
		// prove a token.Pos still resolves to THIS file (an fset rebuild
		// reassigns position ranges; a retained AST left behind by one
		// would otherwise resolve into a different file's offsets).
		tokenName := filepath.Clean(filename)
		path := src.logicalPath(tokenName)
		if src.excludedFiles[path] {
			continue
		}
		retained := retainedGoSource{file: r.file, tokenName: tokenName}
		if sum, ok := src.hashes.lookup(tokenName); ok {
			retained.hash = sum
		}
		out.syntaxByFile[path] = retained
	}
	if len(out.metadataErrors) == 0 {
		for _, path := range s.compiledGoFiles {
			if out.syntaxByFile[path].file == nil {
				out.invariantErrors = append(out.invariantErrors, "loaded syntax is missing for "+path)
			}
		}
	}
	return out
}

// contentLocked resolves one compiled file's bytes (parseLocked). pending is
// read-only while the parse runs: s.mu is held. A swap's bytes come first:
// they supersede the load's, overlay entries (open buffers) included.
func (s *projectSyntaxStore) contentLocked(filename string) ([]byte, error) {
	src := s.source
	path := src.logicalPath(filepath.Clean(filename))
	if content, ok := s.pending[path]; ok {
		return content, nil
	}
	if content, ok := src.overlay[filename]; ok {
		return content, nil
	}
	if read, ok := s.outside[filename]; ok {
		return read.content, read.err
	}
	if src.manifest != nil {
		if snapshot, ok := src.manifest.FileSnapshot(path); ok {
			if content, present := snapshot.Source(); present {
				return content, nil
			}
		}
	}
	return os.ReadFile(filename)
}

func (src *projectSyntaxSource) logicalPath(filename string) string {
	if logical, ok := logicalProjectPath(filename, src.moduleRoot, src.physicalRoot); ok {
		return logical
	}
	return filename
}

// projectSyntaxSwap is one in-place edit refreshGoSyntaxLocked validated:
// the new syntax for a parsed package, or the new bytes for one not parsed.
type projectSyntaxSwap struct {
	path    string
	retain  retainedGoSource // parsed package: the replacement entry
	content []byte           // unparsed package: the bytes to parse later
}

// lock and unlock bracket a swap: refreshGoSyntaxLocked holds every store it
// edits from validation to apply, so no parse can run between the state it
// validated and the edit it installs. Stores are locked in dir order; a parse
// holds one store's lock and takes no other, so the order cannot deadlock.
func (s *projectSyntaxStore) lock()   { s.mu.Lock() }
func (s *projectSyntaxStore) unlock() { s.mu.Unlock() }

// stateLocked returns the syntax and whether the package has been parsed,
// without parsing it. Assumes s.mu.
func (s *projectSyntaxStore) stateLocked() (projectSyntax, bool) {
	return s.result, s.done
}

// applyLocked installs a validated swap. A parsed package gets a new map with
// the one entry replaced (readers holding the previous map keep it); an
// unparsed one records the bytes, which its parse reads and hashes. Assumes
// s.mu, held since the swap was validated.
func (s *projectSyntaxStore) applyLocked(swap projectSyntaxSwap) {
	if s.done {
		s.result.syntaxByFile = maps.Clone(s.result.syntaxByFile)
		s.result.syntaxByFile[swap.path] = swap.retain
		return
	}
	if s.pending == nil {
		s.pending = map[string][]byte{}
	}
	s.pending[swap.path] = swap.content
}

// firstParsed is the FileSet space first parses have taken; 0 without a load.
func (src *projectSyntaxSource) firstParsed() int {
	if src == nil {
		return 0
	}
	return int(src.firstParseBytes.Load())
}
