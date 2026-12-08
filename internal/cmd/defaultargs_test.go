package cmd

import (
	"reflect"
	"strings"
	"testing"

	"switchboard/internal/provider"
)

func TestDefaultArgsOverrides(t *testing.T) {
	spec := provider.Spec{Account: provider.Account{Tool: "codex"}, DefaultArgs: []string{"--model", "old", "-c", "effort=high", "-c", "other=yes"}}
	for _, args := range [][]string{{"--model", "new", "--config", "effort=low"}, {"--model=new", "-c", "effort=low"}} {
		want := append([]string{"-c", "other=yes"}, args...)
		if got := withDefaultArgs(spec, args); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}

func TestDefaultArgsLaunchAndHandoff(t *testing.T) {
	config := "default = 'codex'\n[handoff]\ncodex_account_hop = true\n[[tool_accounts]]\nid = 'codex/work'\ndefault_args = ['-c', 'effort=high']\n[[tool_accounts]]\nid = 'codex/personal'\ndefault_args = ['-c', 'effort=medium']\n"
	r := newHandoffRig(t, config, "codex/work")
	r.exec(0, "codex/work codex/personal")
	if got := r.received("codex/work", "argv"); !strings.HasPrefix(got, "-c\neffort=high\nexec\n") {
		t.Fatal(got)
	}
	if got := r.received("codex/personal", "argv"); !strings.HasPrefix(got, "-c\neffort=medium\nexec\n") || strings.Contains(got, "effort=high") {
		t.Fatal(got)
	}
}

func TestDefaultArgsExplicitAndInformational(t *testing.T) {
	config := "[[tool_accounts]]\nid = 'codex/work'\ndefault_args = ['-c', 'effort=high']\n[[tool_accounts]]\nid = 'claude/work'\ndefault_args = ['--model', 'old']\n"
	for _, tc := range []struct {
		args             []string
		id, want, absent string
	}{
		{[]string{"codex", "work", "--", "exec", "x"}, "codex/work", "-c\neffort=high\nexec\nx\n", ""},
		{[]string{"codex", "work", "--", "-c", "effort=low", "exec", "x"}, "codex/work", "effort=low", "effort=high"},
		{[]string{"claude", "work", "--", "--model=x"}, "claude/work", "--model=x", "old"},
		{[]string{"claude", "work", "--", "--model", "x"}, "claude/work", "--model\nx", "old"},
		{[]string{"claude", "work", "--", "--verbose"}, "claude/work", "--model\nold\n--verbose", ""},
		{[]string{"codex", "work", "--", "--version"}, "codex/work", "--version", "effort=high"},
		{[]string{"codex", "work", "--", "--help"}, "codex/work", "--help", "effort=high"},
	} {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			r := newHandoffRig(t, config, "", "CLAUDE_OAUTH_TOKEN_1=fixture")
			if code := r.run(tc.args...); code != 0 {
				t.Fatal(code, r.diag.String())
			}
			got := r.received(tc.id, "argv")
			if !strings.Contains(got, tc.want) || (tc.absent != "" && strings.Contains(got, tc.absent)) {
				t.Fatal(got)
			}
		})
	}
}

func TestDefaultArgsConfigValidation(t *testing.T) {
	for _, value := range []string{"[" + strings.Repeat("'x',", 16) + "'x']", "['']", "['" + strings.Repeat("x", 257) + "']", `["line\nnext"]`, "['x']\nunknown_key = true"} {
		a, diag := routeApp(t, "[[tool_accounts]]\nid='codex/work'\ndefault_args="+value, nil)
		if code := a.Run([]string{"pick", "codex"}); code != 2 {
			t.Fatal(value, code, diag.String())
		}
	}
}
