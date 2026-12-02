package lsp

import (
	"encoding/json"
	"runtime"
	"time"
)

// statsMethod is the hidden request that reports the server's performance
// counters (docs/superpowers/specs/2026-12-02-lsp-performance-criteria.md,
// section 3). It is not advertised in capabilities; the benchmark harness and
// counter-gate tests send it directly.
const statsMethod = "gsx/stats"

// latencyEdges are gopls' latency telemetry bucket edges
// (gopls/internal/telemetry/latency.go), so results are comparable.
var latencyEdges = [...]time.Duration{
	10 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	5 * time.Second,
}

// LatencyBucketNames labels Histogram.Buckets: bucket i counts samples below
// latencyEdges[i] (and at or above the previous edge); the last counts the rest.
var LatencyBucketNames = [len(latencyEdges) + 1]string{"<10ms", "<50ms", "<100ms", "<200ms", "<500ms", "<1s", "<5s", ">=5s"}

// Histogram is one method's latency distribution in gopls' buckets.
type Histogram struct {
	Count   int64
	SumMs   float64
	MaxMs   float64
	Buckets [len(latencyEdges) + 1]int64
}

func (h *Histogram) add(d time.Duration) {
	h.Count++
	ms := float64(d) / float64(time.Millisecond)
	h.SumMs += ms
	h.MaxMs = max(h.MaxMs, ms)
	i := 0
	for i < len(latencyEdges) && d >= latencyEdges[i] {
		i++
	}
	h.Buckets[i]++
}

// MarshalJSON names the buckets so the report is self-describing.
func (h Histogram) MarshalJSON() ([]byte, error) {
	buckets := make(map[string]int64, len(h.Buckets))
	for i, n := range h.Buckets {
		buckets[LatencyBucketNames[i]] = n
	}
	return json.Marshal(struct {
		Count   int64
		SumMs   float64
		MaxMs   float64
		Buckets map[string]int64
	}{h.Count, h.SumMs, h.MaxMs, buckets})
}

