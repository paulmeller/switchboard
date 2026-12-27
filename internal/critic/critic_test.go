package critic

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	approval = `{"verdict":"approve","summary":"looks good"}`
	revision = `{"verdict":"revise","summary":"fix parsing","issues":["handle EOF","add tests"]}`
)

func TestCriticVerdict(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"raw", approval, "approve"},
		{"json fence", "```json\n" + revision + "\n```", "revise"},
		{"plain fence", "```\n" + approval + "\n```", "approve"},
		{"prose", "Review: " + revision + " Done.", "revise"},
		{"trailing", approval + " end }", "approve"},
		{"malformed", `{"verdict":"approve"`, ""},
		{"unknown", `{"verdict":"maybe"}`, ""},
		{"missing", `{}`, ""},
		{"nested", `{"verdict":"maybe","example":{"verdict":"approve"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ok := parseVerdict(tc.input)
			if ok != (tc.want != "") || v.Verdict != tc.want || ok && v.Issues == nil {
				t.Fatalf("got %+v, ok=%v", v, ok)
			}
		})
	}
}

func TestCriticRounds(t *testing.T) {
	for _, tc := range []struct {
		name          string
		limit, rounds int
		approved      bool
	}{
		{"approve", 0, 1, true},
		{"revise then approve", 0, 2, true},
		{"default cap", 0, 2, false},
		{"one round", 1, 1, false},
		{"clamped", 5, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leads, reviews := 0, 0
			lead := func(_ context.Context, prompt string) (string, int, error) {
				leads++
				if leads == 1 && prompt != "task" {
					t.Fatal(prompt)
				}
				if leads == 2 {
					for _, part := range []string{"task", "fix parsing", "handle EOF", "add tests"} {
						if !strings.Contains(prompt, part) {
							t.Errorf("missing %q in %q", part, prompt)
						}
					}
					return "updated", 0, nil
				}
				return "draft", 0, nil
			}
			review := func(_ context.Context, prompt string) (string, int, error) {
				reviews++
				if tc.approved && reviews == tc.rounds {
					return approval, 0, nil
				}
				return revision, 0, nil
			}
			got := Run(t.Context(), Config{Prompt: "task", MaxRounds: tc.limit}, lead, review)
			status, verdict, output := "max_rounds_reached", "revise", "draft"
			if tc.approved {
				status, verdict = "approved", "approve"
			}
			if tc.rounds == 2 {
				output = "updated"
			}
			if leads != tc.rounds || reviews != tc.rounds || got.RoundsCompleted != tc.rounds || len(got.Rounds) != tc.rounds ||
				got.Approved != tc.approved || got.Status != status || got.FinalOutput != output || got.FinalVerdict == nil || got.FinalVerdict.Verdict != verdict || got.Error != "" {
				t.Fatalf("lead=%d review=%d result=%+v", leads, reviews, got)
			}
			if tc.rounds == 2 && (got.Rounds[0].Verdict != "revise" || got.Rounds[1].Verdict != verdict) {
				t.Fatal(got.Rounds)
			}
		})
	}
}

func TestCriticFailures(t *testing.T) {
	launch := errors.New("private diagnostic")
	for _, tc := range []struct {
		name, status, reply string
		code                int
		err                 error
	}{
		{"lead exit", "lead_failed", "", 4, nil},
		{"lead launch", "lead_failed", "", 0, launch},
		{"critic exit", "critic_failed", approval, 4, nil},
		{"critic launch", "critic_failed", "", 0, launch},
		{"unparseable", "critic_failed", "no verdict", 0, nil},
		{"invalid", "critic_failed", `{"verdict":"maybe"}`, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leads, reviews, wantReviews := 0, 0, 1
			if tc.status == "lead_failed" {
				wantReviews = 0
			}
			lead := func(context.Context, string) (string, int, error) {
				leads++
				if wantReviews == 0 {
					return "", tc.code, tc.err
				}
				return "draft", 0, nil
			}
			review := func(context.Context, string) (string, int, error) {
				reviews++
				return tc.reply, tc.code, tc.err
			}
			got := Run(t.Context(), Config{}, lead, review)
			if got.Status != tc.status || got.Approved || got.Error == "" || strings.Contains(got.Error, launch.Error()) || got.RoundsCompleted != 0 || leads != 1 || reviews != wantReviews {
				t.Fatalf("lead=%d review=%d result=%+v", leads, reviews, got)
			}
		})
	}
}
