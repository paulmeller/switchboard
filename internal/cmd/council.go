package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/council"
	"switchboard/internal/decision"
	"switchboard/internal/provider"
	"switchboard/internal/usage"
)

type CouncilCmd struct {
	Members    []string      `name:"members" short:"m" sep:"," placeholder:"TOOL" help:"Comma-separated tools or tool/profile accounts (default claude,codex,agy)."`
	PromptFile string        `name:"prompt-file" placeholder:"FILE" help:"Read the prompt from a file or - for stdin."`
	Schema     string        `name:"schema" placeholder:"FILE" help:"Validate each reply against a JSON Schema file."`
	CWD        string        `name:"cwd" default:"." placeholder:"DIR" help:"Working directory for all members (default: current)."`
	Timeout    time.Duration `default:"2m" help:"Execution timeout per member."`
	Yes        bool          `help:"Let tools act without asking: pass approval/sandbox bypass flags."`
	Prompt     []string      `arg:"" optional:"" help:"Prompt words (or use --prompt-file)."`
}

type councilReport struct {
	DryRun         bool            `json:"dry_run,omitempty"`
	Schema         string          `json:"schema,omitempty"`
	ScratchCleaned bool            `json:"scratch_cleaned"`
	Total          int             `json:"total"`
	Succeeded      int             `json:"succeeded"`
	Failed         int             `json:"failed"`
	DurationMS     int64           `json:"duration_ms"`
	Members        []councilMember `json:"members"`
}

type councilMember struct {
	Target       string          `json:"target"`
	Tool         string          `json:"tool"`
	Profile      string          `json:"profile,omitempty"`
	Account      string          `json:"account,omitempty"`
	Status       string          `json:"status"`
	ExitCode     *int            `json:"exit_code,omitempty"`
	DurationMS   int64           `json:"duration_ms"`
	Output       string          `json:"output,omitempty"`
	Parsed       json.RawMessage `json:"parsed,omitempty"`
	SchemaValid  *bool           `json:"schema_valid,omitempty"`
	SchemaErrors []string        `json:"schema_errors,omitempty"`
	Error        string          `json:"error,omitempty"`
	Command      []string        `json:"command,omitempty"`
	spec         provider.Spec
	pin, reason  string
}

func (h CouncilCmd) inputs(a *App, reg provider.Registry) ([]councilMember, provider.HeadlessOptions, council.Schema, error) {
	o := provider.HeadlessOptions{Yes: h.Yes}
	invalid := func(msg string) ([]councilMember, provider.HeadlessOptions, council.Schema, error) {
		return nil, o, nil, errors.New(msg)
	}
	if h.Timeout <= 0 {
		return invalid("--timeout must be positive")
	}
	if (h.PromptFile == "") == (len(h.Prompt) == 0) {
		return invalid("provide either a prompt or --prompt-file")
	}
	cwd, err := filepath.Abs(h.CWD)
	if info, e := os.Stat(cwd); err != nil || e != nil || !info.IsDir() {
		return invalid("--cwd must be an existing directory")
	}
	o.CWD = cwd
	// Registry always supplies defaults for absent families.
	if h.Members == nil {
		h.Members = []string{"claude", "codex", "agy"}
	} else if len(h.Members) == 0 {
		return invalid("--members must include at least one target")
	}
	seen := map[string]bool{}
	var members []councilMember
	for _, target := range h.Members {
		target = strings.TrimSpace(target)
		if seen[target] {
			return invalid("duplicate council member")
		}
		seen[target] = true
		tool, _, pinned := strings.Cut(target, "/")
		m := councilMember{Target: target, Tool: tool}
		if pinned {
			if _, err := reg.Parse(target); err != nil {
				return invalid("unknown council account")
			}
			m.pin = target
		} else if tool != "claude" && tool != "codex" && tool != "agy" && tool != "grok" {
			return invalid("unknown council tool")
		}
		members = append(members, m)
	}
	var schema council.Schema
	var compact string
	if h.Schema != "" {
		if info, e := os.Stat(h.Schema); e != nil || !info.Mode().IsRegular() {
			return invalid("--schema must be a readable regular file")
		}
		raw, e := os.ReadFile(h.Schema)
		if e != nil {
			return invalid("cannot read --schema")
		}
		schema, compact, err = council.Parse(raw)
		if err != nil {
			return invalid(err.Error())
		}
	}
	if h.PromptFile != "" {
		o.Prompt, err = a.readPrompt(h.PromptFile)
	} else {
		o.Prompt, err = readPromptText(strings.NewReader(strings.Join(h.Prompt, " ")))
	}
	if err != nil {
		return invalid(err.Error())
	}
	if schema != nil {
		o.Prompt += "\n\nReturn only JSON matching this JSON Schema, without markdown or commentary:\n" + compact
	}
	for _, m := range members {
		if m.Tool == "agy" && len(o.Prompt) > provider.MaxPromptArg {
			return invalid("agy prompt including schema exceeds 100 KiB")
		}
	}
	return members, o, schema, nil
}

