package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOldStateAndReasons(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switchboard", "cooldowns.json")
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil || os.WriteFile(path, []byte(`{"codex/work":"2030-01-01T00:00:00+11:00"}`), 0o600) != nil {
		t.Fatal("setup")
	}
	s, err := Load(path)
	if err != nil || s["codex/work"].IsZero() || len(LoadReasons(path)) != 0 {
		t.Fatal("old state must load without reasons", err)
	}
	until := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)
	if err := Update(path, func(s State, r Reasons) bool {
		s["claude/work"] = until
		r["claude/work"] = Reason{Until: until, Kind: "usage_limit", Source: SourceDefault, SetBy: SetByAuto}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	s, err = Load(path)
	if err != nil || len(s) != 2 {
		t.Fatal("update dropped an entry", err)
	}
	r := LoadReasons(path)
	if _, ok := r.For("claude/work", s["claude/work"]); !ok {
		t.Fatal("reason lost")
	}
	if _, ok := r.For("claude/work", until.Add(time.Hour)); ok {
		t.Fatal("stale reason shown")
	}
	r["claude/work"] = Reason{Until: until, Kind: "usage_limit", Source: "raw text", SetBy: SetByAuto}
	if _, ok := r.For("claude/work", until); ok {
		t.Fatal("unlisted source shown")
	}
	if os.WriteFile(MetaPath(path), []byte("not json"), 0o600) != nil || len(LoadReasons(path)) != 0 {
		t.Fatal("corrupt sidecar must only hide reasons")
	}
}
