package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

const (
	modelsStatic = "static"
	modelsLive   = "live"
	modelsConfig = "config"

	modelsTTL     = time.Hour
	modelsTimeout = 20 * time.Second
)

// accountModels is an account's model list. Authoritative lists refuse unknown
// --model values; others only warn.
type accountModels struct {
	Account       string        `json:"account"`
	Source        string        `json:"source"`
	Detail        string        `json:"source_detail"`
	Authoritative bool          `json:"authoritative"`
	Models        []usage.Model `json:"models"`
	Error         *string       `json:"error"`
}

func (m accountModels) has(name string) bool {
	return slices.ContainsFunc(m.Models, func(v usage.Model) bool { return v.ID == name || (v.Label != "" && v.Label == name) })
}

type cachedModels struct {
	At       time.Time     `json:"at"`
	Detail   string        `json:"source_detail"`
	Complete bool          `json:"complete"`
	Models   []usage.Model `json:"models"`
}

// models returns the account's list: config, else the maintained Claude list,
// else a live read (cached for an hour when cached is true).
func (a *App) models(spec provider.Spec, cached, write bool) accountModels {
	out := accountModels{Account: spec.ID(), Models: []usage.Model{}}
	if len(spec.Models) > 0 {
		out.Source, out.Detail, out.Authoritative = modelsConfig, "models in config [[tool_accounts]]", true
		for _, id := range spec.Models {
			out.Models = append(out.Models, usage.Model{ID: id})
		}
		return out
	}
	path := filepath.Join(a.stateDir(), "models-cache-"+spec.Tool+"-"+spec.Profile+".json")
	if cached && spec.Tool != "claude" {
		if v, ok := loadModels(path, time.Now()); ok {
			out.Source, out.Detail, out.Authoritative, out.Models = modelsLive, v.Detail+" (cached)", v.Complete, v.Models
			return out
		}
	}
	out.Source = modelsLive
	if spec.Tool == "claude" {
		out.Source = modelsStatic
	}
	list, err := a.readModels(spec)
	if err != nil {
		msg := err.Error()
		out.Error = &msg
		return out
	}
	out.Detail, out.Authoritative, out.Models = list.Detail, list.Complete, list.Models
	if write && spec.Tool != "claude" {
		_ = state.SaveJSON(path, cachedModels{time.Now(), list.Detail, list.Complete, list.Models}) // best effort
	}
	return out
}

func (a *App) readModels(spec provider.Spec) (usage.ModelList, error) {
	env, err := provider.Env(spec, a.Home, a.Env)
	if err != nil && spec.Tool != "claude" {
		return usage.ModelList{}, errors.New("mapped environment unavailable")
	}
	runner := a.ModelRunner
	if runner == nil {
		runner = usage.Commands{Home: a.Home}
	}
	ctx, cancel := context.WithTimeout(context.Background(), modelsTimeout)
	defer cancel()
	return usage.Models(ctx, runner, spec.Tool, env)
}

func loadModels(path string, now time.Time) (cachedModels, bool) {
	var v cachedModels
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<16 {
		return v, false
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &v) != nil || len(v.Models) == 0 || v.At.After(now) || now.Sub(v.At) >= modelsTTL {
		return v, false
	}
	for _, m := range v.Models {
		if !usage.ValidModelID(m.ID) {
			return v, false
		}
	}
	return v, true
}

// requestedModel returns the last model named in argv before "--", or "" when
// there is none or the argv selects another provider, whose models are unknown.
func requestedModel(tool string, args []string) string {
	model := ""
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		name, value, joined := strings.Cut(args[i], "=")
		next := func() string {
			if joined {
				return value
			}
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case tool == "agy" && name == "--print": // the next argument is the prompt
			next()
		case name == "--model" || (name == "-m" && tool != "claude" && tool != "agy"):
			model = next()
		case tool == "codex" && (name == "-c" || name == "--config"):
			key, v, _ := strings.Cut(next(), "=")
			switch key {
			case "model":
				model = strings.Trim(v, `"'`)
			case "model_provider":
				return ""
			}
		case tool == "codex" && (name == "--oss" || name == "--local-provider" || name == "--profile" || name == "-p"):
			return ""
		}
	}
	return model
}

