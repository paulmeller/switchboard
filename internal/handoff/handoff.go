// Package handoff decides where a limited headless job may continue and writes
// the briefing the next account receives. The briefing exists only in memory and
// in the next child's argv; it is never stored or logged.
//
// The "hand off, don't restart" briefing (original task, last output, check git
// status/diff first) follows https://github.com/mustikon/cli-relay (Apache-2.0).
package handoff

import (
	"slices"

	"switchboard/internal/config"
)

// Families lists, in order, the families that may continue a job whose account
// in family failed hit a limit: that family first, then the existing fallback
// order. job is the family routing first selected for the job.
//
// Antigravity is never reached from another family. Metered Grok follows the
// routing rule (selected, or allow_metered_fallback). codex=false removes Codex
// altogether, so no second Codex account is used.
func Families(order []string, failed, job string, allowMetered, codex bool) []string {
	out := []string{failed}
	for _, f := range config.Fallback(order, allowMetered) {
		if f != failed && f != "agy" {
			out = append(out, f)
		}
	}
	if job == "grok" && !slices.Contains(out, "grok") {
		out = append(out, "grok")
	}
	if !codex {
		out = slices.DeleteFunc(out, func(f string) bool { return f == "codex" })
	}
	return out
}
