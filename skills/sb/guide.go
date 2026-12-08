// Package sbguide embeds the agent guide shared with the CLI.
package sbguide

import _ "embed"

// Guide is the complete skill document.
//go:embed SKILL.md
var Guide string
