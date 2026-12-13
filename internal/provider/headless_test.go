package provider

import (
	"slices"
	"testing"
)

func TestHeadlessAgyModeFollowsYes(t *testing.T) {
	for _, tc := range []struct {
		yes  bool
		want []string
	}{
		{false, []string{"--disable-slash-commands", "--mode", "plan", "--model", "m", "--print", "hi"}},
		{true, []string{"--disable-slash-commands", "--dangerously-skip-permissions", "--model", "m", "--print", "hi"}},
	} {
		args, via := Headless("agy", HeadlessOptions{CWD: "/w", Model: "m", Yes: tc.yes, Prompt: "hi"})
		if !slices.Equal(args, tc.want) || via != PromptArgument {
			t.Fatalf("yes=%v: %q %s", tc.yes, args, via)
		}
	}
}
