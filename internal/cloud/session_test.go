package cloud

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const created = `printf '\033[32mCreated cloud session:\033[0m Fix tests\r\nView: https://claude.ai/code/session_01AbC?m=0\r\nResume with: claude --teleport session_01AbC\r\n'`

const dialog = `printf 'Quick safety check: is this a project you created or one you trust?\r\n'
`

func TestMain(m *testing.M) {
	if stage := os.Getenv("SB_TEST_CRASH"); stage != "" {
		crash(os.Getenv("SB_TEST_CRASH_PATH"), stage)
	}
	trustInitialDelay = 50 * time.Millisecond
	os.Exit(m.Run())
}

func fakeClaude(t *testing.T, body string) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

func start(t *testing.T, body string, trust TrustPolicy, timeout time.Duration) (Session, string, error) {
	t.Helper()
	path, dir := fakeClaude(t, body)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	s, err := Start(ctx, path, []string{"--cloud", "task"}, os.Environ(), dir, trust)
	return s, dir, err
}

func TestStartReportsSession(t *testing.T) {
	want := Session{Title: "Fix tests", ID: "session_01AbC", URL: "https://claude.ai/code/session_01AbC"}
	// Both a claude that exits and one that stays open.
	for _, body := range []string{"test -t 0 && test -t 1 || exit 9\n" + created, created + "\nsleep 60"} {
		began := time.Now()
		got, _, err := start(t, body, TrustPolicy{}, 20*time.Second)
		if err != nil || got != want || time.Since(began) > 10*time.Second {
			t.Fatal(got, err)
		}
	}
}

func TestStartTrustPrompt(t *testing.T) {
	yesFirst := dialog + `printf '\033[1m❯\033[1C1.\033[1CYes,\033[1CI\033[1Ctrust\033[1Cthis\033[1Cfolder\033[0m\r\n  2. No, exit\r\n'
read answer; echo answered > answered
` + created
	noFirst := dialog + `stty raw -echo
printf '  Yes, I trust this folder\r\n❯ No, exit\r\n'
dd bs=1 count=3 of=arrow 2>/dev/null
printf '❯ Yes, I trust this folder\r\n  No, exit\r\n'
dd bs=1 count=1 of=answered 2>/dev/null
` + created
	allowed := TrustPolicy{Allowed: true, AtRoot: true}
	for name, body := range map[string]string{"cursor on yes": yesFirst, "cursor on no": noFirst} {
		t.Run(name, func(t *testing.T) {
			got, dir, err := start(t, body, allowed, 20*time.Second)
			if err != nil || got.ID != "session_01AbC" {
				t.Fatal(got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "answered")); err != nil {
				t.Fatal("not answered")
			}
			if name == "cursor on no" {
				if b, _ := os.ReadFile(filepath.Join(dir, "arrow")); string(b) != "\x1b[A" {
					t.Fatalf("arrow %q", b)
				}
			}
		})
	}
	for name, tc := range map[string]struct {
		policy TrustPolicy
		want   error
	}{
		"no --trust": {TrustPolicy{AtRoot: true}, ErrTrustRequired},
		"below root": {TrustPolicy{Allowed: true}, ErrTrustNotRoot},
	} {
		t.Run(name, func(t *testing.T) {
			_, dir, err := start(t, yesFirst, tc.policy, 20*time.Second)
			if !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "answered")); err == nil {
				t.Fatal("answered without permission")
			}
		})
	}
}

// The dialog of Claude Code 2.1.357, which lists the refusing choice first.
const refuseFirstDialog = `stty raw -echo
printf '  Trust this folder?\r\n\r\n  /path/to/repo\r\n\r\n  Files here can run code without asking.\r\n  Learn more: https://code.claude.com/docs/en/permissions\r\n\r\n  ❯ No, exit\r\n    Yes, I trust this folder\r\n\r\n  enter to confirm · esc to cancel\r\n'
`

