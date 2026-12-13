package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/usage"
)

func (a *App) usageCommand(c CLI, intervalSet bool) int {
	u := c.Usage
	var alert *float64
	if u.AlertAt != "" {
		v, ok := parsePercent(u.AlertAt)
		if !ok {
			return a.fail(2, "--alert-at must be a percentage above 0 and at most 100")
		}
		alert = &v
	}
	switch {
	case u.ByTag && (u.Watch || u.Count != 0 || intervalSet || alert != nil):
		return a.fail(2, "--by-tag cannot be combined with --watch or --alert-at")
	case !u.Watch && (intervalSet || u.Count != 0):
		return a.fail(2, "--interval and --count need --watch")
	case u.Watch && u.Interval < time.Second:
		return a.fail(2, "--interval must be at least 1s")
	case u.Count < 0:
		return a.fail(2, "--count must not be negative")
	case u.ByTag:
		return a.byTagReport(c)
	}
	conf, err := config.Load(a.configPath(c), "", "")
	if err != nil {
		return a.fail(2, err.Error())
	}
	ctx := context.Background()
	if u.Watch {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
	}
	alerted := map[string]bool{}
	for n := 1; ; n++ {
		report, lines, code, err := a.usageReport(ctx, c, conf)
		if ctx.Err() != nil {
			// Interrupted mid-read: let child processes be killed, print nothing.
			time.Sleep(200 * time.Millisecond)
			return 0
		}
		if err != nil {
			return a.fail(code, err.Error())
		}
		if u.Watch && !c.JSON && !c.Plain && n > 1 {
			lines = append([]string{""}, lines...)
		}
		if u.Watch && !c.JSON {
			lines = append(lines, "checked_at\t"+report.CheckedAt)
		}
		if e := a.emit(c, report, lines); e != 0 {
			return e
		}
		if alert != nil {
			a.alerts(report, *alert, alerted)
		}
		if !u.Watch || (u.Count > 0 && n >= u.Count) {
			return code
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(u.Interval):
		}
	}
}

// alerts warns once when a window reaches the threshold, and again only after it
// has dropped below. A failed or stale reading changes nothing.
func (a *App) alerts(report usage.Report, threshold float64, alerted map[string]bool) {
	for _, row := range report.Accounts {
		if row.Stale {
			continue
		}
		for _, w := range []struct {
			name  string
			used  *float64
			reset *string
		}{{"weekly", row.WeeklyUsedPct, row.WeeklyResetsAt}, {"5h", row.FiveHourUsedPct, row.FiveHourResetsAt}} {
			if w.used == nil {
				continue
			}
			key := row.Tool + "/" + row.Profile + " " + w.name
			over := *w.used >= threshold
			if over && !alerted[key] {
				reset := ""
				if w.reset != nil {
					if at, err := time.Parse(time.RFC3339, *w.reset); err == nil {
						reset = ", resets " + sydneyClock(at, time.Now())
					}
				}
				a.diagnostic(fmt.Sprintf("alert: %s %g%% used (threshold %g%%)%s", key, *w.used, threshold, reset))
			}
			alerted[key] = over
		}
	}
}
