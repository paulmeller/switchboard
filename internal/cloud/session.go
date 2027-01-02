package cloud

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unsafe"
)

const (
	maxOutput = 256 << 10
	// maxArrows bounds the key presses towards the trusting choice.
	maxArrows = 3
)

// trustInitialDelay lets claude finish mounting the trust dialog before the
// first key, and spaces retries: 2.1.357 resets the cursor during startup.
var trustInitialDelay = 500 * time.Millisecond

var (
	// ErrTrustRequired means claude asked to trust the folder without --trust.
	ErrTrustRequired = errors.New("claude asks to trust this folder: review the repository, then pass --trust")
	// ErrNotCreated means claude certainly created no session.
	ErrNotCreated = errors.New("claude failed without creating a cloud session")
	// ErrNotRun means claude was never started.
	ErrNotRun = errors.New("cannot start claude")
	// ErrTrustNotRoot means --trust was given below the repository root.
	ErrTrustNotRoot = errors.New("claude asks to trust this folder: --trust is only honoured when --cwd is the repository root")
)

// Session is what claude --cloud reports about the session it created.
type Session struct {
	Title, ID, URL string
}

// TrustPolicy decides how the folder-trust dialog is answered.
type TrustPolicy struct {
	// Allowed is the user's --trust.
	Allowed bool
	// AtRoot says the working directory is the canonical repository root.
	AtRoot bool
}

