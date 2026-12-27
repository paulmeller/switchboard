package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func councilRig(t *testing.T, body string) *limitRig {
	t.Helper()
	r := newLimitRig(t, "")
	t.Setenv("TMPDIR", r.home)
	r.app.Env = append(r.app.Env, "TRACE="+r.home)
	script := `#!/bin/sh
set -eu
tool=${0##*/}
echo started > "$TRACE/$tool.started"
dir=$SB_COUNCIL_SCRATCH_DIR
test -d "$dir"
echo ok > "$dir/result"
echo "$dir" > "$TRACE/$tool.dir"
` + body
	for _, tool := range []string{"codex", "agy", "grok", "claude"} {
		if err := os.WriteFile(filepath.Join(os.Getenv("PATH"), tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func runCouncilJSON(t *testing.T, r *limitRig, want int, args ...string) councilReport {
	t.Helper()
	code := r.run(append([]string{"--json", "--no-model-check", "council"}, args...)...)
	var rep councilReport
	if code != want || json.Unmarshal(r.out.Bytes(), &rep) != nil || !rep.ScratchCleaned || rep.Total != len(rep.Members) || rep.Total == 0 || rep.Succeeded+rep.Failed != rep.Total {
		t.Fatalf("exit %d: %s %s", code, r.out.String(), r.diag.String())
	}
	for _, m := range rep.Members {
		if rep.DryRun || m.Account == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.home, m.Tool+".dir"))
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Dir(strings.TrimSpace(string(b)))
		if _, err := os.Stat(root); !strings.HasPrefix(filepath.Base(root), "sb-council-") || !os.IsNotExist(err) {
			t.Fatalf("scratch cleanup for %s: %v", m.Tool, err)
		}
	}
	return rep
}

func TestCouncilParallel(t *testing.T) {
	// No member can finish until all three processes have started.
	r := councilRig(t, `
for peer in codex agy grok; do
 while [ ! -f "$TRACE/$peer.dir" ]; do /bin/sleep 0.01; done
done
if [ "$tool" = grok ]; then /bin/sleep 0.15; else /bin/sleep 0.04; fi
echo "$tool"
`)
	rep := runCouncilJSON(t, r, 0, "--members=grok/cli,codex/work,agy/personal", "--timeout=3s", "review")
	if rep.Succeeded != 3 || rep.DurationMS < 140 {
		t.Fatal(rep)
	}
	for i, tool := range []string{"grok", "codex", "agy"} {
		m := rep.Members[i]
		if m.Tool != tool || m.Status != "success" || m.Output != tool+"\n" || m.DurationMS < 30 || m.ExitCode == nil || *m.ExitCode != 0 {
			t.Fatal(m)
		}
	}
}

func TestCouncilFailures(t *testing.T) {
	r := councilRig(t, `if [ "$tool" = codex ]; then echo private-diagnostic >&2; exit 7; fi
echo ok`)
	rep := runCouncilJSON(t, r, 0, "--members=codex/work,agy/personal", "review")
	m := rep.Members[0]
	if rep.Succeeded != 1 || m.Status != "failed" || m.ExitCode == nil || *m.ExitCode != 7 || rep.Members[1].Status != "success" || strings.Contains(r.out.String()+r.diag.String(), "private-diagnostic") {
		t.Fatal(rep)
	}
	if rep := runCouncilJSON(t, r, 1, "--members=codex/work", "review"); rep.Failed != 1 || rep.Members[0].Status != "failed" {
		t.Fatal(rep)
	}
	r.app.Probe = &fakeProbe{}
	if rep := runCouncilJSON(t, r, 3, "--members=codex", "review"); rep.Members[0].Status != "no_eligible_account" {
		t.Fatal(rep)
	}
}

func TestCouncilTimeout(t *testing.T) {
	r := councilRig(t, "exec /bin/sleep 5")
	rep := runCouncilJSON(t, r, 1, "--members=codex/work", "--timeout=250ms", "review")
	if rep.Members[0].Status != "timeout" || rep.DurationMS >= 4000 {
		t.Fatal(rep)
	}
}

func TestCouncilSchema(t *testing.T) {
	r := councilRig(t, `case "$tool" in
 codex) echo '{"ok":true}';;
 agy) echo '{}';;
 grok) echo invalid;;
esac`)
	path := filepath.Join(r.home, "schema.json")
	if err := os.WriteFile(path, []byte(`{"type":"object","required":["ok"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := runCouncilJSON(t, r, 0, "--members=codex/work,agy/personal,grok/cli", "--schema", path, "review")
	m := rep.Members[0]
	if rep.Succeeded != 1 || m.Status != "success" || m.SchemaValid == nil || !*m.SchemaValid || string(m.Parsed) != `{"ok":true}` {
		t.Fatal(rep)
	}
	for _, bad := range rep.Members[1:] {
		if bad.Status != "schema_invalid" || bad.SchemaValid == nil || *bad.SchemaValid || len(bad.SchemaErrors) == 0 {
			t.Fatal(bad)
		}
	}
}

func TestCouncilReadOnly(t *testing.T) {
	r := councilRig(t, "exit 1")
	for _, args := range [][]string{nil, {" "}, {"--bad", "x"}, {"--members=", "x"}, {"--members=unknown", "x"}, {"--members=codex,codex", "x"}, {"--timeout=0s", "x"}, {"--prompt-file=-", "x"}, {"--schema", r.cfg, "x"}, {"--account=codex/work", "x"}} {
		if code := r.run(append([]string{"council"}, args...)...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	rep := runCouncilJSON(t, r, 0, "--dry-run", "hidden-prompt")
	if !rep.DryRun || rep.Total != 3 || strings.Contains(r.out.String()+r.diag.String(), "hidden-prompt") {
		t.Fatal("bad preview")
	}
	for _, m := range rep.Members {
		if m.Status != "dry_run" || len(m.Command) == 0 {
			t.Fatal(m)
		}
	}
	for _, pattern := range []string{"*.started", "sb-council-*"} {
		if files, err := filepath.Glob(filepath.Join(r.home, pattern)); err != nil || len(files) > 0 {
			t.Fatal(pattern, files, err)
		}
	}
}

func TestCouncilOutput(t *testing.T) {
	r := councilRig(t, `printf 'first\nsecond\n'`)
	if r.run("council", "--members=codex/work", "review") != 0 || !strings.Contains(r.out.String(), "=== codex/work [success, ") || !strings.Contains(r.out.String(), "first\nsecond") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	if r.run("--plain", "council", "--members=codex/work", "review") != 0 || !strings.HasPrefix(r.out.String(), "codex/work\tsuccess\t") || !strings.HasSuffix(r.out.String(), "\t\tfirst\\nsecond\\n\n") {
		t.Fatal(r.out.String())
	}
	var schema map[string]json.RawMessage
	if r.run("schema", "--json") != 0 || json.Unmarshal(r.out.Bytes(), &schema) != nil || schema["council_contract"] == nil {
		t.Fatal("missing council contract")
	}
}
