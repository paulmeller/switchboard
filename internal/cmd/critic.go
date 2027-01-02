package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"switchboard/internal/critic"
	"switchboard/internal/decision"
	"switchboard/internal/handoff"
	"switchboard/internal/provider"
	"switchboard/internal/usage"
)

type CriticCmd struct {
	Lead        string `required:"" placeholder:"TOOL" help:"Tool that does the work, or tool/profile."`
	Critic      string `required:"" placeholder:"TOOL" help:"Tool that reviews it, or tool/profile."`
	LeadModel   string `placeholder:"MODEL" help:"Model for the lead."`
	CriticModel string `placeholder:"MODEL" help:"Model for the critic."`
	PromptFile  string `required:"" placeholder:"FILE" help:"Task file, or - for stdin."`
	CWD         string `name:"cwd" default:"." placeholder:"DIR" help:"Existing directory shared by both tools (default: current)."`
	MaxRounds   int    `default:"2" help:"Maximum review rounds (1 or 2)."`
	Yes         bool   `help:"Pass approval or sandbox bypass flags to both tools."`
}

func criticContract() map[string]any {
	return map[string]any{
		"schema_version": 1, "max_rounds": critic.MaxRoundsLimit, "default_max_rounds": critic.DefaultMaxRounds,
		"statuses": []string{critic.Approved, critic.MaxRoundsReached, critic.LeadFailed, critic.CriticFailed},
		"verdicts": []string{critic.Approve, critic.Revise},
		"result":   "status, approved, lead_account, critic_account, max_rounds, rounds_completed, final_output, final_verdict, rounds, optional error",
		"exit":     "0 approved, 1 unapproved or failed, 2 invalid input/config, 3 no eligible account",
	}
}

// A preview must never fall through to a live CLI on a cache miss.
type previewCache struct{ statusSnapshot }

func (s previewCache) Status(_ context.Context, spec provider.Spec) provider.Status {
	for _, p := range s.Accounts {
		if p.Account == spec.ID() {
			return provider.Status{Account: spec.Account, LoginOK: p.LoginOK}
		}
	}
	return provider.Status{Account: spec.Account}
}

func (s previewCache) Read(ctx context.Context, tool, profile string) (usage.Data, error) {
	for _, p := range s.Accounts {
		if p.Account == tool+"/"+profile {
			q := p.Quota
			d := usage.Data{Weekly: q.Weekly, Five: q.Five, WeeklyReset: q.WeeklyReset, FiveReset: q.FiveReset, ObservedAt: s.CheckedAt, Source: "status cache"}
			if q.Blocked != nil {
				d.Blocked = *q.Blocked
			}
			return d, nil
		}
	}
	return usage.Unsupported{}.Read(ctx, tool, profile)
}

type offlineModels struct{}

func (offlineModels) Read(context.Context, usage.Operation, []string) ([]byte, error) {
	return nil, errors.New("live model checks disabled during preview")
}

type criticRole struct {
	name, target, family, pin string
	job                       headlessJob
	spec                      provider.Spec
	decision                  decision.Decision
}

