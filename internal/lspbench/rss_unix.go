//go:build unix

package lspbench

import (
	"os"
	"runtime"
	"syscall"
)

// maxRSSMB reads ru_maxrss: bytes on darwin, kilobytes elsewhere.
func maxRSSMB(state *os.ProcessState) float64 {
	if state == nil {
		return 0
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return float64(usage.Maxrss) / (1 << 20)
	}
	return float64(usage.Maxrss) / 1024
}
