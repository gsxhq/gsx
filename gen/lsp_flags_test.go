package gen

import (
	"io"
	"testing"
	"time"
)

// TestParseLSPFlags pins gsx lsp's arguments: the LSP specification's
// conventional --stdio and --clientProcessId are accepted (VS Code passes
// --stdio), the hidden -debounce parses, and anything else is an error.
func TestParseLSPFlags(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		debounce time.Duration
		ok       bool
	}{
		{nil, -1, true},
		{[]string{"--stdio"}, -1, true},
		{[]string{"--stdio", "--clientProcessId=42"}, -1, true},
		{[]string{"-debounce=0s"}, 0, true},
		{[]string{"-debounce=1h"}, time.Hour, true},
		{[]string{"-debounce=soon"}, 0, false},
		{[]string{"--pipe=/tmp/x"}, 0, false},
		{[]string{"extra"}, 0, false},
	} {
		d, ok := parseLSPFlags(tc.args, io.Discard)
		if ok != tc.ok || (ok && d != tc.debounce) {
			t.Errorf("parseLSPFlags(%q) = %v, %v; want %v, %v", tc.args, d, ok, tc.debounce, tc.ok)
		}
	}
}