func TestStartTrustRefuseFirst(t *testing.T) {
	allowed := TrustPolicy{Allowed: true, AtRoot: true}
	for name, redraw := range map[string]string{
		"full redraw": `printf '\033[4A\r    No, exit\033[K\r\n  ❯ Yes, I trust this folder\033[K\r\n'`,
		"cursor only": `printf '\033[4A\r  \033[1B\r  ❯\033[3B\r'`,
		// The mark is drawn first, then the line it left is reprinted.
		"old line reprinted": `printf '\033[3A\r  ❯\033[1A\r    No, exit'`,
		"split redraw":       `printf '\033[3A\r  ❯'; sleep 0.05; printf ' Yes, I trust this folder\r\n'`,
	} {
		t.Run(name, func(t *testing.T) {
			body := refuseFirstDialog + `dd bs=1 count=3 of=arrow 2>/dev/null
` + redraw + `
dd bs=1 count=1 of=answered 2>/dev/null
` + created
			got, dir, err := start(t, body, allowed, 20*time.Second)
			if err != nil || got.ID != "session_01AbC" {
				t.Fatal(got, err)
			}
			for file, want := range map[string]string{"arrow": "\x1b[B", "answered": "\r"} {
				if b, _ := os.ReadFile(filepath.Join(dir, file)); string(b) != want {
					t.Fatalf("%s %q", file, b)
				}
			}
		})
	}
	t.Run("no --trust", func(t *testing.T) {
		_, dir, err := start(t, refuseFirstDialog+"dd bs=1 count=1 of=typed 2>/dev/null", TrustPolicy{AtRoot: true}, 20*time.Second)
		if !errors.Is(err, ErrTrustRequired) {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "typed")); len(b) != 0 {
			t.Fatalf("typed %q", b)
		}
	})
	// No Enter unless the cursor is seen to leave the refusing choice.
	for name, redraw := range map[string]string{
		"arrow ignored":    `:`,
		"unrelated output": `printf '\033]0;claude\007.'`,
	} {
		t.Run(name, func(t *testing.T) {
			body := refuseFirstDialog + `dd bs=1 count=3 of=arrow 2>/dev/null
` + redraw + `
dd bs=1 count=1 of=answered 2>/dev/null`
			_, dir, err := start(t, body, allowed, time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "answered")); len(b) != 0 {
				t.Fatalf("typed %q", b)
			}
		})
	}
	t.Run("one choice", func(t *testing.T) {
		body := dialog + `stty raw -echo
printf '❯ No, exit\r\n'
dd bs=1 count=1 of=typed 2>/dev/null`
		_, dir, err := start(t, body, allowed, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "typed")); len(b) != 0 {
			t.Fatalf("typed %q", b)
		}
	})
}

// Only the exact wording is the trusting choice, and after an arrow key Enter
// needs the cursor seen on it, or a cursor-only redraw between two choices.
func TestStartTrustExactChoice(t *testing.T) {
	allowed := TrustPolicy{Allowed: true, AtRoot: true}
	const (
		cursorOnly = `printf '\033[4A\r  \033[1B\r  ❯\033[3B\r'`
		footer     = `\r\n\r\n  enter to confirm · esc to cancel\r\n`
	)
	show := func(options string) string {
		return "stty raw -echo\nprintf '  Trust this folder?\\r\\n\\r\\n" + options + footer + "'\n"
	}
	// run reports what was typed after the dialog: the arrow, then the answer.
	run := func(t *testing.T, options, redraw string) (string, string) {
		t.Helper()
		body := show(options) + `dd bs=1 count=3 of=arrow 2>/dev/null
` + redraw + `
dd bs=1 count=1 of=answered 2>/dev/null`
		_, dir, err := start(t, body, allowed, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		arrow, _ := os.ReadFile(filepath.Join(dir, "arrow"))
		answered, _ := os.ReadFile(filepath.Join(dir, "answered"))
		return string(arrow), string(answered)
	}
	for name, label := range map[string]string{
		"wider folders": "Yes, I trust this folder and parent directories",
		"wider grant":   "Trust this folder and bypass permissions",
		"old wording":   "Trust this folder",
	} {
		t.Run(name+" highlighted", func(t *testing.T) {
			body := show("  ❯ "+label+`\r\n    No, exit`) + "dd bs=1 count=1 of=typed 2>/dev/null"
			_, dir, err := start(t, body, allowed, time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "typed")); len(b) != 0 {
				t.Fatalf("typed %q", b)
			}
		})
		// No arrow either: the exact choice is not on screen.
		t.Run(name+" second", func(t *testing.T) {
			body := show(`  ❯ No, exit\r\n    `+label) + "dd bs=1 count=1 of=typed 2>/dev/null"
			_, dir, err := start(t, body, allowed, time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "typed")); len(b) != 0 {
				t.Fatalf("typed %q", b)
			}
		})
	}
	const (
		three      = `  ❯ No, exit\r\n    Trust this folder and bypass permissions\r\n    Yes, I trust this folder`
		threeAfter = `  ❯ No, exit\r\n    Yes, I trust this folder\r\n\r\n    Open in safe mode`
		threeAbove = `    Yes, for every folder\r\n\r\n  ❯ No, exit\r\n    Yes, I trust this folder`
	)
	for name, tc := range map[string]struct{ options, redraw string }{
		"onto a third option": {three, `printf '\033[2A\r    No, exit\r\n  ❯ Trust this folder and bypass permissions\r\n'`},
		"onto unknown text":   {`  ❯ No, exit\r\n    Yes, I trust this folder`, `printf '\033[1A\r  ❯ Something else\r\n'`},
		"cursor only, three":  {three, cursorOnly},
		"cursor only, later":  {threeAfter, cursorOnly},
		"cursor only, above":  {threeAbove, cursorOnly},
	} {
		t.Run(name, func(t *testing.T) {
			if arrow, answered := run(t, tc.options, tc.redraw); arrow != "\x1b[B" || answered != "" {
				t.Fatalf("arrow %q answered %q", arrow, answered)
			}
		})
	}
}

