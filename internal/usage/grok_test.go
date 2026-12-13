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

// fakeGrok answers the two-message billing exchange with reply as message 2.
func fakeGrok(reply string) string {
	return `#!/bin/sh
[ "$*" = 'agent --no-leader stdio' ] || exit 9
IFS= read -r init
echo '{"jsonrpc":"2.0","id":1,"result":{}}'
IFS= read -r billing
echo '{"jsonrpc":"2.0","id":2,` + reply + `}'
read -r done
`
}

// Shaped like the real x.ai/billing reply; values are invented.
const grokWeeklyReply = `"result":{"config":{"creditUsagePercent":61.0,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-07T00:40:34.959+00:00","end":"2026-12-14T00:40:34.959+00:00"},"prepaidBalance":{"val":5},"isUnifiedBillingUser":true},"subscription_tier":"private-tier"}`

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
	read := func(spec provider.Spec) (Row, int) {
		t.Helper()
		reg := provider.NewRegistry([]provider.Spec{spec})
		for _, row := range Rows(reg) {
			if row.Tool == "grok" {
				// No HOME in env: the source's own home must be enough.
				report, code := CollectRows(context.Background(), Live(home, nil, reg, Options{}), 5*time.Second, time.Now(), []Row{row})
				return report.Accounts[0], code
			}
		}
		t.Fatal("no grok row")
		return Row{}, 0
	}
	install := func(script string) {
		t.Helper()
		if os.WriteFile(filepath.Join(binDir, "grok"), []byte(script), 0o700) != nil {
			t.Fatal("write fake")
		}
	}

	if got, _ := read(provider.DefaultGrok()); *got.Error != errGrokMissing.Error() || got.WeeklyUsedPct != nil {
		t.Fatal("missing", *got.Error)
	}
	for _, c := range []struct {
		script string
		want   error
	}{
		{"#!/bin/sh\necho 'Error: private refusal' >&2\nexit 1\n", errGrokUnavailable},
		{fakeGrok(`"error":{"code":-32603,"message":"private refusal"}`), errGrokUnavailable},
		{fakeGrok(`"result":{"config":{}}`), errGrokSchema},
	} {
		install(c.script)
		for _, spec := range []provider.Spec{provider.DefaultGrok(), isolated} {
			got, code := read(spec)
			if code != 1 || got.Error == nil || *got.Error != c.want.Error() || strings.Contains(*got.Error, "private") || got.WeeklyUsedPct != nil || got.Source != nil {
				t.Fatalf("%+v", got)
			}
		}
	}
	install(fakeGrok(grokWeeklyReply))
	got, code := read(provider.DefaultGrok())
	if code != 0 || got.Error != nil || *got.WeeklyUsedPct != 61 || *got.WeeklyResetsAt != "2026-12-14T11:40:34+11:00" || got.FiveHourUsedPct != nil || got.Extra["period"] != "weekly" || *got.Source != grokSource {
		t.Fatalf("%+v", got)
	}
}

func TestGrokCacheAndPeriods(t *testing.T) {
	calls := 0
	reply := `{"config":{"creditUsagePercent":130,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_MONTHLY","end":"2027-01-01T00:00:00Z"}}}`
	runner := readFunc(func(context.Context, Operation, []string) ([]byte, error) {
		calls++
		return []byte(reply), nil
	})
	dir := t.TempDir()
	source := Grok{Runner: runner, CacheDir: dir, CacheTTL: time.Minute, ReadOnly: true}
	d, err := source.Read(context.Background(), "grok", "cli")
	// A monthly allowance is never reported as a weekly window.
	if err != nil || d.Weekly != nil || d.Extra["period"] != "monthly" || d.Extra["period_used_pct"] != 100.0 {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "grok-usage-cache-cli.json")); !os.IsNotExist(err) {
		t.Fatal("read-only run wrote cache")
	}
	source.ReadOnly = false
	for range 2 {
		d, err = source.Read(context.Background(), "grok", "cli")
	}
	if err != nil || calls != 2 || d.Source != grokCachedSource || d.Extra["cache_age_seconds"] == nil {
		t.Fatalf("calls %d %+v %v", calls, d, err)
	}
}
