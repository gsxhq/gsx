package sourceview

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// GoOverlay is a temporary cmd/go overlay projection of a Manifest. Backing
// paths are transport-only and never participate in source/cache identity.
type GoOverlay struct {
	dir  string
	path string
}

func (overlay *GoOverlay) Path() string {
	if overlay == nil {
		return ""
	}
	return overlay.path
}

func (overlay *GoOverlay) Close() error {
	if overlay == nil || overlay.dir == "" {
		return nil
	}
	err := os.RemoveAll(overlay.dir)
	overlay.dir = ""
	overlay.path = ""
	return err
}

// MaterializeGoOverlay writes an overlay JSON file and private backing files
// for cmd/go. packages.Load consumes Manifest.Overlay directly instead.
func (manifest *Manifest) MaterializeGoOverlay() (*GoOverlay, error) {
	if err := manifest.CheckReadable(); err != nil {
		return nil, err
	}
	targets := make(map[string][]byte, len(manifest.overlay))
	for _, logical := range manifest.OverlayPaths() {
		rel, err := filepath.Rel(manifest.moduleRoot, logical)
		if err != nil || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("sourceview: Go overlay target %s is outside logical module root %s", logical, manifest.moduleRoot)
		}
		targets[filepath.Join(manifest.physicalRoot, rel)] = manifest.overlay[logical]
	}
	return materializeOverlay(targets)
}

// MaterializePackagesOverlay writes PackagesOverlay as a cmd/go overlay file,
// as go/packages writes Config.Overlay: both spellings of each target, for a
// go command run with PWD at the logical module root.
func (manifest *Manifest) MaterializePackagesOverlay() (*GoOverlay, error) {
	if err := manifest.CheckReadable(); err != nil {
		return nil, err
	}
	targets, err := manifest.PackagesOverlay()
	if err != nil {
		return nil, err
	}
	return materializeOverlay(targets)
}

// materializeOverlay writes targets (path -> bytes) as an overlay JSON file
// with one private backing file per target.
func materializeOverlay(targets map[string][]byte) (*GoOverlay, error) {
	dir, err := os.MkdirTemp("", "gsx-sourceview-overlay-")
	if err != nil {
		return nil, fmt.Errorf("sourceview: create Go overlay directory: %w", err)
	}
	fail := func(err error) (*GoOverlay, error) {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	paths := make([]string, 0, len(targets))
	for path := range targets {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	replacements := make(map[string]string, len(targets))
	for index, target := range paths {
		backing := filepath.Join(dir, fmt.Sprintf("%06d.go", index))
		if err := os.WriteFile(backing, targets[target], 0o600); err != nil {
			return fail(fmt.Errorf("sourceview: write Go overlay backing for %s: %w", target, err))
		}
		replacements[target] = backing
	}
	data, err := json.Marshal(struct {
		Replace map[string]string
	}{Replace: replacements})
	if err != nil {
		return fail(fmt.Errorf("sourceview: encode Go overlay: %w", err))
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fail(fmt.Errorf("sourceview: write Go overlay: %w", err))
	}
	return &GoOverlay{dir: dir, path: path}, nil
}
