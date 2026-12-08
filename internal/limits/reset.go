package limits

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"switchboard/internal/usage"
)

var (
	epochSuffix = regexp.MustCompile(`^\|(\d{10})$`)
	resetPhrase = regexp.MustCompile(`(?i)\b(?:resets?|try again|retry)(?:\s+(in|after|at))?\s+(.+)$`)
	durationBit = regexp.MustCompile(`(?i)^(?:[\s,]*(?:and\s+)?)(\d{1,6}(?:\.\d+)?)\s*(days?|hours?|hrs?|minutes?|mins?|seconds?|secs?|ms|d|h|m|s)`)
	// [weekday] [Mon D[th][, YYYY][,| at]] H[:MM] [am|pm] [(IANA/Zone)]
	clock = regexp.MustCompile(`(?i)^(?:(sun|mon|tue|wed|thu|fri|sat)[a-z]*\.?,?\s+)?(?:(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?(?:,?\s+(\d{4}))?(?:,|\s+at\b)?\s*)?(\d{1,2})(?::(\d{2}))?(?:\s*([ap])\.?m\b\.?)?(?:\s*\(\s*([A-Za-z0-9_+/-]+)\s*\))?`)
)

// parseReset reads the reset time from the rest of a limit message. It returns
// nil rather than guessing when the time is not fully understood.
func parseReset(text string, now time.Time) *time.Time {
	if m := epochSuffix.FindStringSubmatch(text); m != nil {
		sec, _ := strconv.ParseInt(m[1], 10, 64)
		at := time.Unix(sec, 0)
		return &at
	}
	m := resetPhrase.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	switch strings.ToLower(m[1]) {
	case "in", "after":
		return relative(m[2], now)
	}
	return absolute(m[2], now)
}

// relative reads "2h39m52s", "2h 30m" or "2 days 3 hours".
func relative(text string, now time.Time) *time.Time {
	var total time.Duration
	for {
		m := durationBit.FindStringSubmatch(text)
		if m == nil {
			break
		}
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return nil
		}
		unit := time.Second
		switch u := strings.ToLower(m[2]); {
		case u == "ms":
			unit = time.Millisecond
		case u[0] == 'd':
			unit = 24 * time.Hour
		case u[0] == 'h':
			unit = time.Hour
		case u[0] == 'm':
			unit = time.Minute
		}
		total += time.Duration(n * float64(unit))
		text = text[len(m[0]):]
	}
	// Bound well above the 720h cooldown cap and far below overflow.
	if total <= 0 || total > 366*24*time.Hour {
		return nil
	}
	at := now.Add(total)
	return &at
}

func absolute(text string, now time.Time) *time.Time {
	idx := clock.FindStringSubmatchIndex(text)
	if idx == nil {
		return nil
	}
	m := clock.FindStringSubmatch(text)
	// The time must end cleanly, and a bare number is too ambiguous.
	if next, size := utf8.DecodeRuneInString(text[idx[1]:]); size > 0 && !strings.ContainsRune(" .,;)·∙•|", next) {
		return nil
	}
	if m[6] == "" && m[7] == "" {
		return nil
	}
	hour, _ := strconv.Atoi(m[5])
	minute, _ := strconv.Atoi(m[6])
	if minute > 59 || hour > 23 {
		return nil
	}
	if m[7] != "" {
		if hour < 1 || hour > 12 {
			return nil
		}
		hour %= 12
		if strings.EqualFold(m[7], "p") {
			hour += 12
		}
	}
	loc := now.Location()
	if m[8] != "" {
		if strings.EqualFold(m[8], "local") {
			return nil
		}
		var err error
		if loc, err = time.LoadLocation(m[8]); err != nil {
			return nil
		}
	}
	month, day, year := time.Month(0), 0, 0
	if m[2] != "" {
		parsed, err := time.Parse("Jan", m[2])
		if err != nil {
			return nil
		}
		month = parsed.Month()
		day, _ = strconv.Atoi(m[3])
		year, _ = strconv.Atoi(m[4])
	}
	// Messages are truncated to the minute: a time within the last minute is
	// "about now", not tomorrow.
	at, ok := usage.ResolveClock(now.Add(-time.Minute), loc, month, day, year, hour, minute)
	if !ok {
		return nil
	}
	if month == 0 && m[1] != "" {
		for i := 0; i < 7 && !strings.EqualFold(at.Weekday().String()[:3], m[1]); i++ {
			at = time.Date(at.Year(), at.Month(), at.Day()+1, hour, minute, 0, 0, loc)
		}
	}
	if !at.After(now) {
		if now.Sub(at) > time.Minute {
			return nil
		}
		at = now.Add(time.Minute)
	}
	return &at
}
