package lspbench

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/gsxhq/gsx/internal/lsp"
)

// client drives one `gsx lsp` subprocess over stdio JSON-RPC, so RSS and
// profiles belong to the server and not to the harness.
type client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	root   string
	writeM sync.Mutex

	mu         sync.Mutex
	nextID     int
	pending    map[int]chan response
	diagSubs   map[string][]diagWaiter // uri → waiters for a publishDiagnostics
	readErr    error
	done       chan struct{}
	registered chan struct{} // one value per acknowledged client/registerCapability

	progressOnce  sync.Once
	progressBegun chan struct{} // closed at the first $/progress begin
}

type response struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type wireMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	response
}

// startClient launches gsx lsp in root and performs initialize/initialized.
// env entries are appended to the harness environment.
func startClient(gsxBin, root string, args []string, stderr io.Writer) (*client, error) {
	cmd := exec.Command(gsxBin, args...)
	cmd.Dir = root
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &client{
		cmd: cmd, stdin: stdin, root: root,
		pending:    map[int]chan response{},
		diagSubs:   map[string][]diagWaiter{},
		done:       make(chan struct{}),
		registered: make(chan struct{}, 8),

		progressBegun: make(chan struct{}),
	}
	go c.readLoop(bufio.NewReaderSize(stdout, 1<<20))
	rootURI := pathURI(root)
	_, err = c.call("initialize", map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"capabilities": map[string]any{
			"general": map[string]any{"positionEncodings": []string{"utf-16"}},
			"window":  map[string]any{"workDoneProgress": true},
			// Rename is registered dynamically, and only after watched files
			// are: advertise both, as VS Code and Neovim do.
			"workspace":    map[string]any{"didChangeWatchedFiles": map[string]any{"dynamicRegistration": true}},
			"textDocument": map[string]any{"rename": map[string]any{"dynamicRegistration": true, "prepareSupport": true}},
		},
		"workspaceFolders": []map[string]any{{"uri": rootURI, "name": filepath.Base(root)}},
	}, 0)
	if err != nil {
		_ = c.kill()
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if err := c.notify("initialized", map[string]any{}); err != nil {
		_ = c.kill()
		return nil, err
	}
	// Wait for both registrations (watched files, then rename) so every
	// scenario starts from the same server state.
	for range 2 {
		select {
		case <-c.registered:
		case <-time.After(30 * time.Second):
			_ = c.kill()
			return nil, errors.New("server did not register watched files and rename")
		}
	}
	return c, nil
}

func (c *client) write(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeM.Lock()
	defer c.writeM.Unlock()
	if _, err := fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.stdin.Write(body)
	return err
}

func (c *client) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// send issues a request and returns the channel its response arrives on.
func (c *client) send(method string, params any) (<-chan response, error) {
	ch, _, err := c.sendID(method, params)
	return ch, err
}

// sendID is send that also returns the request's id, for $/cancelRequest.
func (c *client) sendID(method string, params any) (<-chan response, int, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, 0, err
	}
	return ch, id, nil
}

// requestTimeout bounds every request so a hung server fails the run
// instead of stalling it.
const requestTimeout = 5 * time.Minute

func (c *client) wait(ch <-chan response, method string, timeout time.Duration) (json.RawMessage, error) {
	if timeout == 0 {
		timeout = requestTimeout
	}
	select {
	case r := <-ch:
		if r.Error != nil {
			return nil, fmt.Errorf("%s: %d %s", method, r.Error.Code, r.Error.Message)
		}
		return r.Result, nil
	case <-c.done:
		return nil, fmt.Errorf("%s: server exited: %v", method, c.readErr)
	case <-time.After(timeout):
		return nil, fmt.Errorf("%s: no response in %v", method, timeout)
	}
}

func (c *client) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	ch, err := c.send(method, params)
	if err != nil {
		return nil, err
	}
	return c.wait(ch, method, timeout)
}

// timed calls method and returns its client-observed latency.
func (c *client) timed(method string, params any) (time.Duration, json.RawMessage, error) {
	start := time.Now()
	result, err := c.call(method, params, 0)
	return time.Since(start), result, err
}

type diagWaiter struct {
	minVersion int
	ch         chan struct{}
}

// diagnosticsFor returns a channel closed by the first publishDiagnostics for
// uri whose document version is at least minVersion, so a publish answering
// an earlier edit (or the open) cannot satisfy it. Subscribe before sending
// the change that causes it.
func (c *client) diagnosticsFor(uri string, minVersion int) <-chan struct{} {
	ch := make(chan struct{})
	c.mu.Lock()
	c.diagSubs[uri] = append(c.diagSubs[uri], diagWaiter{minVersion, ch})
	c.mu.Unlock()
	return ch
}

