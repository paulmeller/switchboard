package limits

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

var parsers = map[string]func(string, time.Time) match{
	"claude": claudeLine,
	"codex":  codexLine,
	"agy":    agyLine,
	"grok":   grokLine,
}

// Claude Code.
var (
	// "You've hit your session limit · resets 5:10pm (Europe/Paris)":
	// https://github.com/anthropics/claude-code/issues/79765 and
	// https://code.claude.com/docs/en/errors. The limit names are the table in
	// the Claude Code 2.1.337 binary (5-hour, weekly, Opus, Sonnet, Fable, usage
	// credit, monthly spend). "fast limit" is deliberately absent: it only
	// pauses fast mode.
	claudeHit = regexp.MustCompile(`^(?:(?:Error|API Error|Internal error): )?You['’]ve hit your (?:(?:session|weekly|5-hour|Opus|Sonnet|Fable|usage|usage credit|monthly spend|monthly usage|org['’]s monthly spend|org['’]s monthly usage|channel['’]s monthly spend|channel['’]s monthly usage) )?limit(?:\.|(\s*(?:[·∙•|]\s*|, (?:resets )).*))?$`)
	// "5-hour limit reached ∙ resets 2am" (older releases):
	// https://claudeissues.com/issue/7157-5-hour-limit-reached-resets-2am (an
	// issue mirror, seen as a title only). The weekly/Opus/session variants are
	// UNCONFIRMED.
	claudeReached = regexp.MustCompile(`^(?:(?:Error|API Error): )?(?i:5-hour|weekly|session|opus weekly|opus) limit reached(?:\.|(\s*[·∙•|]\s*.*))?$`)
	// "Claude AI usage limit reached|1749924000":
	// https://github.com/anthropics/claude-code/issues/2087
	claudeEpoch = regexp.MustCompile(`^(?:(?:Error|API Error): )?Claude(?: AI)? usage limit reached(\|\d{10})$`)
	// "Claude usage limit reached. Your limit will reset at 1pm (Etc/GMT+5).":
	// https://github.com/anthropics/claude-code/issues/2087
	claudeWillReset = regexp.MustCompile(`^(?:(?:Error|API Error): )?Claude(?: AI)? usage limit reached\. Your limit will (reset at .+)$`)
	// "API Error: Request rejected (429) · ...": https://code.claude.com/docs/en/errors
	// `API Error: 429 {"type":"error","error":{"type":"rate_limit_error",...`:
	// https://github.com/anthropics/claude-code/issues/2087
	claude429 = regexp.MustCompile(`^API Error: (?:Request rejected \(429\)|429 .*"rate_limit_error")`)
	// Billing stops. The messages are strings in the Claude Code 2.1.346 binary;
	// "Credit balance is too low" is also in https://code.claude.com/docs/en/errors.
	claudeCredits = regexp.MustCompile(`^(?:(?:Error|API Error): )?(?:Credit balance is too low|You['’]re out of (?:extra usage|usage credits))(?:[.\s·∙•|]|$)(.*)$`)
)

func claudeText(line string, now time.Time) match {
	for _, re := range []*regexp.Regexp{claudeHit, claudeReached, claudeEpoch, claudeWillReset} {
		if m := re.FindStringSubmatch(line); m != nil {
			return match{kind: UsageLimit, reset: parseReset(m[1], now), fable: strings.Contains(line, "hit your Fable limit")}
		}
	}
	if m := claudeCredits.FindStringSubmatch(line); m != nil {
		return match{kind: OutOfCredits, reset: parseReset(m[1], now)}
	}
	if claude429.MatchString(line) {
		return match{kind: RateLimit}
	}
	return match{}
}

