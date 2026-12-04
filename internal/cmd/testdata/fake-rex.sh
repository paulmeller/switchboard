#!/usr/bin/env bash
# Fake rex for tests. On-disk state lives in $FAKE_REX_DIR:
#   sessions (id<TAB>label), windows (sid<TAB>wid<TAB>label<TAB>bid), exit/<bid>, calls, seq
# `window new` really runs the bash -lc script (unless $FAKE_REX_DIR/hold exists,
# in which case the block stays "running").
D=$FAKE_REX_DIR
mkdir -p "$D/exit"; touch "$D/sessions" "$D/windows" "$D/calls"
printf '%q ' "$@" >> "$D/calls"; echo >> "$D/calls"
[ "$1" = "--autostart=false" ] && [ "$2" = "-S" ] || { echo "missing server flags" >&2; exit 64; }
shift 3
# Fault injection: $D/fail_once holds "<arg1> <arg2>"; that call fails once with exit 4.
if [ -e "$D/fail_once" ] && [ "$1 ${2:-}" = "$(cat "$D/fail_once")" ]; then rm -f "$D/fail_once"; echo "transient" >&2; exit 4; fi
next() { n=$(cat "$D/seq" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$D/seq"; echo "$1:$n"; }
jstr() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'; }
case "$1 ${2:-}" in
"ls --json")
  printf '{"sessions":['; sep=
  while IFS=$'\t' read -r id label; do printf '%s{"session_id":"%s","label":"%s"}' "$sep" "$id" "$(jstr "$label")"; sep=,; done < "$D/sessions"
  printf ']}\n';;
new*)
  label=$2; sid=$(next session); wid=$(next window); bid=$(next block)
  printf '%s\t%s\n' "$sid" "$label" >> "$D/sessions"
  printf '%s\t%s\t%s\t%s\n' "$sid" "$wid" home "$bid" >> "$D/windows"
  printf '{"session_id":"%s","initial_windows":[{"window_id":"%s","block_ids":["%s"],"revision":1}]}\n' "$sid" "$wid" "$bid";;
"window new")
  sid=$4; label=$5; shift 5; cwd=
  while [ "$1" != "--" ]; do [ "$1" = "--cwd" ] && cwd=$2; shift; done; shift
  grep -q "^$sid	" "$D/sessions" || { echo "no session" >&2; exit 3; }
  wid=$(next window); bid=$(next block)
  printf '%s\t%s\t%s\t%s\n' "$sid" "$wid" "$label" "$bid" >> "$D/windows"
  printf '%s\0' "$@" > "$D/last_argv"; printf '%s' "$3" > "$D/last_script"
  if [ ! -e "$D/hold" ]; then (cd "$cwd" && "$@" </dev/null >/dev/null 2>&1); echo $? > "$D/exit/$bid"; fi
  printf '{"window_id":"%s","block_ids":["%s"],"revision":2}\n' "$wid" "$bid";;
"window ls")
  sid=$4; printf '{"windows":['; sep=
  while IFS=$'\t' read -r s w l b; do [ "$s" = "$sid" ] && { printf '%s{"window_id":"%s","label":"%s"}' "$sep" "$w" "$(jstr "$l")"; sep=,; }; done < "$D/windows"
  printf ']}\n';;
"block ls")
  sid=$4; printf '{"blocks":['; sep=
  while IFS=$'\t' read -r s w l b; do [ "$s" = "$sid" ] && { printf '%s{"block_id":"%s","window_id":"%s"}' "$sep" "$b" "$w"; sep=,; }; done < "$D/windows"
  printf ']}\n';;
"wait --json")
  shift 2; for_=; [ "$1" = "--for" ] && { for_=$2; shift 2; }; bid=$1
  grep -q "	$bid\$" "$D/windows" || { echo "not found" >&2; exit 3; }
  if [ -e "$D/exit/$bid" ]; then c=$(cat "$D/exit/$bid")
    if [ "$c" = 0 ]; then echo '{"exit_code":0}'; exit 0; fi
    echo "{\"exit_code\":$c,\"error\":\"exit status $c\"}"; echo "Error: exit status $c" >&2; exit $c
  fi
  [ -n "$for_" ] && { echo "wait timed out" >&2; exit 1; }
  echo "fake would block" >&2; exit 9;;
"window close")
  grep -q "	$5	" "$D/windows" || { echo "not found" >&2; exit 3; }
  grep -v "	$5	" "$D/windows" > "$D/w.tmp"; mv "$D/w.tmp" "$D/windows";;
"window rename")
  awk -F'\t' -v OFS='\t' -v w="$5" -v l="$6" '$2==w{$3=l}1' "$D/windows" > "$D/w.tmp"; mv "$D/w.tmp" "$D/windows";;
"window move")
  awk -F'\t' -v OFS='\t' -v w="$5" -v d="$7" '$2==w{$1=d}1' "$D/windows" > "$D/w.tmp"; mv "$D/w.tmp" "$D/windows";;
"session kill")
  grep -v "^$3	" "$D/sessions" > "$D/s.tmp"; mv "$D/s.tmp" "$D/sessions";;
*) echo "fake rex: unsupported: $*" >&2; exit 64;;
esac
