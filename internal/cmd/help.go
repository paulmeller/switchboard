package cmd

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/alecthomas/kong"
)

const helpWidth = 80

// helpGroups orders the top-level command list. A command missing here is
// still listed, under "Other".
var helpGroups = []struct {
	title    string
	commands []string
}{
	{"Launch", []string{"claude", "codex", "agy", "grok", "run", "exec", "headless", "council", "critic"}},
	{"Accounts & usage", []string{"status", "usage", "models", "pick", "login", "cooldown", "doctor"}},
	{"Jobs & Rex", []string{"jobs", "rex run", "rex reap", "rex ls", "rex close", "rex fold"}},
	{"Routing", []string{"classify", "feedback", "tune"}},
	{"Integrations", []string{"acp", "mcp", "statusline"}},
	{"Reference", []string{"help", "schema"}},
}

// scopedFlags are root flags that only matter to some commands. Help for any
// other command leaves them out; root flags not listed here show everywhere.
var scopedFlags = map[string][]string{
	"dry-run": append([]string{
		"classify", "status", "usage", "models", "login", "cooldown", "mcp", "statusline",
		"rex run", "rex reap", "rex close", "rex fold",
	}, launchCommands...),
	"no-log":            append([]string{"classify", "acp", "mcp", "rex run"}, launchCommands...),
	"stop-at":           launchCommands,
	"tag":               launchCommands,
	"no-model-check":    append([]string{"mcp"}, launchCommands...),
	"account":           {"claude", "codex", "agy", "grok", "run", "exec", "headless", "classify", "feedback", "acp"},
	"client-request-id": {"exec", "rex run"},
	"machine":           {"exec", "rex run"},
}

// classifierCommands can send a task to the classifier or report its setup.
var classifierCommands = []string{"run", "exec", "classify", "acp", "doctor"}

type commandHelp struct {
	usage, detail string
	examples      []string
}

var rootExamples = []string{
	"sb claude personal              # interactive session on a named account",
	"sb codex personal -- --version  # pass arguments to the tool after --",
	"sb exec 'fix tests'             # run unattended and print the reply",
	"sb usage --json                 # quota used, for scripts",
	"sb --dry-run 'fix tests'        # show the choice without launching",
}

var commandHelps = map[string]commandHelp{
	"claude": launcherHelp("claude", "Claude Code", "personal"),
	"codex":  launcherHelp("codex", "Codex", "personal"),
	"agy":    launcherHelp("agy", "Antigravity", "personal"),
	"grok":   launcherHelp("grok", "Grok", "cli"),
	"run": {
		detail:   "The tool opens with your task as its first prompt and stays open for you. sb 'task' is short for sb run 'task'. For scripts, use sb exec.",
		examples: []string{"sb run 'fix tests'", "sb --dry-run 'fix tests'"},
	},
	"exec": {
		detail:   "Nothing stays open: the tool runs once without a terminal session, then exits. If the account hits a usage limit, the job can continue on another account. To work with the tool yourself, use sb run. If --stop-at refuses a run because usage is unknown, retrying with the same --client-request-id checks again; pass the same or a lower percent.",
		examples: []string{"sb exec 'fix tests'", "sb --account codex/work exec 'fix tests'"},
	},
	"headless": {
		detail:   "Takes the same flags for every tool. --prompt-file is required. With --dry-run, prints the command it would run.",
		examples: []string{"sb headless claude --prompt-file brief.md --cwd ~/code/app"},
	},
	"council": {
		examples: []string{"sb council --members claude,codex 'is this design sound?'"},
	},
	"critic": {
		examples: []string{"sb critic --lead claude --critic codex --prompt-file brief.md"},
	},
	"status":   {detail: "Results are cached briefly (status_cache_ttl in the config)."},
	"usage":    {detail: "Usage that cannot be read is shown as unknown (null in JSON), never guessed.", examples: []string{"sb usage --json", "sb usage --watch --interval 5m"}},
	"models":   {examples: []string{"sb models claude personal"}},
	"pick":     {detail: "Writes no state.", examples: []string{"sb pick claude --min-headroom 20"}},
	"login":    {examples: []string{"sb login codex/personal"}},
	"cooldown": {detail: "sb already does this by itself when a launch hits a limit.", examples: []string{"sb cooldown claude/work --duration 2h", "sb cooldown claude/work --clear"}},
	"jobs":     {detail: "Reads local records only.", examples: []string{"sb jobs --limit 10"}},
	"rex":      {detail: "Each repo has one Rex session, and each job is a named window in it. Set the server with SB_REX_SERVER or [rex] server in the config."},
	"rex run": {
		usage:    "sb rex run --repo=SLUG --job=NAME [flags] -- <command>",
		detail:   "Waits for the command and exits with its status, unless --detach is set.",
		examples: []string{"sb rex run --repo myrepo --job lint -- make lint"},
	},
	"rex reap":  {detail: "Windows of successful jobs close now. Windows of failed jobs stay open for review until --failed-ttl has passed. Sessions are never closed."},
	"rex close": {detail: "Never closes the session or its home window."},
	"rex fold":  {examples: []string{"sb rex fold --repo myrepo --from old-session --as build"}},
	"classify":  {detail: "If a classifier key is set, the task text is sent to that service. Otherwise local rules decide.", examples: []string{"sb classify 'fix tests'"}},
	"feedback":  {detail: "Needs --ok, --family or --account. Saved locally, even with --no-log.", examples: []string{"sb feedback last --ok", "sb --account codex/work feedback last"}},
	"tune":      {detail: "Also suggests a minimum classifier probability. Reads the local log only."},
	"mcp":       {examples: []string{"sb mcp", "sb mcp check"}},
	"help":      {examples: []string{"sb help", "sb help --agent"}},
	"schema":    {examples: []string{"sb schema --json"}},
}

