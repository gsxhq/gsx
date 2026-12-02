package lsp

import (
	"testing"
	"time"
)

// settle performs the Run goroutine's side of every request, analysis and
// warm-up in flight until the server is idle, for tests that call handlers
// directly instead of through Run. The timeout only stops a hung test; no
// assertion depends on it.
func settle(t *testing.T, s *Server) {
	t.Helper()
	for !s.idle() {
		select {
		case res := <-s.resultsC:
			if err := s.finishAnalysis(res); err != nil {
				t.Fatal(err)
			}
		case fn := <-s.loopC:
			if err := fn(); err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("server did not settle")
		}
	}
}

// isDebounceDelay reports whether a duration passed to Server.schedule arms a
// diagnostics debounce rather than a progress or warm-up budget timer, for
// tests that capture debounce callbacks.
func isDebounceDelay(d time.Duration) bool {
	return d != progressDelay && d != warmUpAnswerBudget
}

// settleFrame is a gsx/stats barrier (statsParams.Settle): the server reads
// nothing after it until every earlier request, analysis and warm-up has
// finished, so a pre-buffered transcript runs its steps in order.
func settleFrame(id int) string {
	return jsonFrame(map[string]any{"jsonrpc": "2.0", "id": id, "method": statsMethod, "params": map[string]any{"settle": true}})
}
