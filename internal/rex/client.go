// Package rex drives the Rex terminal multiplexer CLI and keeps the local
// repo/job -> Rex ID map. Rex labels are not unique, so IDs are authoritative.
package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

var ErrNotFound = errors.New("not found in rex")

type Session struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
}
type Window struct {
	ID    string `json:"window_id"`
	Label string `json:"label"`
}
type Block struct {
	ID       string `json:"block_id"`
	WindowID string `json:"window_id"`
}
type WindowRef struct {
	WindowID string
	BlockID  string
}

// WaitStatus is the normalized outcome of `rex wait`.
type WaitStatus int

const (
	Exited WaitStatus = iota
	Running
	Gone
)

type WaitResult struct {
	Status WaitStatus
	Code   int
}

// API is the subset of Rex used by switchboard.
type API interface {
	Sessions() ([]Session, error)
	NewSession(label, cwd string) (sessionID, homeWindowID string, err error)
	NewWindow(sessionID, label, cwd string, argv []string) (WindowRef, error)
	Windows(sessionID string) ([]Window, error)
	Blocks(sessionID string) ([]Block, error)
	Wait(blockID string, d time.Duration) (WaitResult, error)
	CloseWindow(sessionID, windowID string) error
	RenameWindow(sessionID, windowID, label string) error
	MoveWindow(srcSessionID, windowID, dstSessionID string) error
	KillSession(sessionID string) error
}

// Client invokes the rex binary. Server and autostart flags are always passed.
type Client struct {
	Bin, Server string
	Env         []string
}

func (c Client) run(ctx context.Context, args ...string) (stdout, stderr string, code int, err error) {
	full := append([]string{"--autostart=false", "-S", c.Server}, args...)
	cmd := exec.CommandContext(ctx, c.Bin, full...)
	if c.Env != nil {
		cmd.Env = c.Env
	}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return o.String(), e.String(), ee.ExitCode(), nil
	}
	if err != nil {
		return "", "", -1, fmt.Errorf("cannot run rex")
	}
	return o.String(), e.String(), 0, nil
}

// Read-only calls are retried on transient failures; mutating calls never are.
const readAttempts = 3

var retryDelay = 300 * time.Millisecond

func readOnly(args []string) bool {
	switch {
	case len(args) >= 1 && args[0] == "ls":
		return true
	case len(args) >= 2 && (args[0] == "window" || args[0] == "block") && args[1] == "ls":
		return true
	}
	return false
}

// call runs a bounded command and decodes JSON into out when out != nil.
// Raw subprocess output is never forwarded in errors.
func (c Client) call(out any, args ...string) error {
	attempts := 1
	if readOnly(args) {
		attempts = readAttempts
	}
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(retryDelay)
		}
		if err = c.callOnce(out, args...); err == nil || errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return err
}

func (c Client) callOnce(out any, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	so, _, code, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	if code == 3 {
		return ErrNotFound
	}
	if code != 0 {
		return fmt.Errorf("rex %s failed (exit %d)", args[0], code)
	}
	if out != nil && json.Unmarshal([]byte(so), out) != nil {
		return fmt.Errorf("rex %s returned unexpected output", args[0])
	}
	return nil
}

func (c Client) Sessions() ([]Session, error) {
	var v struct {
		Sessions []Session `json:"sessions"`
	}
	err := c.call(&v, "ls", "--json")
	return v.Sessions, err
}

func (c Client) NewSession(label, cwd string) (string, string, error) {
	var v struct {
		SessionID string `json:"session_id"`
		Initial   []struct {
			WindowID string `json:"window_id"`
		} `json:"initial_windows"`
	}
	if err := c.call(&v, "new", label, "--window", "home", "--cwd", cwd, "--keep-open", "--json"); err != nil {
		return "", "", err
	}
	if v.SessionID == "" {
		return "", "", errors.New("rex new returned no session id")
	}
	home := ""
	if len(v.Initial) > 0 {
		home = v.Initial[0].WindowID
	}
	return v.SessionID, home, nil
}

func (c Client) NewWindow(sid, label, cwd string, argv []string) (WindowRef, error) {
	var v struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	args := append([]string{"window", "new", "-s", sid, label, "--cwd", cwd, "--keep-open", "--json", "--"}, argv...)
	if err := c.call(&v, args...); err != nil {
		return WindowRef{}, err
	}
	if v.WindowID == "" || len(v.BlockIDs) == 0 {
		return WindowRef{}, errors.New("rex window new returned no ids")
	}
	return WindowRef{v.WindowID, v.BlockIDs[0]}, nil
}

func (c Client) Windows(sid string) ([]Window, error) {
	var v struct {
		Windows []Window `json:"windows"`
	}
	err := c.call(&v, "window", "ls", "-s", sid, "--json")
	return v.Windows, err
}

func (c Client) Blocks(sid string) ([]Block, error) {
	var v struct {
		Blocks []Block `json:"blocks"`
	}
	err := c.call(&v, "block", "ls", "-s", sid, "--json")
	return v.Blocks, err
}

// Wait with d == 0 blocks until the child exits. The JSON exit_code wins;
// exit 1 plus a timeout message means still running; exit 3 means gone.
func (c Client) Wait(block string, d time.Duration) (WaitResult, error) {
	ctx := context.Background()
	args := []string{"wait", "--json"}
	if d > 0 {
		args = append(args, "--for", d.String())
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d+30*time.Second)
		defer cancel()
	}
	attempts := 1
	if d > 0 {
		attempts = readAttempts // bounded --for polls are read-only
	}
	var so, se string
	var code int
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(retryDelay)
		}
		if so, se, code, err = c.run(ctx, append(args, block)...); err != nil {
			continue
		}
		if code == 0 || code == 3 || (code == 1 && strings.Contains(se, "timed out")) || waitExit(so) {
			break
		}
	}
	if err != nil {
		return WaitResult{}, err
	}
	var v struct {
		ExitCode *int `json:"exit_code"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(so)), &v) == nil && v.ExitCode != nil {
		return WaitResult{Exited, *v.ExitCode}, nil
	}
	switch {
	case code == 3:
		return WaitResult{Status: Gone}, nil
	case code == 1 && strings.Contains(se, "timed out"):
		return WaitResult{Status: Running}, nil
	}
	return WaitResult{}, fmt.Errorf("rex wait failed (exit %d)", code)
}

func (c Client) CloseWindow(sid, wid string) error {
	return c.call(nil, "window", "close", "-s", sid, wid)
}

func (c Client) RenameWindow(sid, wid, label string) error {
	return c.call(nil, "window", "rename", "-s", sid, wid, label)
}

func (c Client) MoveWindow(src, wid, dst string) error {
	return c.call(nil, "window", "move", "-s", src, wid, "--to", dst)
}

func (c Client) KillSession(sid string) error { return c.call(nil, "session", "kill", sid) }

func waitExit(so string) bool {
	var v struct {
		ExitCode *int `json:"exit_code"`
	}
	return json.Unmarshal([]byte(strings.TrimSpace(so)), &v) == nil && v.ExitCode != nil
}
