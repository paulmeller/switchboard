package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "jobs.json")
	r := Start("repo", "build")
	if err := Save(path, r); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("permissions")
	}
	r.Finish("ok", 0)
	if err := Save(path, r); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || os.SameFile(info, after) {
		t.Fatal("expected atomic replacement")
	}
	f, err := Load(path)
	if err != nil || len(f.Jobs) != 1 || f.Jobs[0].State != "ok" {
		t.Fatal("update")
	}
	for i := 0; i < 201; i++ {
		if err := Save(path, Record{ID: fmt.Sprint(i), UpdatedAt: r.UpdatedAt.Add(time.Duration(i+1) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	f, err = Load(path)
	if err != nil || len(f.Jobs) != 200 || f.Jobs[0].ID != "200" || f.Jobs[199].ID != "1" {
		t.Fatal("retention")
	}
}

func TestOutcome(t *testing.T) {
	for _, s := range []string{"Approval required", "Please sign in", "Authentication is required", "waiting for user input", "Input required", "Proceed? [Y/n]"} {
		if Outcome(1, nil, []byte(s)) != "needs_input" || Outcome(0, []byte(s)) != "ok" {
			t.Error(s)
		}
	}
	for _, s := range []string{"build failed", "test failed: invalid input", "approval_test.go: expected true"} {
		if Outcome(2, []byte(s)) != "failed" {
			t.Error(s)
		}
	}
}

func TestFilter(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Second)
	f := File{Jobs: []Record{{ID: "b", UpdatedAt: later, Repo: "r", State: "ok"}, {ID: "c", UpdatedAt: now, Repo: "r", State: "ok"}, {ID: "a", UpdatedAt: later, Repo: "s", State: "failed"}}}
	one := 1
	for _, tc := range []struct {
		since       *time.Time
		repo, state string
		limit       *int
		want        string
	}{
		{nil, "", "", nil, "abc"}, {&now, "", "", nil, "ab"}, {nil, "r", "", nil, "bc"}, {nil, "", "failed", nil, "a"}, {&now, "r", "ok", &one, "b"}, {nil, "", "", &one, "a"}, {&later, "", "", nil, ""},
	} {
		got := ""
		for _, r := range f.Filter(tc.since, tc.repo, tc.state, tc.limit).Jobs {
			got += r.ID
		}
		if got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}