func launcherHelp(tool, title, profile string) commandHelp {
	return commandHelp{
		usage: fmt.Sprintf("sb [flags] %s [<profile>] [-- <%s arguments>]", tool, tool),
		detail: fmt.Sprintf("Name a configured profile to use that account. sb flags go before %q; everything after it, apart from the profile, goes to %s unchanged. "+
			"Put -- first so that flags such as --help reach %s.", tool, title, title),
		examples: []string{
			fmt.Sprintf("sb %s", tool),
			fmt.Sprintf("sb %s %s", tool, profile),
			fmt.Sprintf("sb --dry-run %s", tool),
			fmt.Sprintf("sb %s %s -- --help  # %s's own help", tool, profile, title),
		},
	}
}

// wantsLauncherHelp names the launcher whose first argument asks for help.
func wantsLauncherHelp(c CLI) string {
	for family, args := range map[string][]string{"claude": c.Claude.Args, "codex": c.Codex.Args, "agy": c.Agy.Args, "grok": c.Grok.Args} {
		if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
			return family
		}
	}
	return ""
}

// printHelp is the Kong help printer. Names, flags and one-line descriptions
// come from the command structs; this file adds only order and examples.
func printHelp(_ kong.HelpOptions, ctx *kong.Context) error {
	var b strings.Builder
	if node := ctx.Selected(); node != nil {
		writeCommandHelp(&b, ctx.Model, node)
	} else {
		writeRootHelp(&b, ctx.Model)
	}
	_, err := io.WriteString(ctx.Stdout, b.String())
	return err
}

func writeRootHelp(b *strings.Builder, app *kong.Application) {
	fmt.Fprintf(b, "%s\n\nUsage:\n  sb <command> [flags]\n  sb [flags] '<task>'    same as sb run '<task>'\n", app.Help)
	help := map[string]string{}
	rest := []string{}
	for _, leaf := range app.Leaves(true) {
		help[leaf.Path()] = leaf.Help
		rest = append(rest, leaf.Path())
	}
	section := func(title string, names []string) {
		rows := [][2]string{}
		for _, name := range names {
			if text, ok := help[name]; ok {
				rows = append(rows, [2]string{name, text})
				rest = slices.DeleteFunc(rest, func(v string) bool { return v == name })
			}
		}
		// One width for every group keeps the descriptions aligned.
		writeRows(b, title, rows, 10)
	}
	for _, group := range helpGroups {
		section(group.title, group.commands)
	}
	section("Other", slices.Clone(rest))
	writeExamples(b, rootExamples)

	global, launch, advanced := [][2]string{}, [][2]string{}, [][2]string{}
	for _, flag := range app.Flags {
		_, scoped := scopedFlags[flag.Name]
		switch {
		case flag.Hidden:
		case isClassifierFlag(flag):
			advanced = append(advanced, flagRow(flag))
		case scoped && flag.Name != "dry-run" && flag.Name != "no-log":
			launch = append(launch, flagRow(flag))
		default:
			global = append(global, flagRow(flag))
		}
	}
	writeRows(b, "Flags", global, 0)
	writeRows(b, "Launch flags", launch, 0)
	writeRows(b, "Advanced flags", advanced, 0)
	b.WriteString("\nRun \"sb <command> --help\" for more about a command.\n")
}

