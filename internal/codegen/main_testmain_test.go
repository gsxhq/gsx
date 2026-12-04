package codegen

import (
	"os"
	"testing"
)

// TestMain runs every walk on one analysis worker unless GSX_ANALYSIS_WORKERS
// is set (parallel analysis design, decision 8): the counter gates then pin
// serial order, and the concurrency tests set Options.AnalysisWorkers
// explicitly. Setting it runs the whole suite at that many workers.
func TestMain(m *testing.M) {
	if os.Getenv("GSX_ANALYSIS_WORKERS") == "" {
		os.Setenv("GSX_ANALYSIS_WORKERS", "1")
	}
	os.Exit(m.Run())
}
