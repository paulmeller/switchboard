package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"switchboard/internal/classifier"
	"switchboard/internal/decision"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

type fakeProbe struct {
	calls  int
	signed bool
}

func (p *fakeProbe) Status(_ context.Context, s provider.Spec) provider.Status {
	a := s.Account
	p.calls++
	v := p.signed
	return provider.Status{Account: a, LoginOK: &v}
}

func TestCommands(t *testing.T) {
	for _, args := range [][]string{{"usage", "--json"}, {"schema", "--json"}, {"status", "--json"}} {
		var out, err bytes.Buffer
		p := &fakeProbe{signed: true}
		a := App{Out: &out, Err: &err, Home: t.TempDir(), UsageSource: usage.Unsupported{}, Classifier: forbiddenClassifier{t}, Probe: p, Execute: func(string, []string, []string) (int, error) { t.Fatal("unexpected launch"); return 0, nil }}
		code := a.Run(args)
		if _, err := os.Stat(filepath.Join(a.Home, ".local", "share", "switchboard", "decisions.jsonl")); !os.IsNotExist(err) {
			t.Fatal("report wrote decision log")
		}
		if args[0] == "usage" {
			if code != 1 || p.calls != 0 {
				t.Fatal("usage accessed status or wrong code")
			}
		} else if code != 0 {
			t.Fatalf("command %v failed: %s", args, err.String())
		}
		if args[0] == "usage" || args[0] == "schema" || args[0] == "status" {
			var doc any
			if json.Unmarshal(out.Bytes(), &doc) != nil {
				t.Fatalf("not one document: %s", out.String())
			}
		}
	}
}

func TestNoEligibleAndInvalid(t *testing.T) {
	var out, err bytes.Buffer
	a := App{Out: &out, Err: &err, Home: t.TempDir(), Probe: &fakeProbe{}}
	if code := a.Run([]string{"--dry-run", "fake task"}); code != 3 {
		t.Fatal(code)
	}
	if code := a.Run([]string{"cooldown", "invalid"}); code != 2 {
		t.Fatal(code)
	}
}

func TestLauncherArgvAndModes(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	t.Setenv("PATH", dir)
	var out, diag bytes.Buffer
	calls := 0
	p := &fakeProbe{signed: true}
	a := App{Out: &out, Err: &diag, Home: t.TempDir(), UsageSource: usage.Unsupported{}, Env: []string{"KEEP=yes"}, Probe: p, Execute: func(_ string, args, env []string) (int, error) {
		calls++
		if !reflect.DeepEqual(args, []string{"--version", "a,b", "space arg", "--help"}) {
			t.Fatal("argv changed")
		}
		return 0, nil
	}}
	if code := a.Run([]string{"codex", "personal", "--", "--version", "a,b", "space arg", "--help"}); code != 0 || calls != 1 || p.calls != 0 {
		t.Fatal("explicit selection did not bypass routing")
	}
	for _, args := range [][]string{{"--version"}, {"--json", "--version"}, {"--no-input", "--version"}, {"--help"}, {"run", "--help"}, {"status", "--plain"}} {
		out.Reset()
		diag.Reset()
		if a.Run(args) != 0 {
			t.Fatalf("mode %v failed", args)
		}
	}
	out.Reset()
	if code := a.Run([]string{"status", "--json", "--plain"}); code != 2 {
		t.Fatal("conflicting output flags")
	}
}

func TestDryCooldownAndFallback(t *testing.T) {
	var out, diag bytes.Buffer
	home := t.TempDir()
	p := &fakeProbe{signed: true}
	a := App{Out: &out, Err: &diag, Home: home, UsageSource: usage.Unsupported{}, Probe: p, Env: []string{writeConfig(t, hopOff)}}
	if a.Run([]string{"--dry-run", "cooldown", "codex/work"}) != 0 {
		t.Fatal("dry cooldown")
	}
	path := state.Path(home, "")
	if _, e := os.Stat(path); !os.IsNotExist(e) {
		t.Fatal("dry cooldown wrote state")
	}
	if state.Save(path, state.State{"codex/work": time.Now().Add(time.Hour)}) != nil {
		t.Fatal("save cooldown")
	}
	out.Reset()
	if a.Run([]string{"--dry-run", "run", "fake task", "--json"}) != 0 {
		t.Fatal("fallback failed")
	}
	var v map[string]any
	json.Unmarshal(out.Bytes(), &v)
	// codex/personal does not stand in for the cooled primary.
	if v["tool"] != "claude" || v["profile"] != "work" {
		t.Fatal("wrong fallback")
	}
}

