package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/rex"
)

type rexEnv struct {
	t                *testing.T
	home, fake, root string
	state            string
	noServer         bool
	extra            []string
}

func newRexEnv(t *testing.T) *rexEnv {
	t.Helper()
	d := t.TempDir()
	e := &rexEnv{t: t, home: filepath.Join(d, "home"), fake: filepath.Join(d, "fake"), root: filepath.Join(d, "logs"), state: filepath.Join(d, "state", "sessions.json")}
	os.MkdirAll(e.home, 0o755)
	os.MkdirAll(e.fake, 0o755)
	return e
}

func (e *rexEnv) run(args ...string) (int, string, string) {
	e.t.Helper()
	bin, _ := filepath.Abs("testdata/fake-rex.sh")
	var out, errb bytes.Buffer
	env := []string{"PATH=" + os.Getenv("PATH"), "SB_REX_BIN=" + bin, "FAKE_REX_DIR=" + e.fake, "SB_REX_STATE=" + e.state, "SB_REX_LOG_ROOT=" + e.root, "XDG_DATA_HOME=" + filepath.Join(e.home, "data"), "XDG_CONFIG_HOME=" + filepath.Join(e.home, "cfg")}
	if !e.noServer {
		env = append(env, "SB_REX_SERVER=https://rex.example.test")
	}
	a := App{Out: &out, Err: &errb, Home: e.home, Env: append(env, e.extra...)}
	code := a.Run(args)
	return code, out.String(), errb.String()
}

func (e *rexEnv) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.fake, name))
	return string(b)
}

func (e *rexEnv) write(name, s string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.fake, name), []byte(s), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *rexEnv) count(prefix string) int {
	n := 0
	for _, l := range strings.Split(e.read("calls"), "\n") {
		if strings.HasPrefix(l, "--autostart=false -S https://rex.example.test "+prefix) {
			n++
		}
	}
	return n
}

func (e *rexEnv) st() *rex.File {
	f, err := rex.Store{Path: e.state}.Load()
	if err != nil {
		e.t.Fatal(err)
	}
	return f
}

func (e *rexEnv) job(repo, job string) *rex.Job {
	if r := e.st().Repos[repo]; r != nil {
		return r.Jobs[job]
	}
	return nil
}
func (e *rexEnv) windows() string { return e.read("windows") }

func TestRexRunLifecycle(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	code, _, errs := e.run("--no-log", "rex", "run", "--repo", "myrepo", "--job", "a", "--cwd", cwd, "--", "echo hi")
	if code != 0 {
		t.Fatalf("code %d %s", code, errs)
	}
	if !strings.Contains(errs, "sb rex: myrepo/a exit 0 (log: "+filepath.Join(e.root, "myrepo", "a.log")+")") {
		t.Fatalf("stderr %q", errs)
	}
	if e.count("new myrepo --window home") != 1 {
		t.Fatalf("new calls: %s", e.read("calls"))
	}
	f := e.st()
	r := f.Repos["myrepo"]
	if r.SessionID == "" || r.HomeWindowID == "" || f.Server != "https://rex.example.test" || f.Version != 1 {
		t.Fatalf("state %+v", f)
	}
	if j := r.Jobs["a"]; j.State != "ok" || j.ExitCode == nil || *j.ExitCode != 0 || j.WindowID == "" || j.BlockID == "" || j.FinishedAt == "" {
		t.Fatalf("job %+v", j)
	}
	if strings.Contains(e.windows(), "\ta\t") || !strings.Contains(e.windows(), "\thome\t") {
		t.Fatalf("exit 0 must close the job window only: %s", e.windows())
	}
	if b, _ := os.ReadFile(filepath.Join(e.root, "myrepo", "a.log")); !strings.Contains(string(b), "hi\n") || !strings.Contains(string(b), "=== run ") {
		t.Fatalf("log %q", b)
	}
	// Second run reuses the session ID: no second `new`.
	if code, _, errs = e.run("--no-log", "rex", "run", "--repo", "myrepo", "--job", "a", "--cwd", cwd, "--", "true"); code != 0 {
		t.Fatal(errs)
	}
	if e.count("new myrepo") != 1 || e.st().Repos["myrepo"].SessionID != r.SessionID {
		t.Fatal("second session created")
	}
	// Flags are always passed.
	for _, l := range strings.Split(strings.TrimSpace(e.read("calls")), "\n") {
		if !strings.HasPrefix(l, "--autostart=false -S https://rex.example.test ") || strings.Contains(l, "session-naming") {
			t.Fatalf("bad invocation %q", l)
		}
	}
}

