package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sbguide "switchboard/skills/sb"
)

func TestAgentGuide(t *testing.T) {
	if !strings.HasPrefix(sbguide.Guide, "---\nname: sb\n") || !strings.Contains(sbguide.Guide, "\ndescription: Use this when") {
		t.Fatal("invalid guide frontmatter")
	}
	if !strings.Contains(sbguide.Guide, "must use `--json`") || !strings.Contains(sbguide.Guide, "stable tab-separated rows") {
		t.Fatal("guide missing output contract")
	}
	for _, args := range [][]string{{"help", "--agent"}, {"--json", "help", "--agent"}, {"help", "--agent", "--plain"}} {
		var out, diag bytes.Buffer
		a := App{Out: &out, Err: &diag, Home: t.TempDir()}
		if code := a.Run(args); code != 0 || out.String() != sbguide.Guide {
			t.Fatalf("%v: code %d, stderr %s", args, code, diag.String())
		}
	}
}

func TestHelpDoesNotRoute(t *testing.T) {
	var out, diag, expected bytes.Buffer
	p := &fakeProbe{}
	a := App{Out: &out, Err: &diag, Home: t.TempDir(), Probe: p, Classifier: forbiddenClassifier{t}, Execute: func(string, []string, []string) (int, error) { t.Fatal("unexpected launch"); return 0, nil }}
	if code := a.Run([]string{"help"}); code != 0 || p.calls != 0 {
		t.Fatalf("help: code %d, probe calls %d", code, p.calls)
	}
	a.Out = &expected
	if code := a.Run([]string{"--help"}); code != 0 || out.String() != expected.String() {
		t.Fatal("help differs from --help")
	}
}

func TestEmbeddedGuideMatchesFile(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "skills", "sb", "SKILL.md"))
	if err != nil || string(b) != sbguide.Guide {
		t.Fatal("embedded guide differs from SKILL.md", err)
	}
}