// UnmarshalJSON reverses MarshalJSON.
func (h *Histogram) UnmarshalJSON(data []byte) error {
	var wire struct {
		Count   int64
		SumMs   float64
		MaxMs   float64
		Buckets map[string]int64
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	h.Count, h.SumMs, h.MaxMs = wire.Count, wire.SumMs, wire.MaxMs
	for i, name := range LatencyBucketNames {
		h.Buckets[i] = wire.Buckets[name]
	}
	return nil
}

// StatsProvider is the optional Analyzer capability that contributes analysis
// counters (packages.Load calls, packages type-checked, invalidations, module
// walks, retained packages) to gsx/stats. Counters are monotonic unless their
// name says otherwise, so callers compare deltas around a scenario.
type StatsProvider interface {
	Stats() map[string]int64
}

// serverStats is the dispatch-side half of gsx/stats. It is owned by the Run
// goroutine: observeDispatch runs inside handle, observeRequest when a
// request's goroutine has finished.
type serverStats struct {
	latency        map[string]*Histogram // method → handler time, requests and notifications
	queueWait      map[string]*Histogram // method → time from frame read to dispatch
	cancelRequests int64                 // $/cancelRequest notifications received
	cancelsHonored int64                 // requests answered RequestCancelled before their handler replied
}

// unhandledMethod is the one histogram key every method the server does not
// implement shares, so a client cannot grow the maps without bound.
const unhandledMethod = "(unhandled)"

// observeDispatch records one message handled on the Run goroutine. It is
// deferred in handle with the dispatch start time; handled is false when
// handle fell through to its default case. Replies to server-initiated
// requests (no method) are not client work and are skipped.
//
// Queue wait is measured from when the reader goroutine decoded the frame.
// The reader hands frames to Run over an unbuffered channel, so it reads at
// most one frame ahead of dispatch; a backlog still sitting in the pipe is
// invisible here, and the client-side harness measures it instead.
func (s *Server) observeDispatch(f frame, handled bool, start time.Time) {
	if f.Method == "" {
		return
	}
	method := f.Method
	if !handled {
		method = unhandledMethod
	}
	if f.Method == "$/cancelRequest" {
		s.stats.cancelRequests++
	}
	s.observe(method, f.received, start, time.Now())
}

// observeRequest records a concurrent request that was not cancelled (gopls
// leaves cancelled requests out of its latency too). Latency runs from
// dispatch to the end of its goroutine; queue wait (C7) from the frame's
// arrival to dispatch, including any time queued behind
// maxInFlightRequests. Waiting for a warm-up or analysis is latency, not
// queue wait: the request is running, on work it needs.
func (s *Server) observeRequest(r *request, end time.Time) {
	s.observe(r.f.Method, r.f.received, r.dispatched, end)
}

func (s *Server) observe(method string, received, start, end time.Time) {
	if s.stats.latency == nil {
		s.stats.latency = map[string]*Histogram{}
		s.stats.queueWait = map[string]*Histogram{}
	}
	add := func(m map[string]*Histogram, d time.Duration) {
		h := m[method]
		if h == nil {
			h = &Histogram{}
			m[method] = h
		}
		h.add(d)
	}
	add(s.stats.latency, end.Sub(start))
	if !received.IsZero() {
		add(s.stats.queueWait, start.Sub(received))
	}
}

// MemoryStats is the Go runtime's view of the server's heap.
type MemoryStats struct {
	HeapAlloc  uint64
	HeapInuse  uint64
	TotalAlloc uint64
	Sys        uint64
	NumGC      uint32
}

// ServerCounters are the dispatch loop's own gauges and counters.
type ServerCounters struct {
	OpenDocuments    int   // gauge: open editor buffers
	RetainedPackages int   // gauge: analyzed packages the server holds for diagnostics and navigation
	CancelRequests   int64 // $/cancelRequest notifications received
	CancelsHonored   int64 // requests answered RequestCancelled (U5)
	RequestsInFlight int   // gauge: dispatched requests not yet finished, queued ones included
	WarmUpsInFlight  int   // gauge: module loads running in the background
}

// StatsReport is the gsx/stats result, also logged at shutdown.
type StatsReport struct {
	Counters  map[string]int64 // analyzer counters (StatsProvider); nil without one
	Server    ServerCounters
	Memory    MemoryStats
	Latency   map[string]Histogram
	QueueWait map[string]Histogram
}

type statsParams struct {
	// GC forces a collection before reading memory, so HeapInuse measures
	// what is retained rather than what is garbage.
	GC bool `json:"gc"`
	// Settle makes the request a barrier: it answers once no request,
	// analysis or warm-up is in flight (pending debounce timers do not
	// count), and no later message is read until it has. Counters it reports
	// include all the work earlier messages started and none of what later
	// ones start, which deterministic transcripts and counter gates need. A
	// benchmark times through it only to wait for background work on purpose.
	Settle bool `json:"settle"`
}

// Stats returns the current report. It must run on the Run goroutine or after
// Run has returned.
func (s *Server) Stats(gc bool) StatsReport {
	if gc {
		runtime.GC()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	report := StatsReport{
		Server: ServerCounters{
			OpenDocuments:    s.docs.count(),
			RetainedPackages: len(s.pkgs),
			CancelRequests:   s.stats.cancelRequests,
			CancelsHonored:   s.stats.cancelsHonored,
			RequestsInFlight: s.running + len(s.queued),
			WarmUpsInFlight:  s.warmUpsInFlight,
		},
		Memory: MemoryStats{
			HeapAlloc:  ms.HeapAlloc,
			HeapInuse:  ms.HeapInuse,
			TotalAlloc: ms.TotalAlloc,
			Sys:        ms.Sys,
			NumGC:      ms.NumGC,
		},
		Latency:   copyHistograms(s.stats.latency),
		QueueWait: copyHistograms(s.stats.queueWait),
	}
	if provider, ok := s.analyzer.(StatsProvider); ok {
		report.Counters = provider.Stats()
	}
	return report
}

func copyHistograms(in map[string]*Histogram) map[string]Histogram {
	out := make(map[string]Histogram, len(in))
	for method, h := range in {
		out[method] = *h
	}
	return out
}

// handleStats answers gsx/stats on the Run goroutine, which owns everything it
// reads.
func (s *Server) handleStats(f frame) error {
	p, err := parseStatsParams(f)
	if err != nil {
		return s.replyError(f.ID, -32602, "invalid gsx/stats params: "+err.Error())
	}
	if p.Settle && !s.idle() {
		s.settleWaiters = append(s.settleWaiters, f)
		return nil
	}
	return s.reply(f.ID, s.Stats(p.GC))
}

func parseStatsParams(f frame) (statsParams, error) {
	var p statsParams
	if len(f.Params) > 0 && string(f.Params) != "null" {
		if err := json.Unmarshal(f.Params, &p); err != nil {
			return p, err
		}
	}
	return p, nil
}

// answerSettled answers the gsx/stats requests that waited for the server to
// go idle. Run calls it whenever the server is idle.
func (s *Server) answerSettled() error {
	waiters := s.settleWaiters
	s.settleWaiters = nil
	for _, f := range waiters {
		p, _ := parseStatsParams(f)
		if err := s.reply(f.ID, s.Stats(p.GC)); err != nil {
			return err
		}
	}
	return nil
}

// SetDebounce overrides the diagnostics debounce (default 1 s). Call before
// Run. The benchmark measures diagnostic compute with a zero debounce, as
// gopls' bench does; counter-gate tests use a long one to keep background
// analysis out of a measured window.
func (s *Server) SetDebounce(d time.Duration) { s.debounce = d }