func TestRexRunFailureKeepsWindowAndRename(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	code, _, errs := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--", "echo oops; exit 7")
	if code != 7 || !strings.Contains(errs, "exit 7") {
		t.Fatalf("code %d %s", code, errs)
	}
	j := e.job("r", "j")
	if j.State != "failed" || *j.ExitCode != 7 || !strings.Contains(e.windows(), "\tj\t") {
		t.Fatalf("job %+v windows %s", j, e.windows())
	}
	oldWin := j.WindowID
	if code, _, errs = e.run("--no-log", "rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--", "true"); code != 0 {
		t.Fatal(errs)
	}
	var renamed string
	for name, jj := range e.st().Repos["r"].Jobs {
		if jj.WindowID == oldWin {
			renamed = name
		}
	}
	if !strings.HasPrefix(renamed, "j-failed-") || len(renamed) != len("j-failed-")+6 || !strings.Contains(e.windows(), "\t"+renamed+"\t") {
		t.Fatalf("rename %q windows %s", renamed, e.windows())
	}
	// exit codes above 125 are clamped.
	if code, _, _ := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "big", "--cwd", cwd, "--", "exit 200"); code != 125 {
		t.Fatalf("clamp %d", code)
	}
}

func TestRexRunRunningRefused(t *testing.T) {
	e := newRexEnv(t)
	e.write("hold", "")
	cwd := t.TempDir()
	code, out, errs := e.run("--no-log", "--json", "rex", "run", "--repo", "r", "--job", "w", "--cwd", cwd, "--detach", "--", "sleep 1")
	if code != 0 {
		t.Fatal(errs)
	}
	var doc map[string]any
	if json.Unmarshal([]byte(out), &doc) != nil || doc["window_id"] == "" || doc["block_id"] == "" || doc["session_id"] == "" {
		t.Fatalf("doc %s", out)
	}
	if e.job("r", "w").State != "running" {
		t.Fatal("not running")
	}
	if code, _, errs = e.run("--no-log", "rex", "run", "--repo", "r", "--job", "w", "--cwd", cwd, "--detach", "--", "x"); code != 2 || !strings.Contains(errs, "already running") {
		t.Fatalf("code %d %s", code, errs)
	}
}

func TestRexSessionResolution(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	e.write("sessions", "session:a\tdup\nsession:b\tdup\n")
	if code, _, errs := e.run("--no-log", "rex", "run", "--repo", "dup", "--job", "x", "--cwd", cwd, "--", "true"); code != 1 || !strings.Contains(errs, "more than one") || e.count("new") != 0 {
		t.Fatalf("code %d %s", code, errs)
	}
	// ID gone from state, exactly one label match: adopt.
	e.write("sessions", "session:z\tadopt\n")
	e.write("windows", "session:z\twindow:h\thome\tblock:h\n")
	os.MkdirAll(filepath.Dir(e.state), 0o700)
	os.WriteFile(e.state, []byte(`{"version":1,"server":"s","repos":{"adopt":{"session_id":"session:old","home_window_id":"","jobs":{}}}}`), 0o600)
	if code, _, errs := e.run("--no-log", "rex", "run", "--repo", "adopt", "--job", "x", "--cwd", cwd, "--", "true"); code != 0 {
		t.Fatal(errs)
	}
	r := e.st().Repos["adopt"]
	if r.SessionID != "session:z" || r.HomeWindowID != "window:h" || e.count("new") != 0 {
		t.Fatalf("adopt %+v", r)
	}
}

