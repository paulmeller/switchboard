package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHeadlessAgyDefaultMode(t *testing.T) {
	for _, mode := range []string{"'--mode','accept-edits'", "'--mode=accept-edits'"} {
		r, work, prompt := headlessRig(t, "[[tool_accounts]]\nid='agy/personal'\nlabel='p'\ndefault_args=["+mode+"]")
		args := []string{"headless", "agy", "personal", "--cwd", work, "--prompt-file", prompt}
		if r.run(args...) != 0 {
			t.Fatal(r.diag.String())
		}
		if got := recorded(t, r, "0", "argv"); got != "--disable-slash-commands\n--mode\nplan\n--print\ndo the secret thing" {
			t.Fatalf("default %s: argv %q", mode, got)
		}
	}
}

func TestHeadlessAgyDryRunMode(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	for _, yes := range []bool{false, true} {
		args := []string{"--dry-run", "headless", "agy", "personal", "--cwd", work, "--prompt-file", prompt}
		if yes {
			args = append(args, "--yes")
		}
		if r.run(args...) != 0 {
			t.Fatal(r.diag.String())
		}
		plain := r.out.String()
		if strings.Contains(plain, "--mode plan") == yes || strings.Contains(plain, "--dangerously-skip-permissions") != yes {
			t.Fatalf("yes=%v: %s", yes, plain)
		}
		if r.run(append([]string{"--json"}, args...)...) != 0 {
			t.Fatal(r.diag.String())
		}
		var got struct {
			Command  []string `json:"command"`
			Bypassed bool     `json:"approvals_bypassed"`
		}
		if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(got.Command, "plan") == yes || got.Bypassed != yes {
			t.Fatalf("yes=%v: %+v", yes, got)
		}
	}
}

func TestHeadlessCodexOutsideGitRepo(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	outside := filepath.Join(work, "outside")
	if err := os.Symlink("/", outside); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{}, {"--dry-run"}} {
		code := r.run(append(args, "headless", "codex", "work", "--cwd", outside, "--prompt-file", prompt)...)
		diag := r.diag.String()
		if code != 2 || !strings.Contains(diag, "codex needs a git repository") || !strings.Contains(diag, "--yes") || !strings.Contains(diag, "inside a git repository") {
			t.Fatal(args, code, diag)
		}
		if r.out.Len() != 0 {
			t.Fatal(r.out.String())
		}
	}
	if entries, err := os.ReadDir(r.app.value("FAKE_RECORD")); err != nil || len(entries) != 0 {
		t.Fatal("codex launched")
	}
	for name, args := range map[string][]string{
		"yes":          {"headless", "codex", "work", "--cwd", outside, "--yes"},
		"other family": {"--dry-run", "headless", "claude", "work", "--cwd", outside},
	} {
		if code := r.run(append(args, "--prompt-file", prompt)...); code != 0 {
			t.Fatal(name, code, r.diag.String())
		}
	}
}

func TestHeadlessCodexInsideGitRepo(t *testing.T) {
	r, work, prompt := headlessRig(t, "")
	worktree := t.TempDir()
	sub := filepath.Join(work, "a", "b")
	if os.MkdirAll(sub, 0o700) != nil || os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: elsewhere\n"), 0o600) != nil {
		t.Fatal("setup")
	}
	for _, dir := range []string{work, sub, worktree} {
		if code := r.run("--dry-run", "headless", "codex", "work", "--cwd", dir, "--prompt-file", prompt); code != 0 {
			t.Fatal(dir, code, r.diag.String())
		}
	}
}

func TestHeadlessCodexDefaultArgsSkipGitCheck(t *testing.T) {
	r, _, prompt := headlessRig(t, "[[tool_accounts]]\nid='codex/work'\ndefault_args=['--skip-git-repo-check']")
	if code := r.run("headless", "codex", "work", "--cwd", "/", "--prompt-file", prompt); code != 0 {
		t.Fatal(code, r.diag.String())
	}
}

func TestHeadlessCodexChecksGitOnFailover(t *testing.T) {
	config := hopOn + "[[tool_accounts]]\nid='codex/work'\ndefault_args=['--skip-git-repo-check']\n[[tool_accounts]]\nid='codex/personal'"
	r, _, prompt := headlessRig(t, config, "FAKE_LIMIT=ERROR: Your workspace is out of credits. Add credits to continue.")
	if code := r.run("headless", "codex", "--cwd", "/", "--prompt-file", prompt); code != 2 || !strings.Contains(r.diag.String(), "codex needs a git repository") {
		t.Fatal(code, r.diag.String())
	}
	if entries, err := os.ReadDir(r.app.value("FAKE_RECORD")); err != nil || len(entries) != 1 {
		t.Fatal("expected only the first account to launch")
	}
}