// usageError is a launch refused for invalid input (exit 2).
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func launchCode(err error) int {
	if errors.As(err, &usageError{}) {
		return 2
	}
	return 1
}

// checkModel refuses a model the account is known not to support. Anything
// uncertain passes: the genuine CLI has the final word.
func (a *App) checkModel(c CLI, conf config.Config, spec provider.Spec, args []string) error {
	if c.NoModelCheck || informational(args) {
		return nil
	}
	name := requestedModel(spec.Tool, withDefaultArgs(spec, args))
	// Tests with a fake probe and no fake runner never read real CLIs.
	if name == "" || (a.ModelRunner == nil && a.Probe != nil && len(spec.Models) == 0 && spec.Tool != "claude") {
		return nil
	}
	list := a.models(spec, true, !c.DryRun)
	// A cached list may predate a new model, so read again before refusing.
	if !list.has(name) && list.Source == modelsLive {
		list = a.models(spec, false, !c.DryRun)
	}
	switch {
	case list.has(name):
		return nil
	case list.Error != nil:
		a.diagnostic(fmt.Sprintf("cannot check --model for %s: %s", spec.ID(), *list.Error))
		return nil
	}
	shown := name
	if !usage.ValidModelID(name) {
		shown = "(unprintable)"
	}
	if !list.Authoritative {
		a.diagnostic(fmt.Sprintf("model %s is not in the %s list for %s; passing it through", shown, list.Source, spec.ID()))
		return nil
	}
	ids := []string{}
	for _, m := range list.Models {
		if !m.Hidden {
			ids = append(ids, m.ID)
		}
	}
	return usageError{fmt.Sprintf("model %s is not supported by %s; supported: %s (sb models %s %s; --no-model-check skips this)", shown, spec.ID(), strings.Join(ids, ", "), spec.Tool, spec.Profile)}
}

func (a *App) modelsCommand(c CLI) int {
	conf, err := config.Load(a.configPath(c), "", "")
	if err != nil {
		return a.fail(2, err.Error())
	}
	var spec provider.Spec
	found := false
	for _, v := range conf.Registry {
		if v.Tool == c.Models.Tool && (c.Models.Profile == "" || v.Profile == c.Models.Profile) {
			spec, found = v, true
			break
		}
	}
	if !found {
		return a.fail(2, "unknown account; use sb models <claude|codex|agy|grok> [configured profile]")
	}
	list := a.models(spec, false, !c.DryRun)
	lines := []string{}
	table := [][]string{{"Model", "Note"}}
	for _, m := range list.Models {
		note := []string{}
		if m.Default {
			note = append(note, "default")
		}
		if m.Hidden {
			note = append(note, "hidden")
		}
		if m.Label != "" {
			note = append(note, m.Label)
		}
		if len(note) == 0 {
			note = []string{"-"}
		}
		table = append(table, []string{m.ID, strings.Join(note, ", ")})
		lines = append(lines, spec.ID()+"\t"+m.ID+"\t"+list.Source+"\t"+strings.Join(note, ", "))
	}
	if !c.JSON && !c.Plain {
		kind := map[string]string{modelsLive: "live from the CLI", modelsStatic: "static list maintained in sb; may be incomplete", modelsConfig: "from your config"}[list.Source]
		lines = append([]string{spec.ID() + " models (" + kind + ")"}, alignedTable(table)...)
	}
	if e := a.emit(c, list, lines); e != 0 {
		return e
	}
	if list.Error != nil {
		return a.fail(1, *list.Error)
	}
	return 0
}
