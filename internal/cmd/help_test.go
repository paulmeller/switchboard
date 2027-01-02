package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"switchboard/internal/usage"

	"github.com/alecthomas/kong"
)

// helpApp fails the test if showing help probes, routes or launches.
func helpApp(t *testing.T, out, diag *bytes.Buffer) (*App, *fakeProbe) {
	p := &fakeProbe{}
	return &App{Out: out, Err: diag, Home: t.TempDir(), Probe: p, Classifier: forbiddenClassifier{t}, Execute: func(string, []string, []string) (int, error) {
		t.Fatal("unexpected launch")
		return 0, nil
	}}, p
}

func helpFor(t *testing.T, args ...string) string {
	t.Helper()
	var out, diag bytes.Buffer
	a, p := helpApp(t, &out, &diag)
	if code := a.Run(args); code != 0 || diag.Len() != 0 || p.calls != 0 {
		t.Fatalf("%v: code %d, probes %d, stderr %q", args, code, p.calls, diag.String())
	}
	if files, err := os.ReadDir(a.Home); err != nil || len(files) != 0 {
		t.Fatalf("%v wrote state: %v %v", args, files, err)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if len(line) > helpWidth {
			t.Errorf("%v: line over %d columns: %q", args, helpWidth, line)
		}
	}
	return out.String()
}

func helpModel(t *testing.T) *kong.Kong {
	t.Helper()
	k, err := kong.New(&CLI{}, kong.Name("sb"), kong.Writers(io.Discard, io.Discard), kong.Exit(func(int) {}))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func inOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		_, rest, ok := strings.Cut(text, part)
		if !ok {
			t.Fatalf("missing or out of order: %q", part)
		}
		text = rest
	}
}

func TestRootHelp(t *testing.T) {
	text := helpFor(t, "--help")
	inOrder(t, text, "\nUsage:\n", "\nLaunch:\n", "\nAccounts & usage:\n", "\nJobs & Rex:\n", "\nRouting:\n", "\nIntegrations:\n", "\nReference:\n",
		"\nExamples:\n", "\nFlags:\n", "--dry-run", "\nLaunch flags:\n", "--stop-at", "\nAdvanced flags:\n", "--classifier-provider")
	for _, leaf := range helpModel(t).Model.Leaves(true) {
		if strings.Count(text, "\n  "+leaf.Path()+" ") != 1 {
			t.Errorf("%s is not listed exactly once", leaf.Path())
		}
	}
	for _, word := range []string{"sb never prompts", "handoff", "Jev", "Balance"} {
		if strings.Contains(text, word) {
			t.Errorf("help still says %q", word)
		}
	}
}

func TestCommandHelpShowsRelevantFlags(t *testing.T) {
	for _, leaf := range helpModel(t).Model.Leaves(true) {
		text := helpFor(t, append(strings.Fields(leaf.Path()), "--help")...)
		if !strings.HasPrefix(text, leaf.Help+"\n\nUsage:\n") {
			t.Errorf("%s help starts %.80q", leaf.Path(), text)
		}
		for _, flag := range leaf.Flags {
			if !strings.Contains(text, "--"+flag.Name) {
				t.Errorf("%s help omits --%s", leaf.Path(), flag.Name)
			}
		}
		if i := strings.Index(text, "--classifier-"); i >= 0 && i < strings.Index(text, "\nAdvanced flags:\n") {
			t.Errorf("%s help leads with classifier flags", leaf.Path())
		}
	}
	if text := helpFor(t, "usage", "--help"); strings.Contains(text, "--stop-at") || strings.Contains(text, "--classifier-") {
		t.Error("usage help lists launch flags")
	}
	inOrder(t, helpFor(t, "exec", "--help"), "--webhook-url", "--dry-run", "\nGlobal flags:\n", "--json", "\nAdvanced flags:\n")
	inOrder(t, helpFor(t, "rex", "--help"), "\nCommands:\n", "rex run", "rex fold")
}