func (a App) critic(c CLI) int {
	h := c.Critic
	if h.MaxRounds < 1 || h.MaxRounds > critic.MaxRoundsLimit {
		return a.fail(2, "--max-rounds must be 1 or 2")
	}
	cwd, err := filepath.Abs(h.CWD)
	if info, e := os.Stat(cwd); err != nil || e != nil || !info.IsDir() {
		return a.fail(2, "--cwd must be an existing directory")
	}
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	conf.StopAt = stopAt(c)
	roles := []criticRole{{name: "lead", target: h.Lead}, {name: "critic", target: h.Critic}}
	for i := range roles {
		r := &roles[i]
		family, _, pinned := strings.Cut(r.target, "/")
		switch family {
		case "claude", "codex", "agy", "grok":
		default:
			return a.fail(2, "--"+r.name+" must name claude, codex, agy or grok")
		}
		r.family = family
		if pinned {
			if _, err := conf.Registry.Parse(r.target); err != nil {
				return a.fail(2, "--"+r.name+": "+err.Error())
			}
			r.pin = r.target
		}
		model := h.LeadModel
		if i == 1 {
			model = h.CriticModel
		}
		if invalidHeadlessModel(family, model) {
			return a.fail(2, "invalid --"+r.name+"-model")
		}
		r.job.options = provider.HeadlessOptions{CWD: cwd, Model: model, Yes: h.Yes, Prompt: "<prompt>"}
	}
	prompt, err := a.readPrompt(h.PromptFile)
	if err != nil {
		return a.fail(2, err.Error())
	}
	if c.DryRun {
		ttl, _ := time.ParseDuration(conf.StatusCacheTTL)
		snapshot, ok := loadStatusCache(filepath.Join(a.stateDir(), statusCacheFile), conf.Registry, ttl, time.Now())
		if !ok {
			snapshot = statusSnapshot{}
		}
		cache := previewCache{snapshot}
		if a.Probe == nil {
			a.Probe = cache
		}
		if a.UsageSource == nil {
			a.UsageSource = cache
		}
		a.ModelRunner = offlineModels{}
		if conf.StopAt != nil {
			a.diagnostic(stopAtPreview)
		}
	}
	preview := map[string]any{"dry_run": true, "cwd": cwd, "max_rounds": h.MaxRounds, "approvals_bypassed": h.Yes}
	lines := []string{fmt.Sprintf("dry_run\tcwd=%s\tmax_rounds=%d", cwd, h.MaxRounds)}
	for i := range roles {
		r := &roles[i]
		args, via := provider.Headless(r.family, r.job.options)
		if via == provider.PromptArgument && (len(prompt) > provider.MaxPromptArg || i == 1 && len(critic.ReviewPrompt(prompt, 1, h.MaxRounds, "", "")) > provider.MaxPromptArg) {
			return a.fail(2, r.family+" limits prompt arguments to 100 KiB")
		}
		conf.Pin = r.pin
		pick, reason, code, err := a.selectFamily(c, conf, r.family, r.pin)
		if err != nil {
			msg := err.Error()
			if c.DryRun && code == 3 && r.pin == "" {
				msg += "; refresh with sb status --refresh or pin a profile"
			}
			return a.fail(code, r.name+": "+msg)
		}
		r.spec = conf.Registry.Spec(pick)
		if err := a.checkModel(c, conf, r.spec, args); err != nil {
			return a.fail(2, err.Error())
		}
		r.decision = decision.Decision{Record: decision.Record{Family: r.family, Account: pick.ID()}, ExplicitFamily: true, Source: "rules", Reason: reason}
		if r.pin != "" {
			r.decision.Label = &decision.Label{Family: r.family, Account: pick.ID()}
		}
		if c.DryRun {
			command := append([]string{pick.Tool}, withDefaultArgs(r.spec, args)...)
			preview[r.name] = map[string]any{"account": pick.ID(), "command": command, "prompt_via": via, "prompt": "<prompt>"}
			line := r.name + "\t" + pick.ID()
			for _, arg := range command {
				line += " " + shellQuote(arg)
			}
			if via == provider.PromptStdin {
				line += " <prompt>"
			}
			lines = append(lines, line)
		}
	}
	if c.DryRun {
		return a.emit(c, preview, lines)
	}

	cfg := critic.Config{
		Prompt: prompt, MaxRounds: h.MaxRounds, LeadAccount: roles[0].spec.ID(), CriticAccount: roles[1].spec.ID(),
		Snapshot: func(ctx context.Context) string {
			if git := handoff.ReadGitDir(ctx, a.Env, cwd); git != nil {
				return string(git.Status) + string(git.DiffStat)
			}
			return ""
		},
	}
	c.NoModelCheck = true // Both accounts were validated before the first launch.
	runner := func(r criticRole) critic.Runner {
		return func(_ context.Context, prompt string) (string, int, error) {
			child := a
			var stdout, stderr bytes.Buffer
			child.Out, child.Err, child.childDir = &stdout, &stderr, cwd
			args, in := r.job.command(r.family, prompt)
			if in == nil && len(prompt) > provider.MaxPromptArg {
				return "", 1, errors.New("prompt exceeds argument limit")
			}
			child.In = in
			run, err := child.launchAndLog(c, conf, r.decision, r.spec, args, true)
			return stdout.String(), run.code, err
		}
	}
	result := critic.Run(context.Background(), cfg, runner(roles[0]), runner(roles[1]))
	lines = []string{fmt.Sprintf("%s\trounds=%d/%d\tlead=%s\tcritic=%s", result.Status, result.RoundsCompleted, result.MaxRounds, result.LeadAccount, result.CriticAccount)}
	if v := result.FinalVerdict; v != nil {
		lines = append(lines, v.Verdict+"\t"+v.Summary)
		for _, issue := range v.Issues {
			lines = append(lines, "- "+issue)
		}
	}
	if result.FinalOutput != "" {
		lines = append(lines, result.FinalOutput)
	}
	if result.Error != "" {
		a.diagnostic(result.Error)
	}
	if a.emit(c, result, lines) != 0 || !result.Approved {
		return 1
	}
	return 0
}
