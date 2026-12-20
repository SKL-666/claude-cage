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
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
)

const (
	webWorkbenchGuestHost = "127.0.0.1"
	webWorkbenchGuestPort = 3001
)

type uiOptions struct {
	LocalPort int
	Status    bool
	Stop      bool
	NoStart   bool
}

func parseUIArgs(args []string) (uiOptions, error) {
	opts := uiOptions{LocalPort: webWorkbenchGuestPort}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port", "-p":
			if i+1 >= len(args) {
				return opts, errors.New("usage: cage ui [--port <1024-65535>] [--status | --stop | --no-start]")
			}
			i++
			port, err := strconv.Atoi(args[i])
			if err != nil || port < 1024 || port > 65535 {
				return opts, fmt.Errorf("本地端口须为 1024-65535：%q", args[i])
			}
			opts.LocalPort = port
		case "--status":
			opts.Status = true
		case "--stop":
			opts.Stop = true
		case "--no-start":
			opts.NoStart = true
		default:
			return opts, fmt.Errorf("unknown cage ui option %q; usage: cage ui [--port <1024-65535>] [--status | --stop | --no-start]", args[i])
		}
	}
	if opts.Status && opts.Stop {
		return opts, errors.New("--status and --stop cannot be combined")
	}
	return opts, nil
}

func guestSSHLocation(profile, limaHome string) (sshConfigPath, sshTarget string, err error) {
	if containerenv.Configured(profile) {
		return "", "", errors.New("当前环境为容器模式；请直接查看容器网络端口或使用虚拟机环境")
	}
	workspace := cage.EnvironmentDir(profile)
	name := cage.InstanceName(profile, workspace)
	if limaHome == "" {
		limaHome = filepath.Join(profile, "state", "lima")
	}
	sshConfigPath = filepath.Join(limaHome, name, "ssh.config")
	if _, statErr := os.Stat(sshConfigPath); statErr != nil {
		return "", "", fmt.Errorf("未找到客机 SSH 配置（%s）；请先启动 Cage 环境", sshConfigPath)
	}
	return sshConfigPath, "lima-" + name, nil
}

// buildGuestSSHArgs builds strict unidirectional SSH arguments to the guest VM.
// Never enables Agent forwarding, X11 forwarding, remote port forwarding (-R),
// dynamic forwarding (-D), or local commands.
func buildGuestSSHArgs(sshConfig string, localForward string, target string, remoteArgs ...string) []string {
	clearForwardings := "yes"
	if localForward != "" {
		clearForwardings = "no"
	}
	args := []string{
		"-q",
		"-e", "none",
		"-F", sshConfig,
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "PermitLocalCommand=no",
		"-o", "PasswordAuthentication=no",
		"-o", "KbdInteractiveAuthentication=no",
		"-o", "ProxyCommand=none",
		"-o", "ProxyJump=none",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
		"-o", "ForwardAgent=no",
		"-o", "IdentityAgent=none",
		"-o", "ForwardX11=no",
		"-o", "ControlPath=none",
		"-o", "ClearAllForwardings=" + clearForwardings,
	}
	if localForward != "" {
		args = append(args, "-o", "ExitOnForwardFailure=yes", "-N", "-T", "-L", localForward)
	} else {
		args = append(args, "-T")
	}
	args = append(args, target)
	if len(remoteArgs) > 0 {
		args = append(args, "--")
		args = append(args, remoteArgs...)
	}
	return args
}

// webWorkbenchEnsureScript verifies that claudecodeui (web-workbench.service)
// binds strictly to 127.0.0.1:3001 (never 0.0.0.0 or [::]) with auth.db intact.
const webWorkbenchEnsureScript = `set -eu
if [ "${1:-}" = "stop" ]; then
  sudo systemctl stop web-workbench.service 2>/dev/null || true
  echo "stopped"
  exit 0
fi
if [ "${1:-}" = "status" ]; then
  state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
  echo "service=${state:-inactive}"
  ss -tlnH 'sport = :3001' 2>/dev/null || true
  exit 0
fi
if [ "${1:-}" != "no-start" ]; then
  if ! systemctl is-active --quiet web-workbench.service; then
    sudo systemctl start web-workbench.service
  fi
fi
for _ in $(seq 1 30); do
  listeners=$(ss -tlnH 'sport = :3001' 2>/dev/null || true)
  if [ -n "$listeners" ]; then
    if printf '%s\n' "$listeners" | grep -Eq '(0\.0\.0\.0|\*|\[::\]):3001'; then
      echo "REFUSED: guest port 3001 is listening on a wildcard interface instead of 127.0.0.1" >&2
      sudo systemctl stop web-workbench.service 2>/dev/null || true
      exit 77
    fi
    if printf '%s\n' "$listeners" | grep -Fq '127.0.0.1:3001'; then
      echo "ready"
      exit 0
    fi
  fi
  sleep 0.25
done
echo "web-workbench.service did not bind 127.0.0.1:3001 in time" >&2
exit 1
`

func uiLocalForwardSpec(localPort int) string {
	return fmt.Sprintf("127.0.0.1:%d:%s:%d", localPort, webWorkbenchGuestHost, webWorkbenchGuestPort)
}

func runUICommand(profile, limaHome string, args []string, stdout, stderr io.Writer) int {
	opts, err := parseUIArgs(args)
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

	mode := "start"
	switch {
	case opts.Stop:
		mode = "stop"
	case opts.Status:
		mode = "status"
	case opts.NoStart:
		mode = "no-start"
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, 20*time.Second)
	probeArgs := buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", mode)
	probe := exec.CommandContext(probeCtx, sshBin, probeArgs...)
	probe.Stdin = strings.NewReader(webWorkbenchEnsureScript)
	var outBuf, errBuf bytes.Buffer
	probe.Stdout = &outBuf
	probe.Stderr = &errBuf
	probeErr := probe.Run()
	probeCancel()
	if probeErr != nil {
		if msg := strings.TrimSpace(errBuf.String()); msg != "" {
			fmt.Fprintln(stderr, msg)
		} else {
			fmt.Fprintf(stderr, "无法检查或启动客机 claudecodeui 服务：%v\n", probeErr)
		}
		return 1
	}
	if opts.Status || opts.Stop {
		fmt.Fprint(stdout, outBuf.String())
		return 0
	}

	forward := uiLocalForwardSpec(opts.LocalPort)
	fmt.Fprintf(stderr, "claudecodeui 本地回环转发已建立：http://127.0.0.1:%d -> guest %s:%d（仅本机回环，按 Ctrl-C 关闭）\n", opts.LocalPort, webWorkbenchGuestHost, webWorkbenchGuestPort)
	tunnel := exec.CommandContext(ctx, sshBin, buildGuestSSHArgs(sshConfig, forward, target)...)
	tunnel.Stdout = stderr
	tunnel.Stderr = stderr
	if err := tunnel.Run(); err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "本地转发已断开：%v\n", err)
		return 1
	}
	return 0
}
