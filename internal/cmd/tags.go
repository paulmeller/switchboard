package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/provider"
	"switchboard/internal/usage"
)

var tagName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

const (
	tagFile = "tags.jsonl"
	// maxTagBytes rotates the log to one previous generation.
	maxTagBytes = 5 << 20
)

// tagReading is an account's windows at one end of a run.
type tagReading struct {
	Weekly      *float64 `json:"weekly_used_pct"`
	WeeklyReset *string  `json:"weekly_resets_at"`
	Five        *float64 `json:"five_hour_used_pct"`
	FiveReset   *string  `json:"five_hour_resets_at"`
}

// tagRun is one tagged launch. It holds no task text, argv or output.
type tagRun struct {
	Version    int         `json:"schema_version"`
	Tag        string      `json:"tag"`
	Account    string      `json:"account"`
	Start      string      `json:"start"`
	End        string      `json:"end"`
	DurationMS int64       `json:"duration_ms"`
	ExitCode   int         `json:"exit_code"`
	Before     *tagReading `json:"before"`
	After      *tagReading `json:"after"`
}

// currentUsage reads one account now, bypassing caches. It returns nil when no
// live reading is available.
func (a *App) currentUsage(conf config.Config, spec provider.Spec) *tagReading {
	source := a.UsageSource
	if source == nil {
		// A zero cache TTL neither reads nor writes the CLI-read caches.
		source = usage.Live(a.Home, a.Env, conf.Registry, usage.Options{})
	}
	for _, row := range usage.Rows(conf.Registry) {
		if row.Tool != spec.Tool || row.Profile != spec.Profile {
			continue
		}
		now := time.Now()
		report, code := usage.CollectRows(context.Background(), source, 5*time.Second, now, []usage.Row{row})
		got := report.Accounts[0]
		// An error note means a fallback snapshot, which is not this moment.
		if code != 0 || got.Error != nil || (got.WeeklyUsedPct == nil && got.FiveHourUsedPct == nil) {
			return nil
		}
		return &tagReading{got.WeeklyUsedPct, got.WeeklyResetsAt, got.FiveHourUsedPct, got.FiveHourResetsAt}
	}
	return nil
}

// startTag reads usage before a tagged run and returns the function that records
// it afterwards. Without --tag both do nothing.
func (a *App) startTag(c CLI, conf config.Config, spec provider.Spec, args []string) func(int) {
	if c.Tag == "" || informational(args) {
		return func(int) {}
	}
	before := a.currentUsage(conf, spec)
	start := time.Now()
	return func(code int) {
		end := time.Now()
		run := tagRun{
			Version: 1, Tag: c.Tag, Account: spec.ID(), Start: sydneyRFC3339(start), End: sydneyRFC3339(end),
			DurationMS: end.Sub(start).Milliseconds(), ExitCode: code, Before: before, After: a.currentUsage(conf, spec),
		}
		if appendTagRun(filepath.Join(a.stateDir(), tagFile), run) != nil {
			a.diagnostic("cannot record the --tag run")
		}
	}
}

