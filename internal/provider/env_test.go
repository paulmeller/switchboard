package provider

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvSetsOnlyOwnToolVariables(t *testing.T) {
	const home, profile = "/users/me", "/users/me/profile"
	input := map[string]string{"HOME": home, "KEEP": "yes", "CLAUDE_OAUTH_TOKEN_1": "fixture"}
	isolated := func(id string) map[string]string {
		return map[string]string{
			"HOME":              profile,
			"XDG_CONFIG_HOME":   profile + "/.config",
			"XDG_DATA_HOME":     profile + "/.local/share",
			"XDG_CACHE_HOME":    profile + "/.cache",
			"XDG_STATE_HOME":    profile + "/.local/state",
			"SB_ACTIVE_ACCOUNT": id,
		}
	}
	agy := isolated("agy/work")
	agy["AGY_REAL_HOME"] = home
	for _, tc := range []struct {
		spec Spec
		want map[string]string // every variable added or changed
	}{
		{Spec{Account: Account{"claude", "work"}}, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "fixture", "SB_ACTIVE_ACCOUNT": "claude/work"}},
		{Spec{Account: Account{"claude", "work"}, ConfigDir: profile}, map[string]string{"CLAUDE_CONFIG_DIR": profile, "SB_ACTIVE_ACCOUNT": "claude/work"}},
		{Spec{Account: Account{"codex", "work"}, Home: profile}, map[string]string{"CODEX_HOME": profile, "SB_ACTIVE_ACCOUNT": "codex/work"}},
		{Spec{Account: Account{"agy", "work"}, Home: profile}, agy},
		{Spec{Account: Account{"grok", "work"}, Home: profile}, isolated("grok/work")},
	} {
		var in []string
		for k, v := range input {
			in = append(in, k+"="+v)
		}
		env, err := Env(tc.spec, home, in)
		if err != nil {
			t.Fatal(tc.spec.ID(), err)
		}
		changed := map[string]string{}
		for _, v := range env {
			if k, x, _ := strings.Cut(v, "="); input[k] != x {
				changed[k] = x
			}
		}
		if !maps.Equal(changed, tc.want) {
			t.Fatalf("%s set %v, want %v", tc.spec.ID(), changed, tc.want)
		}
	}
}

// Gap fill for marker coverage only. It does not prevent the kind of break fixed
// in 457b33c, where a new agy release started writing a marker sb did not know.
// The fixture is hardcoded on purpose rather than taken from the marker list.
func TestAgyStatusJetskiMarkerOnlyGapFill(t *testing.T) {
	bin, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	profile := filepath.Join(home, "profile")
	dir := filepath.Join(profile, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "jetski_state.pbtxt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	status := (Live{Home: home}).Status(context.Background(), Spec{Account: Account{"agy", "work"}, Home: profile})
	if status.LoginOK == nil || !*status.LoginOK || status.Error != nil {
		t.Fatal("jetski_state.pbtxt alone must report signed in")
	}
}
