package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

func TestHistoryBoundedSafeFile(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h := History{"codex/work": {}}
	value := 12.0
	for i := 400; i >= 0; i-- {
		h["codex/work"] = append(h["codex/work"], Sample{Weekly: &value, At: now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)})
	}
	h["codex/work"] = append(h["codex/work"], Sample{Weekly: &value, At: now.Add(-25 * time.Hour).Format(time.RFC3339)})
	h.Add(nil, now)
	if len(h["codex/work"]) != 288 {
		t.Fatal(len(h["codex/work"]))
	}
	path := filepath.Join(t.TempDir(), "history.json")
	h.Save(path)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string][]map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"weekly_used_pct": true, "weekly_resets_at": true, "five_hour_used_pct": true, "five_hour_resets_at": true, "checked_at": true}
	for _, s := range doc["codex/work"] {
		for k := range s {
			if !allowed[k] {
				t.Fatal(k)
			}
		}
	}
	if strings.Contains(string(b), "@") {
		t.Fatal("unexpected raw text")
	}
}