// Start runs argv in a pseudo-terminal until it reports a created session, then
// stops it. The process group is always torn down before returning. ctx bounds
// the wait.
func Start(ctx context.Context, path string, args, env []string, dir string, trust TrustPolicy) (Session, error) {
	master, slave, err := openPTY()
	if err != nil {
		return Session{}, fmt.Errorf("%w: cannot open a pseudo-terminal", ErrNotRun)
	}
	defer master.Close()
	// Wide enough that session URLs are not wrapped.
	size := struct{ rows, cols, x, y uint16 }{50, 500, 0, 0}
	_ = ioctl(slave, syscall.TIOCSWINSZ, unsafe.Pointer(&size))
	cmd := exec.Command(path, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	err = cmd.Start()
	slave.Close()
	if err != nil {
		return Session{}, ErrNotRun
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	finished := false
	defer func() {
		// The group outlives its leader if claude left helpers behind.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if !finished {
			select {
			case <-exited:
			case <-time.After(500 * time.Millisecond):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-exited
			}
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}()

	chunks := make(chan []byte)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(chunks)
		for {
			buf := make([]byte, 4096)
			n, err := master.Read(buf)
			if n > 0 {
				select {
				case chunks <- buf[:n]:
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	var raw []byte
	var session Session
	// ready follows the initial delay; retry says settle will send another arrow.
	// twoChoices says the dialog listed exactly the trusting and refusing choice
	// when the first arrow was sent.
	var answered, ready, retry, twoChoices bool
	var arrows int
	var key string
	var redraw []byte // output since the last arrow key
	var grace, drain, settle <-chan time.Time
	input := (<-chan []byte)(chunks)
	// result is used once no more output is wanted.
	var exitErr error
	result := func() (Session, error) {
		if s, _ := parseSession(Strip(raw), true); s.ID != "" {
			return s, nil
		}
		// The terminal can close before the exit is seen.
		if !finished {
			select {
			case exitErr = <-exited:
				finished, exited = true, nil
			case <-time.After(500 * time.Millisecond):
			}
		}
		// A failing exit status, not a signal, with no report of a session.
		var status *exec.ExitError
		if errors.As(exitErr, &status) && status.ExitCode() > 0 && status.ExitCode() < 128 && !strings.Contains(Strip(raw), "Created cloud session:") {
			return session, ErrNotCreated
		}
		return session, fmt.Errorf("claude exited without reporting a cloud session")
	}
	press := func(key string) error {
		if _, err := master.WriteString(key); err != nil {
			return errors.New("cannot answer the trust prompt")
		}
		return nil
	}
	enter := func() error {
		answered = true
		return press("\r")
	}
	arrow := func() error {
		arrows++
		redraw = nil
		return press(key)
	}
	// answer makes the first key press, once the cursor is known.
	answer := func() error {
		text := Strip(raw)
		switch highlighted(text) {
		case choiceTrust:
			return enter()
		case choiceRefuse:
			// Move only when both choices are on screen.
			if key = towardsTrust(text); key != "" {
				twoChoices = onlyTwoChoices(Strip(crlf.ReplaceAll(raw, []byte("\n"))))
				return arrow()
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			if s, _ := parseSession(Strip(raw), true); s.ID != "" {
				return s, nil
			}
			return Session{}, ctx.Err()
		case <-grace:
			return session, nil
		case <-drain:
			return result()
		case <-settle:
			settle = nil
			var err error
			switch {
			case arrows == 0:
				ready = true
				err = answer()
			case retry:
				retry = false
				err = arrow()
			default:
				// Anything but the three cases below gets no key.
				line := cursorText(Strip(redraw))
				switch {
				case choice(line) == choiceTrust:
					err = enter()
				// A cursor-only redraw does not reprint the choice it moved
				// to, which is certain only between two choices.
				case squash(line) == "" && twoChoices:
					err = enter()
				case choice(line) == choiceRefuse && arrows < maxArrows:
					// The cursor was put back: wait, then move again.
					retry, redraw = true, nil
					settle = time.After(trustInitialDelay)
				}
			}
			if err != nil {
				return Session{}, err
			}
		case exitErr = <-exited:
			finished, exited = true, nil
			settle = nil // nothing is left to answer
			drain = time.After(500 * time.Millisecond)
		case chunk, ok := <-input:
			if !ok {
				return result()
			}
			raw = append(raw, chunk...)
			if len(raw) > maxOutput {
				raw = raw[len(raw)-maxOutput:]
			}
			if session.ID != "" {
				continue
			}
			text := Strip(raw)
			if s, ok := parseSession(text, false); ok {
				// Give claude a moment to exit by itself.
				session, grace = s, time.After(2*time.Second)
				continue
			}
			if answered || strings.Contains(text, "Created cloud session:") {
				continue
			}
			if arrows > 0 {
				redraw = append(redraw, chunk...)
				// Let the redraw finish before reading it. A moved cursor
				// also calls off a pending retry.
				if strings.Contains(string(redraw), cursorMark) {
					retry = false
					settle = time.After(250 * time.Millisecond)
				}
				continue
			}
			if ready {
				if err := answer(); err != nil {
					return Session{}, err
				}
				continue
			}
			if settle != nil || !trustPrompt(text) {
				continue
			}
			switch {
			case !trust.Allowed:
				return Session{}, ErrTrustRequired
			case !trust.AtRoot:
				return Session{}, ErrTrustNotRoot
			}
			settle = time.After(trustInitialDelay)
		}
	}
}

func ioctl(f *os.File, request uintptr, arg unsafe.Pointer) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	if err := conn.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(arg))
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

var (
	// Cursor movement stands in for the spaces and newlines a TUI does not print.
	cursorRight = regexp.MustCompile(`\x1b\[[0-9]*[CG]`)
	cursorLine  = regexp.MustCompile(`\x1b\[[0-9;]*[ABEFHfd]`)
	escapes     = regexp.MustCompile(`\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b[()][0-9A-Za-z]|\x1b[^\[\]()]`)
)

// Strip removes ANSI escape sequences and control characters.
func Strip(b []byte) string {
	s := cursorRight.ReplaceAllString(string(b), " ")
	s = cursorLine.ReplaceAllString(s, "\n")
	s = escapes.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r':
			return '\n'
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
}

func squash(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

func trustPrompt(text string) bool {
	s := squash(text)
	return strings.Contains(s, "yes,itrustthisfolder") || strings.Contains(s, "trustthisfolder?") || strings.Contains(s, "quicksafetycheck")
}

const (
	choiceUnknown = iota
	choiceTrust
	choiceRefuse
)

var (
	// trustingChoice is the exact wording, matched on the squashed line: a wider
	// label is a different permission.
	trustingChoice = regexp.MustCompile(`^(\d\.)?yes,itrustthisfolder$`)
	// optionLike is a line that reads as a choice wherever it stands.
	optionLike = regexp.MustCompile(`^(\d+\.|yes)`)
	crlf       = regexp.MustCompile(`\r+\n`)
)

const cursorMark = "❯"

// choice classifies one line of the dialog, without its cursor mark.
func choice(line string) int {
	option := squash(line)
	switch {
	case trustingChoice.MatchString(option):
		return choiceTrust
	case strings.HasPrefix(strings.TrimLeft(option, "0123456789."), "no,"):
		return choiceRefuse
	}
	return choiceUnknown
}

// cursorText is the rest of the line after the last cursor mark.
func cursorText(text string) string {
	i := strings.LastIndex(text, cursorMark)
	if i < 0 {
		return ""
	}
	line, _, _ := strings.Cut(text[i+len(cursorMark):], "\n")
	return line
}

// highlighted reads the option on the line of the dialog's last cursor mark.
func highlighted(text string) int {
	return choice(cursorText(text))
}

// onlyTwoChoices reports whether the dialog offers the trusting and a refusing
// choice and nothing else. The options run from the start of the cursor's block
// of lines to the key hint; any other line there counts as another choice, as
// does a line elsewhere that reads like one. text has one newline per row.
func onlyTwoChoices(text string) bool {
	lines := strings.Split(text, "\n")
	cursor := -1
	for i, line := range lines {
		if strings.Contains(line, cursorMark) {
			cursor = i
		}
	}
	if cursor < 0 {
		return false
	}
	start := cursor
	for start > 0 && squash(lines[start-1]) != "" {
		start--
	}
	var trust, refuse, other int
	footer := false
	for i, line := range lines {
		option := squash(strings.Replace(line, cursorMark, "", 1))
		footer = footer || i > cursor && (strings.Contains(option, "entertoconfirm") || strings.Contains(option, "esctocancel"))
		listed := i >= start && !footer && option != ""
		switch kind := choice(option); {
		case kind == choiceTrust:
			trust++
		case kind == choiceRefuse:
			refuse++
		case listed || optionLike.MatchString(option):
			other++
		}
	}
	return trust == 1 && refuse == 1 && other == 0
}

// towardsTrust is the arrow key leading from the refusing choice to the trusting
// one, or empty unless both are listed.
func towardsTrust(text string) string {
	yes, no := -1, -1
	for i, line := range strings.Split(text, "\n") {
		switch choice(strings.Replace(line, cursorMark, "", 1)) {
		case choiceTrust:
			yes = i
		case choiceRefuse:
			no = i
		}
	}
	switch {
	case yes < 0 || no < 0:
		return ""
	case yes > no:
		return "\x1b[B"
	}
	return "\x1b[A"
}

var (
	sessionURL = regexp.MustCompile(`https://claude\.ai/code/(session_[A-Za-z0-9]+)`)
	teleportID = regexp.MustCompile(`--teleport\s+(session_[A-Za-z0-9]+)`)
)

// parseSession reads the report after "Created cloud session:". Unless complete,
// an id at the very end of the text may still be arriving and is not accepted.
func parseSession(text string, complete bool) (Session, bool) {
	_, after, ok := strings.Cut(text, "Created cloud session:")
	if !ok {
		return Session{}, false
	}
	title, rest, lined := strings.Cut(after, "\n")
	if !lined && !complete {
		return Session{}, false
	}
	s := Session{Title: strings.TrimSpace(title)}
	m := sessionURL.FindStringSubmatchIndex(rest)
	if m == nil {
		m = teleportID.FindStringSubmatchIndex(rest)
	}
	if m == nil || m[3] == len(rest) && !complete {
		return s, false
	}
	s.ID = rest[m[2]:m[3]]
	s.URL = "https://claude.ai/code/" + s.ID
	return s, true
}
