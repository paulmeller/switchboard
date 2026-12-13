package limits

import (
	"strings"
	"testing"
	"time"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

type fixture struct {
	name, tool, tail string
	exit             int
	kind             string // "" means no hit
	reset            string // RFC3339, "" means nil
}

// now is Tuesday 2026-12-08 12:00 in Sydney (AEDT, +11:00).
func run(t *testing.T, cases []fixture) {
	t.Helper()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, zone(t, "Australia/Sydney"))
	for _, c := range cases {
		t.Run(c.tool+"/"+c.name, func(t *testing.T) {
			hit, ok := Detect(c.tool, []byte(c.tail), c.exit, now)
			if ok != (c.kind != "") || hit.Kind != c.kind {
				t.Fatalf("hit=%v kind=%q, want kind=%q", ok, hit.Kind, c.kind)
			}
			if !ok {
				return
			}
			if hit.Source != c.tool+" output" {
				t.Fatalf("source %q", hit.Source)
			}
			got := ""
			if hit.ResetAt != nil {
				got = hit.ResetAt.In(now.Location()).Format(time.RFC3339)
			}
			if got != c.reset {
				t.Fatalf("reset %q, want %q", got, c.reset)
			}
		})
	}
}

func TestDetectClaude(t *testing.T) {
	run(t, []fixture{
		{"zone later today", "claude", "You've hit your limit · resets 3pm (Australia/Sydney)\n", 1, UsageLimit, "2026-12-08T15:00:00+11:00"},
		{"zone passed means tomorrow", "claude", "You've hit your session limit · resets 11:10am (Australia/Sydney)", 1, UsageLimit, "2026-12-09T11:10:00+11:00"},
		{"foreign zone", "claude", "You've hit your session limit · resets 5:10pm (Europe/Paris)", 1, UsageLimit, "2026-12-09T03:10:00+11:00"},
		{"weekday", "claude", "You've hit your weekly limit · resets Mon 12:00am", 1, UsageLimit, "2026-12-14T00:00:00+11:00"},
		{"date", "claude", "You've hit your weekly limit · resets Dec 12, 6pm (Australia/Sydney)", 1, UsageLimit, "2026-12-12T18:00:00+11:00"},
		{"year rollover", "claude", "You've hit your weekly limit · resets Jan 2, 9am (Australia/Sydney)", 1, UsageLimit, "2027-01-02T09:00:00+11:00"},
		{"model limit and suffix", "claude", "You've hit your Opus limit · resets 3:45pm · progress saved", 1, UsageLimit, "2026-12-08T15:45:00+11:00"},
		{"past epoch is ignored", "claude", "Claude AI usage limit reached|1749924000", 1, UsageLimit, ""},
		{"future epoch", "claude", "Claude AI usage limit reached|1796720400", 1, UsageLimit, "2026-12-08T20:00:00+11:00"},
		{"will reset", "claude", "Claude usage limit reached. Your limit will reset at 1pm (Etc/GMT+5).", 1, UsageLimit, "2026-12-09T05:00:00+11:00"},
		{"older five hour", "claude", "  ⎿ 5-hour limit reached ∙ resets 2am\n     /upgrade to increase your usage limit.", 1, UsageLimit, "2026-12-09T02:00:00+11:00"},
		{"weekly reached bare", "claude", "Weekly limit reached", 1, UsageLimit, ""},
		{"no reset", "claude", "You've hit your limit", 1, UsageLimit, ""},
		{"unknown zone is not guessed", "claude", "You've hit your limit · resets 3pm (Mars/Olympus)", 1, UsageLimit, ""},
		{"comma form", "claude", "You've hit your limit, resets 8:50pm", 1, UsageLimit, "2026-12-08T20:50:00+11:00"},
		{"comma prose", "claude", "You've hit your limit, so here is a summary.", 1, "", ""},
		{"api 429", "claude", "API Error: Request rejected (429) · this may be a temporary capacity issue. If it persists, check https://status.claude.com.", 1, RateLimit, ""},
		{"api 429 body", "claude", `API Error: 429 {"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."}}`, 1, RateLimit, ""},
		{"stream json", "claude", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796720400}}` + "\n" + `{"type":"result","subtype":"success","is_error":true,"result":"You've hit your limit · resets 3pm","api_error_status":429}`, 1, UsageLimit, "2026-12-08T15:00:00+11:00"},
		{"json result", "claude", `{"type":"result","subtype":"success","terminal_reason":"api_error","is_error":true,"api_error_status":429,"api_error":"usage_limit_reached"}`, 1, UsageLimit, ""},
		{"event reset completes text", "claude", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796720400}}` + "\n" + `{"type":"result","is_error":true,"api_error_status":429}`, 1, UsageLimit, "2026-12-08T20:00:00+11:00"},
		{"credit balance", "claude", "Credit balance is too low", 1, OutOfCredits, ""},
		{"extra usage", "claude", "You're out of extra usage · resets 3pm (Australia/Sydney)", 1, OutOfCredits, "2026-12-08T15:00:00+11:00"},
		{"ansi", "claude", "\x1b[31mYou've hit your limit · resets 3pm\x1b[0m\r\n", 1, UsageLimit, "2026-12-08T15:00:00+11:00"},

		{"successful run quoting it", "claude", "You've hit your limit · resets 3pm", 0, "", ""},
		{"successful run mentions rate limit", "claude", "I added a rate limit (429) handler to the client.\n", 0, "", ""},
		{"failed run mentions rate limit", "claude", "FAIL TestRateLimit: expected rate limit exceeded, got 429 Too Many Requests\n", 1, "", ""},
		{"quoted in code", "claude", `	msg := "You've hit your limit · resets 3pm"`, 1, "", ""},
		{"prose continuation", "claude", "You've hit your limit of patience with this bug; here is the fix.", 1, "", ""},
		{"context limit", "claude", "Context limit reached · /compact or /clear to continue", 1, "", ""},
		{"warning only", "claude", "You've used 85% of your session limit · resets 3:45pm", 1, "", ""},
		{"fast mode only", "claude", "You've hit your fast limit", 1, "", ""},
		{"far from the end", "claude", "You've hit your limit\n" + strings.Repeat("work\n", maxLines), 1, "", ""},
		{"successful json", "claude", `{"type":"result","is_error":false,"result":"You've hit your limit"}`, 1, "", ""},
	})
}

