package config

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ACPHarness is an ACP agent sb can run headless jobs on, always by name and
// never by routing. It holds no credentials: the harness signs in by itself.
type ACPHarness struct {
	Name string `toml:"name"`
	// Command is the argv that starts the agent on stdio. No shell is involved.
	Command []string `toml:"command"`
	// Timeout bounds one run (default 30m, at most 24h).
	Timeout string `toml:"timeout"`
}

const (
	defaultHarnessTimeout = 30 * time.Minute
	maxHarnessTimeout     = 24 * time.Hour
	maxHarnessArgs        = 64
	maxHarnessArg         = 4096
)

var harnessName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// reservedHarnessNames are the built-in tools and every top-level sb command. A
// test in internal/cmd fails when a command is missing here.
var reservedHarnessNames = []string{
	"claude", "codex", "agy", "grok",
	"acp", "classify", "cloud", "cooldown", "council", "critic", "doctor", "exec", "feedback",
	"headless", "help", "jobs", "login", "mcp", "models", "pick", "rex", "run",
	"schema", "status", "statusline", "tune", "usage",
}

func validateHarnesses(list []ACPHarness) error {
	seen := map[string]bool{}
	for _, h := range list {
		if !harnessName.MatchString(h.Name) {
			return errors.New("acp_harnesses name must be 1..64 lowercase letters, digits, underscore or hyphen, starting with a letter")
		}
		if slices.Contains(reservedHarnessNames, h.Name) {
			return errors.New("acp_harnesses name " + h.Name + " is a built-in tool or sb command")
		}
		if seen[h.Name] {
			return errors.New("duplicate acp_harnesses name " + h.Name)
		}
		seen[h.Name] = true
		fail := func(msg string) error { return errors.New("acp_harnesses " + h.Name + " " + msg) }
		if len(h.Command) == 0 || strings.TrimSpace(h.Command[0]) == "" {
			return fail("command must be a non-empty array of strings")
		}
		if len(h.Command) > maxHarnessArgs {
			return fail("command allows at most 64 entries")
		}
		for _, arg := range h.Command {
			if len(arg) > maxHarnessArg || strings.ContainsRune(arg, 0) {
				return fail("command has an invalid entry")
			}
		}
		// A relative path would run a program out of the job's directory.
		if p := h.Command[0]; strings.ContainsRune(p, '/') && !filepath.IsAbs(p) && !strings.HasPrefix(p, "~/") {
			return fail("command must start with a program name on PATH, an absolute path or ~/")
		}
		if h.Timeout != "" {
			if d, err := time.ParseDuration(h.Timeout); err != nil || d <= 0 || d > maxHarnessTimeout {
				return fail("timeout must be a positive duration of at most 24h")
			}
		}
	}
	return nil
}

// Harness returns the configured ACP harness with that name.
func (c Config) Harness(name string) (ACPHarness, bool) {
	for _, h := range c.ACPHarnesses {
		if h.Name == name {
			return h, true
		}
	}
	return ACPHarness{}, false
}

// RunTimeout is the validated run bound.
func (h ACPHarness) RunTimeout() time.Duration {
	if d, err := time.ParseDuration(h.Timeout); err == nil && d > 0 {
		return d
	}
	return defaultHarnessTimeout
}