func TestRexReap(t *testing.T) {
	e := newRexEnv(t)
	e.write("sessions", "session:1\tr\n")
	e.write("windows", "session:1\twindow:ok\tok\tblock:ok\nsession:1\twindow:run\trun\tblock:run\nsession:1\twindow:old\told\tblock:old\nsession:1\twindow:new\tnew\tblock:new\nsession:1\twindow:home\thome\tblock:home\n")
	os.MkdirAll(e.fake+"/exit", 0o755)
	e.write("exit/block:ok", "0")
	e.write("exit/block:old", "3")
	e.write("exit/block:new", "3")
	// block:run has no exit file => still running; block:lost is not in windows.
	hour := func(h int) string { return time.Now().Add(-time.Duration(h) * time.Hour).UTC().Format(time.RFC3339) }
	three := 3
	st := rex.File{Version: 1, Repos: map[string]*rex.Repo{"r": {SessionID: "session:1", HomeWindowID: "window:home", Jobs: map[string]*rex.Job{
		"ok":   {WindowID: "window:ok", BlockID: "block:ok", State: "running"},
		"run":  {WindowID: "window:run", BlockID: "block:run", State: "running"},
		"lost": {WindowID: "window:lost", BlockID: "block:lost", State: "running"},
		"old":  {WindowID: "window:old", BlockID: "block:old", State: "failed", ExitCode: &three, FinishedAt: hour(30)},
		"new":  {WindowID: "window:new", BlockID: "block:new", State: "failed", ExitCode: &three, FinishedAt: hour(1)},
	}}}}
	b, _ := json.Marshal(st)
	os.MkdirAll(filepath.Dir(e.state), 0o700)
	os.WriteFile(e.state, b, 0o600)
	if code, _, errs := e.run("rex", "reap", "--failed-ttl", "24h"); code != 0 {
		t.Fatal(errs)
	}
	jobs := e.st().Repos["r"].Jobs
	if jobs["ok"].State != "ok" || jobs["run"].State != "running" || jobs["new"].State != "failed" || jobs["lost"] != nil || jobs["old"] != nil {
		t.Fatalf("jobs %+v", jobs)
	}
	w := e.windows()
	if strings.Contains(w, "window:ok") || strings.Contains(w, "window:old") || !strings.Contains(w, "window:run") || !strings.Contains(w, "window:new") || !strings.Contains(w, "window:home") {
		t.Fatalf("windows %s", w)
	}
	if e.count("session") != 0 {
		t.Fatal("reap touched a session")
	}
}

func TestRexFold(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	if code, _, errs := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "seed", "--cwd", cwd, "--", "true"); code != 0 {
		t.Fatal(errs)
	}
	dst := e.st().Repos["r"].SessionID
	e.write("sessions", e.read("sessions")+"session:old\toldname\n")
	e.write("windows", e.windows()+"session:old\twindow:o1\tfoo\tblock:o1\nsession:old\twindow:o2\tbar\tblock:o2\n")
	e.write("exit/block:o1", "0")
	// o2 still running: refuse.
	if code, _, errs := e.run("rex", "fold", "--repo", "r", "--from", "oldname", "--as", "legacy"); code != 2 || !strings.Contains(errs, "allow-running") || strings.Contains(e.windows(), "window:o1\t") && strings.Contains(e.windows(), dst+"\twindow:o1") {
		t.Fatalf("code %d %s", code, errs)
	}
	if code, _, errs := e.run("rex", "fold", "--repo", "r", "--from", "oldname", "--as", "legacy", "--allow-running", "--kill-source"); code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	jobs := e.st().Repos["r"].Jobs
	if jobs["legacy"] == nil || jobs["legacy-2"] == nil || jobs["legacy"].State != "ok" || jobs["legacy-2"].State != "running" || jobs["legacy"].Log != "" {
		t.Fatalf("jobs %+v", jobs)
	}
	if !strings.Contains(e.windows(), dst+"\twindow:o1\tlegacy\t") || !strings.Contains(e.windows(), dst+"\twindow:o2\tlegacy-2\t") || strings.Contains(e.read("sessions"), "session:old") {
		t.Fatalf("windows %s sessions %s", e.windows(), e.read("sessions"))
	}
	// Ambiguous label requires full ID.
	e.write("sessions", e.read("sessions")+"session:x\tdupe\nsession:y\tdupe\n")
	if code, _, errs := e.run("rex", "fold", "--repo", "r", "--from", "dupe", "--as", "n"); code != 2 || !strings.Contains(errs, "full session ID") {
		t.Fatalf("code %d %s", code, errs)
	}
}

