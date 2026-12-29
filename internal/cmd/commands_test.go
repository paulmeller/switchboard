package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"switchboard/internal/decision"
	"switchboard/internal/usage"
)

type commandNodeJSON struct {
	Name     string            `json:"name"`
	Children []commandNodeJSON `json:"children"`
}

func leafCommands(prefix string, nodes []commandNodeJSON) []string {
	out := []string{}
	for _, n := range nodes {
		name := strings.TrimSpace(prefix + " " + n.Name)
		if len(n.Children) == 0 {
			out = append(out, name)
			continue
		}
		out = append(out, leafCommands(name, n.Children)...)
	}
	return out
}

type forbiddenRunner struct{ t *testing.T }

func (f forbiddenRunner) Read(context.Context, usage.Operation, []string) ([]byte, error) {
	f.t.Fatal("unexpected model read")
	return nil, nil
}

// commandApp is an App that cannot launch, read real accounts or call a model.
func commandApp(t *testing.T, out, diag *bytes.Buffer) (*App, *fakeProbe) {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, ".config", "switchboard", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[classifier]\nprovider = \"off\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &fakeProbe{signed: true}
	return &App{
		In: strings.NewReader(""), Out: out, Err: diag, Home: home,
		// Placeholders: dry-run launches only check that these are set.
		Env:   []string{"CLAUDE_OAUTH_TOKEN_1=placeholder", "CLAUDE_OAUTH_TOKEN_2=placeholder"},
		Probe: p, UsageSource: usage.Unsupported{}, Classifier: forbiddenClassifier{t},
		ModelRunner: forbiddenRunner{t},
		Execute:     func(string, []string, []string) (int, error) { t.Fatal("unexpected launch"); return 0, nil },
	}, p
}

