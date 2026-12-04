package rex

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runScript(t *testing.T, snippet, stdin string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log dir", "j.log")
	script := Script(filepath.Dir(log), log, snippet, stdin, time.Now())
	err := exec.Command("bash", "-c", script).Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	return code, string(b)
}

func TestScriptRealBash(t *testing.T) {
	code, log := runScript(t, "echo hi; exit 7", "")
	if code != 7 || !strings.Contains(log, "hi\n") || !strings.Contains(log, "=== run ") {
		t.Fatalf("code %d log %q", code, log)
	}
	if code, _ = runScript(t, "true", ""); code != 0 {
		t.Fatal(code)
	}
}

func TestQuoteRoundTrip(t *testing.T) {
	args := []string{"printf", "%s|", "a b", "it's", "$HOME `x` \"q\"", "l1\nl2"}
	code, log := runScript(t, Snippet(args), "")
	if code != 0 || !strings.Contains(log, "a b|it's|$HOME `x` \"q\"|l1\nl2|") {
		t.Fatalf("%d %q", code, log)
	}
	if Snippet([]string{"echo 1; echo 2"}) != "echo 1; echo 2" {
		t.Fatal("single arg must stay a snippet")
	}
}

func TestValidation(t *testing.T) {
	for s, want := range map[string]bool{"borderproof": true, "a-1": true, "": false, "-a": false, "A": false, "a_b": false} {
		if ValidSlug(s) != want {
			t.Fatalf("slug %q", s)
		}
	}
	for s, want := range map[string]bool{"x.y_z-1": true, "home": false, ".a": false, "A": false, "": false} {
		if ValidJob(s) != want {
			t.Fatalf("job %q", s)
		}
	}
}

func TestStoreAtomicAndPerms(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "sub", "s.json"), Server: "x"}
	if err := s.Update(func(f *File) error { f.Repos["a"] = &Repo{SessionID: "session:1", Jobs: map[string]*Job{}}; return nil }); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(s.Path)
	if info.Mode().Perm() != 0o600 {
		t.Fatal(info.Mode())
	}
	f, err := s.Load()
	if err != nil || f.Repos["a"].SessionID != "session:1" || f.Server != "x" {
		t.Fatal(f, err)
	}
}
