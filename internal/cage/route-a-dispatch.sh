#!/usr/bin/env bash
# Lightweight Route A guest worker dispatcher for Codex CLI and Antigravity CLI.
# Runs worker sub-tasks in-VM and returns only the final conclusion + git diff --stat
# so Claude Code's main context window is not flooded with intermediate logs.
set -euo pipefail

usage() {
  cat >&2 <<'EOF'
usage:
  agent-dispatch codex [--cwd DIR] [--worktree TASK_ID] [--reuse-worktree] [--sandbox read-only|workspace-write|danger-full-access] [--review] [--resume ID] [--timeout SEC] [--keep-log] -- "<task>"
  agent-dispatch agy   [--cwd DIR] [--worktree TASK_ID] [--reuse-worktree] [--mode plan|accept-edits|auto] [--server] [--conversation ID] [--timeout SEC] [--keep-log] -- "<task>"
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
timeout_sec="${AGENT_DISPATCH_TIMEOUT_SEC:-0}"
timeout_sec="${timeout_sec:-0}"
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
    --timeout)
      [ "$#" -ge 2 ] || usage
      timeout_sec="$2"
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
    if [ "$review" != "1" ]; then
      [ -n "$task" ] || usage
    fi
    command -v codex >/dev/null 2>&1 || { echo "codex CLI is not installed" >&2; exit 127; }
    ;;
  agy)
    case "$agy_mode" in
      plan|accept-edits|auto) ;;
      *) echo "invalid --mode value: $agy_mode" >&2; exit 2 ;;
    esac
    [ -n "$task" ] || usage
    command -v agy >/dev/null 2>&1 || { echo "agy CLI is not installed" >&2; exit 127; }
    ;;
  *) usage ;;
esac

if [[ ! "$timeout_sec" =~ ^[0-9]+$ ]]; then
  echo "invalid --timeout value: $timeout_sec (expected non-negative integer seconds)" >&2
  exit 2
fi

if [ ! -d "$cwd" ]; then
  echo "invalid --cwd directory: $cwd" >&2
  exit 2
fi
cwd="$(cd "$cwd" && pwd -P)"

