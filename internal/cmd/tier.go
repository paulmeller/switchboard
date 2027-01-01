package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/decision"
	"switchboard/internal/picker"
	"switchboard/internal/provider"
	"switchboard/internal/state"
	"switchboard/internal/usage"
)

// skipNoTierModel marks an account whose configured models lack the tier's.
const skipNoTierModel = "the account's configured models do not include the tier's model"

// fablePool labels Claude's separate Fable week, in candidates and among the
// pools a job has already used.
const fablePool = "fable"

// tierJob is one job routed by tier. A nil *tierJob is today's untiered run.
type tierJob struct {
	requested string
	families  []string // tools the job may run on
	// named says the user chose the model; it is then kept and never downgraded.
	named bool
	model string // the user's model, when known
}

// tierPick is what a tier selection chose. used is empty for a named model.
type tierPick struct {
	account     provider.Account
	reason      string
	used, model string
	downgrades  []string
	candidates  []picker.Candidate
	// unknown reports that only unread usage kept some account out.
	unknown bool
}

// tierFlag validates --tier before anything happens.
func tierFlag(c CLI, command string) string {
	switch {
	case c.Tier == "":
		return ""
	case !slices.Contains([]string{"claude", "codex", "agy", "grok", "run", "exec", "headless"}, command):
		return "--tier applies only to sb claude|codex|agy|run|exec|headless"
	case !slices.Contains(config.TierNames, c.Tier):
		return "--tier must be top, critical, normal or chore"
	}
	return ""
}

// tierJob decides whether the run is routed by tier: --tier, else the
// tier_routing default. argv is the user's own tool arguments (nil for a task).
// A non-empty message refuses a --tier that cannot apply.
func (a *App) tierJob(c CLI, conf config.Config, families, argv []string) (*tierJob, string) {
	if c.Tier == "" && !conf.TierRouting {
		return nil, ""
	}
	job := &tierJob{requested: c.Tier, families: families}
	if c.Tier == "" {
		job.requested = config.DefaultTier
	}
	msg := ""
	if len(families) == 1 {
		tool := families[0]
		switch {
		case !slices.Contains(config.TierTools, tool):
			msg = "--tier: " + tool + " is not in any tier"
		case len(argv) > 0 && slices.Contains(managementCommands[tool], argv[0]):
			msg = "--tier: " + tool + " " + argv[0] + " does not run a model"
		}
		job.named, job.model = namedModel(tool, argv)
	}
	switch {
	case msg == "" && !informational(argv):
		return job, ""
	case c.Tier == "":
		return nil, "" // the config default leaves these launches alone
	}
	return nil, msg
}

// managementCommands are subcommands that run no job, from each CLI's --help.
var managementCommands = map[string][]string{
	"claude": strings.Fields("accept-program agents attach auth auto-mode doctor gateway import install logs mcp plugin plugins purge respawn rm setup-token stop kill ultrareview update upgrade"),
	"codex":  strings.Fields("a agents app-server apply archive cloud completion debug delete doctor exec-server features help login logout mcp mcp-server migrate-nfs-db migrate-rollouts plugin queue remote-control sandbox unarchive update"),
	"agy":    strings.Fields("acp agent agents agentview changelog conversations help install login logout mcp mic-serve models plugin plugins remote-control server update usage"),
}

// namedModel reports whether argv chooses the model itself, directly or through
// a Codex provider or profile, whose model sb does not know.
func namedModel(tool string, argv []string) (bool, string) {
	if model := requestedModel(tool, argv); model != "" {
		return true, model
	}
	if tool != "codex" {
		return false, ""
	}
	for i, v := range argv {
		if v == "--" {
			break
		}
		name, value, _ := strings.Cut(v, "=")
		switch name {
		case "--oss", "--local-provider", "--profile", "-p":
			return true, ""
		case "-c", "--config":
			if value == "" && i+1 < len(argv) {
				value = argv[i+1]
			}
			if strings.HasPrefix(value, "model_provider=") {
				return true, ""
			}
		}
	}
	return false, ""
}

