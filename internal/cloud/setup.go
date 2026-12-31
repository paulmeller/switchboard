package cloud

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// HookScript is the reply hook installed into a repository.
//
//go:embed hook.sh
var HookScript []byte

// Paths the setup installs, relative to the repository root.
const (
	HookPath     = ".claude/hooks/sb-cloud-reply.sh"
	SettingsPath = ".claude/settings.json"
)

const (
	hookName    = "sb-cloud-reply.sh"
	hookCommand = `bash "$CLAUDE_PROJECT_DIR/` + HookPath + `"`
)

var hookEvents = []string{"UserPromptSubmit", "SessionStart", "Stop"}

// MergeSettings adds the reply hook to Claude settings, keeping everything else.
// Settings that already run it are returned unchanged.
func MergeSettings(old []byte) ([]byte, error) {
	bad := errors.New(SettingsPath + " is not a JSON object with a hooks object of lists; fix it first")
	doc := map[string]any{}
	if len(bytes.TrimSpace(old)) > 0 {
		d := json.NewDecoder(bytes.NewReader(old))
		d.UseNumber()
		if d.Decode(&doc) != nil || doc == nil {
			return nil, bad
		}
		if _, err := d.Token(); err != io.EOF {
			return nil, bad
		}
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		if doc["hooks"] != nil {
			return nil, bad
		}
		hooks = map[string]any{}
	}
	changed := false
	for _, event := range hookEvents {
		list, ok := hooks[event].([]any)
		if !ok && hooks[event] != nil {
			return nil, bad
		}
		if runsHook(list) {
			continue
		}
		hooks[event] = append(list, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCommand, "timeout": 60}}})
		changed = true
	}
	if !changed {
		return old, nil
	}
	doc["hooks"] = hooks
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if e.Encode(doc) != nil {
		return nil, bad
	}
	return out.Bytes(), nil
}

func runsHook(list []any) bool {
	for _, entry := range list {
		group, _ := entry.(map[string]any)
		inner, _ := group["hooks"].([]any)
		for _, h := range inner {
			hook, _ := h.(map[string]any)
			if command, _ := hook["command"].(string); strings.Contains(command, hookName) {
				return true
			}
		}
	}
	return false
}

// Git runs git (or another tool) in Dir with bounded calls. Output of a failed
// command is never returned.
type Git struct {
	Dir string
	Env []string
}

// Run returns trimmed stdout of name run with args.
func (g Git) Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.WaitDelay = g.Dir, time.Second
	cmd.Env = append(append([]string{}, g.Env...), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "GIT_OPTIONAL_LOCKS=0")
	out := &capped{max: 1 << 20}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		step := name
		if len(args) > 0 {
			step += " " + args[0]
		}
		return "", errors.New(step + " failed")
	}
	return strings.TrimSpace(out.String()), nil
}

func (g Git) git(ctx context.Context, args ...string) (string, error) {
	return g.Run(ctx, "git", args...)
}

// Root returns the canonical root of the repository containing Dir.
func (g Git) Root(ctx context.Context) (string, error) {
	root, err := g.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", errors.New("--cwd must be inside a git repository")
	}
	return filepath.EvalSymlinks(root)
}

// Repo resolves owner/name from the flag and the origin remote, which must agree
// when both name a GitHub repository.
func (g Git) Repo(ctx context.Context, flag string) (string, error) {
	if flag != "" && !ValidRepo(flag) {
		return "", errors.New("--repo must be owner/name")
	}
	url, _ := g.git(ctx, "remote", "get-url", "origin")
	origin, ok := ParseRemote(url)
	switch {
	case flag == "" && !ok:
		return "", errors.New("cannot read a GitHub repository from the origin remote; pass --repo owner/name")
	case flag == "":
		return origin, nil
	case ok && !strings.EqualFold(flag, origin):
		return "", errors.New("--repo " + flag + " does not match the origin remote " + origin)
	}
	return flag, nil
}

// SetupPlan is a checked hook installation; planning changes nothing.
type SetupPlan struct {
	Root string
	// Branch receives the commit. Current is true when it is checked out.
	Branch  string
	Current bool
	// Base is the branch the pull request targets.
	Base string
	PR   bool
}

// PlanSetup validates the request against the repository at g.Dir.
func PlanSetup(ctx context.Context, g Git, branch string, pr bool) (SetupPlan, error) {
	root, err := g.Root(ctx)
	if err != nil {
		return SetupPlan{}, err
	}
	g.Dir = root
	p := SetupPlan{Root: root, Branch: branch, PR: pr}
	current, _ := g.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if p.Branch == "" && pr {
		p.Branch = "chore/sb-cloud-hooks"
	}
	if p.Branch == "" {
		p.Branch = current
	}
	if p.Branch == "" {
		return p, errors.New("HEAD is detached; pass --branch")
	}
	if _, err := g.git(ctx, "check-ref-format", "--branch", p.Branch); err != nil || strings.HasPrefix(p.Branch, "-") || p.Branch == "replies" {
		return p, errors.New("invalid --branch (replies is reserved for the hook)")
	}
	p.Current = p.Branch == current
	for _, rel := range []string{".claude", ".claude/hooks", HookPath, SettingsPath} {
		if info, err := os.Lstat(filepath.Join(root, rel)); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return p, errors.New(rel + " is a symlink; install the hook by hand")
		}
	}
	if !p.Current {
		return p, nil
	}
	old, err := readOptional(filepath.Join(root, SettingsPath))
	if err != nil {
		return p, err
	}
	if _, err := MergeSettings(old); err != nil {
		return p, err
	}
	// The commit must not sweep up edits the user has not committed. An
	// interrupted earlier setup leaves exactly the merge of HEAD, which is fine.
	for _, rel := range []string{SettingsPath, HookPath} {
		status, err := g.git(ctx, "status", "--porcelain", "--ignored", "--", rel)
		if err != nil {
			return p, err
		}
		if status == "" {
			continue
		}
		have, err := readOptional(filepath.Join(root, rel))
		if err != nil {
			return p, err
		}
		want := HookScript
		if rel == SettingsPath {
			head, _ := g.git(ctx, "show", "HEAD:"+rel)
			if want, err = MergeSettings([]byte(head)); err != nil {
				return p, err
			}
		}
		if !bytes.Equal(bytes.TrimSpace(have), bytes.TrimSpace(want)) {
			return p, errors.New(rel + " has uncommitted changes; commit or stash them first")
		}
	}
	return p, nil
}

