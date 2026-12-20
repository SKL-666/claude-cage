package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
)

const pruneUsage = `usage: cage prune [--dry-run] [--containers] [--volumes] [--logs]

默认仅清理可再生缓存（Docker 悬空镜像/构建缓存、apt/npm/uv/pip 缓存、未完成下载残片、fstrim）。
已停止容器、命名卷和日志默认保留，需分别显式传入 --containers、--volumes、--logs。
提示：若虚拟盘完全写满导致 SSH 无法连接，请在宿主机停机后使用 limactl 或扩容/重建磁盘恢复。`

type pruneOptions struct {
	DryRun     bool
	Containers bool
	Volumes    bool
	Logs       bool
	Help       bool
}

func parsePruneArgs(args []string) (pruneOptions, error) {
	var opts pruneOptions
	for _, arg := range args {
		switch arg {
		case "--dry-run":
			opts.DryRun = true
		case "--containers":
			opts.Containers = true
		case "--volumes":
			opts.Volumes = true
		case "--logs":
			opts.Logs = true
		case "--help", "-h":
			opts.Help = true
			return opts, nil
		default:
			return opts, fmt.Errorf("unknown cage prune option %q\n%s", arg, pruneUsage)
		}
	}
	return opts, nil
}

// guestPruneScript executes strictly over SSH stdin with zero temporary file
// writes inside the guest so it succeeds even when the virtual disk is 100%
// full (ENOSPC) and the workbench / browser stack cannot boot.
// Default cleans only regenerable caches; stopped containers, volumes, and logs
// require explicit opt-in flags. Any step failure returns non-zero.
const guestPruneScript = `set -eu
DRY_RUN="${1:-0}"
PRUNE_CONTAINERS="${2:-0}"
PRUNE_VOLUMES="${3:-0}"
PRUNE_LOGS="${4:-0}"

FAILED_STEPS=""
OK_COUNT=0
SKIP_COUNT=0
FAIL_COUNT=0

record_ok() {
  OK_COUNT=$((OK_COUNT + 1))
  echo "[ok] $1"
}

record_skip() {
  SKIP_COUNT=$((SKIP_COUNT + 1))
  echo "[skip] $1 ($2)"
}

record_fail() {
  label="$1"
  code="$2"
  FAIL_COUNT=$((FAIL_COUNT + 1))
  if [ -n "$FAILED_STEPS" ]; then
    FAILED_STEPS="${FAILED_STEPS}, ${label}(exit ${code})"
  else
    FAILED_STEPS="${label}(exit ${code})"
  fi
  echo "[fail] $label (exit $code)" >&2
}

run_step() {
  label="$1"
  shift
  if [ "$DRY_RUN" = "1" ]; then
    echo "[dry-run] $label: $*"
    OK_COUNT=$((OK_COUNT + 1))
    return 0
  fi
  echo "[prune] $label"
  if "$@"; then
    record_ok "$label"
  else
    rc=$?
    record_fail "$label" "$rc"
  fi
}

echo "== Cleanup scope =="
echo "  caches: enabled (dangling docker images/build cache, apt/npm/uv/pip caches, *.part, fstrim)"
echo "  stopped containers (--containers): $([ "$PRUNE_CONTAINERS" = "1" ] && echo ENABLED || echo preserved)"
echo "  unused docker volumes (--volumes): $([ "$PRUNE_VOLUMES" = "1" ] && echo ENABLED || echo preserved)"
echo "  journal & rotated logs (--logs): $([ "$PRUNE_LOGS" = "1" ] && echo ENABLED || echo preserved)"

echo "== Guest disk usage (before) =="
df -h / || true

if command -v docker >/dev/null 2>&1 && [ -S /var/run/docker.sock ]; then
  local_docker() {
    DOCKER_HOST=unix:///var/run/docker.sock DOCKER_CONTEXT=default docker "$@"
  }
  local_sudo_docker() {
    sudo -n env DOCKER_HOST=unix:///var/run/docker.sock DOCKER_CONTEXT=default docker "$@"
  }
  docker_mode=""
  if local_docker info >/dev/null 2>&1; then
    docker_mode="user"
  elif local_sudo_docker info >/dev/null 2>&1; then
    docker_mode="sudo"
  else
    record_fail "docker-daemon-unreachable" 1
  fi
  if [ "$docker_mode" = "user" ]; then
    run_step "docker dangling images" local_docker image prune -f
    run_step "docker build cache" local_docker builder prune -f
    if [ "$PRUNE_CONTAINERS" = "1" ]; then
      run_step "docker stopped containers" local_docker container prune -f
    fi
    if [ "$PRUNE_VOLUMES" = "1" ]; then
      run_step "docker unused volumes" local_docker volume prune -f
    fi
  elif [ "$docker_mode" = "sudo" ]; then
    run_step "docker dangling images" local_sudo_docker image prune -f
    run_step "docker build cache" local_sudo_docker builder prune -f
    if [ "$PRUNE_CONTAINERS" = "1" ]; then
      run_step "docker stopped containers" local_sudo_docker container prune -f
    fi
    if [ "$PRUNE_VOLUMES" = "1" ]; then
      run_step "docker unused volumes" local_sudo_docker volume prune -f
    fi
  fi
else
  record_skip "docker" "not installed or socket missing"
fi

run_step "apt cache clean" sudo -n apt-get clean
run_step "apt partial archives" sudo -n sh -c 'rm -rf /var/cache/apt/archives/*.deb /var/cache/apt/archives/partial/*'

if [ -d "$HOME/.npm/_cacache" ]; then
  run_step "npm cache" rm -rf "$HOME/.npm/_cacache"
else
  record_skip "npm cache" "absent"
fi
if [ -d "$HOME/.cache/uv" ]; then
  run_step "uv cache" rm -rf "$HOME/.cache/uv"
else
  record_skip "uv cache" "absent"
fi
if [ -d "$HOME/.cache/pip" ]; then
  run_step "pip cache" rm -rf "$HOME/.cache/pip"
else
  record_skip "pip cache" "absent"
fi
if [ -d "$HOME/.cache/tool-downloads" ]; then
  run_step "stale partial tool downloads" find "$HOME/.cache/tool-downloads" -type f -name '*.part' -delete
else
  record_skip "stale partial tool downloads" "absent"
fi

if [ "$PRUNE_LOGS" = "1" ]; then
  if command -v journalctl >/dev/null 2>&1; then
    run_step "systemd journal vacuum" sudo -n journalctl --vacuum-size=50M --vacuum-time=7d
  else
    record_skip "systemd journal vacuum" "journalctl missing"
  fi
  run_step "rotated system logs" sudo -n sh -c 'find /var/log -maxdepth 2 -type f \( -name "*.gz" -o -name "*.[0-9]" -o -name "*.old" \) -delete'
else
  record_skip "logs" "preserved (pass --logs to clean)"
fi

if command -v fstrim >/dev/null 2>&1; then
  run_step "fstrim root" sudo -n fstrim -v /
else
  record_skip "fstrim root" "fstrim missing"
fi

echo "== Guest disk usage (after) =="
df -h / || true

echo "== Summary: ok=$OK_COUNT skipped=$SKIP_COUNT failed=$FAIL_COUNT =="
if [ "$FAIL_COUNT" -gt 0 ]; then
  echo "Failed steps: $FAILED_STEPS" >&2
  exit 1
fi
`

func runPruneCommand(profile, limaHome string, args []string, stdout, stderr io.Writer) int {
	opts, err := parsePruneArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if opts.Help {
		fmt.Fprintln(stdout, pruneUsage)
		return 0
	}
	sshConfig, target, err := guestSSHLocation(profile, limaHome)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	sshBin := host.TrustedSSHExecutable(0)
	if sshBin == "" {
		fmt.Fprintln(stderr, "未找到受信任的系统 ssh 客户端")
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	runCtx, runCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer runCancel()

	flag := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	sshArgs := buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", flag(opts.DryRun), flag(opts.Containers), flag(opts.Volumes), flag(opts.Logs))
	cmd := exec.CommandContext(runCtx, sshBin, sshArgs...)
	cmd.Env = host.FilteredSSHEnvironment()
	host.HideCommandWindow(cmd)
	cmd.Stdin = strings.NewReader(guestPruneScript)
	var errBuf bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(stderr, &errBuf)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return 130
		}
		if strings.TrimSpace(errBuf.String()) == "" {
			fmt.Fprintf(stderr, "客机磁盘清理失败：%v\n", err)
		}
		return 1
	}
	return 0
}
