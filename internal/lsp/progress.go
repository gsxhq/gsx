package lsp

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// progressDelay is how long work runs before the client hears about it
// (criterion U1, decision 9). Warm paths finish well inside it (C2, C3), so
// they never flicker a progress item.
const progressDelay = 500 * time.Millisecond

// work is one unit of long-running server work: a module warm-up, a
// diagnostics analysis, or a request's handler. It is reported with LSP
// work-done progress when the client supports it, else with one
// window/logMessage when it starts and one when it ends. Run goroutine only.
type work struct {
	title       string
	message     string
	cancellable bool
	req         *request // the request a client cancel stops; nil for shared work

	stop  func() // disarms the progressDelay timer
	token string // work-done token, once created
	begun bool   // the client has been told the work started
	ended bool
	// percent is the work's whole-percent progress, once a walk reported
	// it (hasPercent): carried by the begin, and reported when it changes.
	percent    int
	hasPercent bool
}

// Progress receives a module-wide walk's progress: the packages done and the
// packages planned so far.
type Progress func(done, planned int)

// reportWork records a walk's progress on w and, once its work-done progress
// has begun, reports each rise of whole percent. The LSP's percentage only
// rises; a walk planned again may plan more work than it had, so a lower
// fraction keeps the percentage where it was. Run goroutine only; nil is a
// no-op.
func (s *Server) reportWork(w *work, done, planned int) error {
	if w == nil || w.ended || planned <= 0 {
		return nil
	}
	percent := min(100, done*100/planned)
	if w.hasPercent && percent <= w.percent {
		return nil
	}
	w.percent, w.hasPercent = percent, true
	if !w.begun || w.token == "" {
		return nil
	}
	return s.notify("$/progress", progressParams{Token: w.token, Value: workDoneProgressReport{Kind: "report", Percentage: percent}})
}

// beginWork starts tracking work; nothing reaches the client unless the work
// is still running after progressDelay. Run goroutine only.
func (s *Server) beginWork(title, message string, req *request) *work {
	w := &work{title: title, message: message, req: req, cancellable: req != nil}
	w.stop = s.schedule(progressDelay, func() { s.post(func() error { return s.workDue(w) }) })
	return w
}

// workDue reports work that has run for progressDelay. Run goroutine only.
func (s *Server) workDue(w *work) error {
	if w.ended || w.begun || w.token != "" {
		return nil
	}
	if !s.workDoneProgress {
		w.begun = true
		return s.logMessage(messageInfo, "gsx: "+w.title+workSuffix(w.message))
	}
	s.progressSeq++
	w.token = fmt.Sprintf("gsx-progress-%d", s.progressSeq)
	s.progress[w.token] = w
	return s.requestClient(w.token, "window/workDoneProgress/create", workDoneProgressCreateParams{Token: w.token}, func(response frame) error {
		if w.ended || (len(response.Error) != 0 && string(response.Error) != "null") {
			delete(s.progress, w.token)
			return nil
		}
		w.begun = true
		begin := workDoneProgressBegin{Kind: "begin", Title: "gsx: " + w.title, Message: w.message, Cancellable: w.cancellable}
		if w.hasPercent {
			begin.Percentage = &w.percent
		}
		return s.notify("$/progress", progressParams{Token: w.token, Value: begin})
	})
}

// endWork stops tracking work, ending its progress if it began: every begin
// gets exactly one end. failure, when set, is the end's message. Run
// goroutine only; nil is a no-op.
func (s *Server) endWork(w *work, failure string) error {
	if w == nil || w.ended {
		return nil
	}
	w.ended = true
	w.stop()
	if !w.begun {
		return nil
	}
	if w.token == "" {
		if failure != "" {
			return s.logMessage(messageError, "gsx: "+w.title+" failed: "+failure)
		}
		return s.logMessage(messageInfo, "gsx: "+w.title+" done")
	}
	delete(s.progress, w.token)
	return s.notify("$/progress", progressParams{Token: w.token, Value: workDoneProgressEnd{Kind: "end", Message: failure}})
}

// handleProgressCancel stops a cancellable request whose progress the user
// cancelled. Shared work is never cancellable.
func (s *Server) handleProgressCancel(f frame) error {
	var p struct {
		Token json.RawMessage `json:"token"`
	}
	if err := json.Unmarshal(f.Params, &p); err != nil {
		return nil
	}
	var token string
	if err := json.Unmarshal(p.Token, &token); err != nil {
		return nil
	}
	w := s.progress[token]
	if w == nil || !w.cancellable || w.req == nil {
		return nil
	}
	return s.cancelRequest(w.req)
}

func workSuffix(message string) string {
	if message == "" {
		return ""
	}
	return ": " + message
}

// workTitle names a request's progress item.
func workTitle(method string) string {
	switch method {
	case "textDocument/definition":
		return "finding definition"
	case "textDocument/references":
		return "finding references"
	case "textDocument/prepareRename", "textDocument/rename":
		return "renaming"
	case "textDocument/hover":
		return "hover"
	case "textDocument/completion":
		return "completion"
	case "workspace/symbol":
		return "searching symbols"
	}
	return strings.TrimPrefix(strings.TrimPrefix(method, "textDocument/"), "workspace/")
}

// LSP window/logMessage and showMessage types.
const (
	messageError = 1
	messageInfo  = 3
)

func (s *Server) logMessage(typ int, message string) error {
	return s.notify("window/logMessage", messageParams{Type: typ, Message: message})
}

type messageParams struct {
	Type    int    `json:"type"`
	Message string `json:"message"`
}

type workDoneProgressCreateParams struct {
	Token string `json:"token"`
}

type progressParams struct {
	Token string `json:"token"`
	Value any    `json:"value"`
}

type workDoneProgressBegin struct {
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Message     string `json:"message,omitempty"`
	Cancellable bool   `json:"cancellable"`
	Percentage  *int   `json:"percentage,omitempty"`
}

type workDoneProgressReport struct {
	Kind       string `json:"kind"`
	Percentage int    `json:"percentage"`
}

type workDoneProgressEnd struct {
	Kind    string `json:"kind"`
	Message string `json:"message,omitempty"`
}
