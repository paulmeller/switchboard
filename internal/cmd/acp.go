package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"switchboard/internal/provider"
)

var acpLineLimit = 32 * 1024 * 1024

type acpSession struct {
	cwd       string
	history   string
	cancel    context.CancelFunc
	cancelled bool
}
type acpServer struct {
	mu       sync.Mutex
	writes   sync.Mutex
	diag     sync.Mutex
	sessions map[string]*acpSession
	app      *App
	cli      CLI
	wg       sync.WaitGroup
	closing  atomic.Bool
}

func (s *acpServer) send(v any) {
	if s.closing.Load() {
		return
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	_ = json.NewEncoder(s.app.Out).Encode(v)
}

func (s *acpServer) reply(id json.RawMessage, result any, code int, messages ...string) {
	m := map[string]any{"jsonrpc": "2.0", "id": id}
	if code != 0 {
		message := map[int]string{-32601: "method not found", -32602: "invalid params", -32603: "internal error"}[code]
		if len(messages) > 0 {
			message = messages[0]
		}
		m["error"] = map[string]any{"code": code, "message": message}
	} else {
		m["result"] = result
	}
	s.send(m)
}

func (s *acpServer) chunk(id, text string) {
	s.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": id, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}}})
}

type acpDiag struct{ s *acpServer }

func (w acpDiag) Write(p []byte) (int, error) {
	w.s.diag.Lock()
	defer w.s.diag.Unlock()
	return w.s.app.Err.Write(p)
}

type acpWriter struct {
	s       *acpServer
	id      string
	output  provider.Tail
	pending []byte
}

func (w *acpWriter) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	if w.s.sessions[w.id].cancelled {
		return len(p), nil
	}
	_, _ = w.output.Write(p)
	data := append(w.pending, p...)
	end := len(data)
	start := end
	for start > 0 {
		start--
		if utf8.RuneStart(data[start]) {
			if !utf8.FullRune(data[start:]) {
				end = start
			}
			break
		}
	}
	if end > 0 {
		w.s.chunk(w.id, string(data[:end]))
	}
	w.pending = append(w.pending[:0], data[end:]...)
	return len(p), nil
}

func (w *acpWriter) flush() {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	if w.s.sessions[w.id].cancelled {
		w.pending = nil
		return
	}
	if len(w.pending) > 0 {
		w.s.chunk(w.id, strings.ToValidUTF8(string(w.pending), "�"))
		w.pending = nil
	}
}

