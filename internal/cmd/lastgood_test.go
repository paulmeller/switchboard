package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"switchboard/internal/usage"
)

func TestLastGoodPersistsAndDryRunIsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-good.json")
	pct := 16.0
	rows := []usage.Row{{Tool: "codex", Profile: "work", WeeklyUsedPct: &pct, CheckedAt: time.Now().UTC().Format(time.RFC3339)}}
	restoreLastGood(rows, path, true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("dry run wrote cache")
	}
	restoreLastGood(rows, path, false)
	msg := "source failed"
	failed := []usage.Row{{Tool: "codex", Profile: "work", Error: &msg}}
	restoreLastGood(failed, path, false)
	if !failed[0].Stale || failed[0].LastGoodAt == nil || failed[0].WeeklyUsedPct == nil || *failed[0].WeeklyUsedPct != 16 {
		t.Fatalf("not restored: %+v", failed[0])
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("cache permissions")
	}
}

func TestUsageCooldownOverridesSourceErrorAndLastGoodEndToEnd(t *testing.T) {
	r := newLimitRig(t, "", nil...)
	r.app.UsageSource = profileUsage{"codex/work": 16}
	if r.run("--plain", "usage") != 0 || !strings.Contains(r.out.String(), "codex\twork\tweekly=used:16%") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	r.app.UsageSource = usage.Unsupported{}
	_ = r.run("--plain", "usage")
	if !strings.Contains(r.out.String(), "weekly=used:16%") || !strings.Contains(r.out.String(), "last read ") {
		t.Fatal(r.out.String())
	}
	if r.run("cooldown", "claude/work") != 0 {
		t.Fatal(r.diag.String())
	}
	_ = r.run("--plain", "usage")
	for _, line := range strings.Split(r.out.String(), "\n") {
		if strings.HasPrefix(line, "claude\twork\t") && strings.Contains(line, "cooldown until ") {
			return
		}
	}
	t.Fatal(r.out.String())
}

func TestUsageAndStatusDomainOnlyEndToEnd(t *testing.T) {
	r := newLimitRig(t, "", nil...)
	bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
	const address = "person@example.test"
	claude := `#!/bin/sh
printf '%s\n' '{"loggedIn":true,"email":"person@example.test"}'
`
	codex := `#!/bin/sh
if [ "$1" = login ]; then printf '%s\n' 'Logged in using ChatGPT'; exit; fi
while IFS= read -r line; do
 case "$line" in *'"id":1'*) printf '%s\n' '{"id":1,"result":{}}';; *'"id":2'*) printf '%s\n' '{"id":2,"result":{"account":{"email":"person@example.test"},"rateLimits":{}}}';; esac
done
`
	for name, script := range map[string]string{"claude": claude, "codex": codex} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.app.Probe = nil
	r.app.UsageSource = nil
	for _, args := range [][]string{{"status"}, {"--json", "status"}, {"usage"}, {"--json", "usage"}} {
		_ = r.run(args...)
		if !strings.Contains(r.out.String(), "example.test") || strings.Contains(r.out.String()+r.diag.String(), address) {
			t.Fatal("domain missing or address leaked")
		}
	}
	if err := filepath.WalkDir(r.home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), address) {
			t.Error("address persisted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestUsageBurnFromFakeHistory(t *testing.T) {
	r := newLimitRig(t, "", nil...)
	now := time.Now().UTC().Truncate(time.Second)
	historyPath := filepath.Join(r.home, ".local", "state", "switchboard", "usage-last-good.json")
	history := usage.History{}
	used := 10.
	history.Add([]usage.Row{{Tool: "codex", Profile: "work", WeeklyUsedPct: &used, CheckedAt: now.Add(-30 * time.Minute).Format(time.RFC3339)}}, now)
	history.Save(historyPath)
	r.app.UsageSource = headroomSource{}
	if r.run("--plain", "usage") != 0 || !strings.Contains(r.out.String(), "burn=+140.0%/h\tstop=") {
		t.Fatal(r.out.String(), r.diag.String())
	}
}

func TestUsageDryRunBurnAndOldRestore(t *testing.T) {
	r := newLimitRig(t, "", nil...)
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(r.home, ".local", "state", "switchboard", "usage-last-good.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"codex/work":{"weekly_used_pct":10,"checked_at":"` + now.Add(-30*time.Minute).Format(time.RFC3339) + `"}}`)
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := []usage.Row{{Tool: "codex", Profile: "work", Error: ptrString("failed")}}
	restoreLastGood(failed, path, true)
	if !failed[0].Stale || failed[0].WeeklyUsedPct == nil || *failed[0].WeeklyUsedPct != 10 {
		t.Fatal(failed)
	}
	r.app.UsageSource = headroomSource{}
	if r.run("--dry-run", "--plain", "usage") != 0 || !strings.Contains(r.out.String(), "burn=+140.0%/h") {
		t.Fatal(r.out.String(), r.diag.String())
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(old) {
		t.Fatal("dry run changed history", err)
	}
}

func ptrString(s string) *string { return &s }

func TestUsageJSONBurnAndNull(t *testing.T) {
	r := newLimitRig(t, "", nil...)
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(r.home, ".local", "state", "switchboard", "usage-last-good.json")
	h := usage.History{}
	used := 10.0
	h.Add([]usage.Row{{Tool: "codex", Profile: "work", WeeklyUsedPct: &used, CheckedAt: now.Add(-30 * time.Minute).Format(time.RFC3339)}}, now)
	h.Save(path)
	r.app.UsageSource = headroomSource{}
	if r.run("usage", "--json") != 0 {
		t.Fatal(r.diag.String())
	}
	var doc struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	found, grok, empty := false, false, false
	for _, row := range doc.Accounts {
		if row["tool"] == "codex" && row["profile"] == "work" {
			found = true
			if row["burn_pct_per_hour"] == nil || row["burn_window"] != "weekly" || row["reaches_stop_at"] == nil {
				t.Fatal(row)
			}
		}
		if row["tool"] == "grok" {
			grok = true
			if row["burn_pct_per_hour"] != nil || row["burn_window"] != nil || row["reaches_stop_at"] != nil {
				t.Fatal(row)
			}
		}
		if row["tool"] == "codex" && row["profile"] == "personal" {
			empty = true
			if row["burn_pct_per_hour"] != nil || row["burn_window"] != nil || row["reaches_stop_at"] != nil {
				t.Fatal(row)
			}
		}
	}
	if !found || !grok || !empty {
		t.Fatal(doc)
	}
}
