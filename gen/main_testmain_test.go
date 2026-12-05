package gen

import (
	"os"
	"testing"
)

// TestMain isolates every gen test from the real user cache. Tests that
// specifically exercise caching override GSXCACHE with t.Setenv to a temp dir.
//
// It also runs every walk on one analysis worker unless GSX_ANALYSIS_WORKERS
// is set (parallel analysis design, decision 8): the counter gates then pin
// serial order, and the concurrency tests set their workers explicitly.
// Setting it runs the whole suite at that many workers.
func TestMain(m *testing.M) {
	if os.Getenv("GSXCACHE") == "" {
		os.Setenv("GSXCACHE", "off") // default: cache disabled in tests
	}
	if os.Getenv("GSX_ANALYSIS_WORKERS") == "" {
		os.Setenv("GSX_ANALYSIS_WORKERS", "1")
	}
	os.Exit(m.Run())
}
