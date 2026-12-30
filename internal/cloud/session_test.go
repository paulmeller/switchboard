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
