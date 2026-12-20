package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"al.essio.dev/pkg/shellescape"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/paths"
)

const (
	webWorkbenchGuestHost = "127.0.0.1"
	webWorkbenchGuestPort = 3001
)

type uiOptions struct {
	LocalPort int
	Project   string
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
				return opts, errors.New("usage: cage ui [--port <1024-65535>] [--project <dir>] [--status | --stop | --no-start]")
			}
			i++
			port, err := strconv.Atoi(args[i])
			if err != nil || port < 1024 || port > 65535 {
				return opts, fmt.Errorf("本地端口须为 1024-65535：%q", args[i])
			}
			opts.LocalPort = port
		case "--project":
			if i+1 >= len(args) {
				return opts, errors.New("usage: cage ui [--port <1024-65535>] [--project <dir>] [--status | --stop | --no-start]")
			}
			i++
			opts.Project = strings.TrimSpace(args[i])
		case "--status":
			opts.Status = true
		case "--stop":
			opts.Stop = true
		case "--no-start":
			opts.NoStart = true
		default:
			return opts, fmt.Errorf("unknown cage ui option %q; usage: cage ui [--port <1024-65535>] [--project <dir>] [--status | --stop | --no-start]", args[i])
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

type webScopeAncestor struct {
	Mount string   `json:"mount"`
	Allow []string `json:"allow"`
}

func resolveUIProjectScope(profile, requestedProject string) (projectGuest string, maskGuest []string, ancestors []webScopeAncestor) {
	var wb struct {
		Workspace string `json:"workspace"`
	}
	if b, err := os.ReadFile(filepath.Join(profile, "workbench.json")); err == nil {
		_ = json.Unmarshal(b, &wb)
	}
	var saved struct {
		Paths []string `json:"paths"`
	}
	if b, err := os.ReadFile(filepath.Join(profile, "projects.json")); err == nil {
		_ = json.Unmarshal(b, &saved)
	}
	envDir := filepath.Clean(cage.EnvironmentDir(profile))
	allowed := strings.TrimSpace(requestedProject)
	if allowed == "" {
		allowed = strings.TrimSpace(wb.Workspace)
	}
	if allowed != "" {
		if abs, err := filepath.Abs(allowed); err == nil {
			allowed = filepath.Clean(abs)
		}
		if resolved, err := filepath.EvalSymlinks(allowed); err == nil && resolved != "" {
			allowed = filepath.Clean(resolved)
		}
		projectGuest = paths.Guest(paths.Host(allowed))
	}
	seen := map[string]bool{}
	var mounted []string
	addMount := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cp := filepath.Clean(p)
		if cp == envDir || seen[cp] {
			return
		}
		seen[cp] = true
		mounted = append(mounted, cp)
	}
	for _, p := range saved.Paths {
		addMount(p)
	}
	addMount(wb.Workspace)
	sort.Strings(mounted)
	sep := string(filepath.Separator)
	for _, m := range mounted {
		if allowed == "" {
			maskGuest = append(maskGuest, paths.Guest(paths.Host(m)))
			continue
		}
		mRes := m
		if r, err := filepath.EvalSymlinks(m); err == nil && r != "" {
			mRes = filepath.Clean(r)
		}
		if mRes == allowed || strings.HasPrefix(mRes, allowed+sep) {
			continue
		}
		if strings.HasPrefix(allowed, mRes+sep) {
			rel, relErr := filepath.Rel(mRes, allowed)
			if relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
				ancestors = append(ancestors, webScopeAncestor{
					Mount: paths.Guest(paths.Host(m)),
					Allow: []string{paths.Guest(paths.Host(filepath.Join(m, rel)))},
				})
				continue
			}
		}
		maskGuest = append(maskGuest, paths.Guest(paths.Host(m)))
	}
	return projectGuest, maskGuest, ancestors
}

