// Package acpclient drives one prompt turn on an ACP (Agent Client Protocol)
// agent run as a subprocess: newline-delimited JSON-RPC 2.0 over its stdio.
//
// It is the client side only and is unrelated to the `sb acp` server. It offers
// the agent no file system or terminal, and it can only gate what the agent
// asks about with session/request_permission: whatever the agent does without
// asking is outside its control.
package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Defaults for the bounds in Options.
const (
	DefaultSetupTimeout = 60 * time.Second
	DefaultTimeout      = 30 * time.Minute
	DefaultGrace        = 2 * time.Second
	DefaultMaxLine      = 8 << 20
)

const (
	protocolVersion = 1
	// Ids of the only three requests the client sends.
	idInitialize = 1
	idNewSession = 2
	idPrompt     = 3

	authRequired   = -32000
	methodNotFound = -32601
	// exitDrain is how long output still in the pipe is read after the agent
	// process has exited.
	exitDrain   = 500 * time.Millisecond
	maxErrorLen = 200
)

// StopEndTurn is the stop reason of a turn that completed.
const StopEndTurn = "end_turn"

// Options describes one run. Zero durations and MaxLine take the defaults.
type Options struct {
	// Command is the agent's argv. It is executed directly, never by a shell.
	Command []string
	// Dir is the absolute working directory of the process and the session.
	Dir string
	// Env is the agent process environment.
	Env    []string
	Prompt string
	// Allow approves permission requests. Without it every one is cancelled.
	Allow bool
	// Out receives the text of the agent's message chunks.
	Out io.Writer
	// Stderr receives the agent's stderr as it arrives.
	Stderr io.Writer
	// Notify, when set, receives fixed diagnostics of the client itself.
	Notify        func(string)
	ClientName    string
	ClientVersion string

	// SetupTimeout bounds initialize and session/new together.
	SetupTimeout time.Duration
	// Timeout bounds the whole run.
	Timeout time.Duration
	// Grace is how long each shutdown step waits for the agent.
	Grace   time.Duration
	MaxLine int
}

// Result describes a run that got a session/prompt response.
type Result struct {
	StopReason string
	// Approved and Refused count permission requests.
	Approved, Refused int
}

var (
	// ErrStart means the agent process could not be started.
	ErrStart = errors.New("cannot start the harness command")
	// ErrSetupTimeout and ErrTimeout report which bound ended the run.
	ErrSetupTimeout = errors.New("harness did not finish ACP setup in time")
	ErrTimeout      = errors.New("harness run timed out")
	errOutput       = errors.New("cannot write output")
)

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type line struct {
	data []byte
	err  error
}

type client struct {
	o       Options
	ctx     context.Context
	send    chan []byte
	out     chan string
	outErr  chan error
	session string
	// prompting is set while session/prompt awaits its response.
	prompting bool
	skipped   bool
	wrote     bool
	lastByte  byte
	result    Result
}

