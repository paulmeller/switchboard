package usage

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"switchboard/internal/provider"
)

// envRecorder puts fake CLIs on PATH that only record their environment to
// $RECORD/<tool> and fail. It returns a reader that consumes the record.
func envRecorder(t *testing.T, record string) func(tool string) map[string]string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		script := "#!/bin/sh\n/usr/bin/env > \"$RECORD/${0##*/}\"\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return func(tool string) map[string]string {
		t.Helper()
		path := filepath.Join(record, tool)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("fake did not run", tool)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				env[k] = v
			}
		}
		return env
	}
}

func TestGrokUsageSeesMappedHome(t *testing.T) {
	home, record := t.TempDir(), t.TempDir()
	read := envRecorder(t, record)
	profile := filepath.Join(home, "profile")
	reg := provider.NewRegistry([]provider.Spec{{Account: provider.Account{Tool: "grok", Profile: "work"}, Home: profile}})
	env := []string{"HOME=" + home, "RECORD=" + record}
	_, _ = Live(home, env, reg, Options{}).Read(context.Background(), "grok", "work")
	if got := read("grok")["HOME"]; got != profile {
		t.Fatalf("grok usage HOME = %q, want the account home %q", got, profile)
	}
}

func TestLaunchStatusUsageShareEnvMapping(t *testing.T) {
	home, record := t.TempDir(), t.TempDir()
	read := envRecorder(t, record)
	profile := filepath.Join(home, "profile")
	if err := os.Mkdir(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	specs := []provider.Spec{
		{Account: provider.Account{Tool: "claude", Profile: "work"}, ConfigDir: profile},
		{Account: provider.Account{Tool: "codex", Profile: "work"}, Home: profile},
		{Account: provider.Account{Tool: "agy", Profile: "work"}, Home: profile},
		{Account: provider.Account{Tool: "grok", Profile: "work"}, Home: profile},
	}
	reg := provider.NewRegistry(specs)
	env := []string{"HOME=" + home, "RECORD=" + record}
	mapped := func(all map[string]string) map[string]string {
		out := map[string]string{}
		for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "AGY_REAL_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "SB_ACTIVE_ACCOUNT"} {
			if v, ok := all[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	for _, spec := range specs {
		var launch map[string]string
		_, err := provider.Launch(spec, nil, home, env, false, func(_ string, _, got []string) (int, error) {
			launch = map[string]string{}
			for _, v := range got {
				k, x, _ := strings.Cut(v, "=")
				launch[k] = x
			}
			return 0, nil
		})
		if err != nil || launch["SB_ACTIVE_ACCOUNT"] != spec.ID() {
			t.Fatal("launch", spec.ID(), err)
		}
		want := mapped(launch)
		check := func(path string) {
			t.Helper()
			if got := mapped(read(spec.Tool)); !maps.Equal(got, want) {
				t.Fatalf("%s %s env %v, want the launch env %v", spec.ID(), path, got, want)
			}
		}
		// Antigravity and Grok status run no subprocess.
		if spec.Tool == "claude" || spec.Tool == "codex" {
			provider.Live{Home: home, Env: env}.Status(context.Background(), spec)
			check("status")
		}
		_, _ = Live(home, env, reg, Options{}).Read(context.Background(), spec.Tool, spec.Profile)
		check("usage")
	}
}

// Grok status runs no subprocess; its binary lookup shows which env it mapped.
func TestGrokStatusUsesMappedHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	profile := filepath.Join(home, "profile")
	bin := filepath.Join(profile, ".grok", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "grok"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	spec := provider.Spec{Account: provider.Account{Tool: "grok", Profile: "work"}, Home: profile}
	status := provider.Live{Home: home, Env: []string{"HOME=" + home}}.Status(context.Background(), spec)
	if status.Error != nil || status.LoginOK == nil {
		t.Fatal("grok status did not use the account's mapped HOME")
	}
}