func appendTagRun(path string, run tagRun) error {
	line, err := json.Marshal(run)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil && info.Size()+int64(len(line)) >= maxTagBytes {
		if err := os.Rename(path, path+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// readTagRuns reads both generations, skipping lines it does not understand.
func readTagRuns(path string) ([]tagRun, error) {
	out := []tagRun{}
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			var run tagRun
			if json.Unmarshal(scan.Bytes(), &run) == nil && run.Version == 1 && tagName.MatchString(run.Tag) {
				if _, ok := provider.ParseID(run.Account); ok {
					out = append(out, run)
				}
			}
		}
		err = scan.Err()
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// windowDelta is the usage consumed within one window, or false when either
// reading is missing or the window changed in between. Reset times may drift by
// seconds between reads.
func windowDelta(before, after *float64, beforeReset, afterReset *string) (float64, bool) {
	if before == nil || after == nil || *after < *before {
		return 0, false
	}
	if (beforeReset == nil) != (afterReset == nil) {
		return 0, false
	}
	if beforeReset != nil {
		x, e1 := time.Parse(time.RFC3339, *beforeReset)
		y, e2 := time.Parse(time.RFC3339, *afterReset)
		if e1 != nil || e2 != nil || y.Sub(x).Abs() > 10*time.Minute {
			return 0, false
		}
	}
	return *after - *before, true
}

// tagUsage totals runs. Deltas sum only measured runs and are null when none was.
type tagUsage struct {
	Runs             int      `json:"runs"`
	DurationMS       int64    `json:"duration_ms"`
	WeeklyDeltaPct   *float64 `json:"weekly_delta_pct"`
	WeeklyMeasured   int      `json:"weekly_measured_runs"`
	FiveHourDeltaPct *float64 `json:"five_hour_delta_pct"`
	FiveHourMeasured int      `json:"five_hour_measured_runs"`
}

type tagAccount struct {
	Account string `json:"account"`
	tagUsage
}

type tagSummary struct {
	Tag      string       `json:"tag"`
	Runs     int          `json:"runs"`
	LastEnd  string       `json:"last_end"`
	Accounts []tagAccount `json:"accounts"`
}

func (u *tagUsage) add(run tagRun) {
	u.Runs++
	u.DurationMS += run.DurationMS
	if run.Before == nil || run.After == nil {
		return
	}
	sum := func(total **float64, n *int, delta float64, ok bool) {
		if !ok {
			return
		}
		if *total == nil {
			*total = new(float64)
		}
		**total += delta
		*n++
	}
	d, ok := windowDelta(run.Before.Weekly, run.After.Weekly, run.Before.WeeklyReset, run.After.WeeklyReset)
	sum(&u.WeeklyDeltaPct, &u.WeeklyMeasured, d, ok)
	d, ok = windowDelta(run.Before.Five, run.After.Five, run.Before.FiveReset, run.After.FiveReset)
	sum(&u.FiveHourDeltaPct, &u.FiveHourMeasured, d, ok)
}

func summarizeTags(runs []tagRun) []tagSummary {
	byTag := map[string]*tagSummary{}
	for _, run := range runs {
		s := byTag[run.Tag]
		if s == nil {
			s = &tagSummary{Tag: run.Tag}
			byTag[run.Tag] = s
		}
		s.Runs++
		s.LastEnd = run.End
		i := slices.IndexFunc(s.Accounts, func(v tagAccount) bool { return v.Account == run.Account })
		if i < 0 {
			s.Accounts = append(s.Accounts, tagAccount{Account: run.Account})
			i = len(s.Accounts) - 1
		}
		s.Accounts[i].add(run)
	}
	out := []tagSummary{}
	for _, s := range byTag {
		sort.Slice(s.Accounts, func(i, j int) bool { return s.Accounts[i].Account < s.Accounts[j].Account })
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tag < out[j].Tag })
	return out
}

// byTagReport reads only local state: no provider, probe or classifier.
func (a *App) byTagReport(c CLI) int {
	runs, err := readTagRuns(filepath.Join(a.stateDir(), tagFile))
	if err != nil {
		return a.fail(1, "cannot read tag records")
	}
	summaries := summarizeTags(runs)
	delta := func(v *float64, measured, total int) string {
		if v == nil {
			return "null"
		}
		return fmt.Sprintf("+%g%% (%d/%d)", *v, measured, total)
	}
	lines := []string{}
	table := [][]string{{"Tag", "Account", "Runs", "Time", "Weekly used", "5h used"}}
	for _, s := range summaries {
		for _, v := range s.Accounts {
			weekly, five := delta(v.WeeklyDeltaPct, v.WeeklyMeasured, v.Runs), delta(v.FiveHourDeltaPct, v.FiveHourMeasured, v.Runs)
			took := (time.Duration(v.DurationMS) * time.Millisecond).Round(time.Second).String()
			table = append(table, []string{s.Tag, v.Account, fmt.Sprint(v.Runs), took, weekly, five})
			lines = append(lines, fmt.Sprintf("%s\t%s\truns=%d\tduration_ms=%d\tweekly_delta=%s\tfive_hour_delta=%s", s.Tag, v.Account, v.Runs, v.DurationMS, weekly, five))
		}
	}
	if !c.JSON && !c.Plain {
		lines = alignedTable(table)
		if len(summaries) == 0 {
			lines = []string{"No tagged runs recorded (use --tag on a launch)."}
		}
	}
	return a.emit(c, map[string]any{"schema_version": 1, "checked_at": sydneyRFC3339(time.Now()), "by_tag": summaries}, lines)
}
