package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"switchboard/internal/critic"
)

func TestCriticRun(t *testing.T) {
	for _, tc := range []struct {
		name, flag, status string
		exit, rounds       int
	}{
		{"approve", "--json", "approved", 0, 1},
		{"plain", "--plain", "approved", 0, 1},
		{"retry", "--json", "approved", 0, 2},
		{"cap", "--json", "max_rounds_reached", 1, 2},
		{"failure", "--json", "critic_failed", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLimitRig(t, "", "SCENARIO="+tc.name)
			bin := strings.TrimPrefix(r.app.Env[0], "PATH=")
			// Use fake executables to exercise the child streams captured by critic.
			for tool, script := range map[string]string{
				"codex": `#!/bin/sh
/bin/cat > lead-input
echo built
`,
				"agy": `#!/bin/sh
case "$SCENARIO" in
 failure) exit 7 ;;
 retry|cap)
 if [ "$SCENARIO" = cap ] || [ ! -f reviewed ]; then
   : > reviewed
   echo '{"verdict":"revise","summary":"fix parser","issues":["test EOF"]}'
   exit 0
 fi ;;
esac
echo '{"verdict":"approve","summary":"ready"}'
`,
			} {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cwd := t.TempDir()
			r.app.In = strings.NewReader("implement parser")
			if code := r.run("critic", "--lead", "codex/work", "--critic", "agy/personal", "--cwd", cwd, "--prompt-file", "-", tc.flag); code != tc.exit {
				t.Fatalf("exit %d: %s %s", code, r.diag.String(), r.out.String())
			}
			if tc.flag == "--plain" {
				for _, part := range []string{"approved\trounds=1/2", "approve\tready", "built"} {
					if !strings.Contains(r.out.String(), part) {
						t.Fatal(r.out.String())
					}
				}
				return
			}
			var got critic.Result
			if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
				t.Fatalf("%v: %s", err, r.out.String())
			}
			if got.Status != tc.status || got.Approved != (tc.exit == 0) || got.RoundsCompleted != tc.rounds ||
				(got.Error != "") != (tc.status == "critic_failed") || len(got.Rounds) != max(1, tc.rounds) {
				t.Fatalf("%+v", got)
			}
			if tc.rounds == 2 {
				input, err := os.ReadFile(filepath.Join(cwd, "lead-input"))
				if err != nil || !strings.Contains(string(input), "fix parser") || !strings.Contains(string(input), "test EOF") || got.Rounds[0].Verdict != "revise" {
					t.Fatalf("feedback %q: %v, %+v", input, err, got)
				}
			}
		})
	}
}

func TestCriticPreviewAndValidation(t *testing.T) {
	r := newLimitRig(t, "")
	r.app.Execute = func(string, []string, []string) (int, error) { t.Fatal("unexpected launch"); return 1, nil }
	const prompt = "private task text"
	for _, tc := range []struct{ name, lead, review, limit, file string }{
		{"preview", "codex", "agy", "2", "-"},
		{"zero", "codex", "agy", "0", "-"},
		{"too many", "codex", "agy", "3", "-"},
		{"bad lead", "bad", "agy", "2", "-"},
		{"bad critic", "codex", "bad", "2", "-"},
		{"unknown profile", "codex/missing", "agy", "2", "-"},
		{"missing file", "codex", "agy", "2", filepath.Join(r.home, "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.app.In = strings.NewReader(prompt)
			args := []string{"critic", "--json", "--lead", tc.lead, "--critic", tc.review, "--max-rounds", tc.limit, "--prompt-file", tc.file}
			want := 2
			if tc.name == "preview" {
				args = append(args, "--dry-run")
				want = 0
			}
			if code := r.run(args...); code != want {
				t.Fatalf("exit %d: %s", code, r.diag.String())
			}
			if strings.Contains(r.out.String()+r.diag.String(), prompt) {
				t.Fatal("prompt leaked")
			}
			if want == 0 {
				var preview struct{ Lead, Critic struct{ Command []string } }
				if err := json.Unmarshal(r.out.Bytes(), &preview); err != nil {
					t.Fatal(err)
				}
				for tool, cmd := range map[string][]string{"codex": preview.Lead.Command, "agy": preview.Critic.Command} {
					if len(cmd) < 2 || cmd[0] != tool {
						t.Fatalf("expected %s command, got %v", tool, cmd)
					}
				}
			}
		})
	}
}

func TestCriticSchema(t *testing.T) {
	r := newLimitRig(t, "")
	if r.run("schema", "--json") != 0 {
		t.Fatal(r.diag.String())
	}
	var doc struct {
		Commands struct{ Children []struct{ Name string } }
		Contract struct {
			Max int `json:"max_rounds"`
		} `json:"critic_contract"`
	}
	if err := json.Unmarshal(r.out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Contract.Max != 2 {
		t.Fatal("missing or incorrect critic_contract")
	}
	for _, child := range doc.Commands.Children {
		if child.Name == "critic" {
			return
		}
	}
	t.Fatal("missing critic command")
}
