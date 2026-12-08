package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"switchboard/internal/usage"
)

func TestLastGoodPersistsAndDryRunIsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "last-good.json")
	pct := 16.0
	rows := []usage.Row{{Tool: "codex", Profile: "work", WeeklyUsedPct: &pct, CheckedAt: "2026-01-01T00:00:00Z"}}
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
