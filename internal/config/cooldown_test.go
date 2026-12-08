package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCooldownConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	c, err := Load(path, "", "")
	if err != nil || !c.Cooldown.Auto || c.Cooldown.Default != "1h" {
		t.Fatal("defaults", err)
	}
	for body, ok := range map[string]bool{
		"[cooldown]\nauto = false":     true,
		"[cooldown]\ndefault = '720h'": true,
		"[cooldown]\ndefault = '721h'": false,
		"[cooldown]\ndefault = '0s'":   false,
		"[cooldown]\ndefault = '-1h'":  false,
		"[cooldown]\ndefault = 'soon'": false,
		"[cooldown]\nunknown = true":   false,
		"[cooldown]\nauto = 'yes'":     false,
	} {
		if os.WriteFile(path, []byte(body), 0o600) != nil {
			t.Fatal("write")
		}
		c, err := Load(path, "", "")
		if (err == nil) != ok {
			t.Fatal(body, err)
		}
		if body == "[cooldown]\nauto = false" && (c.Cooldown.Auto || c.Cooldown.Default != "1h") {
			t.Fatal("partial table lost defaults")
		}
	}
}
