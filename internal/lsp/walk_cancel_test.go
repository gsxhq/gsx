package lsp

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

// walkAnalyzer's ModuleSymbols stands in for a module-wide walk: it hands the
// test its context and progress on entry, reports the progress steps the test
// sends, and returns when the test closes steps or the context is done.
type walkAnalyzer struct {
	nilAnalyzer
	in    chan walkCall
	steps chan [2]int
}

type walkCall struct {
	ctx      context.Context
	progress Progress
}

func (a *walkAnalyzer) ModuleSymbols(ctx context.Context, progress Progress, _ string, _ map[string][]byte) ([]Symbol, error) {
	a.in <- walkCall{ctx, progress}
	for {
		select {
		case step, ok := <-a.steps:
			if !ok {
				return nil, nil
			}
			progress(step[0], step[1])
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func newWalkAnalyzer() *walkAnalyzer {
	return &walkAnalyzer{in: make(chan walkCall, 1), steps: make(chan [2]int)}
}

// TestCancelledWalkStopsAtOnce is the step 4 gate for C7 and U5: cancelling a
// module-wide request answers it -32800 and has already cancelled the context
// its walk runs under, so the walk starts no further package.
func TestCancelledWalkStopsAtOnce(t *testing.T) {
	a := newWalkAnalyzer()
	h := newHarness(t, a, false)
	h.send(map[string]any{"id": 20, "method": "workspace/symbol", "params": map[string]any{"query": ""}})
	call := <-a.in
	if call.ctx.Err() != nil {
		t.Fatal("the walk's context is done before any cancel")
	}
	h.send(map[string]any{"method": "$/cancelRequest", "params": map[string]any{"id": 20}})
	if code := h.reply("20").errorCode(); code != codeRequestCancelled {
		t.Fatalf("cancelled workspace/symbol answered code %d, want %d", code, codeRequestCancelled)
	}
	// The reply is written after the context is cancelled (cancelRequest).
	if call.ctx.Err() == nil {
		t.Fatal("the walk's context is not done once the request is answered cancelled")
	}
	h.barrier(21)
	h.shutdown()
}

// TestWalkReportsPercentage is the U1 gate for module-wide walks: the walk's
// progress reaches the client as whole percentages — carried by the begin when
// the walk reported before it, then one report per rise, repeats and falls
// dropped — and the item ends once the walk does.
func TestWalkReportsPercentage(t *testing.T) {
	a := newWalkAnalyzer()
	h := newHarness(t, a, true)
	h.send(map[string]any{"id": 20, "method": "workspace/symbol", "params": map[string]any{"query": ""}})
	call := <-a.in
	call.progress(0, 4) // planned before the progress item begins

	if n := h.clock.fire(progressDelay); n == 0 {
		t.Fatal("no progress timer armed for workspace/symbol")
	}
	token := h.answerProgressCreate()
	h.await(func(m message) bool { return m.method() == "$/progress" })
	// (3, 5) is a walk planned again with more work: 60% after 75% is not
	// reported, since the LSP's percentage only rises.
	for _, step := range [][2]int{{1, 4}, {2, 4}, {2, 4}, {3, 4}, {3, 5}, {5, 5}} {
		a.steps <- step
	}
	close(a.steps)
	h.reply("20")
	h.barrier(21)
	log := h.shutdown()

	var got []string
	for _, m := range log {
		if m.method() != "$/progress" {
			continue
		}
		var p struct {
			Token string `json:"token"`
			Value struct {
				Kind       string `json:"kind"`
				Percentage *int   `json:"percentage"`
			} `json:"value"`
		}
		if err := json.Unmarshal(m["params"], &p); err != nil {
			t.Fatal(err)
		}
		if p.Token != token {
			continue
		}
		entry := p.Value.Kind
		if p.Value.Percentage != nil {
			entry += " " + jsonID(*p.Value.Percentage)
		}
		got = append(got, entry)
	}
	want := []string{"begin 0", "report 25", "report 50", "report 75", "report 100", "end"}
	if !slices.Equal(got, want) {
		t.Fatalf("progress = %v, want %v", got, want)
	}
}

// TestModuleProgressGrowsAcrossModules pins workspace/symbol's progress over
// several modules: each module is an equal share, so the request's fraction
// never goes back when the next module's walk starts.
func TestModuleProgressGrowsAcrossModules(t *testing.T) {
	var got [][2]int
	report := func(done, planned int) { got = append(got, [2]int{done, planned}) }
	moduleProgress(report, 0, 2)(1, 2)
	moduleProgress(report, 0, 2)(2, 2)
	moduleProgress(report, 1, 2)(0, 3)
	moduleProgress(report, 1, 2)(3, 3)
	want := [][2]int{{1, 4}, {2, 4}, {3, 6}, {6, 6}}
	if !slices.Equal(got, want) {
		t.Fatalf("module progress = %v, want %v", got, want)
	}
	if moduleProgress(nil, 0, 1) != nil {
		t.Fatal("moduleProgress of no report is not nil")
	}
}
