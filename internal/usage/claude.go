package usage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"switchboard/internal/state"
)

const (
	// ClaudeTimeout bounds one Claude row, including the fallback reads.
	ClaudeTimeout = 15 * time.Second
	// claudeUsageTimeout bounds /usage alone, leaving time to fall back.
	claudeUsageTimeout = 10 * time.Second

	claudeUsageSource  = "live claude -p /usage (built-in slash command)"
	claudeCachedSource = "live claude -p /usage (built-in slash command; cached)"

	errClaudeUsage   = safeError("Claude /usage unavailable; quota not reported")
	errClaudeTimeout = safeError("Claude /usage timed out")
	errClaudeDir     = safeError("Claude /usage unavailable; config directory missing")

	fiveNone    = "none"
	fiveLimited = "limited"
)

// claudeQuota is the whitelist of normalized values taken from /usage. It is
// also the on-disk cache format: no raw CLI text is retained.
type claudeQuota struct {
	ObservedAt  time.Time               `json:"observed_at"`
	Weekly      *float64                `json:"weekly_used_pct"`
	WeeklyReset *string                 `json:"weekly_resets_at"`
	Five        *float64                `json:"five_hour_used_pct"`
	FiveReset   *string                 `json:"five_hour_resets_at"`
	FiveWindow  string                  `json:"five_hour_window,omitempty"`
	Fable       *claudeBucket           `json:"fable_weekly,omitempty"`
	ByModel     map[string]claudeBucket `json:"weekly_by_model,omitempty"`
}

type claudeBucket struct {
	Used  float64 `json:"used_pct"`
	Reset *string `json:"resets_at,omitempty"`
}

func (q claudeQuota) data() Data {
	yes := true
	extra := map[string]any{}
	if q.FiveWindow != "" {
		extra["five_hour_window"] = q.FiveWindow
	}
	if q.FiveWindow == fiveNone {
		extra["five_hour_note"] = "no 5-hour limit (Ultra)"
	}
	if q.Fable != nil {
		extra["fable_weekly_used_pct"] = q.Fable.Used
		if q.Fable.Reset != nil {
			extra["fable_weekly_resets_at"] = *q.Fable.Reset
		}
	}
	if len(q.ByModel) > 0 {
		extra["weekly_by_model"] = q.ByModel
	}
	return Data{
		ObservedAt: q.ObservedAt, LoginOK: &yes, Source: claudeUsageSource, Extra: extra,
		Weekly: q.Weekly, WeeklyReset: q.WeeklyReset, Five: q.Five, FiveReset: q.FiveReset,
	}
}

var (
	claudeLine = regexp.MustCompile(`(?i)^current\s*(session|week\s*\(\s*([^()]*?)\s*\))\s*:\s*(\d+(?:\.\d+)?)\s*%\s*used\b(.*)$`)
	// The date is absent when the reset is near; the year only when it differs.
	claudeReset = regexp.MustCompile(`(?i)^\s*[·•|—–-]?\s*resets\s*(?:at\s+)?(?:([a-z]{3})[a-z]*\.?\s*(\d{1,2})(?:\s*,?\s*(\d{4}))?\s*(?:,|\bat\b)?\s*)?(\d{1,2})(?::(\d{2}))?\s*([ap])\.?m\.?\s*\(\s*([A-Za-z0-9_+/-]+)\s*\)\s*$`)
)

// ParseClaudeUsage normalizes the text of Claude Code's built-in /usage command.
// The all-models weekly line is required; everything unrecognized is ignored.
func ParseClaudeUsage(result string, now time.Time) (Data, error) {
	q, err := parseClaudeQuota(result, now)
	if err != nil {
		return Data{}, err
	}
	return q.data(), nil
}

func parseClaudeQuota(result string, now time.Time) (claudeQuota, error) {
	q := claudeQuota{ObservedAt: now}
	sessionSeen := false
	for _, line := range strings.Split(result, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		// A session line in an unknown format must not read as "no 5-hour limit".
		if strings.HasPrefix(strings.ToLower(line), "current session") {
			sessionSeen = true
		}
		m := claudeLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		used, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			continue
		}
		pct, ok := validPct(&used)
		if !ok {
			continue
		}
		reset := parseClaudeReset(m[4], now)
		model := m[2]
		switch {
		case strings.EqualFold(m[1], "session"):
			if q.Five == nil {
				q.Five, q.FiveReset, q.FiveWindow = &pct, reset, fiveLimited
			}
		case strings.EqualFold(model, "all models"):
			if q.Weekly == nil {
				q.Weekly, q.WeeklyReset = &pct, reset
			}
		case strings.EqualFold(model, "fable"):
			if q.Fable == nil {
				q.Fable = &claudeBucket{pct, reset}
			}
		case safeName.MatchString(model) && len(q.ByModel) < 8:
			if q.ByModel == nil {
				q.ByModel = map[string]claudeBucket{}
			}
			q.ByModel[model] = claudeBucket{pct, reset}
		}
	}
	if q.Weekly == nil {
		return claudeQuota{}, errClaudeUsage
	}
	if !sessionSeen {
		q.FiveWindow = fiveNone
	}
	return q, nil
}

