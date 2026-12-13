package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	r := newLimitRig(t, "usage_exhausted_pct = 100")
	r.app.UsageSource = reportSource{}
	n := 39.0
	path := filepath.Join(filepath.Dir(r.statePath()), "usage-last-good.json")
	if err := state.SaveJSON(path, usage.History{"codex/work": {{Five: &n, At: "2026-01-01T00:00:00Z"}}}); err != nil {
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
				if row["quota_checked_at"] != nil {
					row["quota_checked_at"], row["quota_age_seconds"] = "<timestamp>", "<age>"
				}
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

func TestReportPlainGolden(t *testing.T) {
	for _, command := range []string{"usage", "status"} {
		t.Run(command, func(t *testing.T) {
			r := reportRig(t)
			if code := r.run("--plain", command); code != 0 {
				t.Fatalf("code %d: %s", code, r.diag.String())
			}
			path := filepath.Join("testdata", "report_"+command+".plain")
			if os.Getenv("UPDATE_REPORT_GOLDEN") == "1" {
				if err := os.WriteFile(path, r.out.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if r.out.String() != string(want) {
				t.Fatalf("plain output differs from %s\ngot:\n%s", path, r.out.String())
			}
		})
	}
}

func TestReportHumanTables(t *testing.T) {
	for _, tc := range []struct {
		command  string
		headers  []string
		contains []string
	}{
		{"usage", []string{"Tool", "Account", "Used this week", "Used 5h", "Status", "Last read", "Burn/h", "Stop at", "Domain", "Note"}, []string{"96%", "10.56%", "none (Ultra)", "cooldown until", "unavailable", "no verified safe source", "39%", "Thu 1 Jan"}},
		{"status", []string{"Tool", "Account", "Login", "Cooldown", "Domain", "Note"}, []string{"signed-in", "until", "-"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			r := reportRig(t)
			if code := r.run(tc.command); code != 0 {
				t.Fatalf("code %d: %s", code, r.diag.String())
			}
			text := r.out.String()
			t.Logf("sb %s:\n%s", tc.command, text)
			lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
			if tc.command == "usage" {
				if lines[0] != "Usage (read-only sources; login is not a credit claim)" {
					t.Fatal(lines[0])
				}
				lines = lines[1:]
			}
			offsets := make([]int, len(tc.headers))
			start := 0
			for i, h := range tc.headers {
				n := strings.Index(lines[0][start:], h)
				if n < 0 {
					t.Fatalf("missing header %q", h)
				}
				offsets[i] = start + n
				start = offsets[i] + len(h)
			}
			for _, line := range lines {
				if strings.Contains(line, "=") || strings.Contains(line, "used:") {
					t.Fatal(line)
				}
				for _, offset := range offsets {
					if len(line) <= offset || line[offset] == ' ' {
						t.Fatalf("column at %d misaligned: %q", offset, line)
					}
				}
			}
			if tc.command == "usage" {
				if err := state.Save(r.statePath(), map[string]time.Time{}); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(r.cfg, []byte("usage_exhausted_pct = 95\n[classifier]\nprovider = 'off'\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if r.run("usage") != 0 || !strings.Contains(r.out.String(), "exhausted") {
					t.Fatal("missing exhausted status", r.out.String())
				}
			}
			for _, part := range tc.contains {
				if !strings.Contains(text, part) {
					t.Fatalf("missing %q", part)
				}
			}
		})
	}
}
