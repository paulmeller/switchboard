package cmd

// Headless runs on a configured ACP harness: sb as an ACP client. The server
// side, sb acp, is in acp.go and shares nothing with this.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"switchboard/internal/acpclient"
	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/provider"
)

func (a *App) headlessHarness(c CLI, accountFlag bool) int {
	h := c.Headless
	conf, err := a.loadConfig(c)
	if err != nil {
		return a.fail(2, err.Error())
	}
	harness, ok := conf.Harness(h.Family)
	if !ok {
		return a.fail(2, "invalid family; use claude, codex, agy, grok or a configured [[acp_harnesses]] name")
	}
	switch {
	case h.Profile != "" || accountFlag:
		return a.fail(2, "ACP harnesses have no accounts: drop the profile or --account")
	case c.Tier != "":
		return a.fail(2, "--tier is not supported for ACP harnesses; configure the model in the harness")
	case h.Model != "":
		return a.fail(2, "--model is not supported for ACP harnesses; configure the model in the harness")
	case c.Tag != "":
		return a.fail(2, "--tag is not supported for ACP harnesses: they have no usage to record")
	case h.PromptFile == "":
		return a.fail(2, "--prompt-file is required (use - for stdin)")
	}
	if err := a.configureWebhook(&conf.Webhook, h.WebhookFlags); err != nil {
		return a.fail(2, err.Error())
	}
	cwd := h.CWD
	if cwd == "" {
		cwd = "."
	}
	cwd, err = filepath.Abs(cwd)
	if info, statErr := os.Stat(cwd); err != nil || statErr != nil || !info.IsDir() {
		return a.fail(2, "--cwd must be an existing directory")
	}
	prompt, err := a.readPrompt(h.PromptFile)
	if err != nil {
		return a.fail(2, err.Error())
	}
	// A harness has no account, so the record has none and feedback cannot
	// confirm it as a routing label.
	conf.Pin = ""
	d := decision.Decision{Record: decision.Record{Family: harness.Name}, ExplicitFamily: true, Source: "rules", Reason: "explicit ACP harness"}
	if limit := stopAt(c); limit != nil {
		d.Reason = fmt.Sprintf("--stop-at %g%%: ACP harness %s: usage unknown", *limit, harness.Name)
		a.logDecision(c, conf, d)
		return a.fail(3, d.Reason)
	}
	command := slices.Clone(harness.Command)
	if strings.HasPrefix(command[0], "~/") {
		command[0] = provider.ExpandHome(command[0], a.Home)
	}
	if c.DryRun {
		return a.harnessDryRun(c, conf, d, command, cwd)
	}
	return a.runHarness(c, conf, d, harness, command, cwd, prompt)
}

// harnessDryRun has the keys of the built-in headless dry run; prompt_via "acp"
// says the prompt travels in session/prompt.
func (a *App) harnessDryRun(c CLI, conf config.Config, d decision.Decision, command []string, cwd string) int {
	h := c.Headless
	var file *string
	if h.PromptFile != "-" {
		path, err := filepath.Abs(h.PromptFile)
		if err != nil {
			return a.fail(2, "cannot resolve --prompt-file")
		}
		file = &path
	}
	quoted := []string{}
	for _, v := range command {
		quoted = append(quoted, shellQuote(v))
	}
	result := map[string]any{"dry_run": true, "tool": d.Family, "profile": "", "reason": d.Reason, "cwd": cwd, "command": command, "prompt_via": "acp", "prompt_file": file, "approvals_bypassed": h.Yes}
	if id := a.logDecision(c, conf, d); id != "" {
		result["id"] = id
	}
	return a.emit(c, result, []string{d.Family + "\tcd " + shellQuote(cwd) + " && " + strings.Join(quoted, " ") + " (prompt over ACP)"})
}