// parseClaudeReset returns a Sydney RFC3339 time, or nil if not fully understood.
func parseClaudeReset(text string, now time.Time) *string {
	// Newer CLIs put other segments first ("· day 5 of 7 · resets ..."), so
	// start at the reset segment.
	if i := strings.Index(strings.ToLower(text), "resets"); i >= 0 {
		text = text[i:]
	}
	m := claudeReset.FindStringSubmatch(text)
	if m == nil || m[7] == "Local" {
		return nil
	}
	loc, err := time.LoadLocation(m[7])
	if err != nil {
		return nil
	}
	hour, _ := strconv.Atoi(m[4])
	minute, _ := strconv.Atoi(m[5])
	if hour < 1 || hour > 12 || minute > 59 {
		return nil
	}
	hour %= 12
	if strings.EqualFold(m[6], "p") {
		hour += 12
	}
	month, day, year := time.Month(0), 0, 0
	if m[1] != "" {
		parsed, err := time.Parse("Jan", m[1])
		if err != nil {
			return nil
		}
		month = parsed.Month()
		day, _ = strconv.Atoi(m[2])
		year, _ = strconv.Atoi(m[3])
	}
	at, ok := ResolveClock(now, loc, month, day, year, hour, minute)
	if !ok {
		return nil
	}
	out := sydneyTime(at)
	return &out
}

// ResolveClock places a printed wall-clock reset in loc. Month zero means no
// date was printed: today, or tomorrow once passed. Year zero means the first
// occurrence no more than a day in the past (handles Dec to Jan).
func ResolveClock(now time.Time, loc *time.Location, month time.Month, day, year, hour, minute int) (time.Time, bool) {
	local := now.In(loc)
	if month == 0 {
		at := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
		if at.Before(now) {
			at = time.Date(local.Year(), local.Month(), local.Day()+1, hour, minute, 0, 0, loc)
		}
		return at, true
	}
	first, last := local.Year()-1, local.Year()+1
	if year != 0 {
		first, last = year, year
	}
	for y := first; y <= last; y++ {
		t := time.Date(y, month, day, hour, minute, 0, 0, loc)
		if t.Month() == month && t.Day() == day && (year != 0 || !t.Before(now.Add(-24*time.Hour))) {
			return t, true
		}
	}
	return time.Time{}, false
}

// live returns cached or freshly read /usage quota. Errors are fixed safeErrors.
func (s Claude) live(ctx context.Context, profile, dir string, env []string) (Data, error) {
	now := time.Now()
	path := ""
	if s.CacheDir != "" && s.CacheTTL > 0 {
		path = filepath.Join(s.CacheDir, "claude-usage-cache-"+profile+".json")
		if q, ok := loadClaudeCache(path); ok {
			if age := now.Sub(q.ObservedAt); age >= 0 && age < s.CacheTTL {
				d := q.data()
				d.Source = claudeCachedSource
				d.Extra["cache_age_seconds"] = int64(age.Seconds())
				return d, nil
			}
		}
	}
	// The CLI would create a missing directory; usage reads must not.
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return Data{}, errClaudeDir
	}
	c, cancel := context.WithTimeout(ctx, claudeUsageTimeout)
	defer cancel()
	raw, err := s.Runner.Read(c, ClaudeUsage, env)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Data{}, errClaudeTimeout
		}
		return Data{}, errClaudeUsage
	}
	var reply struct {
		IsError  bool   `json:"is_error"`
		NumTurns int    `json:"num_turns"`
		Result   string `json:"result"`
	}
	// A model turn means /usage was not handled locally; its text is not quota.
	if json.Unmarshal(raw, &reply) != nil || reply.IsError || reply.NumTurns != 0 {
		return Data{}, errClaudeUsage
	}
	q, err := parseClaudeQuota(reply.Result, now)
	if err != nil {
		return Data{}, err
	}
	if path != "" && !s.ReadOnly {
		_ = state.SaveJSON(path, q) // best effort
	}
	return q.data(), nil
}

func loadClaudeCache(path string) (claudeQuota, bool) {
	var q claudeQuota
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return q, false
	}
	f, err := os.Open(path)
	if err != nil {
		return q, false
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || q.Weekly == nil || !valid(q.data(), time.Now()) {
		return claudeQuota{}, false
	}
	if q.FiveWindow != "" && q.FiveWindow != fiveNone && q.FiveWindow != fiveLimited {
		return claudeQuota{}, false
	}
	buckets := []claudeBucket{}
	if q.Fable != nil {
		buckets = append(buckets, *q.Fable)
	}
	for name, b := range q.ByModel {
		if !safeName.MatchString(name) {
			return claudeQuota{}, false
		}
		buckets = append(buckets, b)
	}
	for _, b := range buckets {
		if _, ok := validPct(&b.Used); !ok {
			return claudeQuota{}, false
		}
		if b.Reset != nil {
			if _, err := time.Parse(time.RFC3339, *b.Reset); err != nil {
				return claudeQuota{}, false
			}
		}
	}
	return q, true
}
