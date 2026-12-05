package codegen

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gsxhq/gsx/internal/diag"
)

// DirResult is the per-directory outcome of GenerateDirs.
type DirResult struct {
	Files map[string][]byte // keyed by .gsx path (same as Module.Generate)
	Diags []diag.Diagnostic
}

// GenerateOutcome is one dir's Generate result in GenerateAll, and the time
// its task took.
type GenerateOutcome struct {
	Files   map[string][]byte
	Diags   []diag.Diagnostic
	Err     error
	Elapsed time.Duration
}

// GenerateAll returns Generate's result for every dir, keyed by the spelling
// it was given, and the dirs in dependency order: every spelling, each
// distinct dir after the dirs it imports (DependencyOrder's answer). The dirs
// are planned and generated as tasks on the analysis pool, as Packages
// analyzes them, so each package is type-checked once and independent
// packages are generated side by side. Nothing cancels it.
func (m *Module) GenerateAll(dirs []string) (order []string, outcomes map[string]GenerateOutcome) {
	byDir := make(map[string]GenerateOutcome, len(dirs))
	var mu sync.Mutex
	set := func(dir string, outcome GenerateOutcome) {
		mu.Lock()
		byDir[dir] = outcome
		mu.Unlock()
	}
	var roots []string
	m.runWalk(context.Background(), dirs, walkWork{
		root: func(dir string, w *walk) {
			start := time.Now()
			files, diags, err := m.generateOn(dir, w)
			set(dir, GenerateOutcome{Files: files, Diags: diags, Err: err, Elapsed: time.Since(start)})
		},
		failed:  func(dir string, err error) { set(dir, GenerateOutcome{Err: err}) },
		planned: func(r []string) { roots = r },
	})
	spellings := make(map[string][]string, len(dirs))
	outcomes = make(map[string]GenerateOutcome, len(dirs))
	for _, dir := range dirs {
		clean := filepath.Clean(dir)
		spellings[clean] = append(spellings[clean], dir)
		outcomes[dir] = byDir[clean]
	}
	for _, root := range roots {
		order = append(order, spellings[root]...)
	}
	return order, outcomes
}

// GenerateDirs opens a fresh Module rooted at moduleRoot, applies any override
// bytes, and calls Module.Generate on each dir. opts carries the codegen knobs;
// GenerateDirs fills opts.ModuleRoot from moduleRoot and derives opts.ModulePath
// from go.mod only when the caller left it empty (callers that already know the
// module path pass it to skip the re-read). The dirs are generated on the
// analysis pool (GenerateAll). On a hard (non-diagnostic) error it returns the
// error of the earliest failing dir in dependency order, the dir a serial
// loop would have stopped at, whatever order the tasks ran in; otherwise each
// dir's result is in the returned map, keyed by the same dir strings passed in. override maps absolute .gsx paths
// to in-memory source bytes; pass nil when no overrides are needed.
func GenerateDirs(moduleRoot string, dirs []string, opts Options, override map[string][]byte) (map[string]DirResult, error) {
	opts.ModuleRoot = moduleRoot
	if opts.ModulePath == "" {
		modPath, err := readModulePath(moduleRoot)
		if err != nil {
			return nil, fmt.Errorf("codegen: GenerateDirs: %w", err)
		}
		opts.ModulePath = modPath
	}
	m, err := Open(opts)
	if err != nil {
		return nil, fmt.Errorf("codegen: GenerateDirs: open module: %w", err)
	}
	for path, src := range override {
		m.SetOverride(path, src)
	}
	// Validate the complete global + per-directory merger set only after every
	// in-memory source override is installed, using the Module's one authoritative
	// configured-declaration graph.
	if err := m.ValidateConfiguredMergers(); err != nil {
		return nil, fmt.Errorf("codegen: GenerateDirs: %w", err)
	}
	order, outcomes := m.GenerateAll(dirs)
	result := make(map[string]DirResult, len(dirs))
	for _, dir := range order {
		o := outcomes[dir]
		if o.Err != nil {
			return nil, fmt.Errorf("codegen: GenerateDirs: generate %s: %w", dir, o.Err)
		}
		result[dir] = DirResult{Files: o.Files, Diags: o.Diags}
	}
	return result, nil
}

// readModulePath reads the module path from the go.mod file at moduleRoot.
func readModulePath(moduleRoot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	return ModulePathFromGoMod(data), nil
}
