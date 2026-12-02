package lsp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHistogramBucketsMatchGopls(t *testing.T) {
	var h Histogram
	for _, d := range []time.Duration{
		0, 9 * time.Millisecond, // <10ms
		10 * time.Millisecond,                          // <50ms: an edge belongs to the bucket above it
		99 * time.Millisecond,                          // <100ms
		200 * time.Millisecond, 499 * time.Millisecond, // <500ms
		5 * time.Second, time.Minute, // >=5s
	} {
		h.add(d)
	}
	want := [8]int64{2, 1, 1, 0, 2, 0, 0, 2}
	if h.Buckets != want {
		t.Fatalf("buckets = %v, want %v", h.Buckets, want)
	}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var back Histogram
	if err := json.Unmarshal(data, &back); err != nil || back != h {
		t.Fatalf("round trip = %+v, %v; want %+v (json %s)", back, err, h, data)
	}
}

type statsAnalyzer struct{ nilAnalyzer }

func (statsAnalyzer) Stats() map[string]int64 { return map[string]int64{"ProjectLoadCalls": 7} }

// TestStatsRequest pins gsx/stats: analyzer counters pass through, every
// dispatched client message lands in its method's latency and queue-wait
// histograms, methods the server does not implement share one bucket, and
// $/cancelRequest is counted.
func TestStatsRequest(t *testing.T) {
	uri := "file:///tmp/statsmod/a.go"
	in := framed(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": uri, "languageId": "go", "version": 1, "text": "package a\n"}}})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 1}})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "method": "x/unknownNotification"})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "x/unknownRequest"})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "gsx/stats", "params": map[string]any{"gc": true}})
	in += framed(t, map[string]any{"jsonrpc": "2.0", "method": "exit"})

	var out bytes.Buffer
	srv := NewServer(strings.NewReader(in), &out, statsAnalyzer{})
	if err := srv.Run(); err != nil {
		t.Fatal(err)
	}
	var report StatsReport
	for _, msg := range readFrames(t, out.String()) {
		if string(msg["id"]) == "2" {
			if err := json.Unmarshal(msg["result"], &report); err != nil {
				t.Fatal(err)
			}
		}
	}
	if report.Counters["ProjectLoadCalls"] != 7 {
		t.Errorf("Counters = %v, want the analyzer's", report.Counters)
	}
	if report.Server.OpenDocuments != 1 || report.Server.CancelRequests != 1 {
		t.Errorf("Server = %+v, want 1 open document and 1 cancel request", report.Server)
	}
	if report.Memory.HeapInuse == 0 || report.Memory.NumGC == 0 {
		t.Errorf("Memory = %+v, want a forced GC and a live heap", report.Memory)
	}
	// The stats request reports before its own dispatch finishes, so it is
	// not yet in its histogram.
	for method, want := range map[string]int64{"initialize": 1, "textDocument/didOpen": 1, "$/cancelRequest": 1, unhandledMethod: 2} {
		if report.Latency[method].Count != want || report.QueueWait[method].Count != want {
			t.Errorf("%s: latency %+v, queue wait %+v; want %d samples each", method, report.Latency[method], report.QueueWait[method], want)
		}
	}
	for _, method := range []string{"x/unknownNotification", "x/unknownRequest"} {
		if _, ok := report.Latency[method]; ok {
			t.Errorf("unhandled method %s has its own histogram; want it under %s", method, unhandledMethod)
		}
	}
	if final := srv.Stats(false); final.Latency["gsx/stats"].Count != 1 || final.Latency["exit"].Count != 1 {
		t.Errorf("final latency = %+v, want gsx/stats and exit recorded", final.Latency)
	}
}