func (a *App) serveACP(c CLI) int {
	s := &acpServer{sessions: map[string]*acpSession{}, app: a, cli: c}
	in := a.In
	if in == nil {
		in = os.Stdin
	}
	type lineResult struct {
		data      []byte
		oversized bool
		err       error
	}
	lines := make(chan lineResult)
	readerDone := make(chan struct{})
	defer close(readerDone)
	deliver := func(line lineResult) bool {
		select {
		case lines <- line:
			return true
		case <-readerDone:
			return false
		}
	}
	go func() {
		reader := bufio.NewReader(in)
		for {
			var line []byte
			oversized := false
			for {
				part, prefix, err := reader.ReadLine()
				if !oversized {
					if len(line)+len(part) > acpLineLimit {
						oversized = true
						line = nil
					} else {
						line = append(line, part...)
					}
				}
				if err != nil {
					if err != io.EOF || len(line) == 0 && !oversized {
						deliver(lineResult{err: err})
						return
					}
					prefix = false
				}
				if !prefix {
					if !deliver(lineResult{data: line, oversized: oversized}) {
						return
					}
					if err != nil {
						deliver(lineResult{err: err})
						return
					}
					break
				}
			}
		}
	}()
	signals := a.acpSignals
	if signals == nil {
		signals = make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer signal.Stop(signals)
	}
	exitCode := 0
serve:
	for {
		var line lineResult
		select {
		case sig := <-signals:
			if n, ok := sig.(syscall.Signal); ok {
				exitCode = 128 + int(n)
			} else {
				exitCode = 1
			}
			break serve
		case line = <-lines:
		}
		if line.err != nil {
			if line.err != io.EOF {
				fmt.Fprintln(a.Err, "sb: acp read error")
				exitCode = 1
			}
			break
		}
		if line.oversized {
			s.reply(nil, nil, -32600, "request too large")
			continue
		}
		var req mcpRequest
		if json.Unmarshal(line.data, &req) != nil {
			s.send(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
			continue
		}
		notification := len(req.ID) == 0 || string(req.ID) == "null"
		if req.Method == "session/cancel" {
			var p struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(req.Params, &p) == nil {
				s.mu.Lock()
				if session := s.sessions[p.SessionID]; session != nil && session.cancel != nil {
					session.cancelled = true
					session.cancel()
				}
				s.mu.Unlock()
			}
			continue
		}
		if notification {
			continue
		}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion int `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &p) != nil || p.ProtocolVersion < 1 {
				s.reply(req.ID, nil, -32602)
				continue
			}
			s.reply(req.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": false, "promptCapabilities": map[string]any{"image": false, "audio": false, "embeddedContext": false}}, "agentInfo": map[string]any{"name": "switchboard", "title": "switchboard (sb)", "version": Version}, "authMethods": []any{}}, 0)
		case "session/new":
			var p struct {
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(req.Params, &p) != nil || !filepath.IsAbs(p.Cwd) {
				s.reply(req.ID, nil, -32602)
				continue
			}
			st, err := os.Stat(p.Cwd)
			if err != nil || !st.IsDir() {
				s.reply(req.ID, nil, -32602)
				continue
			}
			var b [16]byte
			if _, err = rand.Read(b[:]); err != nil {
				s.reply(req.ID, nil, -32603)
				continue
			}
			id := "sess_" + hex.EncodeToString(b[:])
			s.mu.Lock()
			s.sessions[id] = &acpSession{cwd: p.Cwd}
			s.mu.Unlock()
			s.reply(req.ID, map[string]any{"sessionId": id}, 0)
		case "session/prompt":
			var p struct {
				SessionID *string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			}
			if json.Unmarshal(req.Params, &p) != nil || p.SessionID == nil {
				s.reply(req.ID, nil, -32602)
				continue
			}
			var parts []string
			for _, v := range p.Prompt {
				if v.Type == "text" && strings.TrimSpace(v.Text) != "" {
					parts = append(parts, v.Text)
				}
			}
			task := strings.Join(parts, "\n\n")
			s.mu.Lock()
			session := s.sessions[*p.SessionID]
			if session == nil {
				s.mu.Unlock()
				s.send(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32002, "message": "session not found", "data": map[string]any{"sessionId": *p.SessionID}}})
				continue
			}
			if session.cancel != nil {
				s.mu.Unlock()
				s.reply(req.ID, nil, -32602, "session busy: a prompt is already running")
				continue
			}
			if task == "" {
				s.mu.Unlock()
				s.reply(req.ID, nil, -32602)
				continue
			}
			ctx, cancel := context.WithCancel(context.Background())
			session.cancel = cancel
			session.cancelled = false
			history := session.history
			cwd := session.cwd
			s.mu.Unlock()
			s.wg.Add(1)
			go func(id json.RawMessage, sessionID, task, history, cwd string, session *acpSession) {
				defer s.wg.Done()
				defer cancel()
				prompt := task
				if history != "" {
					prompt = "Previous conversation:\n" + history + "\n\nNew request:\n" + task
				}
				writer := &acpWriter{s: s, id: sessionID}
				sub := *a
				sub.Out = writer
				sub.Err = acpDiag{s}
				sub.In = bytes.NewReader(nil)
				terminal := false
				sub.Terminal = &terminal
				sub.acpContext = ctx
				sub.acpDir = cwd
				var failure string
				sub.acpFail = &failure
				args := []string{}
				if c.Config != "" {
					args = append(args, "--config", c.Config)
				}
				if c.NoLog {
					args = append(args, "--no-log")
				}
				if c.Account != "" {
					args = append(args, "--account", c.Account)
				}
				args = append(args, "exec", "--", prompt)
				code := sub.Run(args)
				writer.flush()
				s.mu.Lock()
				cancelled := session.cancelled
				if !cancelled {
					session.history += "User: " + task + "\n"
					if code == 0 {
						session.history += "Assistant: " + string(writer.output.Bytes()) + "\n"
					}
					limit := 8192
					if conf, err := sub.loadUnpinnedConfig(c); err == nil {
						limit = conf.Handoff.BriefingMaxBytes
					}
					if len(session.history) > limit {
						session.history = strings.ToValidUTF8(session.history[len(session.history)-limit:], "")
					}
				}
				session.cancel = nil
				s.mu.Unlock()
				if cancelled {
					s.reply(id, map[string]any{"stopReason": "cancelled"}, 0)
				} else if code != 0 {
					message := fmt.Sprintf("sb: routed run failed (exit %d)", code)
					if failure != "" {
						message += ": " + strings.TrimPrefix(failure, "sb: ")
					}
					s.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": message}})
				} else {
					s.reply(id, map[string]any{"stopReason": "end_turn"}, 0)
				}
			}(append(json.RawMessage(nil), req.ID...), *p.SessionID, task, history, cwd, session)
		default:
			s.reply(req.ID, nil, -32601)
		}
	}
	s.closing.Store(true)
	s.mu.Lock()
	for _, session := range s.sessions {
		if session.cancel != nil {
			session.cancelled = true
			session.cancel()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
	return exitCode
}

var _ io.Writer = (*acpWriter)(nil)