func TestDetectCodex(t *testing.T) {
	plus := "ERROR: You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage to purchase more credits"
	run(t, []fixture{
		{"time today", "codex", plus + " or try again at 3:05 PM.", 1, UsageLimit, "2026-12-08T15:05:00+11:00"},
		{"time passed", "codex", plus + " or try again at 11:05 AM.", 1, UsageLimit, "2026-12-09T11:05:00+11:00"},
		{"dated", "codex", "ERROR: You’ve hit your usage limit. Try again at Dec 11th, 2026 9:30 AM.", 1, UsageLimit, "2026-12-11T09:30:00+11:00"},
		{"dated next year", "codex", "ERROR: You've hit your usage limit. Try again at Jan 1st, 2027 12:00 AM.", 1, UsageLimit, "2027-01-01T00:00:00+11:00"},
		{"relative", "codex", "ERROR: You've hit your usage limit. Try again in 2 days 3 hours 5 minutes.", 1, UsageLimit, "2026-12-10T15:05:00+11:00"},
		{"other model", "codex", "ERROR: You’ve hit your usage limit for gpt-5.1-codex. Switch to another model now, or try again at 1:00 PM.", 1, UsageLimit, "2026-12-08T13:00:00+11:00"},
		{"later", "codex", "ERROR: You’ve hit your usage limit. Try again later.", 1, UsageLimit, ""},
		{"credits", "codex", "ERROR: Your workspace is out of credits. Add credits to continue.", 1, OutOfCredits, ""},
		{"spend cap", "codex", "ERROR: You hit your spend cap set in your workspace. Increase your spend cap to continue.", 1, OutOfCredits, ""},
		{"quota", "codex", "ERROR: Quota exceeded. Check your plan and billing details.", 1, OutOfCredits, ""},
		{"retry limit", "codex", "ERROR: exceeded retry limit, last status: 429 Too Many Requests, request id: abc", 1, RateLimit, ""},
		{"stream rate limit", "codex", "ERROR: rate limit exceeded: Please try again in 20m.", 1, RateLimit, "2026-12-08T12:20:00+11:00"},
		{"json", "codex", `{"type":"turn.failed","error":{"message":"You’ve hit your usage limit. Try again at 3:05 PM."}}`, 1, UsageLimit, "2026-12-08T15:05:00+11:00"},

		{"success", "codex", plus + " or try again at 3:05 PM.", 0, "", ""},
		{"no ERROR prefix", "codex", "You've hit your usage limit. Try again later.", 1, "", ""},
		{"retry limit other status", "codex", "ERROR: exceeded retry limit, last status: 500 Internal Server Error", 1, "", ""},
		{"capacity", "codex", "ERROR: Selected model is at capacity. Please try a different model.", 1, "", ""},
		{"test output", "codex", "test_rate_limit ... rate limit exceeded: 429\nERROR: 1 test failed", 1, "", ""},
	})
}

