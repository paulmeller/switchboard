package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"switchboard/internal/state"
	"switchboard/internal/usage"
)

type reportSource struct{}

func (reportSource) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	if tool == "claude" && profile == "work" {
		n := 96.0
		return usage.Data{Source: "fake", ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Weekly: &n, Extra: map[string]any{"five_hour_window": "none"}}, nil
	}
	if tool == "codex" && profile == "personal" {
		n := 10.56
		return usage.Data{Source: "fake", ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Weekly: &n}, nil
	}
	return (usage.Unsupported{}).Read(ctx, tool, profile)
}
func reportRig(t *testing.T) *limitRig {
	r := newLimitRig(t, "")
	r.app.UsageSource = reportSource{}
	n := 39.0
	path := filepath.Join(filepath.Dir(r.statePath()), "usage-last-good.json")
	if err := state.SaveJSON(path, map[string]lastGood{"codex/work": {Five: &n, At: "2026-01-01T00:00:00Z"}}); err != nil {
		t.Fatal(err)
	}
	until := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := state.Save(r.statePath(), map[string]time.Time{"claude/work": until}); err != nil {
		t.Fatal(err)
	}
	return r
}
func TestReportJSONGolden(t *testing.T) {
	for _, command := range []string{"usage", "status"} {
		t.Run(command, func(t *testing.T) {
			r := reportRig(t)
			if code := r.run("--json", command); code != 0 {
				t.Fatalf("code %d: %s", code, r.diag.String())
			}
			var doc map[string]any
			if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			if _, ok := doc["checked_at"]; ok {
				doc["checked_at"] = "<timestamp>"
			}
			for _, item := range doc["accounts"].([]any) {
				row := item.(map[string]any)
				if _, ok := row["checked_at"]; ok {
					row["checked_at"] = "<timestamp>"
				}
			}
			got, err := json.MarshalIndent(doc, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", "report_"+command+".json")
			if os.Getenv("UPDATE_REPORT_GOLDEN") == "1" {
				if err := os.WriteFile(path, got, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("JSON differs from %s\ngot:\n%s", path, got)
			}
		})
	}
}