func writeCommandHelp(b *strings.Builder, app *kong.Application, node *kong.Node) {
	path := node.Path()
	extra := commandHelps[path]
	usage := extra.usage
	if usage == "" {
		usage = "sb " + node.Summary()
	}
	fmt.Fprintf(b, "%s\n\nUsage:\n  %s\n", node.Help, usage)
	if extra.detail != "" {
		b.WriteString("\n" + strings.Join(wrap(extra.detail, helpWidth), "\n") + "\n")
	}
	commands := [][2]string{}
	for _, child := range node.Children {
		if !child.Hidden {
			commands = append(commands, [2]string{child.Path(), child.Help})
		}
	}
	writeRows(b, "Commands", commands, 0)
	arguments := [][2]string{}
	if extra.usage == "" {
		for _, arg := range node.Positional {
			arguments = append(arguments, [2]string{arg.Summary(), arg.Help})
		}
	}
	writeRows(b, "Arguments", arguments, 0)
	writeExamples(b, extra.examples)

	own, global, advanced := [][2]string{}, [][2]string{}, [][2]string{}
	for _, flag := range node.Flags {
		if !flag.Hidden {
			own = append(own, flagRow(flag))
		}
	}
	for _, flag := range app.Flags {
		commands, scoped := scopedFlags[flag.Name]
		switch {
		case flag.Hidden:
		case isClassifierFlag(flag):
			if slices.Contains(classifierCommands, path) {
				advanced = append(advanced, flagRow(flag))
			}
		case !scoped:
			global = append(global, flagRow(flag))
		case slices.Contains(commands, path):
			row := flagRow(flag)
			// Only routed tasks read $SB_ACCOUNT; elsewhere do not advertise it.
			if flag.Name == "account" && !slices.Contains(classifierCommands, path) {
				row[1] = flag.Help
			}
			own = append(own, row)
		}
	}
	writeRows(b, "Flags", own, 0)
	writeRows(b, "Global flags", global, 0)
	writeRows(b, "Advanced flags", advanced, 0)
}

func isClassifierFlag(flag *kong.Flag) bool { return strings.HasPrefix(flag.Name, "classifier-") }

func flagRow(flag *kong.Flag) [2]string {
	name := flag.String()
	if flag.Short == 0 {
		name = "    " + name
	}
	return [2]string{name, kong.DefaultHelpValueFormatter(flag.Value)}
}

func writeExamples(b *strings.Builder, examples []string) {
	if len(examples) > 0 {
		b.WriteString("\nExamples:\n  " + strings.Join(examples, "\n  ") + "\n")
	}
}

// writeRows prints a titled two-column list, or nothing when it is empty.
func writeRows(b *strings.Builder, title string, rows [][2]string, width int) {
	if len(rows) == 0 {
		return
	}
	for _, row := range rows {
		width = max(width, len(row[0]))
	}
	fmt.Fprintf(b, "\n%s:\n", title)
	for _, row := range rows {
		for i, line := range wrap(row[1], helpWidth-width-4) {
			left := row[0]
			if i > 0 {
				left = ""
			}
			fmt.Fprintf(b, "  %-*s  %s\n", width, left, line)
		}
	}
}

func wrap(text string, width int) []string {
	lines := []string{""}
	for _, word := range strings.Fields(text) {
		last := len(lines) - 1
		switch {
		case lines[last] == "":
			lines[last] = word
		case len(lines[last])+1+len(word) <= width:
			lines[last] += " " + word
		default:
			lines = append(lines, word)
		}
	}
	return lines
}