// Run starts the agent, runs one prompt turn and always tears the agent's
// process group down before returning. A nil error means the agent answered
// session/prompt; the caller judges Result.StopReason. Cancelling ctx cancels
// the turn, and Run returns ctx's error.
func Run(ctx context.Context, o Options) (Result, error) {
	if len(o.Command) == 0 || o.Command[0] == "" {
		return Result{}, ErrStart
	}
	setDefault(&o.SetupTimeout, DefaultSetupTimeout)
	setDefault(&o.Timeout, DefaultTimeout)
	setDefault(&o.Grace, DefaultGrace)
	if o.MaxLine <= 0 {
		o.MaxLine = DefaultMaxLine
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Notify == nil {
		o.Notify = func(string) {}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, o.Timeout, ErrTimeout)
	defer cancel()

	// The pipes are our own, so that Wait neither closes nor waits for them.
	inRead, inWrite, err := os.Pipe()
	if err != nil {
		return Result{}, ErrStart
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		_, _ = inRead.Close(), inWrite.Close()
		return Result{}, ErrStart
	}
	cmd := exec.Command(o.Command[0], o.Command[1:]...)
	cmd.Dir, cmd.Env = o.Dir, o.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inRead, outWrite, o.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = o.Grace
	err = cmd.Start()
	_, _ = inRead.Close(), outWrite.Close()
	if err != nil {
		_, _ = inWrite.Close(), outRead.Close()
		return Result{}, ErrStart
	}

	c := &client{o: o, ctx: ctx, send: make(chan []byte, 8), out: make(chan string, 64), outErr: make(chan error, 1)}
	lines := make(chan line)
	discard := make(chan struct{})
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	go read(outRead, o.MaxLine, lines, discard)
	go write(inWrite, c.send)
	go c.print()

	err = c.converse(lines, exited)
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}

	// Teardown: cancel an unfinished turn, close stdin, then end the group.
	close(discard)
	if c.prompting {
		c.offer(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": c.session}})
	}
	_ = inWrite.SetWriteDeadline(time.Now().Add(o.Grace))
	close(c.send)
	stop(cmd.Process.Pid, exited, o.Grace)
	_ = outRead.Close()

	close(c.out)
	if werr := c.flushed(); err == nil {
		err = werr
	}
	return c.result, err
}

// flushed waits for Out to take what is queued: until the run's deadline for a
// slow reader, and only a grace period once the run has ended.
func (c *client) flushed() error {
	select {
	case err := <-c.outErr:
		return err
	case <-c.ctx.Done():
	}
	t := time.NewTimer(c.o.Grace)
	defer t.Stop()
	select {
	case err := <-c.outErr:
		return err
	case <-t.C:
		return errOutput
	}
}

func setDefault(d *time.Duration, v time.Duration) {
	if *d <= 0 {
		*d = v
	}
}

// stop gives the agent a grace period to exit on stdin EOF, then terminates and
// finally kills its process group. The last kill also sweeps up descendants that
// outlived the agent; one that left the group is out of reach.
func stop(pid int, exited <-chan struct{}, grace time.Duration) {
	wait := func() bool {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-exited:
			return true
		case <-t.C:
			return false
		}
	}
	if !wait() {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		if !wait() {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			wait()
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// read delivers lines of at most max bytes until an error. Once discard is
// closed it keeps draining, so the agent can exit instead of blocking.
func read(r io.Reader, max int, lines chan<- line, discard <-chan struct{}) {
	br := bufio.NewReader(r)
	deliver := func(l line) {
		select {
		case lines <- l:
		case <-discard:
		}
	}
	var buf []byte
	tooLong := false
	for {
		part, err := br.ReadSlice('\n')
		if !tooLong && len(buf)+len(part) > max {
			tooLong, buf = true, nil
			deliver(line{err: errors.New("harness sent an ACP line over the size limit")})
		}
		if !tooLong {
			buf = append(buf, part...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !tooLong && len(buf) > 0 {
			deliver(line{data: buf})
		}
		buf, tooLong = nil, false
		if err != nil {
			deliver(line{err: io.EOF})
			return
		}
	}
}

// write sends queued messages and then closes the agent's stdin. A failed write
// only drops later ones: the missing replies end the run.
func write(w *os.File, send <-chan []byte) {
	defer w.Close()
	broken := false
	for b := range send {
		if !broken {
			_, err := w.Write(b)
			broken = err != nil
		}
	}
}

// print keeps a stalled consumer of Out from blocking the protocol loop.
func (c *client) print() {
	var failed error
	for text := range c.out {
		if failed == nil {
			if _, err := io.WriteString(c.o.Out, text); err != nil {
				failed = errOutput
			}
		}
	}
	c.outErr <- failed
}

func encode(v any) []byte {
	b, _ := json.Marshal(v)
	return append(b, '\n')
}

func (c *client) queue(v any) error {
	select {
	case c.send <- encode(v):
		return nil
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

// offer queues a best-effort message during teardown.
func (c *client) offer(v any) {
	select {
	case c.send <- encode(v):
	default:
	}
}

func (c *client) request(id int, method string, params any) error {
	return c.queue(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

func (c *client) converse(lines <-chan line, exited <-chan struct{}) error {
	setup := time.NewTimer(c.o.SetupTimeout)
	defer setup.Stop()
	setupDone := setup.C
	err := c.request(idInitialize, "initialize", map[string]any{
		"protocolVersion":    protocolVersion,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": c.o.ClientName, "version": c.o.ClientVersion},
	})
	if err != nil {
		return err
	}
	awaiting := idInitialize
	var drained <-chan time.Time
	ended := errors.New("harness exited before answering")
	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-setupDone:
			return ErrSetupTimeout
		case <-exited:
			// Read what is left in the pipe, but do not wait for a descendant
			// that still holds it open.
			exited, drained = nil, time.After(exitDrain)
		case <-drained:
			return ended
		case l := <-lines:
			if l.err == io.EOF {
				return ended
			}
			if l.err != nil {
				return l.err
			}
			var m message
			if json.Unmarshal(l.data, &m) != nil {
				if strings.TrimSpace(string(l.data)) != "" && !c.skipped {
					c.skipped = true
					c.o.Notify("ignoring harness output that is not JSON-RPC")
				}
				continue
			}
			if m.Method != "" {
				if err := c.incoming(m); err != nil {
					return err
				}
				continue
			}
			var id int
			if json.Unmarshal(m.ID, &id) != nil || id != awaiting {
				continue
			}
			method := map[int]string{idInitialize: "initialize", idNewSession: "session/new", idPrompt: "session/prompt"}[id]
			if id == idPrompt {
				c.prompting = false
			}
			if m.Error != nil {
				return rpcError(method, m.Error.Code, m.Error.Message)
			}
			switch id {
			case idInitialize:
				var r struct {
					ProtocolVersion int `json:"protocolVersion"`
				}
				if json.Unmarshal(m.Result, &r) != nil || r.ProtocolVersion != protocolVersion {
					return fmt.Errorf("harness does not speak ACP protocol version %d", protocolVersion)
				}
				awaiting = idNewSession
				err = c.request(idNewSession, "session/new", map[string]any{"cwd": c.o.Dir, "mcpServers": []any{}})
			case idNewSession:
				var r struct {
					SessionID string `json:"sessionId"`
				}
				if json.Unmarshal(m.Result, &r) != nil || r.SessionID == "" {
					return errors.New("harness sent no session id")
				}
				c.session = r.SessionID
				setup.Stop()
				setupDone = nil
				awaiting = idPrompt
				c.prompting = true
				err = c.request(idPrompt, "session/prompt", map[string]any{"sessionId": c.session, "prompt": []any{map[string]any{"type": "text", "text": c.o.Prompt}}})
			case idPrompt:
				var r struct {
					StopReason string `json:"stopReason"`
				}
				if json.Unmarshal(m.Result, &r) != nil || r.StopReason == "" {
					return errors.New("harness sent no stop reason")
				}
				c.result.StopReason = clean(r.StopReason)
				if c.wrote && c.lastByte != '\n' {
					return c.emit("\n")
				}
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
}

func (c *client) emit(text string) error {
	if text == "" {
		return nil
	}
	c.wrote, c.lastByte = true, text[len(text)-1]
	select {
	case c.out <- text:
		return nil
	case <-c.ctx.Done():
		return c.ctx.Err()
	}
}

// incoming handles a request or notification from the agent.
func (c *client) incoming(m message) error {
	isRequest := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method == "session/update" && !isRequest:
		var p struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string          `json:"sessionUpdate"`
				Content json.RawMessage `json:"content"`
			} `json:"update"`
		}
		// Other updates give content other shapes; only message text is printed.
		if json.Unmarshal(m.Params, &p) != nil || !c.prompting || p.SessionID != c.session || p.Update.Kind != "agent_message_chunk" {
			return nil
		}
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p.Update.Content, &content) != nil || content.Type != "text" {
			return nil
		}
		return c.emit(content.Text)
	case m.Method == "session/request_permission" && isRequest:
		return c.queue(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": c.permission(m.Params)}})
	case isRequest:
		// No fs/ or terminal/ method was offered.
		return c.queue(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": methodNotFound, "message": "method not found"}})
	}
	return nil
}

// permission answers a request. Only with Allow, only for the running turn, and
// preferring the narrowest grant, an option is selected.
func (c *client) permission(params json.RawMessage) map[string]any {
	var p struct {
		SessionID string `json:"sessionId"`
		Options   []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if c.o.Allow && json.Unmarshal(params, &p) == nil && c.prompting && p.SessionID == c.session {
		for _, kind := range []string{"allow_once", "allow_always"} {
			for _, option := range p.Options {
				if option.Kind == kind && option.ID != "" {
					c.result.Approved++
					return map[string]any{"outcome": "selected", "optionId": option.ID}
				}
			}
		}
	}
	c.result.Refused++
	return map[string]any{"outcome": "cancelled"}
}

func rpcError(method string, code int, msg string) error {
	if code == authRequired {
		return fmt.Errorf("harness requires authentication (%s): sign in with the harness's own tool; sb handles no credentials", method)
	}
	return fmt.Errorf("harness returned an error to %s (code %d): %s", method, code, clean(msg))
}

// clean bounds agent-supplied text used in a diagnostic and removes controls.
func clean(s string) string {
	if len(s) > maxErrorLen {
		s = s[:maxErrorLen]
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[:len(s)-1]
		}
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

// SyncWriter serializes writes from the agent's stderr and the caller's own
// diagnostics to one destination.
type SyncWriter struct {
	mu sync.Mutex
	W  io.Writer
}

func (s *SyncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.W.Write(p)
}
