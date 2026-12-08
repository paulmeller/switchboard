package handoff

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"switchboard/internal/limits"
)

func TestFamilies(t *testing.T) {
	claudeFirst := []string{"claude", "codex", "agy", "grok"}
	codexFirst := []string{"codex", "claude", "agy", "grok"}
	agyFirst := []string{"agy", "claude", "codex", "grok"}
	grokFirst := []string{"grok", "claude", "codex", "agy"}
	for _, tc := range []struct {
		name           string
		order          []string
		failed, job    string
		metered, codex bool
		want           string
	}{
		{"same family first", codexFirst, "claude", "claude", false, true, "claude codex"},
		{"codex blocked", codexFirst, "codex", "codex", false, false, "claude"},
		{"metered", claudeFirst, "claude", "claude", true, true, "claude codex grok"},
		{"from agy", agyFirst, "agy", "agy", false, true, "agy claude codex"},
		{"never back into agy", agyFirst, "claude", "agy", false, true, "claude codex"},
		{"grok selected", grokFirst, "grok", "grok", false, true, "grok claude codex"},
		{"grok chosen by classifier", claudeFirst, "claude", "grok", false, true, "claude codex grok"},
	} {
		got := Families(tc.order, tc.failed, tc.job, tc.metered, tc.codex)
		if !slices.Equal(got, strings.Fields(tc.want)) {
			t.Errorf("%s: %v, want %s", tc.name, got, tc.want)
		}
	}
}

// A CLI that echoes its prompt must not look limited because of what we quoted.
func TestBriefingQuotesAreNotDetected(t *testing.T) {
	for tool, message := range map[string]string{
		"claude": "You've hit your limit · resets 3pm (Australia/Sydney)",
		"codex":  "ERROR: You've hit your usage limit. Try again in 2h.",
		"agy":    "RESOURCE_EXHAUSTED (code 429): Individual quota reached.",
		"grok":   "You've hit the rate limit for your plan.",
	} {
		if _, ok := limits.Detect(tool, []byte(message), 1, time.Now()); !ok {
			t.Fatal("fixture not a limit message: " + tool)
		}
		raw := message + "\n⚠ " + message + "\nspinner\r" + message + "\n\x1b[31m" + message + "\x1b[0m\r\n"
		text := Briefing{Task: "task", Previous: tool + "/work", Kind: "usage_limit", Number: 1, Max: 2, Output: []byte(raw)}.Text(8192)
		if _, ok := limits.Detect(tool, []byte(text), 1, time.Now()); ok {
			t.Errorf("%s: quoted output detected as a limit:\n%s", tool, text)
		}
	}
}

func TestBriefingBounds(t *testing.T) {
	b := Briefing{
		Task: "task", Previous: "claude/work", Kind: "rate_limit", Number: 1, Max: 2,
		Git:    &GitState{Status: []byte(strings.Repeat(" M file\n", 5000)), DiffStat: []byte(strings.Repeat(" file | 1 +\n", 5000) + " 5000 files changed\n")},
		Output: []byte(strings.Repeat("é", 20000) + "\x00\x01\xff"),
	}
	for _, limit := range []int{1024, 1025, 1500, 8192, 65536} {
		got := b.Text(limit)
		if len(got) > limit || !utf8.ValidString(got) || strings.ContainsRune(got, 0) || !strings.Contains(got, "\ntask\n") || !strings.Contains(got, "é") {
			t.Fatal(limit, len(got))
		}
	}
	// Only the last 40 output lines are quoted.
	b.Git, b.Output = nil, []byte("early\n"+strings.Repeat("line\n", 40))
	if got := b.Text(8192); strings.Contains(got, "early") || strings.Count(got, "> line\n") != 40 || strings.Contains(got, "resets") {
		t.Fatal(got)
	}
	// An over-long task is kept whole; the optional sections give way.
	b.Task = strings.Repeat("t", 5000)
	if got := b.Text(1024); !strings.Contains(got, b.Task) || strings.Contains(got, "> ") {
		t.Fatal("task cut or sections kept")
	}
}
