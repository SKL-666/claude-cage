package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type pruneOptions struct {
	DryRun  bool
	Volumes bool
}

func parsePruneArgs(args []string) (pruneOptions, error) {
	var opts pruneOptions
	for _, arg := range args {
		switch arg {
		case "--dry-run":
			opts.DryRun = true
		case "--volumes":
			opts.Volumes = true
		case "--help", "-h":
			return opts, errors.New("usage: cage prune [--dry-run] [--volumes]")
		default:
			return opts, fmt.Errorf("unknown cage prune option %q; usage: cage prune [--dry-run] [--volumes]", arg)
		}
	}
	return opts, nil
}

// guestPruneScript executes strictly over SSH stdin with zero temporary file
// writes inside the guest so it succeeds even when the virtual disk is 100%
// full (ENOSPC) and the workbench / browser stack cannot boot.
const guestPruneScript = `set -eu
DRY_RUN="${1:-0}"
PRUNE_VOLUMES="${2:-0}"

echo "== Guest disk usage (before) =="
df -h / || true

run_step() {
  label="$1"
  shift
  if [ "$DRY_RUN" = "1" ]; then
    echo "[dry-run] $label: $*"
    return 0
  fi
  echo "[prune] $label"
  "$@" || true
}

if command -v docker >/dev/null 2>&1 && [ -S /var/run/docker.sock ]; then
  local_docker() {
    DOCKER_HOST=unix:///var/run/docker.sock DOCKER_CONTEXT=default docker "$@"
  }
  local_sudo_docker() {
    sudo -n env DOCKER_HOST=unix:///var/run/docker.sock DOCKER_CONTEXT=default docker "$@"
  }
  if local_docker info >/dev/null 2>&1; then
    run_step "docker dangling images" local_docker image prune -f
    run_step "docker stopped containers" local_docker container prune -f
    run_step "docker build cache" local_docker builder prune -f
    if [ "$PRUNE_VOLUMES" = "1" ]; then
      run_step "docker unused volumes" local_docker volume prune -f
    fi
  elif local_sudo_docker info >/dev/null 2>&1; then
    run_step "docker dangling images" local_sudo_docker image prune -f
    run_step "docker stopped containers" local_sudo_docker container prune -f
    run_step "docker build cache" local_sudo_docker builder prune -f
    if [ "$PRUNE_VOLUMES" = "1" ]; then
      run_step "docker unused volumes" local_sudo_docker volume prune -f
    fi
  fi
fi

run_step "apt cache clean" sudo -n apt-get clean
run_step "apt partial archives" sudo -n sh -c 'rm -rf /var/cache/apt/archives/*.deb /var/cache/apt/archives/partial/*'

if [ -d "$HOME/.npm/_cacache" ]; then
  run_step "npm cache" rm -rf "$HOME/.npm/_cacache"
fi
if [ -d "$HOME/.cache/uv" ]; then
  run_step "uv cache" rm -rf "$HOME/.cache/uv"
fi
if [ -d "$HOME/.cache/pip" ]; then
  run_step "pip cache" rm -rf "$HOME/.cache/pip"
fi
if [ -d "$HOME/.cache/tool-downloads" ]; then
  run_step "stale partial tool downloads" find "$HOME/.cache/tool-downloads" -type f -name '*.part' -delete
fi

if command -v journalctl >/dev/null 2>&1; then
  run_step "systemd journal vacuum" sudo -n journalctl --vacuum-size=50M --vacuum-time=7d
fi
run_step "rotated system logs" sudo -n sh -c 'find /var/log -maxdepth 2 -type f \( -name "*.gz" -o -name "*.[0-9]" -o -name "*.old" \) -delete'

if command -v fstrim >/dev/null 2>&1; then
  run_step "fstrim root" sudo -n fstrim -v /
fi

echo "== Guest disk usage (after) =="
df -h / || true
`

func runPruneCommand(profile, limaHome string, args []string, stdout, stderr io.Writer) int {
	opts, err := parsePruneArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	sshConfig, target, err := guestSSHLocation(profile, limaHome)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		fmt.Fprintln(stderr, "未找到 ssh 客户端")
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	runCtx, runCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer runCancel()

	dryFlag, volFlag := "0", "0"
	if opts.DryRun {
		dryFlag = "1"
	}
	if opts.Volumes {
		volFlag = "1"
	}
	sshArgs := buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", dryFlag, volFlag)
	cmd := exec.CommandContext(runCtx, sshBin, sshArgs...)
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
