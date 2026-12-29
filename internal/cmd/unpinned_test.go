package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Commands that neither launch nor route must work whatever SB_ACCOUNT holds.
func TestNonLaunchCommandsIgnoreAccountPins(t *testing.T) {
	const bad = "not-an-account"
	statusline := `{"rate_limits":{"seven_day":{"used_percentage":10}}}`
	for _, tc := range []struct {
		name string
		args []string
		in   string
		// flagCode is the exit code with --account not-an-account; it is only
		// non-zero where the flag is a real argument of the command.
		flagCode int
	}{
		{name: "pick claude", args: []string{"pick", "claude"}},
		{name: "pick codex", args: []string{"pick", "codex", "--json"}},
		{name: "status", args: []string{"status"}},
		{name: "status refresh", args: []string{"status", "--refresh"}},
		{name: "usage", args: []string{"usage"}},
		{name: "usage watch", args: []string{"usage", "--watch", "--count", "1"}},
		{name: "usage by tag", args: []string{"usage", "--by-tag"}},
		{name: "models", args: []string{"models", "claude"}},
		{name: "doctor", args: []string{"doctor"}},
		{name: "jobs", args: []string{"jobs"}},
		{name: "schema", args: []string{"schema", "--json"}},
		{name: "help", args: []string{"help"}},
		{name: "help agent", args: []string{"help", "--agent"}},
		{name: "tune", args: []string{"tune"}},
		{name: "feedback", args: []string{"feedback", "last", "--ok"}, flagCode: 2},
		{name: "statusline", args: []string{"statusline"}, in: statusline, flagCode: 2},
		{name: "cooldown", args: []string{"cooldown", "claude/work"}},
		{name: "cooldown clear", args: []string{"cooldown", "claude/work", "--clear"}},
		{name: "login dry run", args: []string{"--dry-run", "login", "codex/work"}},
		{name: "rex ls", args: []string{"rex", "ls"}},
		{name: "rex reap dry run", args: []string{"--dry-run", "rex", "reap"}},
		{name: "rex close dry run", args: []string{"--dry-run", "rex", "close", "--repo", "demo", "--job", "lint"}},
		{name: "rex fold dry run", args: []string{"--dry-run", "rex", "fold", "--repo", "demo", "--from", "old", "--as", "lint"}},
		{name: "mcp", args: []string{"mcp"}},
		{name: "mcp check", args: []string{"mcp", "check"}},
	} {
		for _, pin := range []string{"env", "flag"} {
			t.Run(tc.name+"/"+pin, func(t *testing.T) {
				a, diag := routeApp(t, "", headroomSource{})
				a.ModelRunner = offlineModels{}
				// doctor checks real paths, so give it fake binaries and homes.
				bin := t.TempDir()
				for _, tool := range []string{"claude", "codex", "agy", "grok"} {
					if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				for _, dir := range []string{".codex", ".codex-personal"} {
					if err := os.Mkdir(filepath.Join(a.Home, dir), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", bin)
				a.Env = append(a.Env, "PATH="+bin, "CLAUDE_OAUTH_TOKEN_1=fake", "CLAUDE_OAUTH_TOKEN_2=fake", "SB_REX_STATE="+filepath.Join(a.Home, "rex.json"))
				// feedback needs a decision to label.
				t.Setenv("SB_ACCOUNT", "")
				if a.Run([]string{"--dry-run", "run", "fix bug"}) != 0 {
					t.Fatal(diag.String())
				}

				args, want := tc.args, 0
				if pin == "env" {
					// Kong reads the process environment, sb reads App.Env.
					t.Setenv("SB_ACCOUNT", bad)
					a.Env = append(a.Env, "SB_ACCOUNT="+bad)
				} else {
					args, want = append([]string{"--account", bad}, args...), tc.flagCode
				}
				a.In = strings.NewReader(tc.in)
				a.Out.(*bytes.Buffer).Reset()
				diag.Reset()
				if code := a.Run(args); code != want {
					t.Fatalf("exit %d, want %d: %s", code, want, diag.String())
				}
			})
		}
	}
}

// The MCP server starts with a bad pin, but must not route around it.
func TestMCPRouteStillAppliesAccountPin(t *testing.T) {
	a, diag := routeApp(t, "", headroomSource{})
	t.Setenv("SB_ACCOUNT", "not-an-account")
	a.Env = append(a.Env, "SB_ACCOUNT=not-an-account")
	a.In = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sb_route","arguments":{"task":"fix bug"}}}` + "\n")
	if code := a.Run([]string{"mcp"}); code != 0 {
		t.Fatal(code, diag.String())
	}
	out := a.Out.(*bytes.Buffer).String()
	if !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "account must be a configured id") {
		t.Fatal(out)
	}
}