type councilProbe map[string]provider.Status

func (p councilProbe) Status(_ context.Context, s provider.Spec) provider.Status { return p[s.ID()] }

// Take one snapshot for all unpinned targets. Planning must never start a CLI.
func (a App) councilSelector(c CLI, conf config.Config, members []councilMember) App {
	needed := map[string]bool{}
	for _, m := range members {
		if m.pin == "" {
			needed[m.Tool] = true
		}
	}
	var reg provider.Registry
	for _, s := range conf.Registry {
		if needed[s.Tool] && conf.Registry.Auto(s.Account) {
			reg = append(reg, s)
		}
	}
	p := councilProbe{}
	if c.DryRun {
		a.UsageSource = usage.Unsupported{}
		ttl, _ := time.ParseDuration(conf.StatusCacheTTL)
		snap, ok := loadStatusCache(filepath.Join(a.stateDir(), statusCacheFile), conf.Registry, ttl, time.Now())
		// --stop-at needs a reading; the preview may only use cached ones.
		if conf.StopAt != nil {
			if ok {
				a.UsageSource = previewCache{snap}
			}
			a.diagnostic(stopAtPreview)
		}
		for i, s := range conf.Registry {
			// Without a fresh snapshot, show a provisional pick using local constraints.
			yes := true
			st := provider.Status{Account: s.Account, LoginOK: &yes}
			if ok {
				st.LoginOK = snap.Accounts[i].LoginOK
			}
			p[s.ID()] = st
		}
		if !ok && len(reg) > 0 {
			a.diagnostic("provisional council plan: login status unavailable offline")
		}
	} else {
		for _, st := range a.probeConcurrently(context.Background(), reg) {
			p[st.ID()] = st
		}
	}
	a.Probe = p
	return a
}

func (a *App) council(c CLI) int {
	start := time.Now()
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	conf.StopAt = stopAt(c)
	h := c.Council
	members, o, schema, err := h.inputs(a, conf.Registry)
	if err != nil {
		return a.fail(2, err.Error())
	}
	r := councilReport{DryRun: c.DryRun, Schema: h.Schema, Total: len(members), Members: members, ScratchCleaned: true}
	selector := a.councilSelector(c, conf, members)
	selected := map[string]bool{}
	for i := range members {
		m := &members[i]
		pick, reason, code, e := selector.selectFamily(c, conf, m.Tool, m.pin)
		if code == 3 {
			m.Status, m.Error = "no_eligible_account", e.Error()
			continue
		}
		if e != nil {
			return a.fail(code, e.Error())
		}
		if selected[pick.ID()] {
			return a.fail(2, "members resolve to the same account")
		}
		selected[pick.ID()] = true
		m.Profile, m.Account, m.spec, m.reason = pick.Profile, pick.ID(), conf.Registry.Spec(pick), reason
		plan := o
		plan.Prompt, plan.PromptFile = "<prompt>", "<scratch>/prompt"
		args, _ := provider.Headless(m.Tool, plan)
		if !c.DryRun || len(m.spec.Models) > 0 || m.Tool == "claude" {
			if e := a.checkModel(c, conf, m.spec, args); e != nil {
				return a.fail(2, e.Error())
			}
		}
		if c.DryRun {
			m.Status = "dry_run"
			m.Command = append([]string{m.Tool}, withDefaultArgs(m.spec, args)...)
		}
	}
	if !c.DryRun && len(selected) > 0 {
		if err := a.runCouncil(&r, o, schema, h.Timeout); err != nil {
			return a.fail(1, err.Error())
		}
	}
	for _, m := range members {
		if m.Status == "success" || m.Status == "dry_run" {
			r.Succeeded++
		}
		if !c.DryRun && m.Account != "" {
			conf.Pin = m.pin
			d := decision.Decision{Record: decision.Record{Family: m.Tool, Account: m.Account}, ExplicitFamily: true, Source: "rules", Reason: m.reason, ExitCode: m.ExitCode, DurationMS: &m.DurationMS}
			if m.pin != "" {
				d.Label = &decision.Label{Family: m.Tool, Account: m.Account}
			}
			a.logDecision(c, conf, d)
		}
	}
	r.Failed = r.Total - r.Succeeded
	r.DurationMS = time.Since(start).Milliseconds()
	if a.emit(c, r, r.lines(c.Plain)) != 0 || !r.ScratchCleaned {
		return 1
	}
	if len(selected) == 0 {
		return 3
	}
	if r.Succeeded == 0 {
		return 1
	}
	return 0
}

