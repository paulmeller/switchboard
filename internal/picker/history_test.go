package picker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"switchboard/internal/usage"
)

type historySource struct{}

func (historySource) Read(_ context.Context, _, _ string) (usage.Data, error) {
	v := 42.0
	return usage.Data{Source: "fake", Weekly: &v, ObservedAt: time.Now()}, nil
}

func TestCachedHistoryWriteControl(t *testing.T) {
	for _, write := range []bool{false, true} {
		t.Run(map[bool]string{false: "read_only", true: "write"}[write], func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "usage-cache.json")
			now := time.Now().UTC().Truncate(time.Second)
			Cached(context.Background(), historySource{}, path, []usage.Row{{Tool: "codex", Profile: "work"}}, 0, time.Second, now, write, false)
			h := usage.LoadHistory(filepath.Join(dir, "usage-last-good.json"))
			if write && (len(h["codex/work"]) != 1 || *h["codex/work"][0].Weekly != 42) {
				t.Fatal(h)
			}
			if !write {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 0 {
					t.Fatal(entries, err)
				}
			}
		})
	}
}
