#!/usr/bin/env bash
# Installed by "sb cloud setup". Reports a Claude Code cloud session's replies on
# the repository's "replies" branch, without touching the session's working tree,
# index or branch. It prints nothing on stdout and always exits 0.
# Version 2 also records each job prompt, and on Stop the state of the checkout:
# branch, commit, whether that is on origin, and counts. No file names or content.
[ "${CLAUDE_CODE_REMOTE:-}" = true ] || [ "${SB_CLOUD_HOOK_FORCE:-}" = 1 ] || exit 0
exec >/dev/null
export GIT_TERMINAL_PROMPT=0

# The session cache is private to this user. A path another user could have
# prepared (a symlink, a foreign or shared directory) is left alone.
umask 077
if [ -n "${XDG_RUNTIME_DIR:-}" ] && [ -d "$XDG_RUNTIME_DIR" ]; then
  dir="$XDG_RUNTIME_DIR/sb-cloud-hook"
elif [ -n "${HOME:-}" ]; then
  dir="$HOME/.sb-cloud-hook"
else
  dir="/tmp/sb-cloud-hook-$UID"
fi
mkdir -m 0700 "$dir" 2>/dev/null
[ ! -L "$dir" ] && [ -d "$dir" ] && [ -O "$dir" ] || exit 0
shared="$(find "$dir" -prune \( -perm -020 -o -perm -002 \) -print)" || exit 0
[ -z "$shared" ] || exit 0
work="$(mktemp -d "$dir/run.XXXXXX")" || exit 0
trap 'rm -rf "$work"' EXIT
cat >"$work/input"

# Writes the record to $work/record and prints "<event> <file name>" on fd 3.
# -I keeps Python from importing modules out of the repository.
meta="$(python3 -I - "$work" "$dir" 3>&1 <<'PY'
import datetime, json, os, re, subprocess, sys, tempfile

work, cache = sys.argv[1], sys.argv[2]
with open(os.path.join(work, "input"), encoding="utf-8", errors="replace") as f:
    hook = json.load(f)
event = hook.get("hook_event_name")
session = hook.get("session_id")
if event not in ("UserPromptSubmit", "SessionStart", "Stop") or not isinstance(session, str) or not session:
    sys.exit(0)
safe = re.sub(r"[^A-Za-z0-9_-]", "_", session)[:128]
marker = re.compile(r"\[sb-cloud-job:(sbcloud-[0-9a-f]{16}) turn:([1-9][0-9]{0,5})\]")
cached = os.path.join(cache, safe + ".job")

def emit(message, job, extra={}):
    record = {
        "session_id": session,
        "hook_event_name": event,
        "timestamp": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
        "message": message[:16000],
        "hook": 2,
    }
    if job:
        record["job_token"], record["turn"] = job[0], int(job[1])
    record.update(extra)
    with open(os.path.join(work, "record"), "w") as f:
        f.write(json.dumps(record) + "\n")
    os.write(3, ("%s %s" % (event, safe)).encode())

# What would be lost if the checkout were reused. None when it cannot be told.
def checkout():
    root = os.environ.get("CLAUDE_PROJECT_DIR") or "."

    def git(*args, cwd=root):
        env = dict(os.environ, GIT_OPTIONAL_LOCKS="0")
        return subprocess.run(["git", *args], cwd=cwd, env=env, check=True, capture_output=True, text=True, errors="replace", timeout=10).stdout

    def unpushed(ref, cwd=root):
        return bool(git("rev-list", "-n1", ref, "--not", "--remotes", cwd=cwd).strip())

    def changes(cwd=root):
        return len(git("status", "--porcelain", "--untracked-files=normal", cwd=cwd).splitlines())

    try:
        top = os.path.realpath(git("rev-parse", "--show-toplevel").strip())
        head = git("rev-parse", "HEAD").strip()
        try:
            current = git("symbolic-ref", "--quiet", "HEAD").strip()
        except subprocess.CalledProcessError:
            current = ""
        # Ask origin itself: tracking refs can outlive their branches.
        remote = {}
        for line in git("ls-remote", "--heads", "origin").splitlines():
            sha, ref = line.split("\t")
            if ref != "refs/heads/replies":
                remote[ref[len("refs/heads/"):]] = sha
        tracking = set(git("for-each-ref", "--contains", head, "--format=%(refname)", "refs/remotes/origin").split())

        def ancestor(sha):
            return subprocess.run(["git", "merge-base", "--is-ancestor", head, sha], cwd=root, capture_output=True, timeout=10).returncode == 0

        pushed = any(sha == head or "refs/remotes/origin/" + name in tracking or ancestor(sha) for name, sha in remote.items())
        branches = 0
        for line in git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads").splitlines():
            sha, ref = line.split(" ", 1)
            if ref != current and sha not in remote.values() and unpushed(ref):
                branches += 1
        worktrees = 0
        for line in git("worktree", "list", "--porcelain").splitlines():
            if not line.startswith("worktree "):
                continue
            path = line[len("worktree "):]
            if os.path.realpath(path) != top and os.path.isdir(path) and (changes(path) or unpushed("HEAD", path)):
                worktrees += 1
        return {
            "branch": current[len("refs/heads/"):] if current else "",
            "head": head,
            "pushed": pushed,
            "uncommitted": changes(),
            "stashes": len(git("stash", "list").splitlines()),
            "unpushed_branches": branches,
            "unsafe_worktrees": worktrees,
        }
    except Exception:
        return None

