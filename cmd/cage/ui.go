package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"sync"
	"syscall"
	"time"

	"al.essio.dev/pkg/shellescape"
	"golang.org/x/sys/unix"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/internal/paths"
	"github.com/Lee-xeo/Claude-Cage/shared/processid"
)

const (
	webWorkbenchGuestHost = "127.0.0.1"
	webWorkbenchGuestPort = 3001
	uiUsage               = "usage: cage ui [--port <1024-65535>] [--project <dir>] [--restart] [--status | --stop | --no-start]"
)

type uiOptions struct {
	LocalPort int
	Project   string
	Status    bool
	Stop      bool
	NoStart   bool
	Restart   bool
}

func parseUIArgs(args []string) (uiOptions, error) {
	opts := uiOptions{LocalPort: webWorkbenchGuestPort}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port", "-p":
			if i+1 >= len(args) {
				return opts, errors.New(uiUsage)
			}
			i++
			port, err := strconv.Atoi(args[i])
			if err != nil || port < 1024 || port > 65535 {
				return opts, fmt.Errorf("本地端口须为 1024-65535：%q", args[i])
			}
			opts.LocalPort = port
		case "--project":
			if i+1 >= len(args) {
				return opts, errors.New(uiUsage)
			}
			i++
			opts.Project = strings.TrimSpace(args[i])
		case "--restart":
			opts.Restart = true
		case "--status":
			opts.Status = true
		case "--stop":
			opts.Stop = true
		case "--no-start":
			opts.NoStart = true
		default:
			return opts, fmt.Errorf("unknown cage ui option %q; %s", args[i], uiUsage)
		}
	}
	if opts.Status && (opts.Stop || opts.NoStart || opts.Restart) {
		return opts, errors.New("--status cannot be combined with --stop, --no-start, or --restart")
	}
	if opts.Stop && (opts.NoStart || opts.Restart) {
		return opts, errors.New("--stop cannot be combined with --no-start or --restart")
	}
	if opts.NoStart && opts.Restart {
		return opts, errors.New("--no-start and --restart cannot be combined")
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

func normalizeScopeInputs(maskGuest []string, ancestors []webScopeAncestor) ([]string, []webScopeAncestor) {
	sortedMasks := append([]string(nil), maskGuest...)
	sort.Strings(sortedMasks)
	sortedAnc := make([]webScopeAncestor, len(ancestors))
	for i, a := range ancestors {
		allow := append([]string(nil), a.Allow...)
		sort.Strings(allow)
		sortedAnc[i] = webScopeAncestor{Mount: a.Mount, Allow: allow}
	}
	sort.Slice(sortedAnc, func(i, j int) bool {
		return sortedAnc[i].Mount < sortedAnc[j].Mount
	})
	return sortedMasks, sortedAnc
}

func uiScopeDigest(projectGuest string, maskGuest []string, ancestors []webScopeAncestor) string {
	sortedMasks, sortedAnc := normalizeScopeInputs(maskGuest, ancestors)
	payload, _ := json.Marshal(struct {
		Project   string             `json:"project"`
		Masks     []string           `json:"masks"`
		Ancestors []webScopeAncestor `json:"ancestors"`
	}{
		Project:   projectGuest,
		Masks:     sortedMasks,
		Ancestors: sortedAnc,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func webScopeSetupScript(projectGuest string, maskGuest []string, ancestors []webScopeAncestor) string {
	sortedMasks, sortedAnc := normalizeScopeInputs(maskGuest, ancestors)
	digest := uiScopeDigest(projectGuest, sortedMasks, sortedAnc)
	scopeJSON, _ := json.Marshal(struct {
		Project   string             `json:"project"`
		Masks     []string           `json:"masks"`
		Ancestors []webScopeAncestor `json:"ancestors"`
		Scope     string             `json:"scope"`
	}{
		Project:   projectGuest,
		Masks:     sortedMasks,
		Ancestors: sortedAnc,
		Scope:     digest,
	})
	var b strings.Builder
	b.WriteString("CAGE_DESIRED_PROJECT=" + shellescape.Quote(projectGuest) + "\n")
	b.WriteString("CAGE_DESIRED_SCOPE=" + shellescape.Quote(digest) + "\n")
	b.WriteString("CAGE_DESIRED_SCOPE_JSON=" + shellescape.Quote(string(scopeJSON)) + "\n")
	return b.String()
}

// webWorkbenchEnsureScript serializes guest scope updates & service lifecycle
// via flock /run/web-workbench/scope.flock, enforces strict 127.0.0.1:3001
// loopback binding, verifies HTTP auth enforcement, and checks active.scope and
// shared mount validity without fragile ss -p / ControlGroup introspection.
const webWorkbenchEnsureScript = `set -eu
mode="${1:-start}"
restart_arg="${2:-}"

if [ "$mode" = "status" ]; then
  state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
  echo "service=${state:-inactive}"
  ss -tlnpH 'sport = :3001' 2>/dev/null || ss -tlnH 'sport = :3001' 2>/dev/null || true
  exit 0
fi

read_scope_file() {
  if [ -r "$1" ]; then
    tr -d '\r\n' <"$1" 2>/dev/null || true
  else
    sudo cat "$1" 2>/dev/null | tr -d '\r\n' || true
  fi
}

check_shared_mount() {
  target_proj="$1"
  if [ -z "$target_proj" ] || [ "$target_proj" = "/home/cage" ]; then
    return 0
  fi
  mountinfo_file="${CAGE_MOUNTINFO_PATH:-/proc/self/mountinfo}"
  if [ ! -r "$mountinfo_file" ]; then
    return 0
  fi
  # The flock holder runs as root, which cannot stat an owner-only
  # SSHFS share. Resolve the directory as the original guest user.
  if [ "$EUID" = 0 ] && [ -n "${SUDO_UID:-}" ] && [ -n "${SUDO_GID:-}" ]; then
    real_proj=$(setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --init-groups --no-new-privs realpath -e -- "$target_proj/." 2>/dev/null) || return 1
  else
    [ -d "$target_proj" ] || return 1
    real_proj=$(readlink -f "$target_proj" 2>/dev/null || printf '%s' "$target_proj")
    [ -d "$real_proj" ] || return 1
  fi
  awk -v real="$real_proj" '
    {
      sep = 0
      for (i = 1; i <= NF; i++) {
        if ($i == "-") { sep = i; break }
      }
      if (sep < 6 || sep >= NF) next
      mp = $5
      gsub(/\\040/, " ", mp)
      gsub(/\\011/, "\t", mp)
      gsub(/\\134/, "\\", mp)
      fs = $(sep + 1)
      mp_slash = (mp == "/") ? "/" : mp "/"
      if (mp == "/" || real == mp || index(real, mp_slash) == 1) {
        if (best_len == 0 || length(mp) > best_len) {
          best_len = length(mp)
          best_mp = mp
          best_fs = fs
        }
      }
    }
    END {
      if (best_mp == "" || best_mp == "/") exit 1
      if (best_fs == "virtiofs" || best_fs == "9p" || index(best_fs, "fuse.") == 1) exit 0
      exit 1
    }
  ' "$mountinfo_file"
}

cage_ensure_body() {
  mode="${1:-start}"
  restart_arg="${2:-}"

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
    sudo rm -f /run/web-workbench/active.scope /run/web-workbench/active.project 2>/dev/null || true
    echo "stopped"
    exit 0
  fi

  if [ "$mode" != "no-start" ]; then
    if [ -n "${CAGE_DESIRED_PROJECT:-}" ] && ! check_shared_mount "$CAGE_DESIRED_PROJECT"; then
      echo "ERROR: project directory $CAGE_DESIRED_PROJECT is missing or not on a shared mount" >&2
      exit 76
    fi
    unit_state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
    active_scope=$(read_scope_file /run/web-workbench/active.scope)
    active_project=$(read_scope_file /run/web-workbench/active.project)
    need_restart=0
    if [ "$restart_arg" = "restart" ]; then
      need_restart=1
    elif [ "$unit_state" = "active" ] && [ -n "${CAGE_DESIRED_SCOPE:-}" ] && [ "$active_scope" != "$CAGE_DESIRED_SCOPE" ]; then
      active_conns=$(ss -Htan state established '( sport = :3001 )' 2>/dev/null || true)
      if [ -n "$active_conns" ]; then
        echo "CONFLICT: claudecodeui 当前正在服务项目 ${active_project:-未知项目} 且存在活跃连接；请先关闭原会话，或追加 --restart 强制切换到 ${CAGE_DESIRED_PROJECT:-默认工作区}" >&2
        exit 75
      fi
      need_restart=1
    fi
    if [ -n "${CAGE_DESIRED_SCOPE_JSON:-}" ]; then
      tmp_json="/run/web-workbench/.scope.json.tmp.$$"
      printf '%s\n' "$CAGE_DESIRED_SCOPE_JSON" | sudo tee "$tmp_json" >/dev/null
      sudo chmod 0600 "$tmp_json" 2>/dev/null || true
      sudo mv -f "$tmp_json" /run/web-workbench/scope.json
    fi
    if [ "$need_restart" = "1" ]; then
      sudo rm -f /run/web-workbench/active.scope /run/web-workbench/active.project 2>/dev/null || true
      sudo systemctl restart web-workbench.service
    elif [ "$unit_state" != "active" ]; then
      sudo rm -f /run/web-workbench/active.scope /run/web-workbench/active.project 2>/dev/null || true
      sudo systemctl start web-workbench.service
    fi
  fi

  auth_db="${CAGE_UI_HOME:-${HOME:-}}/.local/share/web-workbench/auth.db"
  for i in $(seq 1 30); do
    unit_state=$(systemctl is-active web-workbench.service 2>/dev/null || true)
    if [ "$mode" = "no-start" ] && [ "$unit_state" != "active" ]; then
      echo "ERROR: web-workbench.service is not active (state=${unit_state:-inactive})" >&2
      exit 76
    fi
    if [ "$mode" != "no-start" ] && [ "$i" -ge 3 ]; then
      if [ "$unit_state" = "failed" ] || [ "$unit_state" = "inactive" ]; then
        exec_rc=$(systemctl show -p ExecMainStatus --value web-workbench.service 2>/dev/null || true)
        echo "ERROR: web-workbench.service entered state $unit_state" >&2
        journalctl -u web-workbench.service -n 5 --no-pager >&2 2>/dev/null || true
        if [ "$exec_rc" = "76" ]; then
          exit 76
        fi
        exit 1
      fi
    fi
    listeners=$(ss -tlnH 'sport = :3001' 2>/dev/null || true)
    if [ -n "$listeners" ]; then
      bad=$(printf '%s\n' "$listeners" | awk '{print $4}' | grep -vx '127\.0\.0\.1:3001' || true)
      if [ -n "$bad" ]; then
        echo "REFUSED: guest port 3001 is listening on non-loopback address(es): $bad" >&2
        sudo systemctl stop web-workbench.service 2>/dev/null || true
        exit 77
      fi
      if [ "$mode" = "no-start" ]; then
        cur_scope=$(read_scope_file /run/web-workbench/active.scope)
        cur_proj=$(read_scope_file /run/web-workbench/active.project)
        if [ -n "${CAGE_DESIRED_SCOPE:-}" ]; then
          if [ -z "$cur_scope" ]; then
            echo "ERROR: /run/web-workbench/active.scope is missing or empty" >&2
            exit 76
          fi
          if [ "$cur_scope" != "$CAGE_DESIRED_SCOPE" ]; then
            echo "CONFLICT: active.scope ($cur_scope) does not match desired scope ($CAGE_DESIRED_SCOPE)" >&2
            exit 75
          fi
        fi
        if ! check_shared_mount "${cur_proj:-${CAGE_DESIRED_PROJECT:-}}"; then
          echo "ERROR: active project ${cur_proj:-${CAGE_DESIRED_PROJECT:-}} is not on a shared mount" >&2
          exit 76
        fi
      fi
      auth_check=$(python3 - "$auth_db" <<'PYAUTH'
import os, sys, urllib.error, urllib.request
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
    sc, sb = get("http://127.0.0.1:3001/api/auth/status")
    setup = sc == 200 and '"needssetup":true' in sb.replace(" ", "").lower()
    print("ready" if db_exists and not setup else "needs_setup")
    sys.exit(0)
if code == 200:
    sc, sb = get("http://127.0.0.1:3001/api/auth/status")
    if sc == 200 and '"needssetup":true' in sb.replace(" ", "").lower():
        print("needs_setup")
        sys.exit(0)
    print(f"auth_bypass:{body[:160]}")
    sys.exit(0)
print(f"http_error:{code}")
PYAUTH
      )
      case "$auth_check" in
        ready|needs_setup)
          if [ "$mode" != "no-start" ] && [ -n "${CAGE_DESIRED_SCOPE:-}" ]; then
            final_scope=$(read_scope_file /run/web-workbench/active.scope)
            final_proj=$(read_scope_file /run/web-workbench/active.project)
            if [ "$final_scope" != "$CAGE_DESIRED_SCOPE" ]; then
              if [ "$i" -lt 30 ]; then
                sleep 0.25
                continue
              fi
              echo "ERROR: web-workbench.service did not apply expected scope ($CAGE_DESIRED_SCOPE vs ${final_scope:-empty})" >&2
              exit 76
            fi
            if ! check_shared_mount "${final_proj:-${CAGE_DESIRED_PROJECT:-}}"; then
              echo "ERROR: active project ${final_proj:-${CAGE_DESIRED_PROJECT:-}} is not on a shared mount" >&2
              exit 76
            fi
          fi
          echo "$auth_check"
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
}

if [ "$mode" = "start" ] || [ "$mode" = "stop" ]; then
  sudo install -d -m 0700 /run/web-workbench
  if command -v flock >/dev/null 2>&1; then
    exec sudo env \
      PATH="$PATH" \
      CAGE_UI_HOME="${HOME:-}" \
      CAGE_MOUNTINFO_PATH="${CAGE_MOUNTINFO_PATH:-}" \
      CAGE_DESIRED_PROJECT="${CAGE_DESIRED_PROJECT:-}" \
      CAGE_DESIRED_SCOPE="${CAGE_DESIRED_SCOPE:-}" \
      CAGE_DESIRED_SCOPE_JSON="${CAGE_DESIRED_SCOPE_JSON:-}" \
      flock -w 25 /run/web-workbench/scope.flock bash -c "$(declare -f read_scope_file check_shared_mount cage_ensure_body); cage_ensure_body \"\$@\"" -- "$mode" "$restart_arg"
  elif [ "$(uname -s)" = "Linux" ]; then
    echo "ERROR: flock utility not found in guest" >&2
    exit 1
  fi
fi

cage_ensure_body "$mode" "$restart_arg"
`

func uiLocalForwardSpec(localPort int) string {
	return fmt.Sprintf("127.0.0.1:%d:%s:%d", localPort, webWorkbenchGuestHost, webWorkbenchGuestPort)
}

type uiTunnelState struct {
	PID           int    `json:"pid"`
	Started       string `json:"started,omitempty"`
	TunnelPID     int    `json:"tunnel_pid,omitempty"`
	TunnelStarted string `json:"tunnel_started,omitempty"`
	LocalAddr     string `json:"local_addr"`
	Scope         string `json:"scope"`
	Project       string `json:"project,omitempty"`
}

func uiTunnelLockPath(profile string) string {
	return filepath.Join(profile, "state", "ui-tunnel.flock")
}

func uiTunnelStatePath(profile string) string {
	return filepath.Join(profile, "state", "ui-tunnel.json")
}

func writeUITunnelState(profile string, st uiTunnelState) error {
	dir := filepath.Join(profile, "state")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dst := uiTunnelStatePath(profile)
	tmp := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readUITunnelState(profile string) (*uiTunnelState, error) {
	data, err := os.ReadFile(uiTunnelStatePath(profile))
	if err != nil {
		return nil, err
	}
	var st uiTunnelState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func cleanupStaleUITunnelState(profile string) {
	if cur, err := readUITunnelState(profile); err == nil && cur != nil {
		if cur.TunnelPID > 1 && cur.TunnelPID != os.Getpid() && host.ProcessExists(cur.TunnelPID) && cage.ProcessStartMatches(cur.TunnelPID, cur.TunnelStarted) {
			_ = syscall.Kill(cur.TunnelPID, syscall.SIGTERM)
		}
	}
	_ = os.Remove(uiTunnelStatePath(profile))
}

func tryFlockExclusive(f *os.File) (bool, error) {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return false, nil
		}
		return false, err
	}
}

// acquireUITunnelLock acquires <profile>/state/ui-tunnel.flock (O_CLOEXEC).
// When the lock is already held:
//   - If !forceTakeover: returns reused state with exitCode=0 when Scope matches,
//     or conflict state with exitCode=75 when Scope differs.
//   - If forceTakeover (--restart or --stop): sends SIGTERM to the recorded live
//     holder PID and waits up to takeoverTimeout for the lock to release.
func acquireUITunnelLock(ctx context.Context, profile, desiredScope string, forceTakeover bool, takeoverTimeout time.Duration) (lockFile *os.File, state *uiTunnelState, exitCode int, err error) {
	stateDir := filepath.Join(profile, "state")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, nil, 1, err
	}
	f, err := os.OpenFile(uiTunnelLockPath(profile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, nil, 1, err
	}
	locked, err := tryFlockExclusive(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, 1, err
	}
	if locked {
		cleanupStaleUITunnelState(profile)
		return f, nil, 0, nil
	}

	if !forceTakeover {
		var cur *uiTunnelState
		for range 5 {
			cur, _ = readUITunnelState(profile)
			if cur != nil && cur.Scope != "" {
				break
			}
			time.Sleep(20 * time.Millisecond)
			if ok, fErr := tryFlockExclusive(f); fErr == nil && ok {
				cleanupStaleUITunnelState(profile)
				return f, nil, 0, nil
			}
		}
		_ = f.Close()
		if cur != nil && desiredScope != "" && cur.Scope == desiredScope {
			return nil, cur, 0, nil
		}
		return nil, cur, 75, nil
	}

	deadline := time.Now().Add(takeoverTimeout)
	signaled := map[int]bool{}
	for {
		if cur, rErr := readUITunnelState(profile); rErr == nil && cur != nil {
			if cur.PID > 1 && cur.PID != os.Getpid() && !signaled[cur.PID] {
				if host.ProcessExists(cur.PID) && cage.ProcessStartMatches(cur.PID, cur.Started) {
					_ = syscall.Kill(cur.PID, syscall.SIGTERM)
				}
				signaled[cur.PID] = true
			}
		}
		ok, fErr := tryFlockExclusive(f)
		if fErr != nil {
			_ = f.Close()
			return nil, nil, 1, fErr
		}
		if ok {
			cleanupStaleUITunnelState(profile)
			return f, nil, 0, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, nil, 1, fmt.Errorf("等待旧 claudecodeui 转发会话释放锁超时（%s）", takeoverTimeout)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, nil, 0, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func waitForLocalPortFree(ctx context.Context, localAddr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", localAddr, 100*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func probeExitStatus(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		switch code := exitErr.ExitCode(); code {
		case 75, 76, 77, 79:
			return code
		}
	}
	return 1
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

	if opts.Status {
		probeCtx, probeCancel := context.WithTimeout(ctx, 25*time.Second)
		defer probeCancel()
		probe := exec.CommandContext(probeCtx, sshBin, buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", "status")...)
		probe.Env = host.FilteredSSHEnvironment()
		host.HideCommandWindow(probe)
		probe.Stdin = strings.NewReader(webWorkbenchEnsureScript)
		var outBuf, errBuf bytes.Buffer
		probe.Stdout = &outBuf
		probe.Stderr = &errBuf
		if err := probe.Run(); err != nil {
			if msg := strings.TrimSpace(errBuf.String()); msg != "" {
				fmt.Fprintln(stderr, msg)
			} else {
				fmt.Fprintf(stderr, "无法检查客机 claudecodeui 服务：%v\n", err)
			}
			return 1
		}
		fmt.Fprint(stdout, outBuf.String())
		return 0
	}

	var (
		projectGuest string
		maskGuest    []string
		ancestors    []webScopeAncestor
		desiredScope string
	)
	if !opts.Stop {
		projectGuest, maskGuest, ancestors = resolveUIProjectScope(profile, opts.Project)
		desiredScope = uiScopeDigest(projectGuest, maskGuest, ancestors)
	}

	lockFile, existing, lockCode, lockErr := acquireUITunnelLock(ctx, profile, desiredScope, opts.Restart || opts.Stop, 5*time.Second)
	if lockErr != nil {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintf(stderr, "无法获取本机 claudecodeui 转发锁：%v\n", lockErr)
		return 1
	}
	if lockFile == nil {
		if lockCode == 0 && existing != nil {
			label := existing.Project
			if label == "" {
				label = "默认工作区"
			}
			fmt.Fprintf(stderr, "claudecodeui 本地回环转发已在运行（PID %d，项目 %s）：复用 http://%s -> guest %s:%d\n", existing.PID, label, existing.LocalAddr, webWorkbenchGuestHost, webWorkbenchGuestPort)
			return 0
		}
		label := "未知项目"
		pid := 0
		if existing != nil {
			pid = existing.PID
			if existing.Project != "" {
				label = existing.Project
			} else {
				label = "默认工作区"
			}
		}
		fmt.Fprintf(stderr, "CONFLICT: 本机已有运行中的 claudecodeui 转发会话（PID %d）正在服务项目 %s；请先关闭原会话，或追加 --restart 强制切换。\n", pid, label)
		return 75
	}

	localAddr := fmt.Sprintf("127.0.0.1:%d", opts.LocalPort)
	selfStarted := processid.StartToken(os.Getpid())
	if !opts.Stop {
		if err := writeUITunnelState(profile, uiTunnelState{
			PID:       os.Getpid(),
			Started:   selfStarted,
			LocalAddr: localAddr,
			Scope:     desiredScope,
			Project:   projectGuest,
		}); err != nil {
			_ = lockFile.Close()
			fmt.Fprintf(stderr, "无法记录本机 claudecodeui 转发状态：%v\n", err)
			return 1
		}
	}
	defer func() {
		_ = os.Remove(uiTunnelStatePath(profile))
		_ = lockFile.Close()
	}()

	mode := "start"
	restartFlag := ""
	ensureScript := webWorkbenchEnsureScript
	switch {
	case opts.Stop:
		mode = "stop"
	case opts.NoStart:
		mode = "no-start"
		ensureScript = webScopeSetupScript(projectGuest, maskGuest, ancestors) + ensureScript
	default:
		ensureScript = webScopeSetupScript(projectGuest, maskGuest, ancestors) + ensureScript
		if opts.Restart {
			restartFlag = "restart"
		}
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, 25*time.Second)
	probe := exec.CommandContext(probeCtx, sshBin, buildGuestSSHArgs(sshConfig, "", target, "bash", "-s", "--", mode, restartFlag)...)
	probe.Env = host.FilteredSSHEnvironment()
	host.HideCommandWindow(probe)
	probe.Stdin = strings.NewReader(ensureScript)
	var outBuf, errBuf bytes.Buffer
	probe.Stdout = &outBuf
	probe.Stderr = &errBuf
	probeErr := probe.Run()
	probeCancel()
	if probeErr != nil {
		if ctx.Err() != nil {
			return 0
		}
		if msg := strings.TrimSpace(errBuf.String()); msg != "" {
			fmt.Fprintln(stderr, msg)
		} else {
			fmt.Fprintf(stderr, "无法检查或启动客机 claudecodeui 服务：%v\n", probeErr)
		}
		return probeExitStatus(probeErr)
	}
	if opts.Stop {
		fmt.Fprint(stdout, outBuf.String())
		return 0
	}
	if strings.TrimSpace(outBuf.String()) == "needs_setup" {
		fmt.Fprintln(stderr, "提示：claudecodeui 尚未完成首次账户初始化，请在打开页面后立即创建本地登录密码。")
	}

	if opts.Restart && !waitForLocalPortFree(ctx, localAddr, 2*time.Second) {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintf(stderr, "无法接管本地回环端口 %s：端口仍被其他进程占用\n", localAddr)
		return 1
	}

	forward := uiLocalForwardSpec(opts.LocalPort)
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}
	retries := 0
	establishedOnce := false
	for {
		if establishedOnce {
			if conn, dialErr := net.DialTimeout("tcp", localAddr, 150*time.Millisecond); dialErr == nil {
				_ = conn.Close()
				fmt.Fprintf(stderr, "本地转发重连中止：端口 %s 已被其他进程占用\n", localAddr)
				return 1
			}
		}
		tail := &boundedTailBuffer{limit: 4096}
		tunnel := exec.CommandContext(ctx, sshBin, buildGuestSSHArgs(sshConfig, forward, target)...)
		tunnel.Env = host.FilteredSSHEnvironment()
		host.HideCommandWindow(tunnel)
		tunnel.Stdout = stderr
		tunnel.Stderr = io.MultiWriter(stderr, tail)
		if err := tunnel.Start(); err != nil {
			if ctx.Err() != nil {
				return 0
			}
			fmt.Fprintf(stderr, "无法启动本地回环转发：%v\n", err)
			return 1
		}
		_ = writeUITunnelState(profile, uiTunnelState{
			PID:           os.Getpid(),
			Started:       selfStarted,
			TunnelPID:     tunnel.Process.Pid,
			TunnelStarted: processid.StartToken(tunnel.Process.Pid),
			LocalAddr:     localAddr,
			Scope:         desiredScope,
			Project:       projectGuest,
		})
		done := make(chan error, 1)
		go func() { done <- tunnel.Wait() }()
		ready, exited, startExitErr := waitForTunnelReady(ctx, localAddr, done, tail, establishedOnce)
		if !ready {
			if !exited {
				_ = tunnel.Process.Kill()
				<-done
			}
			if ctx.Err() != nil {
				return 0
			}
			if !establishedOnce || isFatalLocalForwardError(tail.String()) {
				if exited {
					if startExitErr != nil {
						fmt.Fprintf(stderr, "本地转发未能建立：%v\n", startExitErr)
					} else {
						fmt.Fprintln(stderr, "本地转发未能建立：SSH 连接提前退出")
					}
				} else {
					fmt.Fprintf(stderr, "本地回环端口 %s 在 8 秒内未就绪\n", localAddr)
				}
				return 1
			}
			if retries >= len(backoffs) {
				fmt.Fprintf(stderr, "本地转发重试 %d 次后仍未能恢复\n", retries)
				return 1
			}
		} else {
			connectedAt := time.Now()
			if !establishedOnce {
				fmt.Fprintf(stderr, "claudecodeui 本地回环转发已建立：http://%s -> guest %s:%d（仅本机回环，按 Ctrl-C 关闭）\n", localAddr, webWorkbenchGuestHost, webWorkbenchGuestPort)
			} else {
				fmt.Fprintf(stderr, "claudecodeui 本地回环转发已恢复：http://%s -> guest %s:%d\n", localAddr, webWorkbenchGuestHost, webWorkbenchGuestPort)
			}
			establishedOnce = true
			err := <-done
			if ctx.Err() != nil {
				return 0
			}
			if isFatalLocalForwardError(tail.String()) {
				fmt.Fprintf(stderr, "本地转发绑定失败，已停止重试：%v\n", err)
				return 1
			}
			if time.Since(connectedAt) >= 5*time.Second {
				retries = 0
			}
			fmt.Fprintf(stderr, "本地转发已断开：%v；正在检查客机可达性并尝试重连…\n", err)
		}
		for {
			if retries >= len(backoffs) {
				fmt.Fprintf(stderr, "本地转发已断开，已达最大重连次数（%d）\n", len(backoffs))
				return 1
			}
			wait := backoffs[retries]
			retries++
			select {
			case <-ctx.Done():
				return 0
			case <-time.After(wait):
			}
			status, detail := checkGuestTunnelScope(ctx, sshBin, sshConfig, target, desiredScope, projectGuest)
			switch status {
			case tunnelScopeOK:
			case tunnelScopeChanged:
				fmt.Fprintf(stderr, "本地转发重连中止：客机 claudecodeui 服务状态或项目范围已变化（%s），请重新运行 cage ui。\n", detail)
				return 1
			default:
				if ctx.Err() != nil {
					return 0
				}
				fmt.Fprintf(stderr, "客机 SSH 当前不可达或无法确认范围（第 %d/%d 次重连），继续退避等待…\n", retries, len(backoffs))
				continue
			}
			break
		}
	}
}

type boundedTailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *boundedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

func (b *boundedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func isFatalLocalForwardError(stderrText string) bool {
	lower := strings.ToLower(stderrText)
	for _, needle := range []string{
		"address already in use",
		"cannot assign requested address",
		"could not request local forwarding",
		"permission denied",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func waitForTunnelReady(ctx context.Context, localAddr string, done <-chan error, tail *boundedTailBuffer, confirmReconnect bool) (ready, exited bool, exitErr error) {
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			return false, true, err
		case <-ctx.Done():
			return false, false, ctx.Err()
		default:
		}
		conn, dialErr := net.DialTimeout("tcp", localAddr, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			if confirmReconnect {
				timer := time.NewTimer(100 * time.Millisecond)
				select {
				case err := <-done:
					timer.Stop()
					return false, true, err
				case <-ctx.Done():
					timer.Stop()
					return false, false, ctx.Err()
				case <-timer.C:
				}
			} else {
				select {
				case err := <-done:
					return false, true, err
				default:
				}
			}
			if tail != nil && isFatalLocalForwardError(tail.String()) {
				return false, false, nil
			}
			return true, false, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false, false, nil
}

type tunnelScopeCheck int

const (
	tunnelScopeOK tunnelScopeCheck = iota
	tunnelScopeUnreachable
	tunnelScopeChanged
)

func classifyTunnelScopeCheck(exitCode int, stdout string) (tunnelScopeCheck, string) {
	text := strings.TrimSpace(stdout)
	if exitCode == 75 || strings.HasPrefix(text, "SCOPE_MISMATCH:") {
		return tunnelScopeChanged, strings.TrimPrefix(text, "SCOPE_MISMATCH:")
	}
	if exitCode == 0 && text == "SCOPE_OK" {
		return tunnelScopeOK, ""
	}
	return tunnelScopeUnreachable, text
}

func buildReconnectCheckScript(expectedScope, expectedProject string) string {
	return "set -u\n" +
		"export CAGE_DESIRED_SCOPE=" + shellescape.Quote(expectedScope) + "\n" +
		"export CAGE_DESIRED_PROJECT=" + shellescape.Quote(expectedProject) + "\n" +
		"out=$(bash -s -- no-start '' <<'CAGE_ENSURE_CHECK'\n" +
		webWorkbenchEnsureScript + "\nCAGE_ENSURE_CHECK\n)\n" +
		"rc=$?\n" +
		"if [ \"$rc\" -ne 0 ]; then\n" +
		"  case \"$rc\" in\n" +
		"    75|76|77|79)\n" +
		"      printf 'SCOPE_MISMATCH:ensure_exit_%d\\n' \"$rc\"\n" +
		"      exit 75\n" +
		"      ;;\n" +
		"  esac\n" +
		"  exit \"$rc\"\n" +
		"fi\n" +
		"status=$(printf '%s\\n' \"$out\" | awk 'NF{print; exit}')\n" +
		"if [ \"$status\" != \"ready\" ] && [ \"$status\" != \"needs_setup\" ]; then\n" +
		"  printf 'SCOPE_MISMATCH:bad_status:%s\\n' \"${status:-empty}\"\n" +
		"  exit 75\n" +
		"fi\n" +
		"echo SCOPE_OK\n"
}

func checkGuestTunnelScope(parent context.Context, sshBin, sshConfig, target, expectedScope, expectedProject string) (tunnelScopeCheck, string) {
	if expectedScope == "" {
		return tunnelScopeChanged, "unknown-scope"
	}
	probeCtx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	script := buildReconnectCheckScript(expectedScope, expectedProject)
	cmd := exec.CommandContext(probeCtx, sshBin, buildGuestSSHArgs(sshConfig, "", target, "bash", "-s")...)
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = host.FilteredSSHEnvironment()
	host.HideCommandWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err == nil {
		return classifyTunnelScopeCheck(0, out.String())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return classifyTunnelScopeCheck(exitErr.ExitCode(), out.String())
	}
	return tunnelScopeUnreachable, ""
}