func TestRexLsAndClose(t *testing.T) {
	e := newRexEnv(t)
	e.write("hold", "")
	cwd := t.TempDir()
	e.run("--no-log", "rex", "run", "--repo", "r", "--job", "w", "--cwd", cwd, "--detach", "--", "sleep 1")
	code, out, _ := e.run("--json", "rex", "ls")
	var doc struct{ Rows []map[string]any }
	if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || len(doc.Rows) != 1 || doc.Rows[0]["state"] != "running" {
		t.Fatalf("ls %s", out)
	}
	// Window vanishes from Rex: flagged gone.
	e.write("windows", "")
	if _, out, _ := e.run("--plain", "rex", "ls"); !strings.Contains(out, "\tgone\t") || strings.Contains(out, "REPO") {
		t.Fatalf("plain %q", out)
	}
	e.write("windows", "session:1\twindow:2\tw\tblock:3\n")
	if code, _, errs := e.run("rex", "close", "--repo", "r", "--job", "w"); code != 2 || !strings.Contains(errs, "running") {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, errs := e.run("rex", "close", "--repo", "r", "--job", "w", "--force"); code != 0 {
		t.Fatal(errs)
	}
	if e.job("r", "w") != nil || e.count("session") != 0 {
		t.Fatal("close left state or touched session")
	}
	if code, _, _ := e.run("rex", "close", "--repo", "r", "--job", "home"); code != 2 {
		t.Fatal("home must be rejected")
	}
}

func TestRexDryRunAndValidation(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	code, out, _ := e.run("--dry-run", "rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--", "echo", "a b")
	if code != 0 || !strings.Contains(out, "bash -lc") || e.read("calls") != "" {
		t.Fatalf("dry run %d %q", code, out)
	}
	for _, p := range []string{e.state, e.root, filepath.Join(e.home, "data")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("dry-run created %s", p)
		}
	}
	missing := filepath.Join(cwd, "missing.md")
	for _, args := range [][]string{
		{"--repo", "Bad_Slug", "--job", "j", "--", "x"},
		{"--repo", "-bad", "--job", "j", "--", "x"},
		{"--repo", "r", "--job", "home", "--", "x"},
		{"--repo", "r", "--job", "Bad", "--", "x"},
		{"--repo", "r", "--job", "j"},
		{"--repo", "r", "--job", "j", "--stdin", missing, "--", "x"},
		{"--repo", "r", "--job", "j", "--cwd", missing, "--", "x"},
	} {
		if code, _, _ := e.run(append([]string{"rex", "run"}, args...)...); code != 2 {
			t.Fatalf("%v => %d", args, code)
		}
	}
	if e.read("calls") != "" {
		t.Fatal("invalid input reached rex")
	}
}

