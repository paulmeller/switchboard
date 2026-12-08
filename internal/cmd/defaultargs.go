package cmd

import (
	"strings"

	"switchboard/internal/provider"
)

// withDefaultArgs drops defaults overridden by user flags, including keyed Codex config flags.
func withDefaultArgs(spec provider.Spec, args []string) []string {
	type flag struct {
		key   string
		width int
	}
	parse := func(argv []string, i int) flag {
		name, value, hasValue := strings.Cut(argv[i], "=")
		if !strings.HasPrefix(name, "-") || name == "-" {
			return flag{}
		}
		width := 1
		if !hasValue && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
			value = argv[i+1]
			width = 2
		}
		if spec.Tool == "codex" && (name == "-c" || name == "--config") {
			key, _, _ := strings.Cut(value, "=")
			return flag{key: "config:" + key, width: width}
		}
		return flag{key: name, width: width}
	}
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		f := parse(args, i)
		if f.key != "" {
			seen[f.key] = true
			i += f.width - 1
		}
	}
	out := []string{}
	for i := 0; i < len(spec.DefaultArgs); i++ {
		f := parse(spec.DefaultArgs, i)
		if f.key == "" {
			out = append(out, spec.DefaultArgs[i])
			continue
		}
		if !seen[f.key] {
			out = append(out, spec.DefaultArgs[i:i+f.width]...)
		}
		i += f.width - 1
	}
	return append(out, args...)
}