func (c *client) readLoop(r *bufio.Reader) {
	defer close(c.done)
	for {
		msg, err := readMessage(r)
		if err != nil {
			c.readErr = err
			return
		}
		switch {
		case msg.Method == "" && len(msg.ID) > 0:
			id, _ := strconv.Atoi(string(msg.ID))
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg.response
			}
		case msg.Method != "" && len(msg.ID) > 0:
			// A server-initiated request (registerCapability,
			// workDoneProgress/create): acknowledge it.
			_ = c.write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": nil})
			if msg.Method == "client/registerCapability" {
				select {
				case c.registered <- struct{}{}:
				default: // only startup waits; never block the reader
				}
			}
		case msg.Method == "$/progress":
			var p struct {
				Value struct {
					Kind string `json:"kind"`
				} `json:"value"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if p.Value.Kind == "begin" {
				c.progressOnce.Do(func() { close(c.progressBegun) })
			}
		case msg.Method == "textDocument/publishDiagnostics":
			var p struct {
				URI     string `json:"uri"`
				Version *int   `json:"version"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			version := 0
			if p.Version != nil {
				version = *p.Version
			}
			c.mu.Lock()
			var keep []diagWaiter
			for _, w := range c.diagSubs[p.URI] {
				if version >= w.minVersion {
					close(w.ch)
				} else {
					keep = append(keep, w)
				}
			}
			c.diagSubs[p.URI] = keep
			c.mu.Unlock()
		}
	}
}

func readMessage(r *bufio.Reader) (wireMessage, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return wireMessage{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			length, err = strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return wireMessage{}, err
			}
		}
	}
	if length < 0 {
		return wireMessage{}, errors.New("message without Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return wireMessage{}, err
	}
	var msg wireMessage
	err := json.Unmarshal(body, &msg)
	return msg, err
}

// stats sends gsx/stats once the server is idle (settle): the counters then
// include the background work earlier messages started, such as the module
// warm-up and debounced analyses already launched.
func (c *client) stats(gc bool) (lsp.StatsReport, error) {
	var report lsp.StatsReport
	raw, err := c.call("gsx/stats", map[string]any{"gc": gc, "settle": true}, 0)
	if err != nil {
		return report, err
	}
	err = json.Unmarshal(raw, &report)
	return report, err
}

// rssMB is the server's current resident set size.
func (c *client) rssMB() float64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(c.cmd.Process.Pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return kb / 1024
}

// close shuts the server down cleanly and returns its peak RSS in MB.
func (c *client) close() (float64, error) {
	if _, err := c.call("shutdown", nil, 30*time.Second); err != nil {
		_ = c.kill()
		return 0, err
	}
	_ = c.notify("exit", nil)
	_ = c.stdin.Close()
	errC := make(chan error, 1)
	go func() { errC <- c.cmd.Wait() }()
	select {
	case err := <-errC:
		if err != nil {
			return 0, err
		}
	case <-time.After(30 * time.Second):
		_ = c.kill()
		return 0, errors.New("server did not exit after shutdown")
	}
	return maxRSSMB(c.cmd.ProcessState), nil
}

func (c *client) kill() error {
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	return c.cmd.Wait()
}

// document is one open buffer the harness edits.
type document struct {
	path    string
	uri     string
	lang    string
	text    string
	version int
}

func (c *client) open(rel string) (*document, error) {
	path := filepath.Join(c.root, filepath.FromSlash(rel))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lang := "go"
	if strings.HasSuffix(path, ".gsx") {
		lang = "gsx"
	}
	d := &document{path: path, uri: pathURI(path), lang: lang, text: string(data), version: 1}
	err = c.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": d.uri, "languageId": lang, "version": 1, "text": d.text},
	})
	return d, err
}

func (c *client) change(d *document, text string) error {
	d.version++
	d.text = text
	return c.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": d.uri, "version": d.version},
		"contentChanges": []map[string]any{{"text": text}},
	})
}

// position resolves p against text as an LSP position (UTF-16 columns).
func position(text string, p Position) (map[string]any, error) {
	line, col, err := Locate(text, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"line": line, "character": col}, nil
}

// Locate resolves p against text as a zero-based line and UTF-16 column.
// p.Find must occur exactly once.
func Locate(text string, p Position) (line, col int, err error) {
	if n := strings.Count(text, p.Find); n != 1 {
		return 0, 0, fmt.Errorf("probe %q occurs %d times in %s, want exactly once", p.Find, n, p.File)
	}
	offset := strings.Index(text, p.Find) + p.Offset
	line = strings.Count(text[:offset], "\n")
	lineStart := strings.LastIndex(text[:offset], "\n") + 1
	return line, len(utf16.Encode([]rune(text[lineStart:offset]))), nil
}

func pathURI(path string) string {
	return "file://" + filepath.ToSlash(path)
}
