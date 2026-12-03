// Command gsx-lspbench generates synthetic gsx modules and benchmarks the gsx
// language server against them, or against an external module, as a real
// subprocess. See docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md
// section 3 and `make bench-lsp`.
//
//	gsx-lspbench gen -preset M -out DIR [-third-party-modules N -third-party-packages K]
//	gsx-lspbench run -preset S,M -count 20 [-scenarios definition,hover] [-o bench.txt] [-summary summary.md]
//	gsx-lspbench run -module /path/to/eos -probes eos-probes.json -count 20
//
// run prints benchstat-compatible lines to -o (stdout by default), a p50/p95
// markdown table to -summary (stderr by default), and per-sample progress
// with counter deltas to stderr.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gsxhq/gsx/internal/lspbench"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "gen":
		err = gen(os.Args[2:])
	case "run":
		err = run(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gsx-lspbench:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: gsx-lspbench gen -preset NAME -out DIR | run [-preset NAMES | -module DIR] [flags]")
	os.Exit(2)
}

func gen(args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	preset := fs.String("preset", "S", "preset: "+strings.Join(lspbench.PresetNames, ", "))
	out := fs.String("out", "", "output directory (must not exist or be empty)")
	gsxRoot := fs.String("gsx-root", ".", "gsx repository the module's go.mod replaces github.com/gsxhq/gsx with")
	gsxBin := fs.String("gsx", "", "gsx binary used to run `gsx generate` in the new module (built from -gsx-root when empty)")
	thirdParty := fs.Int("third-party-modules", -1, "third-party modules, only the first in the .go probes' closure (default: the preset's)")
	thirdPartyPackages := fs.Int("third-party-packages", -1, "packages per third-party module (default: the preset's)")
	_ = fs.Parse(args)
	if *out == "" {
		return errors.New("gen: -out is required")
	}
	root, err := filepath.Abs(*gsxRoot)
	if err != nil {
		return err
	}
	bin := *gsxBin
	if bin == "" {
		if bin, err = buildGSX(root, filepath.Join(os.TempDir(), "gsx-lspbench")); err != nil {
			return err
		}
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return err
	}
	params, ok := lspbench.Presets[*preset]
	if !ok {
		return fmt.Errorf("unknown preset %q (have %s)", *preset, strings.Join(lspbench.PresetNames, ", "))
	}
	if *thirdParty >= 0 {
		params.ThirdPartyModules = *thirdParty
	}
	if *thirdPartyPackages >= 0 {
		params.ThirdPartyPackages = *thirdPartyPackages
	}
	return generate(*preset, params, *out, root, bin)
}

func generate(preset string, params lspbench.Params, out, gsxRoot, gsxBin string) error {
	start := time.Now()
	if _, err := lspbench.Generate(out, gsxRoot, params); err != nil {
		return err
	}
	cmd := exec.Command(gsxBin, "generate", "-q", ".")
	cmd.Dir = out
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gsx generate in %s: %w", out, err)
	}
	fmt.Fprintf(os.Stderr, "generated preset %s in %s (%v)\n", preset, out, time.Since(start).Round(time.Millisecond))
	return nil
}

