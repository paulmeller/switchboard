package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHandoffConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	load := func(text string) (Config, error) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path, "", "")
	}
	c, err := load("")
	if err != nil || c.Handoff != (Handoff{Enabled: true, MaxHandoffs: 2, CodexAccountHop: true, BriefingMaxBytes: 8192}) {
		t.Fatal(c.Handoff, err)
	}
	c, err = load("[handoff]\nmax_handoffs = 0\ncodex_account_hop = false")
	if err != nil || c.Handoff != (Handoff{Enabled: true, BriefingMaxBytes: 8192}) {
		t.Fatal(c.Handoff, err)
	}
	for _, bad := range []string{
		"[handoff]\nunknown = 1",
		"[handoff]\nmax_handoffs = -1",
		"[handoff]\nbriefing_max_bytes = 0",
		"[handoff]\nbriefing_max_bytes = 1000000",
		"[handoff]\nenabled = 'yes'",
	} {
		if _, err := load(bad); err == nil {
			t.Error("accepted: " + bad)
		}
	}
	if _, err := Load(filepath.Join("..", "..", "config.example.toml"), "", ""); err != nil {
		t.Fatal(err)
	}
}