func (a *App) runCouncil(r *councilReport, o provider.HeadlessOptions, schema council.Schema, timeout time.Duration) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()
	root, err := os.MkdirTemp("", "sb-council-*")
	if err != nil {
		return errors.New("cannot create council scratch directory")
	}
	defer func() {
		r.ScratchCleaned = os.RemoveAll(root) == nil
		if !r.ScratchCleaned {
			a.diagnostic("cannot remove council scratch directory")
		}
	}()
	// umask is process-wide. Set it before starting any isolated providers.
	for _, m := range r.Members {
		if (m.Tool == "agy" || m.Tool == "grok") && m.spec.Home != "" {
			defer syscall.Umask(syscall.Umask(0o077))
			break
		}
	}
	var wg sync.WaitGroup
	for i := range r.Members {
		m := &r.Members[i]
		if m.Account == "" {
			continue
		}
		dir := filepath.Join(root, strconv.Itoa(i))
		wg.Go(func() { m.run(ctx, a, o, schema, timeout, dir) })
	}
	wg.Wait()
	return nil
}

func (m *councilMember) run(parent context.Context, a *App, o provider.HeadlessOptions, schema council.Schema, timeout time.Duration, dir string) {
	start := time.Now()
	defer func() { m.DurationMS = time.Since(start).Milliseconds() }()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	m.Status, m.Error = "failed", "cannot prepare member scratch directory"
	if os.Mkdir(dir, 0o700) != nil {
		return
	}
	if m.Tool == "grok" {
		o.PromptFile = filepath.Join(dir, "prompt")
		if os.WriteFile(o.PromptFile, []byte(o.Prompt), 0o600) != nil {
			return
		}
	}
	job := headlessJob{o}
	args, in := job.command(m.Tool, o.Prompt)
	var stdout, stderr bytes.Buffer
	run := provider.RunACP(ctx, o.CWD, in, &stdout, &stderr)
	env := append(a.Env[:len(a.Env):len(a.Env)], "SB_COUNCIL_SCRATCH_DIR="+dir)
	code, err := provider.LaunchWithCurrentMask(m.spec, withDefaultArgs(m.spec, args), a.Home, env, false, run)
	m.ExitCode = &code
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		m.Status, m.Error = "timeout", "member timed out"
	case ctx.Err() != nil:
		m.Error = "member cancelled"
	case err != nil:
		m.Error = "cannot launch member; check sb doctor"
	case code != 0:
		m.Error = fmt.Sprintf("member exited with code %d", code)
	default:
		m.Status, m.Error, m.Output = "success", "", stdout.String()
		if schema != nil {
			m.Parsed, m.SchemaErrors = council.Reply(schema, m.Output)
			valid := len(m.SchemaErrors) == 0
			m.SchemaValid = &valid
			if !valid {
				m.Status = "schema_invalid"
				m.Error = strings.Join(m.SchemaErrors, ", ")
			}
		}
	}
}

func (r councilReport) lines(plain bool) []string {
	var lines []string
	escape := strings.NewReplacer("\\", "\\\\", "\t", "\\t", "\r", "\\r", "\n", "\\n")
	for _, m := range r.Members {
		id := m.Account
		if id == "" {
			id = m.Target
		}
		body := m.Output
		if m.Error != "" {
			body = m.Error
		}
		if len(m.Command) > 0 {
			var quoted []string
			for _, arg := range m.Command {
				quoted = append(quoted, shellQuote(arg))
			}
			body = strings.Join(quoted, " ")
		}
		valid := ""
		if m.SchemaValid != nil {
			valid = strconv.FormatBool(*m.SchemaValid)
		}
		if plain {
			lines = append(lines, fmt.Sprintf("%s\t%s\t%d\t%s\t%s", id, m.Status, m.DurationMS, valid, escape.Replace(body)))
			continue
		}
		lines = append(lines, fmt.Sprintf("=== %s [%s, %dms] ===", id, m.Status, m.DurationMS))
		if r.Schema != "" {
			indicator := "not checked"
			if valid == "true" {
				indicator = "pass"
			} else if valid == "false" {
				indicator = "fail"
			}
			lines = append(lines, "Schema: "+indicator)
		}
		lines = append(lines, strings.TrimSuffix(body, "\n"))
	}
	return lines
}

func councilContract() map[string]string {
	return map[string]string{
		"members": "ordered tool or tool/profile targets; default claude,codex,agy",
		"json":    "{dry_run?, schema?, scratch_cleaned, total, succeeded, failed, duration_ms, members: [{target, tool, profile?, account?, status, exit_code?, duration_ms, output?, parsed?, schema_valid?, schema_errors?, error?, command?}]}",
		"status":  "success|failed|timeout|schema_invalid|no_eligible_account|dry_run",
		"plain":   "account, status, duration_ms, schema_valid, output or error (tab-separated, escaped)",
		"exit":    "0 any success, 1 all attempts failed, 2 invalid input, 3 no eligible account",
	}
}
