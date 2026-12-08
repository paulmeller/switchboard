package handoff

import (
	"context"
	"os/exec"
	"time"
)

// GitState is the bounded, read-only view of the working tree.
type GitState struct {
	Status   []byte
	DiffStat []byte
}

const (
	gitTimeout  = 3 * time.Second
	gitMaxBytes = 32 * 1024
)

// head keeps the first gitMaxBytes written to it.
type head struct{ b []byte }

func (h *head) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), gitMaxBytes-len(h.b))]...)
	return len(p), nil
}

// ReadGit reads the current directory's git state, or returns nil when it is not
// a work tree, git is missing, or git fails or times out. It takes no optional
// locks, so the index is not rewritten, and runs no fsmonitor, external diff or
// textconv program. git's diagnostics are discarded.
func ReadGit(ctx context.Context, env []string) *GitState {
	return ReadGitDir(ctx, env, "")
}

// ReadGitDir reads git state in the supplied working directory.
func ReadGitDir(ctx context.Context, env []string, dir string) *GitState {
	run := func(args ...string) ([]byte, bool) {
		ctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		c := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false"}, args...)...)
		c.Env = env
		c.Dir = dir
		c.WaitDelay = time.Second
		var out head
		c.Stdout = &out
		err := c.Run()
		return out.b, err == nil
	}
	status, ok := run("status", "--porcelain=v1")
	if !ok {
		return nil
	}
	stat, ok := run("diff", "--no-ext-diff", "--no-textconv", "--stat")
	if !ok {
		return nil
	}
	return &GitState{Status: status, DiffStat: stat}
}