func TestDetectAgy(t *testing.T) {
	quota := "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h39m52s."
	run(t, []fixture{
		{"plain", "agy", "Error: " + quota, 3, UsageLimit, "2026-12-08T14:39:52+11:00"},
		{"structured", "agy", `AGY_ERROR: {"short_error":"` + quota + `","retryable":true}`, 3, UsageLimit, "2026-12-08T14:39:52+11:00"},
		{"banner days", "agy", "⚠ Individual quota reached. Check the Models tab on the Settings page to learn about upgrade options. Resets in 161h48m58s", 1, UsageLimit, "2026-12-15T05:48:58+11:00"},
		{"timeout exits zero", "agy", `{"event":"result","result":{"status":"ERROR","error":"API error (attempt 3): ` + quota + `"}}` + "\n[agy] print timeout after 23s with turn in progress; returning partial output", 0, UsageLimit, "2026-12-08T14:39:52+11:00"},
		{"unconfirmed short form", "agy", "RESOURCE_EXHAUSTED: quota exceeded, try again in 2h 5m", 1, UsageLimit, "2026-12-08T14:05:00+11:00"},
		{"plain 429", "agy", "RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota).", 3, RateLimit, ""},

		{"success", "agy", "Error: " + quota, 0, "", ""},
		{"timeout without quota", "agy", "[agy] print timeout after 23s with turn in progress; returning partial output", 0, "", ""},
		{"mention", "agy", "The client now retries RESOURCE_EXHAUSTED and quota exceeded errors.", 1, "", ""},
		{"other error", "agy", `AGY_ERROR: {"short_error":"PERMISSION_DENIED (code 403): no access"}`, 3, "", ""},
	})
}

func TestDetectGrok(t *testing.T) {
	run(t, []fixture{
		{"plan", "grok", "You’ve hit the rate limit for your plan. Upgrade your account or try again later.", 1, RateLimit, ""},
		{"team", "grok", "Error: You’ve hit your team’s API rate limit. Ask a team admin to purchase more credits for higher limits, or try again later.", 1, RateLimit, ""},
		{"free", "grok", "You’ve reached your free Grok Build usage limit for now. Get SuperGrok for much higher limits, or try again later: https://grok.com/supergrok?referrer=grok-build", 1, UsageLimit, ""},
		{"weekly", "grok", "┃ You hit your weekly limit.", 1, UsageLimit, ""},
		{"retry", "grok", "┃ Retry failed: rate_limit_error: Rate limit exceeded", 1, RateLimit, ""},
		{"api", "grok", "Error: API error (status 429 Too Many Requests): rate limit exceeded, retry after 90s", 1, RateLimit, "2026-12-08T12:01:30+11:00"},
		{"api free", "grok", "API error (status 429 Too Many Requests): subscription:free-usage-exhausted: used up", 1, UsageLimit, ""},
		{"json", "grok", `{"type":"error","message":"You’ve hit the rate limit for your plan. Upgrade your account or try again later."}`, 1, RateLimit, ""},

		{"success", "grok", "You hit your weekly limit.", 0, "", ""},
		{"mention", "grok", "added a test for 'rate limit' and HTTP 429 handling", 1, "", ""},
		{"other status", "grok", "Error: API error (status 503): overloaded", 1, "", ""},
		{"unknown tool", "other", "You hit your weekly limit.", 1, "", ""},
	})
}

// A reset within the minute just gone is not pushed to tomorrow.
func TestResetJustPassed(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 30, 0, time.UTC)
	hit, ok := Detect("codex", []byte("ERROR: You’ve hit your usage limit. Try again at 3:00 PM."), 1, now)
	if !ok || hit.ResetAt == nil || !hit.ResetAt.Equal(now.Add(time.Minute)) {
		t.Fatal(ok, hit.ResetAt)
	}
}
