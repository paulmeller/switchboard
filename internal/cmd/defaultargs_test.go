package cmd

import (
	"reflect"
	"testing"

	"switchboard/internal/provider"
)

func TestDefaultArgsOverrides(t *testing.T) {
	spec := provider.Spec{Account: provider.Account{Tool: "codex"}, DefaultArgs: []string{"--model", "old", "-c", "effort=high", "-c", "other=yes"}}
	for _, args := range [][]string{{"--model", "new", "--config", "effort=low"}, {"--model=new", "-c", "effort=low"}} {
		want := append([]string{"-c", "other=yes"}, args...)
		if got := withDefaultArgs(spec, args); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}
