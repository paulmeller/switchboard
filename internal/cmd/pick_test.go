package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