func TestLauncherHelp(t *testing.T) {
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		want := helpFor(t, "--help", tool)
		inOrder(t, want, "[<profile>] [<"+tool+" arguments>]", " --help  # ")
		if strings.Contains(want, "-- ") {
			t.Errorf("%s help still asks for --", tool)
		}
		for _, args := range [][]string{{tool, "--help"}, {tool, "-h"}, {"--account", tool + "/x", tool, "--help"}, {"--config", "/does/not/exist", tool, "--help"}} {
			if got := helpFor(t, args...); got != want {
				t.Errorf("%v does not show sb's help", args)
			}
		}
	}
}

// A named profile ends sb's own parsing: the rest is the tool's, even flags
// that sb also defines. A leading -- is optional and dropped.
func TestLauncherForwardsArgsToTool(t *testing.T) {
	bin := t.TempDir()
	tools := []string{"claude", "codex", "agy", "grok"}
	accounts := ""
	for _, tool := range tools {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		accounts += "[[tool_accounts]]\nid = \"" + tool + "/personal\"\nlabel = \"Test\"\n"
		if tool == "claude" {
			accounts += "config_dir = \"" + t.TempDir() + "\"\n"
		}
	}
	t.Setenv("PATH", bin)
	conf := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(conf, []byte(accounts), 0o600); err != nil {
		t.Fatal(err)
	}
	sbFlags := []string{"-p", "x y", "--json", "--plain", "--version", "--dry-run", "--account", "other", "--config=none", "--help"}
	for _, tool := range tools {
		for _, tc := range []struct{ args, want []string }{
			{[]string{tool, "personal", "--help"}, []string{"--help"}},
			{[]string{tool, "personal", "-h"}, []string{"-h"}},
			{[]string{tool, "personal", "-p", "x"}, []string{"-p", "x"}},
			{append([]string{tool, "personal"}, sbFlags...), sbFlags},
			{[]string{tool, "personal", "--", "--help"}, []string{"--help"}},
			{[]string{tool, "personal", "-p", "--", "--help"}, []string{"-p", "--", "--help"}},
			{[]string{tool, "--", "--help"}, []string{"--help"}},
			{[]string{tool, "exec", "--help"}, []string{"exec", "--help"}},
			{[]string{"--account", tool + "/personal", tool, "personal", "--help"}, []string{"--help"}},
			{[]string{"--account=" + tool + "/personal", "--no-log", tool, "personal", "-p", "x"}, []string{"-p", "x"}},
		} {
			var out, diag bytes.Buffer
			a, _ := helpApp(t, &out, &diag)
			a.Probe = profileProbe{map[string]bool{tool + "/personal": true}}
			a.UsageSource = usage.Unsupported{}
			var got []string
			a.Execute = func(_ string, argv, _ []string) (int, error) { got = argv; return 0, nil }
			if code := a.Run(append([]string{"--config", conf}, tc.args...)); code != 0 || !reflect.DeepEqual(got, tc.want) || out.Len() != 0 {
				t.Errorf("%v: code %d, argv %q, stderr %q", tc.args, code, got, diag.String())
			}
			if !strings.Contains(diag.String(), "using "+tool+"/personal") {
				t.Errorf("%v: stderr %q", tc.args, diag.String())
			}
		}
	}
}

// Every example must be a command line sb accepts.
func TestHelpExamplesParse(t *testing.T) {
	check := func(command, example string) {
		line, _, _ := strings.Cut(example, "  #")
		args := []string{}
		for i, part := range strings.Split(strings.TrimSpace(line), "'") {
			if i%2 == 1 {
				args = append(args, part)
			} else {
				args = append(args, strings.Fields(part)...)
			}
		}
		ctx, err := helpModel(t).Parse(normalize(args[1:]))
		if err != nil || args[0] != "sb" || (command != "" && !strings.HasPrefix(ctx.Command(), command)) {
			t.Errorf("example %q: %v", example, err)
		}
	}
	for _, example := range rootExamples {
		check("", example)
	}
	paths := map[string]bool{"rex": true}
	for _, leaf := range helpModel(t).Model.Leaves(true) {
		paths[leaf.Path()] = true
	}
	for command, extra := range commandHelps {
		if !paths[command] {
			t.Errorf("help text for unknown command %q", command)
		}
		for _, example := range extra.examples {
			check(command, example)
		}
	}
}
