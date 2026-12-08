package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"switchboard/internal/usage"
)

func TestPickReadOnlyAndHeadroom(t *testing.T) {
	a, diag := routeApp(t, "", headroomSource{})
	out := a.Out.(*bytes.Buffer)
	stateDir := filepath.Join(a.Home, ".local", "state")
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"pick", "claude"}, 0, "claude/personal\n"},
		{[]string{"pick", "claude", "--min-headroom", "90"}, 3, ""},
		{[]string{"pick", "invalid"}, 2, ""},
	} {
		out.Reset()
		diag.Reset()
		if code := a.Run(tc.args); code != tc.code || out.String() != tc.want {
			t.Fatalf("%v: %d %q %q", tc.args, code, out.String(), diag.String())
		}
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("pick wrote state: %v", err)
	}
	out.Reset()
	diag.Reset()
	if a.Run([]string{"pick", "claude", "--json"}) != 0 {
		t.Fatal(diag.String())
	}
	var v map[string]any
	if json.Unmarshal(out.Bytes(), &v) != nil || v["account"] != "claude/personal" || v["headroom_pct"] != float64(80) {
		t.Fatal(out.String())
	}
}

func TestPickCodexPrimaryAndSchema(t *testing.T) {
	for _, tc := range []struct {
		config string
		code   int
		want   string
	}{{"", 3, ""}, {hopOn, 0, "codex/personal\n"}} {
		a, diag := routeApp(t, tc.config, headroomSource{}, "codex/work")
		out := a.Out.(*bytes.Buffer)
		out.Reset()
		diag.Reset()
		if code := a.Run([]string{"pick", "codex"}); code != tc.code || out.String() != tc.want {
			t.Fatalf("%d %q %q", code, out.String(), diag.String())
		}
	}
	a, _ := routeApp(t, "", headroomSource{})
	out := a.Out.(*bytes.Buffer)
	if a.Run([]string{"schema", "--json"}) != 0 || !strings.Contains(out.String(), `"name":"pick"`) {
		t.Fatal("schema missing pick")
	}
}

func TestPickValidationShapeAndPins(t *testing.T) {
	a, diag := routeApp(t, "", headroomSource{})
	out := a.Out.(*bytes.Buffer)
	for _, args := range [][]string{{"pick", "claude", "--min-headroom", "-1"}, {"pick", "claude", "--min-headroom", "101"}, {"pick", "claude", "--min-headroom", "NaN"}} {
		out.Reset()
		diag.Reset()
		if code := a.Run(args); code != 2 || out.Len() != 0 {
			t.Fatal(args, code, out.String(), diag.String())
		}
	}
	a.Env = append(a.Env, "SB_ACCOUNT=claude/work")
	for _, args := range [][]string{{"pick", "claude", "--json"}, {"--account", "claude/work", "pick", "claude", "--json"}} {
		out.Reset()
		diag.Reset()
		if code := a.Run(args); code != 0 {
			t.Fatal(code, diag.String())
		}
		var v map[string]any
		if err := json.Unmarshal(out.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"family", "account", "reason", "headroom_pct", "weekly_used_pct", "five_hour_used_pct"} {
			if _, ok := v[key]; !ok {
				t.Fatal(key, v)
			}
		}
		if len(v) != 6 || v["account"] != "claude/personal" || v["family"] != "claude" {
			t.Fatal(v)
		}
	}
}

type pickUsage map[string]*float64

func (p pickUsage) Read(_ context.Context, tool, profile string) (usage.Data, error) {
	return usage.Data{Source: "fake", ObservedAt: time.Now(), Weekly: p[tool+"/"+profile]}, nil
}

func TestPickEligibility(t *testing.T) {
	fifty, exhausted, twenty := 50., 95., 20.
	for _, tc := range []struct {
		name   string
		source pickUsage
		cooled []string
		signed map[string]bool
		args   []string
		env    string
		want   string
		code   int
	}{
		{name: "cooldown", source: pickUsage{"claude/work": &twenty, "claude/personal": &fifty}, cooled: []string{"claude/work"}, want: "claude/personal\n"},
		{name: "exhausted", source: pickUsage{"claude/work": &exhausted, "claude/personal": &fifty}, want: "claude/personal\n"},
		{name: "signed out", source: pickUsage{"claude/work": &twenty, "claude/personal": &fifty}, signed: map[string]bool{"claude/personal": true}, want: "claude/personal\n"},
		{name: "minimum excludes unknown and fifty", source: pickUsage{"claude/work": &fifty}, args: []string{"--min-headroom", "60"}, code: 3},
		{name: "default admits unknown", source: pickUsage{"claude/work": &exhausted}, want: "claude/personal\n"},
		{name: "pins ignored", source: pickUsage{"claude/work": &fifty, "claude/personal": &twenty}, args: []string{"--account", "claude/work"}, env: "SB_ACCOUNT=claude/work", want: "claude/personal\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, diag := routeApp(t, "", tc.source, tc.cooled...)
			if tc.signed != nil {
				a.Probe = profileProbe{tc.signed}
			}
			if tc.env != "" {
				a.Env = append(a.Env, tc.env)
			}
			out := a.Out.(*bytes.Buffer)
			out.Reset()
			diag.Reset()
			args := append([]string{"pick", "claude"}, tc.args...)
			if code := a.Run(args); code != tc.code || out.String() != tc.want {
				t.Fatalf("%d %q %q", code, out.String(), diag.String())
			}
		})
	}
}

func TestPickStrictReadOnlySnapshot(t *testing.T) {
	home, stateHome := t.TempDir(), t.TempDir()
	dir := filepath.Join(stateHome, "switchboard")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cooldowns.json", "usage-cache.json", "usage-last-good.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func() map[string]string {
		result := map[string]string{}
		for _, root := range []string{home, stateHome} {
			err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := d.Info()
				if err != nil {
					return err
				}
				var sum [32]byte
				if !d.IsDir() {
					b, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					sum = sha256.Sum256(b)
				}
				result[path] = fmt.Sprintf("%v %d %x %d", info.Mode(), info.Size(), sum, info.ModTime().UnixNano())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	if err := os.WriteFile(filepath.Join(dir, "usage-cache.json"), []byte(`[{"tool":"codex","profile":"work","at":"2000-01-01T00:00:00Z","weekly_used_pct":10}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, record := t.TempDir(), filepath.Join(t.TempDir(), "launches")
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nprintf launch >> \"$RECORD\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot()
	a, diag := routeApp(t, "", headroomSource{})
	a.Home = home
	a.Env = append(a.Env, "HOME="+home, "XDG_STATE_HOME="+stateHome, "XDG_DATA_HOME="+filepath.Join(home, "data"), "PATH="+bin, "RECORD="+record)
	for _, args := range [][]string{{"pick", "claude"}, {"pick", "codex", "--json"}} {
		a.Out.(*bytes.Buffer).Reset()
		diag.Reset()
		if code := a.Run(args); code != 0 {
			t.Fatal(code, diag.String())
		}
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("fake CLI launched: %v", err)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("filesystem changed: before=%v after=%v", before, after)
	}
}