// withTierModel adds the tier's model to a job's argv, spelled so that it also
// replaces a model in the account's default_args.
func withTierModel(spec provider.Spec, args []string, model string) []string {
	flag := []string{"--model", model}
	at := 0
	if spec.Tool == "codex" {
		long := slices.ContainsFunc(spec.DefaultArgs, func(v string) bool { return v == "--model" || strings.HasPrefix(v, "--model=") })
		if !long {
			flag[0] = "-m"
		}
		if len(args) > 0 {
			switch args[0] {
			case "exec", "e", "resume", "fork":
				at = 1
			case "review": // has no model flag of its own
				at, flag = 1, []string{"-c", "model=" + model}
			}
		}
	}
	return slices.Insert(slices.Clone(args), at, flag...)
}

// steps lists the tiers to try, highest first, and the model of tool in one.
func (j *tierJob) steps() []string {
	if j.named {
		return []string{""}
	}
	return config.TiersFrom(j.requested)
}

func (j *tierJob) modelFor(conf config.Config, tier, tool string) string {
	if j.named {
		return j.model
	}
	return conf.TierModel(tier, tool)
}

// from is the job continued after a handoff: never above the tier it reached.
func (j *tierJob) from(d decision.Decision) *tierJob {
	next := *j
	if d.TierUsed != "" {
		next.requested = d.TierUsed
	}
	return &next
}

// tierCap gives an unpinned tiered run its default --stop-at.
func tierCap(conf config.Config) config.Config {
	if conf.StopAt == nil {
		limit := conf.TierStopAtPct
		conf.StopAt = &limit
	}
	return conf
}

// pickTier returns the best account of the highest tier, from the requested one
// down, that has one. Every family of a tier is ranked together. used holds the
// account IDs (and ID+fablePool) this job has already run on. An invalid account
// means no tier has room.
func (a *App) pickTier(ctx context.Context, c CLI, conf config.Config, job *tierJob, statuses []provider.Status, s state.State, statePath string, used map[string]bool, now time.Time) tierPick {
	conf = tierCap(conf)
	rows := []usage.Row{}
	read := map[string]bool{}
	out := tierPick{}
	steps := job.steps()
	for i, tier := range steps {
		families := []string{}
		models := map[string]string{}
		for _, tool := range job.families {
			if model := job.modelFor(conf, tier, tool); model != "" || job.named {
				families, models[tool] = append(families, tool), model
			}
		}
		// Read a family only when a tier gets as far as it; Antigravity is slow.
		needed := []provider.Status{}
		for _, st := range statuses {
			if slices.Contains(families, st.Tool) && !read[st.Tool] && conf.Registry.Auto(st.Account) {
				needed = append(needed, st)
			}
		}
		for _, tool := range families {
			read[tool] = true
		}
		rows = append(rows, a.selectionUsage(ctx, c, conf, needed, s, statePath, now)...)

		fable := usage.FableModel("claude", models["claude"])
		judged := slices.Clone(rows)
		for i := range judged {
			if fable && judged[i].Tool == "claude" {
				judged[i] = judged[i].FablePool()
			}
		}
		eligible, lacking := []provider.Status{}, map[string]provider.Status{}
		for _, st := range statuses {
			spec := conf.Registry.Spec(st.Account)
			switch {
			case used[st.ID()] || (fable && used[st.ID()+fablePool]):
			case !job.named && models[st.Tool] != "" && len(spec.Models) > 0 && !slices.Contains(spec.Models, models[st.Tool]):
				lacking[st.ID()] = st
			default:
				eligible = append(eligible, st)
			}
		}
		pick, reason, candidates := picker.PickAcross(conf.Registry, families, eligible, s, judged, conf.Cap(), conf.HarvestMinHeadroomPct, conf.HarvestWindowHours, now, conf.Handoff.CodexAccountHop)
		for i := range candidates {
			v := &candidates[i]
			if st, ok := lacking[v.Account]; ok {
				skip := skipNoTierModel
				v.Login, v.Skipped = st.LoginOK, &skip
			}
			if fable && strings.HasPrefix(v.Account, "claude/") {
				v.Pool = fablePool
			}
		}
		out.candidates = candidates
		if pick.Valid() {
			out.account, out.reason, out.used, out.model = pick, reason, tier, models[pick.Tool]
			for _, note := range excludedByStopAt(conf, candidates, families) {
				a.diagnostic(fmt.Sprintf("tier routing, %g%% cut: skipping %s", *conf.StopAt, note))
			}
			return out
		}
		out.unknown = out.unknown || refusedUnknown(conf, candidates, families)
		why := fmt.Sprintf("no eligible account under %g%%", *conf.StopAt)
		if excluded := excludedByStopAt(conf, candidates, families); len(excluded) > 0 {
			why += " (" + strings.Join(excluded, ", ") + ")"
		}
		if len(families) == 0 {
			why = "no model for " + strings.Join(job.families, ", ")
		}
		if i+1 < len(steps) {
			a.downgrade(&out, tier, why, steps[i+1])
		} else if tier != "" {
			out.reason = "tier " + tier + ": " + why
		} else {
			out.reason = why
		}
	}
	return out
}

