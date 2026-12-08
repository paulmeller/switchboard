package usage

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHistoryBurnAndReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(time.Hour).Format(time.RFC3339)
	a, b := 20., 30.
	row := Row{Tool: "codex", Profile: "work", WeeklyUsedPct: &b, WeeklyResetsAt: &reset}
	h := History{"codex/work": {{Weekly: &a, WeeklyReset: &reset, At: now.Add(-30 * time.Minute).Format(time.RFC3339)}, {Weekly: &b, WeeklyReset: &reset, At: now.Format(time.RFC3339)}}}
	rate, window, stop := h.Burn(row, now, 35)
	if rate == nil || *rate != 20 || *window != "weekly" || stop == nil {
		t.Fatal(rate, window, stop)
	}
	old := now.Add(2 * time.Hour).Format(time.RFC3339)
	h["codex/work"][0].WeeklyReset = &old
	if rate, _, _ := h.Burn(row, now, 95); rate != nil {
		t.Fatal("reset retained old sample")
	}
	if _, _, stop := h.Burn(row, now, 30); stop == nil || !stop.Equal(now) {
		t.Fatal("already exhausted")
	}
}

func TestHistoryOldFormatAndPrune(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(`{"codex/work":{"weekly_used_pct":12,"checked_at":"`+now.Format(time.RFC3339)+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := LoadHistory(path)
	if len(h["codex/work"]) != 1 {
		t.Fatal(h)
	}
	v := 13.
	h.Add([]Row{{Tool: "codex", Profile: "work", WeeklyUsedPct: &v, CheckedAt: now.Add(30 * time.Second).Format(time.RFC3339)}}, now.Add(30*time.Second))
	if len(h["codex/work"]) != 1 {
		t.Fatal("too close")
	}
	h.Add(nil, now.Add(25*time.Hour))
	if len(h["codex/work"]) != 0 {
		t.Fatal("not pruned")
	}
}