type forbiddenClassifier struct{ t *testing.T }

func (f forbiddenClassifier) Choose(context.Context, string, []string, float64) classifier.Result {
	f.t.Fatal("usage invoked classifier")
	return classifier.Result{}
}

type fakeClassifier struct{ calls int }

func (f *fakeClassifier) Choose(context.Context, string, []string, float64) classifier.Result {
	f.calls++
	p := 0.95
	return classifier.Result{Family: "codex", Probability: &p, Confidence: &p, OK: true}
}

func TestRoutingDryRunClassifier(t *testing.T) {
	for _, args := range [][]string{
		{"--dry-run", "fake task", "--json"},
		{"run", "--dry-run", "fake task", "--json"},
		{"classify", "fake task", "--json"},
		{"--dry-run", "--plain", "fake task"},
	} {
		var out, diag bytes.Buffer
		home := t.TempDir()
		f := &fakeClassifier{}
		a := App{
			Out: &out, Err: &diag, Home: home, UsageSource: usage.Unsupported{}, Probe: &fakeProbe{signed: true}, Classifier: f,
			Execute: func(string, []string, []string) (int, error) { t.Fatal("dry-run launched"); return 0, nil },
		}
		if a.Run(args) != 0 || f.calls != 1 {
			t.Fatal("dry-run did not classify")
		}
		if !bytes.Contains(out.Bytes(), []byte("Jev classification")) || !bytes.Contains(out.Bytes(), []byte("0.95")) {
			t.Fatal("missing classification output")
		}
		onlyDecisionLog(t, home)
	}
}

func TestClassifierOffAndOverrides(t *testing.T) {
	var out, diag bytes.Buffer
	f := &fakeClassifier{}
	a := App{Out: &out, Err: &diag, Home: t.TempDir(), UsageSource: usage.Unsupported{}, Env: []string{"SB_CLASSIFIER_PROVIDER=invalid"}, Probe: &fakeProbe{signed: true}, Classifier: f}
	if a.Run([]string{"--dry-run", "fake task"}) != 2 {
		t.Fatal("invalid environment config")
	}
	if a.Run([]string{"--classifier-provider", "off", "--dry-run", "fake task", "--json"}) != 0 || f.calls != 0 {
		t.Fatal("off override")
	}
	var result map[string]any
	if json.Unmarshal(out.Bytes(), &result) != nil || result["confidence"] != nil {
		t.Fatal("rules confidence")
	}
}

func TestDoctorClassifier(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var out, diag bytes.Buffer
	a := App{Out: &out, Err: &diag, Home: t.TempDir(), UsageSource: usage.Unsupported{}, Env: []string{"SB_CLASSIFIER_PROVIDER=off"}, Classifier: forbiddenClassifier{t}}
	a.Run([]string{"doctor", "--json"})
	if !bytes.Contains(out.Bytes(), []byte("classifier provider off")) || bytes.Contains(out.Bytes(), []byte("classifier key present")) {
		t.Fatal("off doctor")
	}
	out.Reset()
	a.Env = []string{"TYPESAFE_API_KEY=fake-test-value"}
	a.Run([]string{"doctor", "--json"})
	if !bytes.Contains(out.Bytes(), []byte("classifier key present")) || bytes.Contains(out.Bytes(), []byte("fake-test-value")) {
		t.Fatal("doctor key presence")
	}
	if _, err := os.Stat(filepath.Join(a.Home, ".local", "share", "switchboard", "decisions.jsonl")); !os.IsNotExist(err) {
		t.Fatal("doctor wrote decision log")
	}
}

type calibrationClassifier struct{ probability float64 }