// claudeLine also reads --output-format json/stream-json lines:
// https://github.com/anthropics/claude-code/issues/103807 (result fields) and
// https://github.com/mustikon/cli-relay tests/fixtures/claude_rate_limited.ndjson
// (rate_limit_event; Apache-2.0, adapted).
func claudeLine(line string, now time.Time) match {
	if !strings.HasPrefix(line, "{") {
		return claudeText(line, now)
	}
	var v struct {
		Type     string `json:"type"`
		IsError  bool   `json:"is_error"`
		Result   string `json:"result"`
		APIError string `json:"api_error"`
		Status   any    `json:"api_error_status"`
		Info     *struct {
			Status   string `json:"status"`
			ResetsAt int64  `json:"resetsAt"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal([]byte(line), &v) != nil {
		return match{}
	}
	switch {
	case v.Type == "rate_limit_event" && v.Info != nil && v.Info.Status == "rejected":
		m := match{kind: UsageLimit}
		if v.Info.ResetsAt > 0 {
			at := time.Unix(v.Info.ResetsAt, 0)
			m.reset, m.eventReset = &at, &at
		}
		return m
	case v.Type == "result" && v.IsError:
		if m := claudeText(v.Result, now); m.kind != "" {
			return m
		}
		if v.APIError == "usage_limit_reached" {
			return match{kind: UsageLimit}
		}
		if v.Status == float64(429) {
			return match{kind: RateLimit}
		}
	}
	return match{}
}

// Codex. All messages are from
// https://github.com/openai/codex/blob/main/codex-rs/protocol/src/error.rs
// (UsageLimitReachedError, RetryLimitReachedError, CodexErrorDetails; read at
// d280a50). exec prints them as "ERROR: <message>" on stderr
// (codex-rs/exec/src/event_processor_with_human_output.rs); the prefix is
// required so command output quoted in the transcript does not match.
var (
	// "You’ve hit your usage limit. ... or try again at 11:05 AM." The same
	// shape was captured from codex-cli 0.167 in
	// https://github.com/mustikon/cli-relay tests/fixtures/codex_rate_limited.ndjson.
	// "try again in 2 days 3 hours" is older wording, UNCONFIRMED here.
	codexUsage = regexp.MustCompile(`^You['’]ve hit your usage limit(?: for [^\n]{1,80}?)?\.(.*)$`)
	codexSpend = regexp.MustCompile(`^(?:Your workspace is out of credits\.|You hit your spend cap set |Quota exceeded\. Check your plan and billing details\.|Your API (?:key|project|organization) has reached its spend limit\.)`)
	codexRetry = regexp.MustCompile(`^exceeded retry limit, last status: 429 Too Many Requests`)
	codexRate  = regexp.MustCompile(`^rate limit exceeded: (.*)$`)
)

func codexMessage(msg string, now time.Time) match {
	if m := codexUsage.FindStringSubmatch(msg); m != nil {
		return match{kind: UsageLimit, reset: parseReset(m[1], now)}
	}
	if codexSpend.MatchString(msg) {
		return match{kind: OutOfCredits}
	}
	if codexRetry.MatchString(msg) {
		return match{kind: RateLimit}
	}
	if m := codexRate.FindStringSubmatch(msg); m != nil {
		return match{kind: RateLimit, reset: parseReset(m[1], now)}
	}
	return match{}
}

// codexLine also reads `codex exec --json` events (error, turn.failed), shaped
// as in the cli-relay fixture above.
func codexLine(line string, now time.Time) match {
	if strings.HasPrefix(line, "{") {
		var v struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(line), &v) != nil {
			return match{}
		}
		switch {
		case v.Type == "error":
			return codexMessage(v.Message, now)
		case v.Type == "turn.failed" && v.Error != nil:
			return codexMessage(v.Error.Message, now)
		}
		return match{}
	}
	for _, prefix := range []string{"ERROR: ", "Error: "} {
		if msg, ok := strings.CutPrefix(line, prefix); ok {
			return codexMessage(msg, now)
		}
	}
	return match{}
}

// Antigravity.
var (
	// "RESOURCE_EXHAUSTED (code 429): Individual quota reached. ... Resets in
	// 2h39m52s.": https://github.com/google-antigravity/antigravity-cli/issues/1018
	// and .../issues/234. The "RESOURCE_EXHAUSTED: ..." form without a code is
	// from the cli-relay agy_quota fixture and UNCONFIRMED against agy.
	agyExhausted = regexp.MustCompile(`^(?:Error: )?(?:API error \(attempt \d+\): )?RESOURCE_EXHAUSTED(?: \(code 429\))?: (.*)$`)
	// "⚠ Individual quota reached. ... Resets in 161h48m58s" (same issue 234).
	agyQuota = regexp.MustCompile(`^(?:Error: )?Individual quota reached\.(.*)$`)
	agyPrint = regexp.MustCompile(`^\[agy\] print timeout after \S+ with .*(?:turn|response)`)
)

func agyTimedOut(lines []string) bool {
	for _, line := range lines {
		if agyPrint.MatchString(line) {
			return true
		}
	}
	return false
}

func agyMessage(msg string, now time.Time) match {
	if m := agyQuota.FindStringSubmatch(msg); m != nil {
		return match{kind: UsageLimit, reset: parseReset(m[1], now)}
	}
	if m := agyExhausted.FindStringSubmatch(msg); m != nil {
		kind := RateLimit
		if strings.Contains(m[1], "Individual quota reached") || strings.HasPrefix(m[1], "quota exceeded") {
			kind = UsageLimit
		}
		return match{kind: kind, reset: parseReset(m[1], now)}
	}
	return match{}
}

// agyLine also reads the `AGY_ERROR: {...}` stderr line ("short_error",
// confirmed by the agy 1.5.25 binary changelog and issue 1018) and JSON output
// "error" fields (issue 1018; cli-relay adapters/antigravity.py).
func agyLine(line string, now time.Time) match {
	text, structured := strings.CutPrefix(line, "AGY_ERROR: ")
	if !structured && !strings.HasPrefix(line, "{") {
		return agyMessage(line, now)
	}
	type payload struct {
		Short  string `json:"short_error"`
		Error  any    `json:"error"`
		Status string `json:"status"`
	}
	var v struct {
		payload
		Result *payload `json:"result"`
	}
	if json.Unmarshal([]byte(text), &v) != nil {
		return match{}
	}
	p := v.payload
	if v.Result != nil {
		p = *v.Result
	}
	if structured {
		return agyMessage(p.Short, now)
	}
	if msg, ok := p.Error.(string); ok {
		return agyMessage(msg, now)
	}
	return match{}
}

// Grok.
var (
	// Headless messages are the constants in
	// https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-shell/src/sampling/error.rs
	// (RATE_LIMITED_USER_MESSAGE_OAUTH/_API_KEY, FREE_USAGE_USER_MESSAGE).
	grokRate = regexp.MustCompile(`^(?:Error: )?You['’]ve hit (?:the rate limit for your plan\.|your team['’]s API rate limit\.)`)
	grokFree = regexp.MustCompile(`^(?:Error: )?You['’]ve reached your free Grok Build usage limit`)
	// "You hit your weekly limit.": xai-grok-pager/src/app/dispatch/billing.rs.
	// "Retry failed: rate_limit_error: ..." and "Request denied (403): ...usage
	// limit reached": https://github.com/songsid/AgEnD/issues/2324
	grokWeekly = regexp.MustCompile(`^(?:Error: )?(?:You hit your weekly limit\.$|Request denied \(403\): invalid_request_error: usage limit reached)`)
	grokRetry  = regexp.MustCompile(`^(?:Error: )?Retry failed: rate_limit_error: `)
	// "API error (status 429 Too Many Requests): ...":
	// xai-grok-sampling-types/src/error.rs
	grokAPI = regexp.MustCompile(`^(?:Error: )?(?:Retry failed: )?API error \(status 429[^)]*\): (.*)$`)
)

func grokMessage(msg string, now time.Time) match {
	switch {
	case grokFree.MatchString(msg), grokWeekly.MatchString(msg):
		return match{kind: UsageLimit}
	case grokRate.MatchString(msg), grokRetry.MatchString(msg):
		return match{kind: RateLimit}
	}
	if m := grokAPI.FindStringSubmatch(msg); m != nil {
		if strings.Contains(m[1], "subscription:free-usage-exhausted") {
			return match{kind: UsageLimit}
		}
		return match{kind: RateLimit, reset: parseReset(m[1], now)}
	}
	return match{}
}

// grokLine also reads the headless JSON error `{"type":"error","message":...}`
// (xai-grok-pager/src/headless.rs on_error).
func grokLine(line string, now time.Time) match {
	if !strings.HasPrefix(line, "{") {
		return grokMessage(line, now)
	}
	var v struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(line), &v) != nil || v.Type != "error" {
		return match{}
	}
	return grokMessage(v.Message, now)
}
