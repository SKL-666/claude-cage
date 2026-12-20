#!/usr/bin/env bash
# Lightweight Route A guest worker dispatcher for Codex CLI and Antigravity CLI.
# Runs worker sub-tasks in-VM and returns only the final conclusion + git diff --stat
# so Claude Code's main context window is not flooded with intermediate logs.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage:
  agent-dispatch codex [--cwd DIR] [--worktree TASK_ID] [--sandbox read-only|workspace-write] [--review] [--resume ID] "<task>"
  agent-dispatch agy   [--cwd DIR] [--worktree TASK_ID] [--mode plan|accept-edits|auto] [--server] [--conversation ID] "<task>"
EOF
  exit 2
}

[ "$#" -ge 1 ] || usage
worker="$1"
shift

cwd="$PWD"
worktree=""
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
  codex|agy) ;;
  *) usage ;;
esac

if [ -n "$worktree" ]; then
  if [[ ! "$worktree" =~ ^[A-Za-z0-9._-]+$ ]]; then
    echo "invalid worktree task id: $worktree" >&2
    exit 2
  fi
  repo_root="$(git -C "$cwd" rev-parse --show-toplevel)"
  wt_dir="$repo_root/.worktrees/$worktree"
  if [ ! -d "$wt_dir" ]; then
    mkdir -p "$repo_root/.worktrees"
    git -C "$repo_root" worktree add --detach "$wt_dir" HEAD >/dev/null
  fi
  cwd="$wt_dir"
fi

tmp_dir="$(mktemp -d)"
cleanup() {
  if [ "$keep_log" != "1" ]; then
    rm -rf "$tmp_dir"
  fi
}
trap cleanup EXIT

log_file="$tmp_dir/worker.log"
last_msg="$tmp_dir/last_msg.txt"
status=0

if [ "$worker" = "codex" ]; then
  command -v codex >/dev/null 2>&1 || { echo "codex CLI is not installed" >&2; exit 127; }
  if [ "$review" = "1" ]; then
    cmd=(codex exec -C "$cwd" --json -o "$last_msg" review)
    [ -n "$task" ] && cmd+=("$task")
  elif [ -n "$resume_id" ]; then
    [ -n "$task" ] || usage
    cmd=(codex exec -C "$cwd" -s "$sandbox" --json -o "$last_msg" resume "$resume_id" "$task")
  else
    [ -n "$task" ] || usage
    cmd=(codex exec -C "$cwd" -s "$sandbox" --json -o "$last_msg" "$task")
  fi
  "${cmd[@]}" >"$log_file" 2>&1 || status=$?
  conclusion=""
  if [ -s "$last_msg" ]; then
    conclusion="$(cat "$last_msg")"
  else
    conclusion="$(tail -n 30 "$log_file" || true)"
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
  conclusion="$(python3 - "$log_file" <<'PYEXTRACT'
import json, sys
from pathlib import Path
text = Path(sys.argv[1]).read_text(encoding="utf-8", errors="replace").strip()
if not text:
    sys.exit(0)
# Prefer final JSON object result/message/output field when --output-format json is emitted.
for line in reversed(text.splitlines()):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        obj = json.loads(line)
    except ValueError:
        continue
    if isinstance(obj, dict):
        for key in ("result", "output", "message", "text", "content"):
            val = obj.get(key)
            if isinstance(val, str) and val.strip():
                print(val.strip())
                sys.exit(0)
print("\n".join(text.splitlines()[-30:]))
PYEXTRACT
)"
fi

printf '=== Worker: %s (exit=%d, cwd=%s) ===\n' "$worker" "$status" "$cwd"
if [ -n "$conclusion" ]; then
  printf '%s\n' "$conclusion"
fi
if git -C "$cwd" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  diff_stat="$(git -C "$cwd" diff --stat 2>/dev/null || true)"
  if [ -n "$diff_stat" ]; then
    printf '\n=== git diff --stat ===\n%s\n' "$diff_stat"
  fi
fi
if [ "$keep_log" = "1" ]; then
  printf '\n[log saved: %s]\n' "$log_file" >&2
fi
exit "$status"
