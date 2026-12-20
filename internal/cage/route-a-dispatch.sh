#!/usr/bin/env bash
# Lightweight Route A guest worker dispatcher for Codex CLI and Antigravity CLI.
# Runs worker sub-tasks in-VM and returns only the final conclusion + git diff --stat
# so Claude Code's main context window is not flooded with intermediate logs.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage:
  agent-dispatch codex [--cwd DIR] [--worktree TASK_ID] [--reuse-worktree] [--sandbox read-only|workspace-write|danger-full-access] [--review] [--resume ID] [--keep-log] -- "<task>"
  agent-dispatch agy   [--cwd DIR] [--worktree TASK_ID] [--reuse-worktree] [--mode plan|accept-edits|auto] [--server] [--conversation ID] [--keep-log] -- "<task>"
EOF
  exit 2
}

[ "$#" -ge 1 ] || usage
worker="$1"
shift

cwd="$PWD"
worktree=""
reuse_worktree=0
sandbox="read-only"
review=0
resume_id=""
agy_mode="plan"
agy_server=0
agy_conversation=""
keep_log=0
task=""

while [ "$#" -gt 0 ]; do
  case "$1" in
    --cwd|-C)
      [ "$#" -ge 2 ] || usage
      cwd="$2"
      shift 2
      ;;
    --worktree)
      [ "$#" -ge 2 ] || usage
      worktree="$2"
      shift 2
      ;;
    --reuse-worktree)
      reuse_worktree=1
      shift
      ;;
    --sandbox|-s)
      [ "$#" -ge 2 ] || usage
      sandbox="$2"
      shift 2
      ;;
    --review)
      review=1
      shift
      ;;
    --resume)
      [ "$#" -ge 2 ] || usage
      resume_id="$2"
      shift 2
      ;;
    --mode)
      [ "$#" -ge 2 ] || usage
      agy_mode="$2"
      shift 2
      ;;
    --server)
      agy_server=1
      shift
      ;;
    --conversation)
      [ "$#" -ge 2 ] || usage
      agy_conversation="$2"
      shift 2
      ;;
    --keep-log)
      keep_log=1
      shift
      ;;
    --help|-h)
      usage
      ;;
    --)
      shift
      task="$*"
      break
      ;;
    -*)
      echo "unknown option: $1" >&2
      usage
      ;;
    *)
      if [ -n "$task" ]; then
        task="$task $1"
      else
        task="$1"
      fi
      shift
      ;;
  esac
done

case "$worker" in
  codex)
    case "$sandbox" in
      read-only|workspace-write|danger-full-access) ;;
      *) echo "invalid --sandbox value: $sandbox" >&2; exit 2 ;;
    esac
    ;;
  agy)
    case "$agy_mode" in
      plan|accept-edits|auto) ;;
      *) echo "invalid --mode value: $agy_mode" >&2; exit 2 ;;
    esac
    ;;
  *) usage ;;
esac

lock_dir=""
tmp_dir="$(mktemp -d)"
cleanup() {
  if [ -n "$lock_dir" ] && [ -d "$lock_dir" ]; then
    rmdir "$lock_dir" 2>/dev/null || true
  fi
  if [ "$keep_log" != "1" ]; then
    rm -rf "$tmp_dir"
  fi
}
trap cleanup EXIT