func webScopeSetupScript(projectGuest string, maskGuest []string, ancestors []webScopeAncestor) string {
	ancJSON, _ := json.Marshal(ancestors)
	var b strings.Builder
	b.WriteString("sudo install -d -m 0700 /run/web-workbench\n")
	b.WriteString("printf '%s\\n' " + shellescape.Quote(projectGuest) + " | sudo tee /run/web-workbench/project >/dev/null\n")
	b.WriteString(": | sudo tee /run/web-workbench/mask-paths >/dev/null\n")
	for _, mp := range maskGuest {
		b.WriteString("printf '%s\\n' " + shellescape.Quote(mp) + " | sudo tee -a /run/web-workbench/mask-paths >/dev/null\n")
	}
	b.WriteString("printf '%s\\n' " + shellescape.Quote(string(ancJSON)) + " | sudo tee /run/web-workbench/ancestors.json >/dev/null\n")
	return b.String()
}

// webWorkbenchEnsureScript verifies that claudecodeui (web-workbench.service)
// owns the listener, binds strictly to 127.0.0.1:3001 (never 0.0.0.0, [::], or
// any non-loopback guest IP), fast-fails if the unit crashes, and verifies HTTP
// authentication enforcement before reporting ready or needs_setup.
const webWorkbenchEnsureScript = `set -eu
mode="${1:-start}"
if [ "$mode" = "stop" ]; then
  sudo systemctl stop web-workbench.service
  state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
  if [ "$state" = "active" ] || [ "$state" = "activating" ] || [ "$state" = "deactivating" ]; then
    echo "ERROR: web-workbench.service still $state after stop" >&2
    exit 1
  fi
  left=$(ss -tlnH 'sport = :3001' 2>/dev/null || true)
  if [ -n "$left" ]; then
    echo "ERROR: port 3001 still listening after stop: $left" >&2
    exit 1
  fi
  echo "stopped"
  exit 0
fi
if [ "$mode" = "status" ]; then
  state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
  echo "service=${state:-inactive}"
  ss -tlnpH 'sport = :3001' 2>/dev/null || ss -tlnH 'sport = :3001' 2>/dev/null || true
  exit 0
fi
if [ "$mode" != "no-start" ]; then
  if [ "${2:-}" = "restart" ]; then
    sudo systemctl restart web-workbench.service
  elif ! systemctl is-active --quiet web-workbench.service; then
    sudo systemctl start web-workbench.service
  fi
fi

auth_db="/home/cage/.local/share/web-workbench/auth.db"
for i in $(seq 1 30); do
  unit_state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
  if [ "$mode" != "no-start" ] && [ "$i" -ge 3 ]; then
    if [ "$unit_state" = "failed" ] || [ "$unit_state" = "inactive" ]; then
      echo "ERROR: web-workbench.service entered state $unit_state" >&2
      journalctl -u web-workbench.service -n 5 --no-pager >&2 2>/dev/null || true
      exit 1
    fi
  fi
  listeners=$(ss -tlnpH 'sport = :3001' 2>/dev/null || ss -tlnH 'sport = :3001' 2>/dev/null || true)
  if [ -n "$listeners" ]; then
    # Every listener on port 3001 must be strictly 127.0.0.1:3001.
    bad=$(printf '%s\n' "$listeners" | awk '{print $4}' | grep -vx '127\.0\.0\.1:3001' || true)
    if [ -n "$bad" ]; then
      echo "REFUSED: guest port 3001 is listening on non-loopback address(es): $bad" >&2
      sudo systemctl stop web-workbench.service 2>/dev/null || true
      exit 77
    fi
    # Verify service MainPID owns the listener when systemd exposes MainPID.
    main_pid=$(systemctl show -p MainPID --value web-workbench.service 2>/dev/null || true)
    if [ -n "$main_pid" ] && [ "$main_pid" != "0" ]; then
      if ! printf '%s\n' "$listeners" | grep -Eq "pid=${main_pid}([^0-9]|$)"; then
        echo "REFUSED: guest port 3001 is not owned by web-workbench.service (MainPID=$main_pid)" >&2
        exit 78
      fi
    fi
    # Verify HTTP auth enforcement on a protected API endpoint without credentials.
    auth_check=$(python3 - "$auth_db" <<'PYAUTH'
import json, os, sys, urllib.error, urllib.request
db = sys.argv[1]
db_exists = os.path.isfile(db) and os.path.getsize(db) > 0
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
def get(url):
    try:
        with opener.open(url, timeout=2) as r:
            return r.status, r.read(2048).decode("utf-8", errors="ignore")
    except urllib.error.HTTPError as e:
        return e.code, e.read(2048).decode("utf-8", errors="ignore")
    except Exception:
        return 0, ""

code, body = get("http://127.0.0.1:3001/api/projects")
if code == 0:
    print("wait")
    sys.exit(0)
if code in (401, 403):
    if db_exists:
        print("ready")
    else:
        print("needs_setup")
    sys.exit(0)
if code == 200:
    sc, sb = get("http://127.0.0.1:3001/api/auth/status")
    if sc == 200 and '"needsSetup":true' in sb.replace(" ", "").lower():
        print("needs_setup")
        sys.exit(0)
    print(f"auth_bypass:{body[:160]}")
    sys.exit(0)
print(f"http_error:{code}")
PYAUTH
    )
    case "$auth_check" in
      ready)
        echo "ready"
        exit 0
        ;;
      needs_setup)
        echo "needs_setup"
        exit 0
        ;;
      auth_bypass:*)
        echo "REFUSED: unauthenticated request to /api/projects returned HTTP 200 without auth enforcement" >&2
        sudo systemctl stop web-workbench.service 2>/dev/null || true
        exit 79
        ;;
      http_error:*)
        echo "ERROR: unexpected HTTP status from web-workbench: $auth_check" >&2
        exit 1
        ;;
      wait)
        ;;
    esac
  fi
  sleep 0.25
done
echo "web-workbench.service did not become ready on 127.0.0.1:3001 in time" >&2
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
	sshBin := host.TrustedSSHExecutable(0)
	if sshBin == "" {
		fmt.Fprintln(stderr, "未找到受信任的系统 ssh 客户端")
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	mode := "start"
	restartFlag := ""
	ensureScript := webWorkbenchEnsureScript
	switch {
	case opts.Stop:
		mode = "stop"
	case opts.Status:
		mode = "status"
	case opts.NoStart:
		mode = "no-start"
	default:
		projectGuest, maskGuest, ancestors := resolveUIProjectScope(profile, opts.Project)
		ensureScript = webScopeSetupScript(projectGuest, maskGuest, ancestors) + ensureScript
		if opts.Project != "" {
			restartFlag = "restart"
		}
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, 25*time.Second)
	probeArgs := buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", mode, restartFlag)
	probe := exec.CommandContext(probeCtx, sshBin, probeArgs...)
	probe.Env = host.FilteredSSHEnvironment()
	host.HideCommandWindow(probe)
	probe.Stdin = strings.NewReader(ensureScript)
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
	if strings.TrimSpace(outBuf.String()) == "needs_setup" {
		fmt.Fprintln(stderr, "提示：claudecodeui 尚未完成首次账户初始化，请在打开页面后立即创建本地登录密码。")
	}

	forward := uiLocalForwardSpec(opts.LocalPort)
	tunnel := exec.CommandContext(ctx, sshBin, buildGuestSSHArgs(sshConfig, forward, target)...)
	tunnel.Env = host.FilteredSSHEnvironment()
	host.HideCommandWindow(tunnel)
	tunnel.Stdout = stderr
	tunnel.Stderr = stderr
	if err := tunnel.Start(); err != nil {
		fmt.Fprintf(stderr, "无法启动本地回环转发：%v\n", err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- tunnel.Wait() }()
	localAddr := fmt.Sprintf("127.0.0.1:%d", opts.LocalPort)
	deadline := time.Now().Add(8 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if ctx.Err() != nil {
				return 0
			}
			fmt.Fprintf(stderr, "本地转发未能建立：%v\n", err)
			return 1
		default:
		}
		conn, dialErr := net.DialTimeout("tcp", localAddr, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		_ = tunnel.Process.Kill()
		<-done
		fmt.Fprintf(stderr, "本地回环端口 %s 在 8 秒内未就绪\n", localAddr)
		return 1
	}
	fmt.Fprintf(stderr, "claudecodeui 本地回环转发已建立：http://%s -> guest %s:%d（仅本机回环，按 Ctrl-C 关闭）\n", localAddr, webWorkbenchGuestHost, webWorkbenchGuestPort)
	if err := <-done; err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "本地转发已断开：%v\n", err)
		return 1
	}
	return 0
}
