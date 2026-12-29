package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type mcpReply struct {
	JSONRPC string
	ID      json.RawMessage
	Error   *struct{ Code int }
	Result  *struct {
		Content []struct{ Text string }
		IsError bool
	}
}

// mcpServe runs the server over lines and requires every output line to be a
// JSON-RPC response with exactly one of result and error.
func mcpServe(t *testing.T, a *App, lines ...string) []mcpReply {
	t.Helper()
	var out, diag bytes.Buffer
	a.In, a.Out, a.Err = strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, &diag
	if code := a.Run([]string{"mcp"}); code != 0 {
		t.Fatal(code, diag.String())
	}
	var replies []mcpReply
	for line := range strings.Lines(out.String()) {
		var r mcpReply
		dec := json.NewDecoder(strings.NewReader(line))
		if err := dec.Decode(&r); err != nil || dec.Decode(new(any)) != io.EOF || r.JSONRPC != "2.0" || len(r.ID) == 0 || (r.Error == nil) == (r.Result == nil) {
			t.Fatalf("stdout line is not a JSON-RPC response: %q", line)
		}
		replies = append(replies, r)
	}
	return replies
}

func mcpCall(tool, arguments string) string {
	if arguments != "" {
		arguments = `,"arguments":` + arguments
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q%s}}`, tool, arguments)
}

// mcpRig is an App with fake CLIs and accounts that records every launch.
func mcpRig(t *testing.T, script string) (*App, string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for _, tool := range []string{"claude", "codex", "agy", "grok"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, []byte("[classifier]\nprovider = 'off'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &App{
		Home: home, Env: []string{"PATH=" + bin, "SB_CONFIG=" + cfg},
		Probe: profileProbe{map[string]bool{"codex/work": true}}, UsageSource: headroomSource{},
	}, home
}

func TestMCPArgumentTypes(t *testing.T) {
	a, home := mcpRig(t, "#!/bin/sh\nexit 0\n")
	a.Execute = func(path string, args, _ []string) (int, error) {
		t.Errorf("launched %s %q", path, args)
		return 0, nil
	}
	refuse := func(tool, arguments string) {
		t.Helper()
		got := mcpServe(t, a, mcpCall(tool, arguments))
		if len(got) != 1 || got[0].Error == nil || got[0].Error.Code != -32602 {
			b, _ := json.Marshal(got)
			t.Errorf("%s %s: want -32602, got %s", tool, arguments, b)
		}
	}

	// Every declared argument of every tool refuses the other JSON types.
	raw, err := json.Marshal(mcpTools())
	if err != nil {
		t.Fatal(err)
	}
	var tools []struct {
		Name        string
		InputSchema struct {
			AdditionalProperties *bool
			Required             []string
			Properties           map[string]struct{ Type string }
		}
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	wrong := map[string][]string{
		"string":  {`123`, `true`, `null`, `[]`, `{}`},
		"integer": {`"1"`, `true`, `null`, `[]`, `{}`, `1.5`, `0`},
	}
	for _, tool := range tools {
		schema := tool.InputSchema
		if schema.AdditionalProperties == nil || *schema.AdditionalProperties {
			t.Errorf("%s accepts undeclared arguments", tool.Name)
		}
		valid := map[string]any{}
		for _, name := range schema.Required {
			valid[name] = "codex/work"
		}
		for name, property := range schema.Properties {
			values := wrong[property.Type]
			if values == nil {
				t.Fatalf("%s %s: untested type %q", tool.Name, name, property.Type)
			}
			for _, value := range values {
				args := map[string]any{}
				for k, v := range valid {
					args[k] = v
				}
				args[name] = json.RawMessage(value)
				b, _ := json.Marshal(args)
				refuse(tool.Name, string(b))
			}
		}
		// Each required argument is missing in turn.
		for _, name := range schema.Required {
			args := map[string]any{}
			for _, other := range slices.DeleteFunc(slices.Clone(schema.Required), func(v string) bool { return v == name }) {
				args[other] = "codex/work"
			}
			b, _ := json.Marshal(args)
			refuse(tool.Name, string(b))
			refuse(tool.Name, "")
			refuse(tool.Name, "null")
		}
		for _, arguments := range []string{`[]`, `"x"`, `1`} {
			refuse(tool.Name, arguments)
		}
		// A misspelt or differently cased name must not be ignored or matched.
		valid["unknown"] = "x"
		b, _ := json.Marshal(valid)
		refuse(tool.Name, string(b))
	}
	refuse("sb_exec", `{"task":123}`)
	refuse("sb_exec", `{"task":"x","acount":"codex/work"}`)
	refuse("sb_exec", `{"task":"x","Account":"codex/work"}`)
	refuse("sb_exec", `{"Task":"x"}`)

	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("refused calls wrote state: %v %v", entries, err)
	}
}

func TestMCPArgumentsAccepted(t *testing.T) {
	a, _ := mcpRig(t, "#!/bin/sh\nexit 0\n")
	for _, c := range [][2]string{
		{"sb_status", ""},
		{"sb_status", `null`},
		{"sb_usage", `{}`},
		{"sb_jobs", ""},
		{"sb_jobs", `{"updated_since":"2026-01-01T00:00:00Z","repo":"r","state":"ok","limit":2.0}`},
		{"sb_jobs", `{"repo":"","state":""}`},
		{"sb_route", `{"task":"x","account":""}`},
		{"sb_route", `{"task":"x","account":"codex/work"}`},
		{"sb_exec", `{"task":"x","account":"codex/work","clientRequestId":"a1","machine":""}`},
		{"sb_cooldown", `{"account":"codex/work","duration":""}`},
		{"sb_cooldown", `{"account":"codex/work","duration":"1m"}`},
		{"sb_council", `{"prompt":"x","members":"codex/work","schema":"","cwd":".","timeout":"1m"}`},
	} {
		got := mcpServe(t, a, mcpCall(c[0], c[1]))
		if len(got) != 1 || got[0].Result == nil || got[0].Result.IsError {
			b, _ := json.Marshal(got)
			t.Errorf("%s %s: %s", c[0], c[1], b)
		}
	}
}

func TestMCPParseError(t *testing.T) {
	a, _ := mcpRig(t, "#!/bin/sh\nexit 0\n")
	ping := `{"jsonrpc":"2.0","id":7,"method":"ping"}`
	for _, line := range []string{
		`{broken`,
		`not json`,
		`{"jsonrpc":"2.0","id":1,"method":"ping"`,
		ping + ` trailing`,
		ping + ping,
	} {
		got := mcpServe(t, a, line, ping)
		if len(got) != 2 || got[0].Error == nil || got[0].Error.Code != -32700 || string(got[0].ID) != "null" || got[1].Result == nil || string(got[1].ID) != "7" {
			b, _ := json.Marshal(got)
			t.Errorf("%q: want -32700 then the ping reply, got %s", line, b)
		}
	}
}

// A child that prints to both streams, even something shaped like a reply, must
// reach the client only as text inside the tool result.
func TestMCPChildOutputStaysInResult(t *testing.T) {
	a, _ := mcpRig(t, `#!/bin/sh
echo 'CHILD-STDOUT not json'
echo '{"jsonrpc":"2.0","id":99,"result":{}}'
printf 'CHILD-NO-NEWLINE'
echo CHILD-STDERR >&2
`)
	// Nothing may bypass App.Out for the process's own stdout either.
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	defer func() { os.Stdout = stdout }()

	got := mcpServe(t, a,
		mcpCall("sb_exec", `{"task":"x","account":"codex/work"}`),
		mcpCall("sb_council", `{"prompt":"x","members":"codex/work"}`))

	os.Stdout = stdout
	write.Close()
	leaked, err := io.ReadAll(read)
	if err != nil || len(leaked) != 0 {
		t.Fatalf("process stdout got %q (%v)", leaked, err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 replies, got %d", len(got))
	}
	for _, r := range got {
		if string(r.ID) != "1" || r.Result == nil || r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "CHILD-STDOUT") || !strings.Contains(r.Result.Content[0].Text, "CHILD-NO-NEWLINE") {
			b, _ := json.Marshal(r)
			t.Fatalf("child output missing from result: %s", b)
		}
	}
}
