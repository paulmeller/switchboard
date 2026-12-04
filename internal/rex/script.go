package rex

import (
	"regexp"
	"strings"
	"time"
)

var (
	slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	jobRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
)

func ValidSlug(s string) bool { return slugRE.MatchString(s) }

// ValidJob rejects the reserved name "home".
func ValidJob(s string) bool { return s != "home" && jobRE.MatchString(s) }

// Quote single-quotes s for POSIX shells.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Snippet: one argument is a shell snippet, several are quoted individually.
func Snippet(argv []string) string {
	if len(argv) == 1 {
		return argv[0]
	}
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Script tees inside bash with pipefail, so the window exit status is CMD's.
func Script(logDir, log, snippet, stdin string, now time.Time) string {
	body := "{ " + snippet + "\n}"
	if stdin != "" {
		body = "{ " + body + " < " + Quote(stdin) + "; }"
	}
	return "set -o pipefail; mkdir -p " + Quote(logDir) + `; echo "=== run ` + now.Format(time.RFC3339) + ` ===" >> ` + Quote(log) + "; " + body + " 2>&1 | tee -a " + Quote(log)
}