// Claude Code 2.1.357 puts the cursor back on the refusing choice when its
// startup finishes, undoing an arrow sent too early.
func TestStartTrustCursorReset(t *testing.T) {
	allowed := TrustPolicy{Allowed: true, AtRoot: true}
	const (
		toYes = `printf '\033[4A\r    No, exit\033[K\r\n  ❯ Yes, I trust this folder\033[K\r\n\033[2B'`
		toNo  = `printf '\033[4A\r  ❯ No, exit\033[K\r\n    Yes, I trust this folder\033[K\r\n\033[2B'`
	)
	read := func(dir, file string) string {
		b, _ := os.ReadFile(filepath.Join(dir, file))
		return string(b)
	}
	t.Run("recovers", func(t *testing.T) {
		// Nothing may be typed for the first 200ms of the dialog.
		old := trustInitialDelay
		trustInitialDelay = 600 * time.Millisecond
		t.Cleanup(func() { trustInitialDelay = old })
		body := refuseFirstDialog + `stty min 0 time 2
dd bs=3 count=1 of=early 2>/dev/null
stty min 1 time 0
dd bs=1 count=3 of=arrow1 2>/dev/null
` + toYes + `
sleep 0.15
` + toNo + `
dd bs=1 count=3 of=arrow2 2>/dev/null
` + toYes + `
dd bs=1 count=1 of=answered 2>/dev/null
` + created
		got, dir, err := start(t, body, allowed, 20*time.Second)
		if err != nil || got.ID != "session_01AbC" {
			t.Fatal(got, err)
		}
		for file, want := range map[string]string{"early": "", "arrow1": "\x1b[B", "arrow2": "\x1b[B", "answered": "\r"} {
			if b := read(dir, file); b != want {
				t.Fatalf("%s %q", file, b)
			}
		}
	})
	t.Run("gives up", func(t *testing.T) {
		body := refuseFirstDialog + `for i in 1 2 3; do
dd bs=1 count=3 2>/dev/null >>arrows
` + toNo + `
done
dd bs=1 count=1 of=extra 2>/dev/null`
		_, dir, err := start(t, body, allowed, 3*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if b := read(dir, "arrows"); b != strings.Repeat("\x1b[B", 3) {
			t.Fatalf("arrows %q", b)
		}
		if b := read(dir, "extra"); b != "" {
			t.Fatalf("typed %q", b)
		}
	})
}

// Anything that is not the trust dialog with a known cursor gets no key press.
func TestStartNeverTypesBlind(t *testing.T) {
	for name, body := range map[string]string{
		"other prompt": `printf 'Choose a theme\r\n❯ 1. Dark\r\n'`,
		"no cursor":    dialog + `printf 'Yes, I trust this folder\r\n'`,
		"wider trust":  dialog + `printf '❯ Yes, I trust this repository and my home folder\r\n'`,
	} {
		t.Run(name, func(t *testing.T) {
			body += "\nsleep 60 & echo $! > pid\nread answer; echo answered > answered; wait"
			_, dir, err := start(t, body, TrustPolicy{Allowed: true, AtRoot: true}, time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "answered")); err == nil {
				t.Fatal("typed into an unknown prompt")
			}
			// The whole process group is gone, or a zombie awaiting its reaper.
			raw, _ := os.ReadFile(filepath.Join(dir, "pid"))
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal("no child pid")
			}
			for deadline := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
				stat, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
				if strings.Contains(string(stat), ") Z ") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("child survived teardown")
				}
			}
		})
	}
}

func TestStartWithoutSession(t *testing.T) {
	_, _, err := start(t, "echo 'private failure detail'; exit 1", TrustPolicy{}, 20*time.Second)
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
}

func TestStripAndParseSession(t *testing.T) {
	text := Strip([]byte("\x1b]0;title\x07\x1b[2J\x1b[38;5;2mCreated\x1b[1Ccloud\x1b[1Csession:\x1b[0m A b\x1b[2;1HView: https://claude.ai/code/session_9Z\x1b[K"))
	if strings.Contains(text, "\x1b") || !strings.Contains(text, "Created cloud session: A b\nView:") {
		t.Fatalf("%q", text)
	}
	// An id at the very end may be cut off mid-write.
	if _, ok := parseSession(text, false); ok {
		t.Fatal("accepted a partial id")
	}
	if s, ok := parseSession(text, true); !ok || s.ID != "session_9Z" || s.Title != "A b" {
		t.Fatal(s, ok)
	}
	if _, ok := parseSession("https://claude.ai/code/session_echoed\n", true); ok {
		t.Fatal("accepted a URL without the creation report")
	}
}
