package usage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/provider"
)

func TestGrokRowFromFallbackBinary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	binDir := filepath.Join(home, ".grok", "bin")
	if os.MkdirAll(binDir, 0o700) != nil {
		t.Fatal("mkdir")
	}
	isolated := provider.DefaultGrok()
	isolated.Home = filepath.Join(home, "profile")
	read := func(spec provider.Spec) Row {
		t.Helper()
		reg := provider.NewRegistry([]provider.Spec{spec})
		for _, row := range Rows(reg) {
			if row.Tool == "grok" {
				// No HOME in env: the source's own home must be enough.
				report, code := CollectRows(context.Background(), Live(home, nil, reg, Options{}), 5*time.Second, time.Now(), []Row{row})
				got := report.Accounts[0]
				if code != 1 || got.Error == nil || got.Source != nil || got.LoginOK != nil || got.WeeklyUsedPct != nil || got.FiveHourUsedPct != nil || got.WeeklyResetsAt != nil || got.FiveHourResetsAt != nil {
					t.Fatalf("grok row must be an error with nulls: %+v", got)
				}
				return got
			}
		}
		t.Fatal("no grok row")
		return Row{}
	}

	if got := *read(provider.DefaultGrok()).Error; got != errGrokMissing.Error() {
		t.Fatal("missing", got)
	}
	for _, c := range []struct {
		script string
		want   error
	}{
		{"echo \"Error: private refusal\" >&2\nexit 1\n", errGrokUnavailable},
		{"[ \"$*\" = 'usage --json' ] || exit 9\necho '{}'\n", errGrokSchema},
	} {
		if os.WriteFile(filepath.Join(binDir, "grok"), []byte("#!/bin/sh\n"+c.script), 0o700) != nil {
			t.Fatal("write fake")
		}
		for _, spec := range []provider.Spec{provider.DefaultGrok(), isolated} {
			got := *read(spec).Error
			if got != c.want.Error() || strings.Contains(got, "private") {
				t.Fatal(got)
			}
		}
	}
}
