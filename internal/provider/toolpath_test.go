package provider

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func fakeBin(t *testing.T, path string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLookTool(t *testing.T) {
	home, account, grokHome, bin := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	check := func(tool string, env []string, want string) {
		t.Helper()
		got, err := LookTool(tool, home, env)
		if got != want || (err == nil) != (want != "") {
			t.Fatalf("LookTool(%s) = %q, %v; want %q", tool, got, err, want)
		}
	}
	check("grok", nil, "")

	// Non-executable files and directories are ignored.
	installed := fakeBin(t, filepath.Join(home, ".grok", "bin", "grok"), 0o600)
	if os.Mkdir(filepath.Join(home, ".grok", "bin", "grok.exe"), 0o700) != nil {
		t.Fatal("mkdir")
	}
	check("grok", nil, "")
	if os.Chmod(installed, 0o700) != nil {
		t.Fatal("chmod")
	}
	check("grok", nil, installed)
	// An isolated account without its own install shares the user's.
	check("grok", []string{"HOME=" + account}, installed)
	own := fakeBin(t, filepath.Join(account, ".grok", "bin", "grok.exe"), 0o700)
	check("grok", []string{"HOME=" + account}, own)
	// GROK_HOME is the grok folder itself, so no extra .grok level.
	fakeBin(t, filepath.Join(grokHome, ".grok", "bin", "grok"), 0o700)
	check("grok", []string{"HOME=" + account, "GROK_HOME=" + grokHome}, own)
	preferred := fakeBin(t, filepath.Join(grokHome, "bin", "grok"), 0o700)
	check("grok", []string{"HOME=" + account, "GROK_HOME=" + grokHome}, preferred)

	// Relative directories never resolve.
	t.Chdir(home)
	if got, err := LookTool("grok", ".", []string{"HOME=.", "GROK_HOME=."}); err == nil {
		t.Fatal("relative root", got)
	}

	// Other tools are PATH only.
	fakeBin(t, filepath.Join(home, ".grok", "bin", "codex"), 0o700)
	check("codex", nil, "")

	onPath := fakeBin(t, filepath.Join(bin, "grok"), 0o700)
	check("grok", []string{"GROK_HOME=" + grokHome}, onPath)
}

func TestGrokFallbackLaunchAndStatus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	isolated := DefaultGrok()
	isolated.Home = "~/profile"
	live := Live{Home: home, Env: []string{"HOME=" + home}}
	var got string
	run := func(path string, _, _ []string) (int, error) { got = path; return 0, nil }

	if _, err := Launch(DefaultGrok(), nil, home, live.Env, false, run); err == nil || err.Error() != MissingTool("grok") || got != "" {
		t.Fatal("missing launch", err)
	}
	if s := live.Status(context.Background(), DefaultGrok()); s.Error == nil || *s.Error != MissingTool("grok") {
		t.Fatal("missing status")
	}
	want := fakeBin(t, filepath.Join(home, ".grok", "bin", "grok"), 0o700)
	for _, spec := range []Spec{DefaultGrok(), isolated} {
		got = ""
		if _, err := Launch(spec, nil, home, live.Env, false, run); err != nil || got != want {
			t.Fatal("fallback launch", got, err)
		}
		if s := live.Status(context.Background(), spec); s.Error != nil || s.LoginOK == nil || *s.LoginOK {
			t.Fatal("fallback status")
		}
	}
}
