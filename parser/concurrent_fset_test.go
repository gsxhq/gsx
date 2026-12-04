package parser

import (
	"fmt"
	"go/token"
	"strings"
	"sync"
	"testing"
)

// TestParseFileConcurrentFileSet pins that parses sharing one FileSet may run
// concurrently: a Module's analyses parse into its one FileSet side by side
// (parallel analysis, step 3), so every file the parser adds — the .gsx file
// and each embedded Go fragment — takes its base atomically (AddFile with a
// negative base), never from a separate Base() read another parse can race.
func TestParseFileConcurrentFileSet(t *testing.T) {
	var src strings.Builder
	src.WriteString("package p\n\n")
	for i := range 20 {
		fmt.Fprintf(&src, "component C%d(n int, s string) {\n\t<div class={ s }>{ n }<span>{ s | upper }</span></div>\n}\n\n", i)
	}
	fset := token.NewFileSet()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range 20 {
				if _, err := ParseFile(fset, fmt.Sprintf("g%d_%d.gsx", g, i), src.String(), 0); err != nil {
					t.Errorf("parse: %v", err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}