func TestRexScriptShapeStdinAndQuoting(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	in := filepath.Join(cwd, "my prompt's file.md")
	os.WriteFile(in, []byte("from stdin\n"), 0o600)
	weird := "a b\tit's \"q\" $HOME `x`\nline2"
	code, _, errs := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "q", "--cwd", cwd, "--stdin", in, "--", "sh", "-c", `cat; printf '%s' "$1"`, "_", weird)
	if code != 0 {
		t.Fatal(errs)
	}
	log, _ := os.ReadFile(filepath.Join(e.root, "r", "q.log"))
	if !strings.Contains(string(log), "from stdin\n"+weird) {
		t.Fatalf("round trip failed: %q", log)
	}
	argv := strings.Split(strings.TrimSuffix(e.read("last_argv"), "\x00"), "\x00")
	if len(argv) != 3 || argv[0] != "bash" || argv[1] != "-lc" {
		t.Fatalf("argv %q", argv)
	}
	s := argv[2]
	if !strings.HasPrefix(s, "set -o pipefail; mkdir -p ") || !strings.Contains(s, "} 2>&1 | tee -a ") || strings.Index(s, "pipefail") > strings.Index(s, "tee") {
		t.Fatalf("script %q", s)
	}
}

func TestRexSchemaAndDecisionLog(t *testing.T) {
	e := newRexEnv(t)
	_, out, _ := e.run("schema", "--json")
	if !strings.Contains(out, `"name":"rex"`) {
		t.Fatal("schema lacks rex")
	}
	for _, c := range []string{`"name":"run"`, `"name":"reap"`, `"name":"fold"`, `"name":"close"`, `"name":"ls"`, `"name":"stdin"`, `"name":"kill-source"`} {
		if !strings.Contains(out, c) {
			t.Fatalf("schema lacks %s", c)
		}
	}
	cwd := t.TempDir()
	secret := "TOPSECRET-VALUE"
	if code, _, errs := e.run("rex", "run", "--repo", "r", "--job", "d", "--cwd", cwd, "--", "echo "+secret); code != 0 {
		t.Fatal(errs)
	}
	path := filepath.Join(e.home, "data", "switchboard", "decisions.jsonl")
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), secret) || !strings.Contains(string(b), `"type":"rex_job"`) || !strings.Contains(string(b), `"argv_sha256"`) || !strings.Contains(string(b), `"family":"rex"`) {
		t.Fatalf("log %q %v", b, err)
	}
	// Readers still work with rex_job records present.
	for _, args := range [][]string{{"tune", "--json"}, {"feedback", "last", "--ok"}} {
		code, _, errs := e.run(args...)
		if args[0] == "tune" && code != 0 {
			t.Fatalf("tune broke: %s", errs)
		}
		if args[0] == "feedback" && (code != 2 || !strings.Contains(errs, "decision not found")) {
			t.Fatalf("feedback %d %s", code, errs)
		}
	}
	if code, _, _ := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "e", "--cwd", cwd, "--", "true"); code != 0 {
		t.Fatal("no-log run")
	}
	if b2, _ := os.ReadFile(path); !bytes.Equal(b, b2) {
		t.Fatal("--no-log wrote a record")
	}
}

func TestRexNoServerFailsBeforeSideEffects(t *testing.T) {
	e := newRexEnv(t)
	e.noServer = true
	cwd := t.TempDir()
	for _, args := range [][]string{
		{"rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--", "true"},
		{"rex", "reap"},
		{"rex", "close", "--repo", "r", "--job", "j"},
		{"rex", "fold", "--repo", "r", "--from", "old", "--as", "x"},
	} {
		code, _, errs := e.run(append([]string{"--no-log"}, args...)...)
		if code != 2 || !strings.Contains(errs, "SB_REX_SERVER") || !strings.Contains(errs, "[rex] server") {
			t.Fatalf("%v => %d %q", args, code, errs)
		}
	}
	if e.read("calls") != "" {
		t.Fatal("rex was called")
	}
	for _, p := range []string{e.state, e.root} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("created %s", p)
		}
	}
	// ls: state-only output with a stderr note, still no rex calls.
	code, _, errs := e.run("rex", "ls")
	if code != 0 || !strings.Contains(errs, "SB_REX_SERVER") || e.read("calls") != "" {
		t.Fatalf("ls %d %q", code, errs)
	}
}