func (f calibrationClassifier) Choose(context.Context, string, []string, float64) classifier.Result {
	confidence, difficulty, dc := 0.3, 1.2, 0.2
	return classifier.Result{Family: "claude", Probability: &f.probability, Confidence: &confidence, Difficulty: &difficulty, DifficultyConfidence: &dc, OK: true}
}

func TestCalibrationProbabilityAndDifficulty(t *testing.T) {
	for _, command := range []string{"classify", "run"} {
		for _, probability := range []float64{0.55, 0.4} {
			var out, diag bytes.Buffer
			home := t.TempDir()
			a := App{Out: &out, Err: &diag, Home: home, UsageSource: usage.Unsupported{}, Probe: &fakeProbe{signed: true}, Classifier: calibrationClassifier{probability}, Execute: func(string, []string, []string) (int, error) { t.Fatal("calibration launched"); return 0, nil }}
			if a.Run([]string{command, "--dry-run", "--json", "fake task"}) != 0 {
				t.Fatal("calibration failed")
			}
			var result map[string]any
			if json.Unmarshal(out.Bytes(), &result) != nil {
				t.Fatal("invalid JSON")
			}
			source := "rules"
			if probability >= .5 {
				source = "jev"
			}
			if result["source"] != source || result["difficulty"] != nil || result["jev"].(map[string]any)["probability"] != probability {
				t.Fatal("decoupled gates or raw numbers")
			}
			onlyDecisionLog(t, home)
		}
	}
}

type profileProbe struct{ signed map[string]bool }

func (p profileProbe) Status(_ context.Context, s provider.Spec) provider.Status {
	a := s.Account
	v := p.signed[a.ID()]
	return provider.Status{Account: a, LoginOK: &v}
}

type forbiddenUsage struct{ t *testing.T }

func (f forbiddenUsage) Read(context.Context, string, string) (usage.Data, error) {
	f.t.Fatal("pin collected usage")
	return usage.Data{}, nil
}

func TestPins(t *testing.T) {
	for _, mode := range []string{"flag", "env", "config"} {
		for _, blocked := range []string{"", "signed-out", "cooldown"} {
			t.Run(mode+blocked, func(t *testing.T) {
				home := t.TempDir()
				var out, diag bytes.Buffer
				a := App{Out: &out, Err: &diag, Home: home, Probe: profileProbe{map[string]bool{"codex/personal": blocked != "signed-out", "claude/work": true}}, Classifier: forbiddenClassifier{t}, UsageSource: forbiddenUsage{t}}
				args := []string{"classify", "--json", "fake task"}
				switch mode {
				case "flag":
					args = append(args, "--account", "codex/personal")
				case "env":
					a.Env = []string{"SB_ACCOUNT=codex/personal"}
				case "config":
					path := filepath.Join(home, "config.toml")
					os.WriteFile(path, []byte("pin='codex/personal'"), 0o600)
					args = append(args, "--config", path)
				}
				if blocked == "cooldown" {
					state.Save(state.Path(home, ""), state.State{"codex/personal": time.Now().Add(time.Hour)})
				}
				code := a.Run(args)
				if blocked != "" {
					if code != 3 {
						t.Fatal(code)
					}
					return
				}
				if code != 0 {
					t.Fatal(diag.String())
				}
				var r map[string]any
				json.Unmarshal(out.Bytes(), &r)
				records, err := decision.Read(decision.Path(home, ""))
				if err != nil || len(records) != 1 || records[0].Label == nil || records[0].Label.Account != "codex/personal" {
					t.Fatal("missing implicit pin label")
				}
				if r["tool"] != "codex" || r["profile"] != "personal" {
					t.Fatal("pin changed")
				}
			})
		}
	}
}

type headroomSource struct{}

func (headroomSource) Read(_ context.Context, tool, profile string) (usage.Data, error) {
	v := 80.
	if profile == "personal" {
		v = 20
	}
	return usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: &v}, nil
}

