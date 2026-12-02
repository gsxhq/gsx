//go:build !unix

package lspbench

import "os"

// maxRSSMB is 0 where os.ProcessState carries no syscall.Rusage (Windows):
// cold samples then report no peak RSS.
func maxRSSMB(*os.ProcessState) float64 { return 0 }