// Each command in sb schema must reach its own handler. want is text that only
// that handler produces, so a command that is missing from dispatch, or treated
// as a bare task, fails here. A new command needs a row.
func TestEverySchemaCommandRunsAsItself(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	cases := map[string]struct {
		args []string
		code int
		want string
	}{
		"acp":        {[]string{"--dry-run", "acp"}, 2, "acp does not support --dry-run"},
		"agy":        {[]string{"--dry-run", "agy", "personal"}, 0, "agy/personal"},
		"classify":   {[]string{"classify", "--json", "task"}, 0, `"family"`},
		"claude":     {[]string{"--dry-run", "claude", "work"}, 0, "claude/work"},
		"codex":      {[]string{"--dry-run", "codex", "work"}, 0, "codex/work"},
		"cooldown":   {[]string{"--dry-run", "cooldown", "codex/work"}, 0, "codex/work"},
		"council":    {[]string{"--account", "codex/work", "council", "hi"}, 2, "use --members instead of --account"},
		"critic":     {[]string{"--dry-run", "critic", "--lead", "bogus", "--critic", "codex", "--prompt-file", "absent"}, 2, "--lead"},
		"doctor":     {[]string{"doctor"}, 1, "classifier provider off"},
		"exec":       {[]string{"--dry-run", "exec", "task"}, 0, "handoffs happen only at run time"},
		"feedback":   {[]string{"feedback", "last", "--ok"}, 2, "decision not found"},
		"grok":       {[]string{"--dry-run", "grok", "cli"}, 0, "grok/cli"},
		"headless":   {[]string{"--dry-run", "headless", "bogus"}, 2, "invalid family; use claude, codex, agy or grok"},
		"help":       {[]string{"help"}, 0, "Usage: sb"},
		"jobs":       {[]string{"jobs", "--json"}, 0, `"jobs"`},
		"login":      {[]string{"--dry-run", "login", "codex/work"}, 0, "codex login"},
		"mcp":        {[]string{"mcp", "bogus"}, 2, "usage: sb mcp [check]"},
		"models":     {[]string{"models", "claude"}, 0, "claude/work"},
		"pick":       {[]string{"pick", "codex"}, 0, "codex/work"},
		"rex close":  {[]string{"--dry-run", "rex", "close", "--repo", "r", "--job", "j"}, 0, "would close r/j"},
		"rex fold":   {[]string{"--dry-run", "rex", "fold", "--repo", "r", "--from", "old", "--as", "j"}, 0, "would fold old into r as j"},
		"rex ls":     {[]string{"rex", "ls"}, 0, "showing recorded state only"},
		"rex reap":   {[]string{"--dry-run", "rex", "reap"}, 0, "would reap tracked jobs"},
		"rex run":    {[]string{"--dry-run", "rex", "run", "--repo", "r", "--job", "j", "--", "true"}, 0, "would run window"},
		"run":        {[]string{"--dry-run", "run", "task"}, 0, "candidate\t"},
		"schema":     {[]string{"schema", "--json"}, 0, `"exit_codes"`},
		"status":     {[]string{"status", "--plain"}, 0, "health="},
		"statusline": {[]string{"statusline", "bogus"}, 2, "unknown claude profile"},
		"tune":       {[]string{"tune"}, 0, "labelled_decisions"},
		"usage":      {[]string{"usage", "--json"}, 1, `"schema_version"`},
	}

	var out, diag bytes.Buffer
	a, _ := commandApp(t, &out, &diag)
	if code := a.Run([]string{"schema", "--json"}); code != 0 {
		t.Fatal(diag.String())
	}
	var schema struct {
		Commands commandNodeJSON `json:"commands"`
	}
	if err := json.Unmarshal(out.Bytes(), &schema); err != nil {
		t.Fatal(err)
	}
	commands := leafCommands("", schema.Commands.Children)
	if len(commands) != len(cases) {
		t.Errorf("schema has %d commands, table has %d", len(commands), len(cases))
	}
	for _, name := range commands {
		t.Run(name, func(t *testing.T) {
			tc, ok := cases[name]
			if !ok {
				t.Fatalf("no row for schema command %q", name)
			}
			var out, diag bytes.Buffer
			a, _ := commandApp(t, &out, &diag)
			code := a.Run(tc.args)
			if all := out.String() + diag.String(); code != tc.code || !strings.Contains(all, tc.want) {
				t.Fatalf("sb %s: code %d want %d, missing %q in: %s", strings.Join(tc.args, " "), code, tc.code, tc.want, all)
			}
		})
	}
}

func TestHelpDoesNotProbeOrLaunch(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"help", "--agent"}, {"--json", "help"}, {"--dry-run", "help"}} {
		var out, diag bytes.Buffer
		a, p := commandApp(t, &out, &diag)
		a.UsageSource = forbiddenUsage{t}
		if code := a.Run(args); code != 0 || p.calls != 0 {
			t.Fatalf("sb %v: code %d, probe calls %d, stderr %s", args, code, p.calls, diag.String())
		}
		if _, err := os.Stat(decision.Path(a.Home, "")); !os.IsNotExist(err) {
			t.Fatalf("sb %v wrote the decision log", args)
		}
	}
}

func TestFeedbackFamiliesComeFromRegistry(t *testing.T) {
	var out, diag bytes.Buffer
	a, _ := commandApp(t, &out, &diag)
	if code := a.Run([]string{"classify", "task"}); code != 0 {
		t.Fatal(diag.String())
	}
	reg, err := a.registry(CLI{})
	if err != nil {
		t.Fatal(err)
	}
	families := []string{"grok"}
	for _, spec := range reg {
		families = append(families, spec.Tool)
	}
	for _, family := range families {
		diag.Reset()
		if code := a.Run([]string{"feedback", "last", "--family", family}); code != 0 {
			t.Fatalf("family %s: code %d, stderr %s", family, code, diag.String())
		}
	}
	diag.Reset()
	if code := a.Run([]string{"feedback", "last", "--family", "unknown"}); code != 2 || !strings.Contains(diag.String(), "invalid feedback family") {
		t.Fatalf("unknown family: code %d, stderr %s", code, diag.String())
	}
}