func TestDefaultFamilyAndStatusFallback(t *testing.T) {
	for _, codex := range []bool{true, false} {
		home := t.TempDir()
		path := filepath.Join(home, "config.toml")
		os.WriteFile(path, []byte("default='codex/work'\n[classifier]\nprovider='off'"), 0o600)
		var out, diag bytes.Buffer
		a := App{Out: &out, Err: &diag, Home: home, Probe: profileProbe{map[string]bool{"codex/work": codex, "codex/personal": codex, "claude/work": true}}, UsageSource: headroomSource{}, Classifier: forbiddenClassifier{t}}
		if a.Run([]string{"--config", path, "classify", "--json", "fake task"}) != 0 {
			t.Fatal(diag.String())
		}
		var r map[string]any
		json.Unmarshal(out.Bytes(), &r)
		if codex {
			if r["tool"] != "codex" || r["profile"] != "personal" {
				t.Fatal("default became pin")
			}
		} else if r["tool"] != "claude" {
			t.Fatal("no family fallback")
		}
	}
}

func TestLoginCommand(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	for _, tool := range []string{"claude", "codex", "agy"} {
		if os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700) != nil {
			t.Fatal("fake binary")
		}
	}
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfgPath, []byte(`
[[tool_accounts]]
id = "claude/client"
label = "Claude (client)"
config_dir = "~/claude-client"
[[tool_accounts]]
id = "codex/client"
label = "Codex (client)"
home = "~/codex-client"
[[tool_accounts]]
id = "agy/second"
label = "Antigravity (second)"
home = "~/agy-second"
`), 0o600)

	var gotPath string
	var gotArgs, gotEnv []string
	execFn := func(path string, args, env []string) (int, error) {
		gotPath, gotArgs, gotEnv = path, args, env
		return 0, nil
	}
	newApp := func(out, diag *bytes.Buffer) *App {
		return &App{Out: out, Err: diag, Home: home, Env: []string{"PATH=" + binDir, "SB_CONFIG=" + cfgPath}, Execute: execFn}
	}

	// Dry-run does not create directory or invoke Execute.
	var out, diag bytes.Buffer
	if newApp(&out, &diag).Run([]string{"--dry-run", "login", "claude/client"}) != 0 || gotPath != "" {
		t.Fatal("dry-run login failed", diag.String())
	}
	if _, err := os.Stat(filepath.Join(home, "claude-client")); !os.IsNotExist(err) {
		t.Fatal("dry-run created config_dir")
	}

	// Real claude login creates config_dir and invokes claude auth login.
	out.Reset()
	diag.Reset()
	if newApp(&out, &diag).Run([]string{"login", "claude/client"}) != 0 {
		t.Fatal("claude login failed", diag.String())
	}
	if len(gotArgs) != 2 || gotArgs[0] != "auth" || gotArgs[1] != "login" {
		t.Fatal("unexpected claude args", gotArgs)
	}
	if info, err := os.Stat(filepath.Join(home, "claude-client")); err != nil || !info.IsDir() {
		t.Fatal("claude config_dir not created")
	}
	hasConfigDir := false
	for _, e := range gotEnv {
		if e == "CLAUDE_CONFIG_DIR="+filepath.Join(home, "claude-client") {
			hasConfigDir = true
		}
	}
	if !hasConfigDir {
		t.Fatal("missing CLAUDE_CONFIG_DIR", gotEnv)
	}

	// Codex login invokes codex login.
	gotPath, gotArgs = "", nil
	if newApp(&out, &diag).Run([]string{"login", "codex/client"}) != 0 || len(gotArgs) != 1 || gotArgs[0] != "login" {
		t.Fatal("codex login failed", gotArgs, diag.String())
	}

	// Agy login creates home and invokes agy.
	gotPath, gotArgs = "", nil
	if newApp(&out, &diag).Run([]string{"login", "agy/second"}) != 0 || len(gotArgs) != 0 {
		t.Fatal("agy login failed", gotArgs, diag.String())
	}
	if info, err := os.Stat(filepath.Join(home, "agy-second")); err != nil || !info.IsDir() {
		t.Fatal("agy home not created")
	}

	// Claude without config_dir fails with exit 2.
	cfgNoDir := filepath.Join(t.TempDir(), "nodir.toml")
	os.WriteFile(cfgNoDir, []byte(""), 0o600)
	a := App{Out: &out, Err: &diag, Home: home, Env: []string{"PATH=" + binDir, "SB_CONFIG=" + cfgNoDir}, Execute: execFn}
	if a.Run([]string{"login", "claude/work"}) != 2 {
		t.Fatal("expected exit 2 for token-based claude login")
	}
}