// downgrade records and prints one step down.
func (a *App) downgrade(t *tierPick, from, why, to string) {
	note := fmt.Sprintf("tier %s: %s; downgraded to %s", from, why, to)
	t.downgrades = append(t.downgrades, note)
	a.diagnostic(note)
}

// pinTier keeps the pinned account and chooses its model. Usage matters only
// under --stop-at, which may move the run to a lower tier (Claude's Fable and
// normal weeks differ) but never to another account.
func (a *App) pinTier(c CLI, conf config.Config, job *tierJob, pick provider.Account) tierPick {
	out := tierPick{account: pick, reason: "pinned account; usage selection bypassed"}
	var row usage.Row
	if conf.StopAt != nil {
		row = a.pinnedUsage(c, conf, pick)
	}
	steps := job.steps()
	why := ""
	for i, tier := range steps {
		model := job.modelFor(conf, tier, pick.Tool)
		if model == "" && !job.named {
			why = "no model for " + pick.Tool
		} else {
			judged := row
			if usage.FableModel(pick.Tool, model) {
				judged = row.FablePool()
			}
			msg, unknown := stopAtRefusal(conf, pick, judged)
			if msg == "" {
				out.used, out.model = tier, model
				return out
			}
			why, out.unknown = msg, out.unknown || unknown
		}
		if i+1 < len(steps) {
			a.downgrade(&out, tier, why, steps[i+1])
		} else if tier != "" {
			why = "tier " + tier + ": " + why
		}
	}
	return tierPick{reason: why, downgrades: out.downgrades, unknown: out.unknown}
}

// selectTier picks the account and model of a tiered family launch or task. On
// failure code is the exit status and the pick's reason explains it.
func (a *App) selectTier(c CLI, conf config.Config, job *tierJob, pin string) (t tierPick, code int) {
	if pin != "" {
		account, _ := conf.Registry.Parse(pin)
		if t = a.pinTier(c, conf, job, account); !t.account.Valid() {
			return t, 3
		}
		return t, 0
	}
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(statePath)
	if err != nil {
		return tierPick{reason: err.Error()}, 2
	}
	ctx, now := context.Background(), time.Now()
	reg := provider.Registry{}
	for _, spec := range conf.Registry {
		if slices.Contains(job.families, spec.Tool) {
			reg = append(reg, spec)
		}
	}
	statuses := a.statuses(ctx, reg)
	if t = a.pickTier(ctx, c, conf, job, statuses, s, statePath, nil, now); !t.account.Valid() {
		t.reason = "no eligible signed-in account; check sb status and local cooldowns (" + t.reason + ")"
		if slices.Contains(job.families, "codex") {
			t.reason += codexNote(tierCap(conf), statuses, s, now, t.candidates)
		}
		return t, 3
	}
	return t, 0
}

