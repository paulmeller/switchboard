package provider

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LookTool resolves the genuine executable for tool: PATH first, then, for grok
// only, its installer directory: $GROK_HOME/bin (GROK_HOME is the grok folder
// itself), then .grok/bin under HOME, both from env (the account's mapped
// environment), then .grok/bin under home (the user's home). An isolated account
// usually shares the user's install, so home is always checked last. Relative
// directories are ignored so nothing is run from the working directory.
func LookTool(tool, home string, env []string) (string, error) {
	path, err := exec.LookPath(tool)
	if err == nil || tool != "grok" {
		return path, err
	}
	values := map[string]string{}
	for _, v := range env {
		if k, x, ok := strings.Cut(v, "="); ok {
			values[k] = x
		}
	}
	for _, c := range []struct{ root, bin string }{
		{values["GROK_HOME"], "bin"},
		{values["HOME"], filepath.Join(".grok", "bin")},
		{home, filepath.Join(".grok", "bin")},
	} {
		if !filepath.IsAbs(c.root) {
			continue
		}
		for _, name := range []string{"grok", "grok.exe"} {
			path := filepath.Join(c.root, c.bin, name)
			if info, e := os.Stat(path); e == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return path, nil
			}
		}
	}
	return "", &exec.Error{Name: tool, Err: exec.ErrNotFound}
}

// MissingTool is the fixed message for a tool LookTool cannot resolve.
func MissingTool(tool string) string {
	if tool == "grok" {
		return "tool missing on PATH or in ~/.grok/bin; install the genuine CLI"
	}
	return "tool missing on PATH; install the genuine CLI"
}
