package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"switchboard/internal/decision"
)

func TestExecHeadlessAndMeteredFallback(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700) != nil {
			t.Fatal("fake binary")
		}
	}
	var gotArgs []string
	var gotPath string
	execFn := func(path string, args, env []string) (int, error) {
		gotPath, gotArgs = path, args
		return 0, nil
	}

	// Default allow_metered_fallback = false: if subs are signed out and only grok is signed in, exit 3.
	cfgNoFallback := filepath.Join(t.TempDir(), "no-fallback.toml")
	os.WriteFile(cfgNoFallback, []byte("[classifier]\nprovider = 'off'\n"), 0o600)
	var out, diag bytes.Buffer
	a := App{
		Out: &out, Err: &diag, Home: home,
		Env:     []string{"PATH=" + binDir, "SB_CONFIG=" + cfgNoFallback},
		Probe:   profileProbe{map[string]bool{"grok/cli": true}},
		Execute: execFn,
	}
	if a.Run([]string{"exec", "fix bug"}) != 3 {
		t.Fatal("expected exit 3 without allow_metered_fallback")
	}

	// With allow_metered_fallback = true, falls back to grok -p.
	cfgFallback := filepath.Join(t.TempDir(), "fallback.toml")
	os.WriteFile(cfgFallback, []byte("allow_metered_fallback = true\n[classifier]\nprovider = 'off'\n"), 0o600)
	a.Env = []string{"PATH=" + binDir, "SB_CONFIG=" + cfgFallback}
	if a.Run([]string{"exec", "fix bug"}) != 0 || !strings.HasSuffix(gotPath, "/grok") || len(gotArgs) != 2 || gotArgs[0] != "-p" || gotArgs[1] != "fix bug" {
		t.Fatalf("expected grok -p fallback, got path=%s args=%v diag=%s", gotPath, gotArgs, diag.String())
	}

	// Headless exec onto codex sub uses codex exec.
	a.Probe = profileProbe{map[string]bool{"codex/work": true, "grok/cli": true}}
	if a.Run([]string{"exec", "fix bug"}) != 0 || !strings.HasSuffix(gotPath, "/codex") || len(gotArgs) != 2 || gotArgs[0] != "exec" || gotArgs[1] != "fix bug" {
		t.Fatalf("expected codex exec, got path=%s args=%v diag=%s", gotPath, gotArgs, diag.String())
	}

	// Headless exec pinned to claude/work uses claude -p.
	a.Probe = profileProbe{map[string]bool{"claude/work": true}}
	a.Env = []string{"PATH=" + binDir, "SB_CONFIG=" + cfgFallback, "CLAUDE_OAUTH_TOKEN_1=fixture"}
	if a.Run([]string{"--account", "claude/work", "exec", "design api"}) != 0 || !strings.HasSuffix(gotPath, "/claude") || len(gotArgs) != 2 || gotArgs[0] != "-p" || gotArgs[1] != "design api" {
		t.Fatalf("expected claude -p, got path=%s args=%v diag=%s", gotPath, gotArgs, diag.String())
	}
}

func TestMCPServe(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[classifier]\nprovider = 'off'\n"), 0o600)

	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(`#!/bin/sh
echo "$1:$2"
echo diagnostic >&2
# Council members run in their own scratch directory and succeed; sb_exec fails.
if [ -n "$SB_COUNCIL_SCRATCH_DIR" ]; then exit 0; fi
exit 4
`), 0o700); err != nil {
		t.Fatal(err)
	}
	a := App{
		Home: home,
		Env:  []string{"PATH=" + binDir, "SB_CONFIG=" + cfg},
		Probe: profileProbe{map[string]bool{
			"codex/work": true,
		}},
		UsageSource: headroomSource{},
	}

	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sb_route","arguments":{"task":"implement parser"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sb_exec","arguments":{"task":"implement parser"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sb_council","arguments":{"prompt":"review parser","members":"codex/work"}}}`,
		`{broken`,
		`{"jsonrpc":"2.0","id":6,"method":"unknown"}`,
	}, "\n") + "\n"

	a.In = strings.NewReader(reqs)
	var out, diag bytes.Buffer
	a.Out, a.Err = &out, &diag
	if a.Run([]string{"mcp"}) != 0 {
		t.Fatal("mcp failed", diag.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 MCP responses, got %d: %s", len(lines), out.String())
	}
	var listResp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(lines[1]), &listResp) != nil || len(listResp.Result.Tools) != 7 {
		t.Fatalf("expected 7 MCP tools, got %s", lines[1])
	}
	var call struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	var report councilReport
	if json.Unmarshal([]byte(lines[4]), &call) != nil || call.Result.IsError || len(call.Result.Content) != 1 ||
		json.Unmarshal([]byte(call.Result.Content[0].Text), &report) != nil || len(report.Members) != 1 ||
		report.Members[0].Account != "codex/work" || report.Members[0].Status != "success" {
		t.Fatalf("sb_council response %s", lines[4])
	}
	want := map[string][4]bool{
		"sb_council":  {false, true, false, true},
		"sb_jobs":     {true, false, true, false},
		"sb_route":    {true, false, true, true},
		"sb_status":   {true, false, true, true},
		"sb_usage":    {true, false, true, true},
		"sb_exec":     {false, true, false, true},
		"sb_cooldown": {false, false, false, false},
	}
	for _, tool := range listResp.Result.Tools {
		name, _ := tool["name"].(string)
		hints, ok := want[name]
		if !ok {
			t.Fatalf("unexpected tool %q", name)
		}
		delete(want, name)
		annotations, _ := tool["annotations"].(map[string]any)
		for i, key := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if annotations[key] != hints[i] {
				t.Errorf("%s %s = %v", name, key, annotations[key])
			}
		}
	}
	for i, line := range lines {
		var reply struct {
			JSONRPC string
			ID      json.RawMessage
			Error   struct{ Code int }
			Result  struct{ IsError bool }
		}
		if json.Unmarshal([]byte(line), &reply) != nil || reply.JSONRPC != "2.0" ||
			string(reply.ID) != []string{"1", "2", "3", "4", "5", "null", "6"}[i] ||
			reply.Error.Code != []int{0, 0, 0, 0, 0, -32700, -32601}[i] || reply.Result.IsError != (i == 3) {
			t.Fatalf("unexpected response %s", line)
		}
	}
	if !strings.Contains(lines[3], "exec:implement parser") || !strings.Contains(lines[3], "diagnostic") {
		t.Fatal(lines[3])
	}
	records, err := decision.Read(decision.Path(home, ""))
	if err != nil || len(records) != 2 || records[0].DryRun || records[1].DryRun {
		t.Fatalf("expected the exec decision and one council member decision, got %d (%v)", len(records), err)
	}
}

func TestMCPCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	var out, diag bytes.Buffer
	a := App{Home: home, Env: []string{}, Out: &out, Err: &diag, In: strings.NewReader("bad input"), Execute: func(string, []string, []string) (int, error) {
		t.Fatal("unexpected launch")
		return 1, nil
	}}
	run := func(code int, args ...string) {
		t.Helper()
		out.Reset()
		diag.Reset()
		if got := a.Run(args); got != code || (code == 0 && diag.Len() != 0) || (code != 0 && (out.Len() != 0 || diag.Len() == 0)) {
			t.Fatalf("%v: exit %d, stdout %q stderr %q", args, got, out.String(), diag.String())
		}
	}
	run(0, "mcp", "check")
	if !strings.Contains(out.String(), "OK switchboard") || !strings.Contains(out.String(), "sb_route") {
		t.Fatal(out.String())
	}
	run(0, "mcp", "check", "--json")
	var report struct {
		OK                        bool
		Server, Version, Protocol string
		Tools                     []struct {
			Name     string
			ReadOnly *bool `json:"read_only"`
		}
	}
	if json.Unmarshal(out.Bytes(), &report) != nil || !report.OK || report.Server != "switchboard" || report.Version != Version || report.Protocol != "2024-11-05" || len(report.Tools) != 7 {
		t.Fatal(out.String())
	}
	for _, tool := range report.Tools {
		if tool.ReadOnly == nil || *tool.ReadOnly != (tool.Name != "sb_exec" && tool.Name != "sb_cooldown" && tool.Name != "sb_council") {
			t.Fatal(out.String())
		}
	}
	if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
		t.Fatalf("unexpected state %v %v", files, err)
	}
	run(2, "mcp", "other")
	run(2, "mcp", "")
	run(2, "mcp", "check", "extra")
	bad := filepath.Join(home, "invalid.toml")
	if err := os.WriteFile(bad, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	run(2, "--config", bad, "mcp", "check", "--json")
	run(2, "--config", bad, "mcp")
	reader, writer := io.Pipe()
	reader.Close()
	a.Out = writer
	run(1, "mcp", "check")
}

func TestDoctorFindsGrokOutsidePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if os.WriteFile(cfg, []byte("[classifier]\nprovider = 'off'\n"), 0o600) != nil {
		t.Fatal("config")
	}
	check := func(want bool) {
		t.Helper()
		var out, diag bytes.Buffer
		a := App{Out: &out, Err: &diag, Home: home, Env: []string{"HOME=" + home, "SB_CONFIG=" + cfg}}
		a.Run([]string{"--json", "doctor"})
		var got struct {
			Checks []struct {
				Check string `json:"check"`
				OK    bool   `json:"ok"`
			} `json:"checks"`
		}
		if json.Unmarshal(out.Bytes(), &got) != nil {
			t.Fatal("doctor json", diag.String())
		}
		for _, c := range got.Checks {
			if c.Check == "grok binary" {
				if c.OK != want {
					t.Fatalf("grok binary = %t, want %t", c.OK, want)
				}
				return
			}
		}
		t.Fatal("no grok check")
	}
	check(false)
	bin := filepath.Join(home, ".grok", "bin")
	if os.MkdirAll(bin, 0o700) != nil || os.WriteFile(filepath.Join(bin, "grok"), []byte("#!/bin/sh\nexit 0\n"), 0o700) != nil {
		t.Fatal("fake grok")
	}
	check(true)
}