// harnessEnv is the environment of a harness: sb's own, without the webhook
// signing settings and the variables that feed sb's Claude accounts.
func (a *App) harnessEnv(conf config.Config) []string {
	drop := []string{"CLAUDE_OAUTH_TOKEN_1", "CLAUDE_OAUTH_TOKEN_2", "SB_ACTIVE_ACCOUNT"}
	for _, t := range conf.ToolAccounts {
		if t.TokenEnv != "" {
			drop = append(drop, t.TokenEnv)
		}
	}
	return slices.DeleteFunc(a.childEnv(conf.Webhook), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return slices.Contains(drop, key)
	})
}

func (a *App) runHarness(c CLI, conf config.Config, d decision.Decision, harness config.ACPHarness, command []string, cwd, prompt string) (code int) {
	name := harness.Name
	// Signals end the run through the client, which tears the harness down.
	// SIGPIPE is taken so a closed stdout cannot kill sb and orphan it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	defer signal.Stop(signals)
	received := make(chan syscall.Signal, 1)
	go func() {
		for {
			select {
			case s := <-signals:
				if n, ok := s.(syscall.Signal); ok && n != syscall.SIGPIPE {
					received <- n
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	var last runResult
	defer a.track(c, conf.Webhook, cwd, &code, &last)()
	start := time.Now()
	defer func() {
		exit, elapsed := code, time.Since(start).Milliseconds()
		d.ExitCode, d.DurationMS = &exit, &elapsed
		a.logDecision(c, conf, d)
	}()

	errOut := &acpclient.SyncWriter{W: a.Err}
	note := func(msg string) { fmt.Fprintln(errOut, "sb: "+msg) }
	note("using ACP harness " + name + " (usage unknown)")
	if !c.Headless.Yes {
		note("without --yes, ACP permission requests are refused; this does not stop tools the harness runs without asking")
	}
	var stdout, stderr provider.Tail
	result, err := acpclient.Run(ctx, acpclient.Options{
		Command: command, Dir: cwd, Env: a.harnessEnv(conf), Prompt: prompt, Allow: c.Headless.Yes,
		Out: tailWriter{a.Out, &stdout}, Stderr: tailWriter{errOut, &stderr}, Notify: note,
		ClientName: "switchboard", ClientVersion: Version,
		Timeout: harness.RunTimeout(),
	})
	last.stdout, last.stderr = stdout.Bytes(), stderr.Bytes()
	if result.Approved > 0 {
		a.diagnostic(fmt.Sprintf("approved %d permission request(s) (--yes)", result.Approved))
	}
	if result.Refused > 0 {
		a.diagnostic(fmt.Sprintf("refused %d permission request(s)", result.Refused))
	}
	select {
	case n := <-received:
		return a.fail(128+int(n), "harness run interrupted")
	default:
	}
	switch {
	case errors.Is(err, acpclient.ErrStart):
		if _, e := exec.LookPath(command[0]); e != nil {
			return a.fail(1, "harness "+name+": command not found; check [[acp_harnesses]] and sb doctor")
		}
		return a.fail(1, "harness "+name+": "+err.Error())
	case errors.Is(err, acpclient.ErrTimeout):
		return a.fail(1, fmt.Sprintf("harness %s: run timed out after %s", name, harness.RunTimeout()))
	case err != nil:
		return a.fail(1, "harness "+name+": "+err.Error())
	case result.StopReason != acpclient.StopEndTurn:
		return a.fail(1, "harness "+name+" stopped early: "+result.StopReason)
	}
	return 0
}

type tailWriter struct {
	w    io.Writer
	tail *provider.Tail
}

func (t tailWriter) Write(p []byte) (int, error) {
	_, _ = t.tail.Write(p)
	return t.w.Write(p)
}

// harnessChecks adds one offline sb doctor check per configured harness.
func (a *App) harnessChecks(conf config.Config, add func(string, bool, string)) {
	for _, h := range conf.ACPHarnesses {
		path := h.Command[0]
		if strings.HasPrefix(path, "~/") {
			path = provider.ExpandHome(path, a.Home)
		}
		_, err := exec.LookPath(path)
		add("harness "+h.Name+" command", err == nil, "Install the harness or fix command in [[acp_harnesses]]")
	}
}