func TestRexDryRunNoServer(t *testing.T) {
	e := newRexEnv(t)
	e.noServer = true
	cwd := t.TempDir()
	for _, args := range [][]string{
		{"rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--", "true"},
		{"rex", "reap"},
		{"rex", "close", "--repo", "r", "--job", "j"},
		{"rex", "fold", "--repo", "r", "--from", "old", "--as", "x"},
	} {
		code, out, errs := e.run(append([]string{"--dry-run", "--json"}, args...)...)
		var doc struct {
			Server string `json:"server"`
			DryRun bool   `json:"dry_run"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &doc) != nil || doc.Server != "<unset>" || !doc.DryRun {
			t.Fatalf("%v => %d %q %q", args, code, out, errs)
		}
	}
	if e.read("calls") != "" {
		t.Fatal("rex was called")
	}
}

func TestRexConfigPrecedence(t *testing.T) {
	e := newRexEnv(t)
	e.noServer = true
	cfg := filepath.Join(e.home, "cfg", "switchboard", "config.toml")
	os.MkdirAll(filepath.Dir(cfg), 0o755)
	cfgState := filepath.Join(e.home, "cfgstate.json")
	body := "[rex]\nserver = \"https://cfg.example.test\"\nstate = \"" + cfgState + "\"\nlog_root = \"~/cfglogs\"\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := func(extra ...string) (rexCtx, error) {
		app := App{Home: e.home, Env: append([]string{"XDG_CONFIG_HOME=" + filepath.Join(e.home, "cfg")}, extra...)}
		return app.rexCtx(CLI{}, app.loadUnpinnedConfig)
	}
	x, err := a()
	if err != nil || x.server != "https://cfg.example.test" || x.st.Path != cfgState || x.logRoot != filepath.Join(e.home, "cfglogs") {
		t.Fatalf("config %+v %v", x, err)
	}
	x, _ = a("SB_REX_SERVER=https://env.example.test", "SB_REX_STATE=/env/s.json", "SB_REX_LOG_ROOT=/env/logs")
	if x.server != "https://env.example.test" || x.st.Path != "/env/s.json" || x.logRoot != "/env/logs" {
		t.Fatalf("env %+v", x)
	}
	os.Remove(cfg)
	x, _ = a()
	if x.server != "" || x.st.Path != filepath.Join(e.home, ".local", "state", "switchboard", "rex-sessions.json") || x.logRoot != filepath.Join(e.home, "rex-logs") {
		t.Fatalf("default %+v", x)
	}
}

func TestRexRetriesReadOnlyOnly(t *testing.T) {
	e := newRexEnv(t)
	cwd := t.TempDir()
	if code, _, errs := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "j", "--cwd", cwd, "--detach", "--", "true"); code != 0 {
		t.Fatal(errs)
	}
	e.write("fail_once", "ls --json")
	before := e.count("ls --json")
	if code, _, errs := e.run("--no-log", "rex", "fold", "--repo", "r", "--from", "nope", "--as", "x"); code != 2 || strings.Contains(errs, "exit 4") {
		t.Fatalf("fold should retry past transient failure: %d %q", code, errs)
	}
	if n := e.count("ls --json") - before; n != 3 { // failed once, then EnsureSession + Sessions
		t.Fatalf("ls attempts %d", n)
	}
	// Mutating call: one attempt only.
	e.write("fail_once", "window new")
	n := e.count("window new")
	code, _, errs := e.run("--no-log", "rex", "run", "--repo", "r", "--job", "k", "--cwd", cwd, "--", "true")
	if code != 1 || e.count("window new")-n != 1 {
		t.Fatalf("mutating retry? %d %q", code, errs)
	}
}
