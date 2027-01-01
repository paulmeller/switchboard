#!/bin/sh
# Stand-in for claude/codex/agy/grok in handoff tests. Accounts listed in
# FAKE_LIMITED do some work, then print their tool's real-shaped limit message
# and fail. Others record their argv and stdin in FAKE_RECORD and succeed.
# Shell builtins only, because tests replace PATH.
tool=${SB_ACTIVE_ACCOUNT%/*}
name=$tool-${SB_ACTIVE_ACCOUNT#*/}
printf '%s\n' "$SB_ACTIVE_ACCOUNT" >>"$FAKE_RECORD/runs"
printf '%s\n' "$@" >"$FAKE_RECORD/$name.argv"
printf '%s' "$1" >"$FAKE_RECORD/$name.flag"
printf '%s' "$2" >"$FAKE_RECORD/$name.prompt"
if [ -n "$FAKE_CONSUME_STDIN" ]; then
 while IFS= read -r line || [ -n "$line" ]; do :; done
fi
# FAKE_FABLE_LIMITED accounts are out of Claude's Fable week only.
case " $FAKE_FABLE_LIMITED |$*" in
*" $SB_ACTIVE_ACCOUNT "*"|"*claude-fable*)
	printf '%s\n' "You've hit your Fable limit · resets 3pm (Australia/Sydney)"; exit 1 ;;
esac
case " $FAKE_LIMITED " in
*" $SB_ACTIVE_ACCOUNT "*)
	[ -n "$FAKE_WORK" ] && printf '%s\n' "$FAKE_WORK"
	[ -n "$FAKE_INTERRUPT" ] && kill -INT "$PPID" && /bin/sleep 0.3
	case $tool in
	claude) printf '%s\n' "You've hit your limit · resets 3pm (Australia/Sydney)"; exit 1 ;;
	codex) printf '%s\n' "ERROR: You’ve hit your usage limit. Try again in 2h." >&2; exit 1 ;;
	agy) printf '%s\n' "RESOURCE_EXHAUSTED (code 429): Individual quota reached. Resets in 2h0m0s." >&2; exit 3 ;;
	grok) printf '%s\n' "You've hit the rate limit for your plan." >&2; exit 1 ;;
	esac
	;;
esac
stdin=
while IFS= read -r line || [ -n "$line" ]; do stdin=$stdin$line; done
printf '%s' "$stdin" >"$FAKE_RECORD/$name.stdin"
printf 'done by %s\n' "$SB_ACTIVE_ACCOUNT"
exit "${FAKE_EXIT:-0}"
