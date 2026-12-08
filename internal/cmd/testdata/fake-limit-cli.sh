#!/bin/sh
# Stand-in for claude/codex/agy/grok: prints what the test asks for and exits.
# Shell builtins only, because tests replace PATH.
[ -n "$FAKE_STDOUT" ] && printf '%s\n' "$FAKE_STDOUT"
[ -n "$FAKE_STDERR" ] && printf '%s\n' "$FAKE_STDERR" >&2
exit "${FAKE_EXIT:-0}"
