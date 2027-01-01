// Package limits recognizes the rate and usage limit messages the genuine CLIs
// print. Detection is pure: the output tail is inspected and discarded, and a
// Hit carries only fixed labels and a parsed time.
//
// False positives matter more than misses, so every pattern is anchored to the
// start of a line in the shape the CLI itself prints, only the last lines of a
// stream are considered, and the run must have failed:
//
//   - claude: -p exits 1 on a usage limit
//     (https://github.com/anthropics/claude-code/issues/103807, .../104343).
//   - codex: exec exits 1 once a turn error was seen
//     (https://github.com/openai/codex/blob/main/codex-rs/exec/src/lib.rs).
//   - agy: 1.2.14 and later exit 3
//     (https://github.com/google-antigravity/antigravity-cli/issues/1018).
//     Older releases exit 0 after a print timeout, so exit 0 is accepted only
//     together with that exact "[agy] print timeout" line.
//   - grok: a headless turn error exits non-zero
//     (https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-pager/src/headless.rs).
package limits

import (
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // zones printed by the CLIs must resolve everywhere
)

// Hit kinds.
const (
	RateLimit  = "rate_limit"
	UsageLimit = "usage_limit"
	// OutOfCredits is a billing stop (credits or spend cap): no printed window
	// reset explains it.
	OutOfCredits = "out_of_credits"
)

// Hit is a recognized limit. ResetAt is nil when no future time was printed.
type Hit struct {
	Kind    string
	ResetAt *time.Time
	Source  string // fixed label such as "claude output"
	// Fable marks Claude's own message for its separate Fable limit.
	Fable bool
}

const (
	// maxLines is how far from the end of a stream a limit message may be.
	maxLines = 40
	// maxLineBytes skips pathological lines (a JSON result line can be long).
	maxLineBytes = 32 * 1024
)

var (
	ansi = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)
	// Terminal decorations the CLIs put before their own messages.
	decoration = regexp.MustCompile(`^[\s⎿┃⚠●✗■]+`)
)

// Detect reports whether the tail of a finished run shows the tool's own rate
// or usage limit message. Times without a printed zone are in now's location.
func Detect(tool string, tail []byte, exitCode int, now time.Time) (Hit, bool) {
	parse, ok := parsers[tool]
	if !ok {
		return Hit{}, false
	}
	lines := lastLines(tail)
	if exitCode == 0 && !(tool == "agy" && agyTimedOut(lines)) {
		return Hit{}, false
	}
	var best match
	var eventReset *time.Time
	for _, line := range lines {
		m := parse(line, now)
		if m.eventReset != nil {
			eventReset = m.eventReset
		}
		// Prefer out of credits, then a usage limit, then a printed reset, then
		// the later line.
		if m.kind != "" && (best.kind == "" || m.score() >= best.score()) {
			best = m
		}
	}
	if best.kind == "" {
		return Hit{}, false
	}
	if best.reset == nil {
		best.reset = eventReset
	}
	if best.reset != nil && !best.reset.After(now) {
		best.reset = nil
	}
	return Hit{Kind: best.kind, ResetAt: best.reset, Source: tool + " output", Fable: best.fable}, true
}

type match struct {
	kind  string
	reset *time.Time
	fable bool
	// eventReset is a structured reset time that completes another line's hit.
	eventReset *time.Time
}

func (m match) score() int {
	n := 0
	switch m.kind {
	case OutOfCredits:
		n += 4
	case UsageLimit:
		n += 2
	}
	if m.reset != nil {
		n++
	}
	return n
}

func lastLines(tail []byte) []string {
	all := strings.Split(ansi.ReplaceAllString(string(tail), ""), "\n")
	out := []string{}
	for i := len(all) - 1; i >= 0 && len(out) < maxLines; i-- {
		line := all[i]
		// Keep only what a terminal would show after carriage returns.
		line = strings.TrimRight(line, "\r")
		if cut := strings.LastIndexByte(line, '\r'); cut >= 0 {
			line = line[cut+1:]
		}
		line = strings.TrimRight(decoration.ReplaceAllString(line, ""), " \t")
		if line == "" || len(line) > maxLineBytes {
			continue
		}
		out = append(out, line)
	}
	// Restore output order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