if event == "UserPromptSubmit":
    found = marker.findall(str(hook.get("prompt", "")))
    if found:
        # Renaming over the name never writes through a symlink.
        fd, temp = tempfile.mkstemp(dir=cache, prefix=".job-")
        with os.fdopen(fd, "w") as f:
            f.write(" ".join(found[-1]))
        os.replace(temp, cached)
        # Tells sb that the session has started the job.
        emit("", found[-1])
    sys.exit(0)

def text_of(message):
    content = message.get("content") if isinstance(message, dict) else None
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(b.get("text", "") for b in content if isinstance(b, dict) and b.get("type") == "text")
    return ""

job, said = None, ""
transcript = hook.get("transcript_path")
if isinstance(transcript, str) and os.path.isfile(transcript):
    with open(transcript, encoding="utf-8", errors="replace") as f:
        for line in f:
            try:
                entry = json.loads(line)
                kind, text = entry.get("type"), text_of(entry.get("message"))
            except Exception:
                continue
            # Only what the user typed: tool results can quote any marker.
            if kind == "user" and marker.search(text):
                job = marker.findall(text)[-1]
            elif kind == "assistant" and text.strip():
                said = text
try:
    with os.fdopen(os.open(cached, os.O_RDONLY | os.O_NOFOLLOW)) as f:
        token, turn = f.read().split()
        job = (token, turn)
except (OSError, ValueError):
    pass

if event == "SessionStart":
    message = "started"
else:
    # A session sb did not start is not reported.
    if job is None:
        sys.exit(0)
    message = hook.get("last_assistant_message")
    if not isinstance(message, str) or not message.strip():
        message = said

state = checkout() if event == "Stop" else None
emit(message, job, {"work": state} if state else {})
PY
)" || exit 0
[ -s "$work/record" ] || exit 0
event="${meta%% *}"
file="replies/${meta#* }.jsonl"

cd "${CLAUDE_PROJECT_DIR:-.}" || exit 0
git rev-parse --git-dir >/dev/null 2>&1 || exit 0
if [ -z "$(git config user.name)" ]; then
  export GIT_AUTHOR_NAME="sb cloud hook" GIT_COMMITTER_NAME="sb cloud hook"
fi
if [ -z "$(git config user.email)" ]; then
  export GIT_AUTHOR_EMAIL="sb-cloud-hook@users.noreply.invalid" GIT_COMMITTER_EMAIL="sb-cloud-hook@users.noreply.invalid"
fi

index="$work/index"
for attempt in 1 2 3 4 5; do
  rm -f "$index" "$work/blob"
  base=""
  if git fetch -q origin refs/heads/replies; then
    base="$(git rev-parse FETCH_HEAD)"
    GIT_INDEX_FILE="$index" git read-tree "$base" || exit 0
    if git cat-file -e "$base:$file" 2>/dev/null; then
      git cat-file blob "$base:$file" >"$work/blob" || exit 0
    fi
  else
    # The first reply creates the branch. If the fetch failed for another
    # reason, the push below is not a fast-forward and is rejected.
    GIT_INDEX_FILE="$index" git read-tree --empty || exit 0
  fi
  cat "$work/record" >>"$work/blob"
  blob="$(git hash-object -w "$work/blob")" || exit 0
  GIT_INDEX_FILE="$index" git update-index --add --cacheinfo "100644,$blob,$file" || exit 0
  tree="$(GIT_INDEX_FILE="$index" git write-tree)" || exit 0
  commit="$(git commit-tree "$tree" ${base:+-p "$base"} -m "sb-cloud: $event")" || exit 0
  git push -q origin "$commit:refs/heads/replies" && exit 0
  # Several sessions share the branch: spread the retries.
  [ "$attempt" = 5 ] || sleep $((1 + RANDOM % 3))
done
echo "sb-cloud-reply: could not push to the replies branch" >&2
exit 0