lock_file=""
check_clean=0
if [ -n "$worktree" ]; then
  if [[ ! "$worktree" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || [[ "$worktree" == *".."* ]]; then
    echo "invalid worktree task id: $worktree" >&2
    exit 2
  fi
  repo_root="$(git -C "$cwd" rev-parse --show-toplevel)"
  wt_dir="$repo_root/.worktrees/$worktree"
  if [ -e "$wt_dir" ]; then
    if ! git -C "$repo_root" worktree list --porcelain | grep -Fqx "worktree $wt_dir"; then
      echo "REFUSED: $wt_dir exists but is not a registered git worktree of $repo_root" >&2
      exit 2
    fi
    if [ "$reuse_worktree" != "1" ]; then
      check_clean=1
    fi
  else
    mkdir -p "$repo_root/.worktrees"
    git -C "$repo_root" worktree add --detach "$wt_dir" HEAD >/dev/null
  fi
  git_dir="$(git -C "$wt_dir" rev-parse --absolute-git-dir)"
  lock_file="$git_dir/cage-dispatch.flock"
  cwd="$wt_dir"
fi

exec python3 -I - \
  "$worker" "$cwd" "$lock_file" "$check_clean" "$timeout_sec" "$keep_log" \
  "$sandbox" "$review" "$resume_id" "$agy_mode" "$agy_server" "$agy_conversation" "$task" <<'PYSUP'
from __future__ import annotations
import fcntl
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time

(
    worker,
    cwd,
    lock_file,
    check_clean,
    timeout_raw,
    keep_log,
    sandbox,
    review,
    resume_id,
    agy_mode,
    agy_server,
    agy_conversation,
    task,
) = sys.argv[1:14]
limit_sec = int(timeout_raw)

lock_fd = None
if lock_file:
    lock_fd = os.open(lock_file, os.O_CREAT | os.O_RDWR, 0o600)
    os.set_inheritable(lock_fd, False)
    try:
        fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        sys.stderr.write(f"REFUSED: worktree {cwd} is currently locked by another dispatch task\n")
        sys.exit(2)

if check_clean == "1":
    dirty = subprocess.run(
        ["git", "-C", cwd, "status", "--porcelain"],
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        close_fds=True,
    ).stdout.strip()
    if dirty:
        sys.stderr.write(f"REFUSED: existing worktree {cwd} has uncommitted changes (pass --reuse-worktree to continue)\n")
        sys.exit(2)

interrupted = 0


def handle_signal(signum, _frame):
    global interrupted
    if not interrupted:
        interrupted = 128 + signum


for _sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
    signal.signal(_sig, handle_signal)


def pg_alive(pgid: int) -> bool:
    try:
        os.killpg(pgid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def kill_group(proc: subprocess.Popen | None, grace: float = 5.0) -> None:
    if proc is None:
        return
    pgid = proc.pid
    proc.poll()
    if not pg_alive(pgid):
        return
    try:
        os.killpg(pgid, signal.SIGTERM)
    except ProcessLookupError:
        return
    deadline = time.monotonic() + grace
    while time.monotonic() < deadline:
        proc.poll()
        if not pg_alive(pgid):
            return
        time.sleep(0.05)
    try:
        os.killpg(pgid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    end_kill = time.monotonic() + 1.0
    while time.monotonic() < end_kill:
        proc.poll()
        if not pg_alive(pgid):
            return
        time.sleep(0.05)


def sanitize_tail(log_path: str, code: int, reason: str) -> str:
    text = Path(log_path).read_text(encoding="utf-8", errors="replace")
    clean = re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", text)
    clean = re.sub(r"(?i)(bearer\s+|sk-|ghp_|token[=:]\s*)[A-Za-z0-9._-]+", r"\1[REDACTED]", clean)
    lines = [ln.strip() for ln in clean.splitlines() if ln.strip()][-5:]
    out = [f"Worker exited with code {code} {reason}"]
    for ln in lines:
        out.append(f"  {ln[:240]}")
    out.append(f"Log file: {log_path}")
    return "\n".join(out)


def extract_agy_conclusion(log_path: str, code: int) -> str:
    text = Path(log_path).read_text(encoding="utf-8", errors="replace").strip()
    if not text:
        return ""

    def pick(obj):
        if isinstance(obj, dict):
            for key in ("result", "output", "message", "text", "content"):
                val = obj.get(key)
                if isinstance(val, str) and val.strip():
                    return val.strip()
        return None

    try:
        picked = pick(json.loads(text))
        if picked:
            return picked
    except ValueError:
        pass

    for line in reversed(text.splitlines()):
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            picked = pick(json.loads(line))
            if picked:
                return picked
        except ValueError:
            continue

    return sanitize_tail(log_path, code, "without structured JSON result.")


def git_output(args: list[str]) -> str:
    res = subprocess.run(
        ["git", "-C", cwd, *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        close_fds=True,
    )
    return res.stdout.rstrip("\n") if res.returncode == 0 else ""


tmp_dir = tempfile.mkdtemp()
log_file = os.path.join(tmp_dir, "worker.log")
last_msg = os.path.join(tmp_dir, "last_msg.txt")
proc = None
status = 0

try:
    if worker == "codex":
        if review == "1":
            cmd = ["codex", "exec", "-C", cwd, "-s", sandbox, "--json", "-o", last_msg, "review"]
            if task:
                cmd.extend(["--", task])
        elif resume_id:
            cmd = ["codex", "exec", "-C", cwd, "-s", sandbox, "--json", "-o", last_msg, "resume", resume_id, "--", task]
        else:
            cmd = ["codex", "exec", "-C", cwd, "-s", sandbox, "--json", "-o", last_msg, "--", task]
    else:
        cmd = ["agy", "-p", task, "--output-format", "json", "--mode", agy_mode, "--sandbox"]
        if agy_server != "1":
            cmd.append("--no-server")
        if agy_conversation:
            cmd.extend(["--conversation", agy_conversation])

    if interrupted:
        sys.exit(interrupted)

    with open(log_file, "wb") as log_f:
        proc = subprocess.Popen(
            cmd,
            cwd=cwd,
            stdin=subprocess.DEVNULL,
            stdout=log_f,
            stderr=subprocess.STDOUT,
            close_fds=True,
            start_new_session=True,
        )
        deadline = (time.monotonic() + limit_sec) if limit_sec > 0 else None
        timed_out = False
        rc = None
        while True:
            if interrupted:
                kill_group(proc, grace=5.0)
                sys.exit(interrupted)
            rc = proc.poll()
            if rc is not None:
                break
            if deadline is not None and time.monotonic() >= deadline:
                timed_out = True
                break
            time.sleep(0.05)

        if interrupted:
            kill_group(proc, grace=5.0)
            sys.exit(interrupted)

        if timed_out:
            kill_group(proc, grace=5.0)
            log_f.write(f"\n[agent-dispatch] worker timed out after {limit_sec}s\n".encode("utf-8"))
            log_f.flush()
            status = 124
        else:
            kill_group(proc, grace=1.0)
            status = (128 + (-rc)) if rc < 0 else rc

    if worker == "codex":
        if os.path.isfile(last_msg) and os.path.getsize(last_msg) > 0:
            conclusion = Path(last_msg).read_text(encoding="utf-8", errors="replace").rstrip("\n")
        else:
            conclusion = sanitize_tail(log_file, status, "without a final message.")
    else:
        conclusion = extract_agy_conclusion(log_file, status)

    print(f"=== Worker: {worker} (exit={status}, cwd={cwd}) ===")
    if conclusion:
        print(conclusion)

    in_git = subprocess.run(
        ["git", "-C", cwd, "rev-parse", "--is-inside-work-tree"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        close_fds=True,
    ).returncode == 0
    if in_git:
        staged_stat = git_output(["diff", "--cached", "--stat"])
        diff_stat = git_output(["diff", "--stat"])
        untracked = git_output(["ls-files", "--others", "--exclude-standard"])
        if staged_stat:
            print(f"\n=== git diff --cached --stat ===\n{staged_stat}")
        if diff_stat:
            print(f"\n=== git diff --stat ===\n{diff_stat}")
        if untracked:
            print(f"\n=== untracked files ===\n{untracked}")

    if keep_log == "1":
        sys.stderr.write(f"\n[log saved: {log_file}]\n")
finally:
    if interrupted and proc is not None:
        kill_group(proc, grace=5.0)
    if keep_log != "1":
        shutil.rmtree(tmp_dir, ignore_errors=True)

sys.exit(status)
PYSUP