// nextTier is nextAccount for a tiered job.
func (a *App) nextTier(ctx context.Context, c CLI, conf config.Config, job *tierJob, used map[string]bool) (tierPick, error) {
	statePath := state.Path(a.Home, a.value("XDG_STATE_HOME"))
	s, err := state.Load(statePath)
	if err != nil {
		return tierPick{}, err
	}
	probe := a.Probe
	if probe == nil {
		probe = provider.Live{Home: a.Home, Env: a.Env}
	}
	now := time.Now()
	statuses := []provider.Status{}
	for _, spec := range conf.Registry {
		if slices.Contains(job.families, spec.Tool) && !used[spec.ID()] && conf.Registry.Auto(spec.Account) && s.Eligible(spec.Account, now) {
			statuses = append(statuses, probe.Status(ctx, spec))
		}
	}
	return a.pickTier(ctx, c, conf, job, statuses, s, statePath, used, now), nil
}

// markUsed records what a finished run rules out for the rest of the job. A
// Fable limit leaves the account's other Claude models available.
func markUsed(used map[string]bool, id string, run runResult) {
	if run.limit != nil && run.limit.fable {
		id += fablePool
	}
	used[id] = true
}

// record adds the tier choice to a decision; launches take their model from it.
func (t tierPick) record(d *decision.Decision, job *tierJob) {
	if job != nil {
		d.Tier, d.TierUsed, d.Model = job.requested, t.used, t.model
	}
}

// describe adds the tier choice to a dry run's JSON and plain output.
func (t tierPick) describe(result map[string]any, job *tierJob) string {
	if job == nil {
		return ""
	}
	optional := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	downgrades := t.downgrades
	if downgrades == nil {
		downgrades = []string{}
	}
	result["tier"], result["tier_used"], result["model"], result["downgrades"] = job.requested, optional(t.used), optional(t.model), downgrades
	return "\t" + t.text(job)
}

// text is the tier choice as tab-separated labels; null means the user named the
// model (tier_used) or sb does not know it (model).
func (t tierPick) text(job *tierJob) string {
	label := func(s string) string {
		if s == "" {
			return "null"
		}
		return s
	}
	return "tier=" + job.requested + "\ttier_used=" + label(t.used) + "\tmodel=" + label(t.model)
}

// using is the suffix of the stderr line that names the chosen account.
func (t tierPick) using(job *tierJob) string {
	if job == nil {
		return ""
	}
	return " (" + strings.ReplaceAll(t.text(job), "\t", " ") + ")"
}

func tierContract(table map[string]map[string]string) map[string]any {
	return map[string]any{
		"enable":      "--tier top|critical|normal|chore on sb claude|codex|agy|run|exec|headless, or config tier_routing = true (then the default tier is normal); otherwise launches are unchanged",
		"top":         "only with an explicit --tier top; never a default and never reached from a lower tier",
		"models":      table,
		"override":    "[tiers.<tier>] claude|codex|agy = model id; an empty string removes the tool from the tier",
		"selection":   "task runs rank the accounts of every tool in the tier together (rules, default and classifier are not used); pins keep their account",
		"stop_at":     "unpinned tiered runs skip accounts at or over tier_stop_at_pct (80) or with unknown usage, as under --stop-at; an explicit --stop-at wins",
		"downgrade":   "top, critical, normal, chore: one tier down when no account is eligible, each on stderr; chore exhausted exits 3",
		"fable":       "a Fable model is judged on Claude's Fable week and the shared five-hour window; other Claude models on the all-models week",
		"model":       "a model in the user's own arguments is kept; tier_used is then null and nothing is downgraded",
		"dry_run":     map[string]string{"tier": "requested tier", "tier_used": "tier|null", "model": "model id|null", "downgrades": "array of strings"},
		"not_covered": "council, critic, classify, pick, ACP harnesses and grok",
	}
}