// buildGSX builds cmd/gsx from gsxRoot into dir.
func buildGSX(gsxRoot, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "gsx")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/gsx")
	cmd.Dir = gsxRoot
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("build gsx: %w", err)
	}
	return bin, nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	presets := fs.String("preset", "", "comma-separated presets to benchmark: "+strings.Join(lspbench.PresetNames, ", "))
	module := fs.String("module", "", "benchmark an external module at this path instead of a preset")
	probesPath := fs.String("probes", "", "probe file for -module (default MODULE/"+lspbench.ProbesFile+")")
	count := fs.Int("count", 10, "samples per scenario")
	scenarios := fs.String("scenarios", "", "comma-separated scenario names or prefixes (default all)")
	gsxRoot := fs.String("gsx-root", ".", "gsx repository to build the server from")
	gsxBin := fs.String("gsx", "", "gsx binary to benchmark (built from -gsx-root when empty)")
	work := fs.String("work", filepath.Join(os.TempDir(), "gsx-lspbench"), "directory for the built binary and generated modules (reused across runs)")
	outPath := fs.String("o", "", "benchstat output file (default stdout)")
	summaryPath := fs.String("summary", "", "markdown summary file (default stderr)")
	serverLog := fs.String("server-log", "", "append server stderr (including shutdown stats) to this file")
	_ = fs.Parse(args)
	if (*presets == "") == (*module == "") {
		return errors.New("run: give exactly one of -preset or -module")
	}

	root, err := filepath.Abs(*gsxRoot)
	if err != nil {
		return err
	}
	bin := *gsxBin
	if bin == "" {
		if bin, err = buildGSX(root, *work); err != nil {
			return err
		}
	}
	if bin, err = filepath.Abs(bin); err != nil {
		return err
	}
	versionOut, _ := exec.Command(bin, "version").Output()
	version, _, _ := strings.Cut(string(versionOut), "\n")

	var out io.Writer = os.Stdout
	if *outPath != "" {
		f, err := os.Create(*outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	var summary io.Writer = os.Stderr
	if *summaryPath != "" {
		f, err := os.Create(*summaryPath)
		if err != nil {
			return err
		}
		defer f.Close()
		summary = f
	}
	stderr := io.Discard
	if *serverLog != "" {
		f, err := os.OpenFile(*serverLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		stderr = f
	}

	type target struct{ name, root, probes string }
	var targets []target
	if *module != "" {
		modRoot, err := filepath.Abs(*module)
		if err != nil {
			return err
		}
		p := *probesPath
		if p == "" {
			p = filepath.Join(modRoot, lspbench.ProbesFile)
		}
		targets = append(targets, target{filepath.Base(modRoot), modRoot, p})
	} else {
		for preset := range strings.SplitSeq(*presets, ",") {
			dir, err := presetModule(preset, root, bin, *work)
			if err != nil {
				return err
			}
			targets = append(targets, target{preset, dir, filepath.Join(dir, lspbench.ProbesFile)})
		}
	}

	var filter []string
	if *scenarios != "" {
		filter = strings.Split(*scenarios, ",")
	}
	for i, t := range targets {
		data, err := os.ReadFile(t.probes)
		if err != nil {
			return fmt.Errorf("read probes: %w", err)
		}
		var probes lspbench.Probes
		if err := json.Unmarshal(data, &probes); err != nil {
			return fmt.Errorf("parse %s: %w", t.probes, err)
		}
		// Resolve symlinks (macOS /tmp) so the server's paths match ours.
		modRoot, err := filepath.EvalSymlinks(t.root)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "== %s: %s\n", t.name, modRoot)
		results, runErr := lspbench.Run(lspbench.Options{
			GSXBin: bin, Root: modRoot, Probes: probes, Count: *count, Scenarios: filter,
			Stderr: stderr, Progress: os.Stderr,
		})
		header := map[string]string{}
		if i == 0 {
			header = map[string]string{
				"goos":   runtime.GOOS,
				"goarch": runtime.GOARCH,
				"pkg":    "github.com/gsxhq/gsx/lspbench",
				"gsx":    strings.TrimSpace(version),
			}
		}
		lspbench.WriteBenchstat(out, header, t.name, results)
		lspbench.WriteSummary(summary, t.name, results)
		if runErr != nil {
			return runErr
		}
	}
	return nil
}

// presetModule returns the generated module for preset under work, creating
// it on first use. The directory name carries a hash of the parameters and
// the gsx root, so a changed preset never reuses a stale tree.
func presetModule(preset, gsxRoot, gsxBin, work string) (string, error) {
	params, ok := lspbench.Presets[preset]
	if !ok {
		return "", fmt.Errorf("unknown preset %q", preset)
	}
	// The .x.go files come from gsxBin, so its bytes are part of the key.
	binary, err := os.ReadFile(gsxBin)
	if err != nil {
		return "", err
	}
	binarySum := sha256.Sum256(binary)
	key, _ := json.Marshal(struct {
		P         lspbench.Params
		Root      string
		Generator int
		Binary    []byte
	}{params, gsxRoot, lspbench.GeneratorVersion, binarySum[:]})
	sum := sha256.Sum256(key)
	dir := filepath.Join(work, "modules", preset+"-"+hex.EncodeToString(sum[:6]))
	if _, err := os.Stat(filepath.Join(dir, ".complete")); err == nil {
		return dir, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := generate(preset, params, dir, gsxRoot, gsxBin); err != nil {
		return "", err
	}
	return dir, os.WriteFile(filepath.Join(dir, ".complete"), nil, 0o644)
}