func readOptional(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, errors.New("cannot read " + filepath.Base(path))
	}
	return b, nil
}

// Apply writes, commits and pushes the hook, and opens a pull request when asked.
// A branch that is not checked out is built in a temporary worktree, so the
// user's checkout is never switched. It returns the pull request URL.
func (p *SetupPlan) Apply(ctx context.Context, g Git, repo string) (string, error) {
	g.Dir = p.Root
	if p.PR {
		out, err := g.git(ctx, "ls-remote", "--symref", "origin", "HEAD")
		if err != nil {
			return "", err
		}
		fields := strings.Fields(out)
		if len(fields) < 2 || fields[0] != "ref:" {
			return "", errors.New("cannot read the default branch of origin")
		}
		p.Base = strings.TrimPrefix(fields[1], "refs/heads/")
		if p.Base == p.Branch {
			return "", errors.New("--pr needs a --branch other than the default branch")
		}
	}
	work := g
	if !p.Current {
		tmp, err := os.MkdirTemp("", "sb-cloud-setup-*")
		if err != nil {
			return "", errors.New("cannot create a temporary directory")
		}
		defer os.RemoveAll(tmp)
		work.Dir = filepath.Join(tmp, "tree")
		if err := p.addWorktree(ctx, g, work.Dir); err != nil {
			return "", err
		}
		defer func() { _, _ = g.git(context.Background(), "worktree", "remove", "--force", work.Dir) }()
	}
	if err := install(ctx, work); err != nil {
		return "", err
	}
	if _, err := work.git(ctx, "push", "origin", "HEAD:refs/heads/"+p.Branch); err != nil {
		return "", errors.New("git push to origin failed; the hook is committed, so re-run after fixing access")
	}
	if !p.PR {
		return "", nil
	}
	url, err := work.Run(ctx, "gh", "pr", "create", "--repo", repo, "--base", p.Base, "--head", p.Branch,
		"--title", "Add sb cloud reply hook", "--body", "Adds the Claude Code hook that reports cloud session replies on the `replies` branch (installed by `sb cloud setup`).")
	if err != nil {
		if url, err = work.Run(ctx, "gh", "pr", "view", p.Branch, "--repo", repo, "--json", "url", "--jq", ".url"); err != nil {
			return "", errors.New("gh pr create failed; the branch is pushed, so open the pull request by hand")
		}
	}
	lines := strings.Split(url, "\n")
	return lines[len(lines)-1], nil
}

func (p *SetupPlan) addWorktree(ctx context.Context, g Git, dir string) error {
	if _, err := g.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+p.Branch); err == nil {
		_, err = g.git(ctx, "worktree", "add", dir, p.Branch)
		if err != nil {
			return errors.New("cannot check out " + p.Branch + "; is it in use by another worktree?")
		}
		return nil
	}
	// A new local branch starts from the remote one, else the pull request base,
	// else HEAD.
	start := "HEAD"
	if _, err := g.git(ctx, "fetch", "origin", "refs/heads/"+p.Branch); err == nil {
		start = "FETCH_HEAD"
	} else if p.Base != "" {
		if _, err := g.git(ctx, "fetch", "origin", "refs/heads/"+p.Base); err != nil {
			return err
		}
		start = "FETCH_HEAD"
	}
	_, err := g.git(ctx, "worktree", "add", "-b", p.Branch, dir, start)
	return err
}

func install(ctx context.Context, g Git) error {
	for _, rel := range []string{".claude", ".claude/hooks", HookPath, SettingsPath} {
		if info, err := os.Lstat(filepath.Join(g.Dir, rel)); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New(rel + " is a symlink; install the hook by hand")
		}
	}
	settingsPath, hookPath := filepath.Join(g.Dir, SettingsPath), filepath.Join(g.Dir, HookPath)
	old, err := readOptional(settingsPath)
	if err != nil {
		return err
	}
	merged, err := MergeSettings(old)
	if err != nil {
		return err
	}
	if os.MkdirAll(filepath.Dir(hookPath), 0o755) != nil ||
		os.WriteFile(hookPath, HookScript, 0o755) != nil ||
		os.Chmod(hookPath, 0o755) != nil ||
		os.WriteFile(settingsPath, merged, 0o644) != nil {
		return errors.New("cannot write the hook files")
	}
	// -f: an ignored .claude directory would leave the cloud session without it.
	if _, err := g.git(ctx, "add", "-f", "--", HookPath, SettingsPath); err != nil {
		return err
	}
	staged, err := g.git(ctx, "diff", "--cached", "--name-only", "--", HookPath, SettingsPath)
	if err != nil || staged == "" {
		return err
	}
	// Committing by path leaves anything else the user staged alone.
	_, err = g.git(ctx, "commit", "-m", "Add sb cloud reply hook", "--", HookPath, SettingsPath)
	return err
}