func TestStatuslineCommand(t *testing.T) {
	home := t.TempDir()
	payload := `{"rate_limits":{"five_hour":{"used_percentage":18.5,"resets_at":1800000100},"seven_day":{"used_percentage":42.0,"resets_at":1800000000}}}`
	var out, diag bytes.Buffer
	a := App{
		In:   strings.NewReader(payload),
		Out:  &out,
		Err:  &diag,
		Home: home,
		Env:  []string{"SB_ACTIVE_ACCOUNT=claude/work"},
	}
	if a.Run([]string{"statusline"}) != 0 {
		t.Fatalf("statusline failed: %s", diag.String())
	}
	snap, err := (usage.Snapshot{Dir: usage.SnapshotDir(home, "")}).Read(context.Background(), "claude", "work")
	if err != nil || snap.Five == nil || *snap.Five != 18.5 || snap.Weekly == nil || *snap.Weekly != 42.0 {
		t.Fatalf("expected claude-work snapshot, got %+v err=%v", snap, err)
	}

	// Non-rate-limit statusLine tick is a silent no-op.
	a.In = strings.NewReader(`{"model":{"id":"claude"}}`)
	if a.Run([]string{"statusline"}) != 0 {
		t.Fatalf("expected silent no-op for payload without rate_limits")
	}
}

func TestStatuslineRequiresNamedProfile(t *testing.T) {
	payload := `{"rate_limits":{"five_hour":{"used_percentage":1,"resets_at":1800000100}}}`
	for _, env := range [][]string{nil, {"SB_ACTIVE_ACCOUNT=claude/plain"}, {"SB_ACTIVE_ACCOUNT=codex/work"}} {
		home := t.TempDir()
		var out, diag bytes.Buffer
		a := App{In: strings.NewReader(payload), Out: &out, Err: &diag, Home: home, Env: env}
		if code := a.Run([]string{"statusline"}); code != 0 || diag.Len() != 0 || out.Len() != 0 {
			t.Fatalf("env %v: code %d diag %q", env, code, diag.String())
		}
		if entries, _ := os.ReadDir(usage.SnapshotDir(home, "")); len(entries) != 0 {
			t.Fatal("snapshot written without a named profile")
		}
	}
	var out, diag bytes.Buffer
	a := App{In: strings.NewReader(payload), Out: &out, Err: &diag, Home: t.TempDir(), Env: nil}
	if a.Run([]string{"statusline", "plain"}) != 2 {
		t.Fatal("explicit plain profile accepted")
	}
}

func TestStatusAndUsageListOnlyNamedClaudeProfiles(t *testing.T) {
	for _, cmdName := range []string{"status", "usage"} {
		var out, diag bytes.Buffer
		a := App{Home: t.TempDir(), Env: []string{"SB_CONFIG=" + filepath.Join(t.TempDir(), "none.toml")}, Out: &out, Err: &diag, Probe: &fakeProbe{signed: true}, UsageSource: usage.Unsupported{}}
		a.Run([]string{cmdName, "--json"})
		var rep struct{ Accounts []map[string]any }
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatal(cmdName, err, out.String())
		}
		var claude []string
		for _, r := range rep.Accounts {
			if r["tool"] == "claude" {
				claude = append(claude, r["profile"].(string))
			}
		}
		if !reflect.DeepEqual(claude, []string{"work", "personal"}) {
			t.Fatal(cmdName, "claude profiles", claude)
		}
	}
}

func TestSchemaListsTopLevelCommands(t *testing.T) {
	var out, diag bytes.Buffer
	a := App{Out: &out, Err: &diag, Home: t.TempDir()}
	if code := a.Run([]string{"schema", "--json"}); code != 0 {
		t.Fatal(code)
	}
	var doc struct {
		Commands struct {
			Children []struct {
				Name string `json:"name"`
			} `json:"children"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, child := range doc.Commands.Children {
		names[child.Name] = true
	}
	for _, name := range []string{"usage", "status", "exec", "rex", "acp"} {
		if !names[name] {
			t.Fatalf("missing %s", name)
		}
	}
}
