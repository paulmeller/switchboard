package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func loadHarness(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, "", "")
}

func TestACPHarnesses(t *testing.T) {
	c, err := loadHarness(t, "[[acp_harnesses]]\nname='pi'\ncommand=['pi-acp']\n[[acp_harnesses]]\nname='other_1'\ncommand=['~/bin/agent','--acp']\ntimeout='2h'")
	if err != nil {
		t.Fatal(err)
	}
	pi, ok := c.Harness("pi")
	other, _ := c.Harness("other_1")
	if !ok || pi.RunTimeout() != 30*time.Minute || other.RunTimeout() != 2*time.Hour {
		t.Fatal(c.ACPHarnesses)
	}
	if _, ok := c.Harness("none"); ok {
		t.Fatal("unknown harness")
	}
	entry := func(name, rest string) string { return "[[acp_harnesses]]\nname='" + name + "'\n" + rest }
	bad := map[string]string{
		"empty array":   entry("pi", "command=[]"),
		"no command":    entry("pi", ""),
		"empty program": entry("pi", "command=[' ']"),
		"shell string":  entry("pi", "command='pi-acp --flag'"),
		"relative path": entry("pi", "command=['./agent']"),
		"nested path":   entry("pi", "command=['bin/agent']"),
		"NUL":           entry("pi", `command=["a","b\u0000"]`),
		"long arg":      entry("pi", "command=['a','"+strings.Repeat("x", 4097)+"']"),
		"many args":     entry("pi", "command=["+strings.Repeat("'a',", 65)+"]"),
		"unknown key":   entry("pi", "command=['a']\napi_key='x'"),
		"env key":       entry("pi", "command=['a']\nenv={A='b'}"),
		"bad timeout":   entry("pi", "command=['a']\ntimeout='0s'"),
		"huge timeout":  entry("pi", "command=['a']\ntimeout='25h'"),
		"no name":       "[[acp_harnesses]]\ncommand=['a']",
		"upper case":    entry("Pi", "command=['a']"),
		"slash":         entry("pi/work", "command=['a']"),
		"duplicate":     entry("pi", "command=['a']\n") + entry("pi", "command=['b']"),
		"table typo":    "[[acp_harness]]\nname='pi'\ncommand=['a']",
		"as default":    "default='pi'\n" + entry("pi", "command=['a']"),
		"as rule":       entry("pi", "command=['a']\n") + "[[rules]]\ncontains='x'\naccount='pi'",
		"as pin":        "pin='pi'\n" + entry("pi", "command=['a']"),
	}
	for _, name := range reservedHarnessNames {
		bad["reserved "+name] = entry(name, "command=['a']")
	}
	for label, body := range bad {
		if _, err := loadHarness(t, body); err == nil {
			t.Error("accepted " + label)
		}
	}
}

// The commented example in config.example.toml must load once uncommented.
func TestACPHarnessExample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(raw), "# [[acp_harnesses]]\n")
	block, _, _ := strings.Cut(rest, "\n\n")
	if !found {
		t.Fatal("no example")
	}
	body := "[[acp_harnesses]]\n"
	for _, line := range strings.Split(block, "\n") {
		body += strings.TrimPrefix(line, "# ") + "\n"
	}
	c, err := loadHarness(t, body)
	if h, ok := c.Harness("pi"); err != nil || !ok || h.Command[0] != "pi-acp" {
		t.Fatal(err, c.ACPHarnesses, body)
	}
}