if [ -n "$worktree" ]; then
  if [[ ! "$worktree" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || [[ "$worktree" == *".."* ]]; then
    echo "invalid worktree task id: $worktree" >&2
    exit 2
  fi
  repo_root="$(git -C "$cwd" rev-parse --show-toplevel)"
  wt_dir="$repo_root/.worktrees/$worktree"
  if [ -e "$wt_dir" ]; then
    # Verify existing dir is registered as a worktree of this repository.
    if ! git -C "$repo_root" worktree list --porcelain | grep -Fqx "worktree $wt_dir"; then
      echo "REFUSED: $wt_dir exists but is not a registered git worktree of $repo_root" >&2
      exit 2
    fi
    if [ "$reuse_worktree" != "1" ] && [ -n "$(git -C "$wt_dir" status --porcelain 2>/dev/null || true)" ]; then
      echo "REFUSED: existing worktree $wt_dir has uncommitted changes (pass --reuse-worktree to continue)" >&2
      exit 2
    fi
  else
    mkdir -p "$repo_root/.worktrees"
    git -C "$repo_root" worktree add --detach "$wt_dir" HEAD >/dev/null
  fi
  lock_dir="$wt_dir/.cage-dispatch.lock"
  if ! mkdir "$lock_dir" 2>/dev/null; then
    echo "REFUSED: worktree $wt_dir is currently locked by another dispatch task" >&2
    lock_dir=""
    exit 2
  fi
  cwd="$wt_dir"
fi

log_file="$tmp_dir/worker.log"
last_msg="$tmp_dir/last_msg.txt"
status=0

sanitize_tail() {
  python3 - "$1" "$2" <<'PYTAIL'
import re, sys
from pathlib import Path
text = Path(sys.argv[1]).read_text(encoding="utf-8", errors="replace")
code = sys.argv[2]
text = re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", text)
text = re.sub(r"(?i)(bearer\s+|sk-|ghp_|token[=:]\s*)[A-Za-z0-9._-]+", r"\1[REDACTED]", text)
lines = [ln.strip() for ln in text.splitlines() if ln.strip()][-5:]
print(f"Worker exited with code {code} without a final message.")
if lines:
    for ln in lines:
        print(f"  {ln[:240]}")
print(f"Log file: {sys.argv[1]}")
PYTAIL
}

if [ "$worker" = "codex" ]; then
  command -v codex >/dev/null 2>&1 || { echo "codex CLI is not installed" >&2; exit 127; }
  if [ "$review" = "1" ]; then
    cmd=(codex exec -C "$cwd" -s "$sandbox" --json -o "$last_msg" review)
    [ -n "$task" ] && cmd+=(-- "$task")
  elif [ -n "$resume_id" ]; then
    [ -n "$task" ] || usage
    cmd=(codex exec -C "$cwd" -s "$sandbox" --json -o "$last_msg" resume "$resume_id" -- "$task")
  else
    [ -n "$task" ] || usage
    cmd=(codex exec -C "$cwd" -s "$sandbox" --json -o "$last_msg" -- "$task")
  fi
  "${cmd[@]}" >"$log_file" 2>&1 || status=$?
  conclusion=""
  if [ -s "$last_msg" ]; then
    conclusion="$(cat "$last_msg")"
  else
    conclusion="$(sanitize_tail "$log_file" "$status")"
  fi
else
  command -v agy >/dev/null 2>&1 || { echo "agy CLI is not installed" >&2; exit 127; }
  [ -n "$task" ] || usage
  cmd=(agy -p "$task" --output-format json --mode "$agy_mode" --sandbox)
  if [ "$agy_server" != "1" ]; then
    cmd+=(--no-server)
  fi
  if [ -n "$agy_conversation" ]; then
    cmd+=(--conversation "$agy_conversation")
  fi
  (cd "$cwd" && "${cmd[@]}") >"$log_file" 2>&1 || status=$?
  conclusion="$(python3 - "$log_file" "$status" <<'PYEXTRACT'
import json, re, sys
from pathlib import Path
text = Path(sys.argv[1]).read_text(encoding="utf-8", errors="replace").strip()
code = sys.argv[2]
if not text:
    sys.exit(0)

def pick(obj):
    if isinstance(obj, dict):
        for key in ("result", "output", "message", "text", "content"):
            val = obj.get(key)
            if isinstance(val, str) and val.strip():
                return val.strip()
    return None

# Try full-document JSON first (handles pretty-printed multi-line output).
try:
    picked = pick(json.loads(text))
    if picked:
        print(picked)
        sys.exit(0)
except ValueError:
    pass

# Fallback to NDJSON lines scanning from the end.
for line in reversed(text.splitlines()):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        picked = pick(json.loads(line))
        if picked:
            print(picked)
            sys.exit(0)
    except ValueError:
        continue

clean = re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", text)
clean = re.sub(r"(?i)(bearer\s+|sk-|ghp_|token[=:]\s*)[A-Za-z0-9._-]+", r"\1[REDACTED]", clean)
lines = [ln.strip() for ln in clean.splitlines() if ln.strip()][-5:]
print(f"Worker exited with code {code} without structured JSON result.")
for ln in lines:
    print(f"  {ln[:240]}")
print(f"Log file: {sys.argv[1]}")
PYEXTRACT
)"
fi

printf '=== Worker: %s (exit=%d, cwd=%s) ===\n' "$worker" "$status" "$cwd"
if [ -n "$conclusion" ]; then
  printf '%s\n' "$conclusion"
fi
if git -C "$cwd" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  diff_stat="$(git -C "$cwd" diff --stat 2>/dev/null || true)"
  staged_stat="$(git -C "$cwd" diff --cached --stat 2>/dev/null || true)"
  untracked="$(git -C "$cwd" ls-files --others --exclude-standard 2>/dev/null || true)"
  if [ -n "$staged_stat" ]; then
    printf '\n=== git diff --cached --stat ===\n%s\n' "$staged_stat"
  fi
  if [ -n "$diff_stat" ]; then
    printf '\n=== git diff --stat ===\n%s\n' "$diff_stat"
  fi
  if [ -n "$untracked" ]; then
    printf '\n=== untracked files ===\n%s\n' "$untracked"
  fi
fi
if [ "$keep_log" = "1" ]; then
  printf '\n[log saved: %s]\n' "$log_file" >&2
fi
exit "$status"
