# Pause the legacy web viewer while publishing its static modules. A listening
# activation socket could otherwise start the viewer again during an update.
for unit in browser-web-viewer.socket browser-web-viewer.service; do
  if systemctl is-active --quiet "$unit"; then sudo systemctl stop "$unit"; fi
done
# gnome-keyring and gdbus (libglib2.0-bin) unlock the keyring of an account's
# standalone browser, which runs without Claude Desktop installed (#1509).
if ! command -v ip >/dev/null || ! test -x /usr/sbin/iptables || ! command -v Xtigervnc >/dev/null || ! command -v openbox >/dev/null || ! command -v xrandr >/dev/null || ! command -v xprop >/dev/null || ! command -v xdotool >/dev/null || ! command -v ibus-daemon >/dev/null || ! command -v gnome-keyring-daemon >/dev/null || ! command -v gdbus >/dev/null || ! /usr/bin/python3 -c 'import gi; gi.require_version("IBus", "1.0"); gi.require_version("Gtk", "3.0")' 2>/dev/null; then
  # APT can reuse an empty Packages file after an InRelease cache hit, and
  # cloud guest images ship with an empty /var/lib/apt/lists. Clear empty
  # package indexes under APT's lists lock and refresh them before installing.
  cage_apt_get update
  cage_apt_get install -y --no-install-recommends tigervnc-standalone-server tigervnc-tools openbox x11-utils x11-xserver-utils xdotool libgtk-3-0 ibus ibus-gtk3 gir1.2-ibus-1.0 gir1.2-gtk-3.0 python3-gi python3-xlib xsettingsd iproute2 iptables gnome-keyring libglib2.0-bin
fi
sudo install -d -m 0755 /usr/local/share
cage_novnc_root=/usr/share/novnc
sudo install -d -m 0755 /etc/workbench /usr/local/lib
# New website passwords belong to the host vault. Keep existing browser data.
# Firefox binds its BiDi listener to loopback. Deny other local users access
# before the browser starts, including on a cold boot of a persistent disk.
sudo tee /usr/local/libexec/browser-ports >/dev/null <<'PORTS'
#!/bin/bash
set -eu
uid=$(id -u cage-browser)
for tool in /usr/sbin/iptables /usr/sbin/ip6tables; do
  rule=(-o lo -p tcp --dport 18510:18529 -m owner ! --uid-owner "$uid" -j REJECT)
  "$tool" -w -C OUTPUT "${rule[@]}" 2>/dev/null || "$tool" -w -I OUTPUT "${rule[@]}"
done
PORTS
sudo chmod 0755 /usr/local/libexec/browser-ports
# Resolve Tailscale application links in the workbench browser's user session.
if ! command -v xdg-mime >/dev/null; then
  cage_apt_get update
  cage_apt_get install -y --no-install-recommends xdg-utils
fi
sudo install -d -m 0755 /usr/local/share/applications
printf '%s\n' '[Desktop Entry]' 'Type=Application' 'Name=Tailscale' 'NoDisplay=true' 'Exec=/usr/local/bin/xdg-open %u' 'MimeType=x-scheme-handler/tailscale;' | sudo tee /usr/local/share/applications/tailnet-login.desktop >/dev/null
sudo -H -u cage-browser sh -ec 'mkdir -p "${XDG_CONFIG_HOME:-$HOME/.config}"'
sudo -H -u cage-browser xdg-mime default tailnet-login.desktop x-scheme-handler/tailscale
sudo tee /usr/local/libexec/editor-start >/dev/null <<'SCRIPT'
#!/bin/sh
set -eu
workspace=$(cat /home/cage/.config/workbench/editor-workspace)
exec /usr/bin/code-server --socket /run/code-server/desktop/http.sock --config /home/cage/.config/workbench/code-server.yaml --disable-telemetry --disable-update-check --disable-workspace-trust --disable-proxy "$workspace"
SCRIPT
sudo chmod 0755 /usr/local/libexec/editor-start
sudo tee /etc/systemd/system/code-editor.service >/dev/null <<'UNIT'
[Unit]
Description=Code editor
[Service]
User=cage
WorkingDirectory=/home/cage
Environment=HOME=/home/cage
EnvironmentFile=/etc/workbench/environment
RuntimeDirectory=code-server/desktop
RuntimeDirectoryMode=0700
ExecStart=/usr/local/libexec/service-log /usr/local/libexec/editor-start
TimeoutStartSec=15
ExecStartPost=/bin/sh -c 'until curl -fsS --noproxy "*" --max-time 1 --unix-socket /run/code-server/desktop/http.sock http://localhost/healthz >/dev/null 2>&1; do sleep .1; done'
LogNamespace=services
Restart=on-failure
RestartSec=2
TimeoutStopSec=15
UNIT
# Older code-server builds support a Unix socket but do not accept an
# inherited listener. PID 1 queues first connections until the editor is ready.
sudo tee /etc/systemd/system/code-editor.socket >/dev/null <<'UNIT'
[Unit]
Description=File editor listener
[Socket]
ListenStream=127.0.0.1:18080
Service=code-editor-forward.service
UNIT
sudo tee /etc/systemd/system/code-editor-forward.service >/dev/null <<'UNIT'
[Unit]
Description=File editor connection
Requires=code-editor.service
After=code-editor.service
[Service]
User=cage
ExecStart=/usr/lib/systemd/systemd-socket-proxyd /run/code-server/desktop/http.sock
NoNewPrivileges=true
UNIT
printf 'cage-browser ALL=(root) NOPASSWD: /usr/bin/systemctl restart code-editor.service\n' | sudo tee /etc/sudoers.d/editor-restart >/dev/null
sudo chmod 0440 /etc/sudoers.d/editor-restart
# Every shell, and every program that reads a login shell's environment,
# takes only the standard time and locale settings from the service
# environment. Values the services use internally stay with those services.
sudo tee /etc/profile.d/workbench.sh >/dev/null <<'SCRIPT'
if [ -r /etc/workbench/environment ]; then
  while IFS='=' read -r env_key env_value || [ -n "$env_key" ]; do
    case $env_key in
      TZ|LANG|LC_ALL) export "$env_key=$env_value" ;;
    esac
  done < /etc/workbench/environment
  unset env_key env_value
fi
# PulseAudio clients find the shared server in the system client configuration.
if [ "${PULSE_SERVER:-}" = unix:/run/audio-output/native ]; then
  unset PULSE_SERVER
fi
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY FTP_PROXY NO_PROXY http_proxy https_proxy all_proxy ftp_proxy no_proxy
# Keep a browser opener handed down by the launcher.
if [ -z "${BROWSER:-}" ]; then
  export BROWSER=/usr/local/bin/xdg-open
fi
SCRIPT
if ! grep -q '/etc/profile.d/workbench.sh' /etc/zsh/zshenv; then
  echo '. /etc/profile.d/workbench.sh' | sudo tee -a /etc/zsh/zshenv >/dev/null
fi
sudo tee /etc/systemd/system/browser-display.service >/dev/null <<'UNIT'
[Unit]
Description=Virtual browser display
Wants=display-governor.service
[Service]
User=cage-browser
ExecStartPre=/usr/bin/rm -f /home/cage-browser/.vnc/display.sock
ExecStart=/usr/local/libexec/service-log /usr/bin/Xtigervnc :77 -geometry 2880x1800 -depth 24 -rfbport 15900 -localhost -nolisten tcp -SecurityTypes VncAuth -PasswordFile /home/cage-browser/.vnc/passwd -AlwaysShared
LogNamespace=services
Restart=on-failure
UNIT
sudo tee /etc/workbench/openbox.xml >/dev/null <<'WINDOW_CONFIG'
<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
<focus><focusNew>yes</focusNew><followMouse>no</followMouse></focus>
<desktops><number>1</number></desktops>
<keyboard></keyboard><mouse></mouse>
<applications><application type="normal"><decor>no</decor><maximized>yes</maximized></application></applications>
</openbox_config>
WINDOW_CONFIG
sudo tee /etc/systemd/system/browser-window-manager.service >/dev/null <<'UNIT'
[Unit]
Description=Browser window geometry and focus (no desktop shell)
Requires=browser-display.service
After=browser-display.service
[Service]
User=cage-browser
Environment=DISPLAY=:77
ExecStart=/usr/local/libexec/service-log /usr/bin/openbox --config-file /etc/workbench/openbox.xml
LogNamespace=services
Restart=on-failure
UNIT
sudo tee /etc/systemd/system/browser-session.service >/dev/null <<'UNIT'
[Unit]
Description=Persistent browser
Requires=browser-display.service browser-window-manager.service
After=browser-display.service browser-window-manager.service
[Service]
User=cage-browser
Environment=DISPLAY=:77
EnvironmentFile=/etc/workbench/environment
EnvironmentFile=-/etc/workbench/browser.env
ExecStartPre=+/usr/local/libexec/browser-ports
ExecStart=/usr/local/libexec/service-log /usr/local/libexec/input-session /usr/bin/node /usr/local/lib/browser-agent.mjs
LogNamespace=services
# Let the controller close Firefox and flush its tabs and profile before
# systemd terminates any remaining child processes.
KillMode=mixed
Restart=on-failure
RestartSec=2
UNIT
# Starts, restarts and stops with the display it paces. The display only
# wants it: a guest without python3-xlib keeps its full refresh rate.
sudo tee /etc/systemd/system/display-governor.service >/dev/null <<'UNIT'
[Unit]
Description=Browser display pacing
PartOf=browser-display.service
After=browser-display.service
[Service]
User=cage-browser
Environment=DISPLAY=:77
# The browser controller reports here the scrolling it delivers to a page.
Environment=DISPLAY_ACTIVITY_SOCKET=/home/cage-browser/.cache/display/activity.sock
ExecStart=/usr/local/libexec/service-log /usr/local/libexec/display-governor
LogNamespace=services
Restart=on-failure
RestartSec=5
UNIT
sudo tee /etc/systemd/system/browser-web-viewer.service >/dev/null <<'UNIT'
[Unit]
Description=Browser web access
Requires=browser-display.service browser-web-viewer.socket
After=browser-display.service
[Service]
User=cage-browser
StandardInput=socket
StandardOutput=journal
ExecStart=/usr/local/libexec/service-log /usr/bin/websockify --inetd --web=/usr/share/novnc 127.0.0.1:15900
LogNamespace=services
Restart=on-failure
UNIT
sudo tee /etc/systemd/system/browser-web-viewer.socket >/dev/null <<'UNIT'
[Unit]
Description=Browser web viewer listener
[Socket]
ListenStream=127.0.0.1:16080
UNIT
sudo tee /usr/local/libexec/web-workbench-start >/dev/null <<'SCRIPT'
#!/bin/sh
set -eu
unset HTTP_PROXY HTTPS_PROXY ALL_PROXY FTP_PROXY NO_PROXY http_proxy https_proxy all_proxy ftp_proxy no_proxy
unset DISABLE_AUTH SKIP_AUTH NO_AUTH CLAUDE_CODE_UI_DISABLE_AUTH
GUEST_USER="cage"
GUEST_HOME="/home/cage"
SCOPE_DIR="/run/web-workbench"
if [ "$(id -u)" -eq 0 ] && [ "${WEB_WORKBENCH_ISOLATED:-0}" != "1" ]; then
  exec unshare -m /usr/bin/python3 -I - "$SCOPE_DIR" "$GUEST_USER" "$GUEST_HOME" <<'PYISOLATE'
import json, os, pwd, subprocess, sys
from pathlib import Path

scope_dir = Path(sys.argv[1])
guest_user = sys.argv[2]
guest_home = sys.argv[3]
pw = pwd.getpwnam(guest_user)

def run(cmd):
    subprocess.run(cmd, check=True)

def run_best_effort(cmd):
    subprocess.run(cmd, check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

run(["mount", "--make-rprivate", "/"])

scope_json_file = scope_dir / "scope.json"
scope_snapshot = None
if scope_json_file.is_file():
    scope_snapshot = json.loads(scope_json_file.read_text(encoding="utf-8"))

if scope_snapshot is not None:
    ancestors = scope_snapshot.get("ancestors") or []
else:
    ancestors_file = scope_dir / "ancestors.json"
    ancestors = json.loads(ancestors_file.read_text(encoding="utf-8")) if ancestors_file.is_file() else []

if ancestors:
    for vidx, view in enumerate(ancestors):
        mp = view.get("mount", "")
        allows = [a for a in view.get("allow", []) if a]
        if not mp or not os.path.isdir(mp):
            sys.exit("cannot isolate shared ancestor")
        stage = f"/tmp/.cage-web-iso-{os.getpid()}-{vidx}"
        os.makedirs(stage, mode=0o700, exist_ok=True)
        slots = []
        for idx, agp in enumerate(allows):
            if os.path.isdir(agp):
                slot = f"{stage}/{idx}"
                os.makedirs(slot, exist_ok=True)
                run(["mount", "--bind", agp, slot])
                slots.append((agp, slot))
        run_best_effort(["umount", "-l", mp])
        run(["mount", "-t", "tmpfs", "-o", "rw,size=64k,mode=0555", "tmpfs", mp])
        for agp, slot in slots:
            os.makedirs(agp, exist_ok=True)
            run(["mount", "--bind", slot, agp])
            run_best_effort(["umount", "-l", slot])
        run(["mount", "-o", "remount,ro", mp])
        run_best_effort(["rm", "-rf", stage])

if scope_snapshot is not None:
    mask_lines = [str(m).strip() for m in (scope_snapshot.get("masks") or [])]
else:
    mask_file = scope_dir / "mask-paths"
    mask_lines = [line.strip() for line in mask_file.read_text(encoding="utf-8").splitlines()] if mask_file.is_file() else []

for mp in mask_lines:
    if not mp:
        continue
    # Owner-only SSHFS can deny stat to root. Always require the mask.
    run_best_effort(["umount", "-cl", "--", mp])
    run(["mount", "-t", "tmpfs", "-o", "ro,size=4k,mode=0000", "tmpfs", mp])

active_proj = guest_home
scope_matched = True
if scope_snapshot is not None:
    proj = str(scope_snapshot.get("project") or "").strip()
    desired_scope = str(scope_snapshot.get("scope") or "").strip()
else:
    project_file = scope_dir / "project"
    proj = project_file.read_text(encoding="utf-8").strip() if project_file.is_file() else ""
    desired_scope_file = scope_dir / "desired.scope"
    desired_scope = desired_scope_file.read_text(encoding="utf-8").strip() if desired_scope_file.is_file() else ""

def is_on_shared_mount(path):
    try:
        real = os.path.realpath(path)
        mountinfo = Path("/proc/self/mountinfo").read_text(encoding="utf-8", errors="ignore")
    except OSError:
        return False
    best_mp = None
    best_fs = ""
    for line in mountinfo.splitlines():
        parts = line.split(" - ", 1)
        if len(parts) != 2:
            continue
        left = parts[0].split()
        right = parts[1].split()
        if len(left) < 5 or not right:
            continue
        mp = left[4].replace("\\040", " ").replace("\\011", "\t").replace("\\012", "\n").replace("\\134", "\\")
        fstype = right[0]
        if mp == "/" or real == mp or real.startswith(mp.rstrip("/") + "/"):
            if best_mp is None or len(mp) > len(best_mp):
                best_mp = mp
                best_fs = fstype
    if not best_mp or best_mp == "/":
        return False
    return best_fs in ("virtiofs", "fuse.sshfs", "9p") or best_fs.startswith("fuse.")

if proj:
    if is_on_shared_mount(proj):
        # Enter the project only as its FUSE owner after setpriv.
        active_proj = proj
    else:
        def _clear_atomic(path):
            tmp = path.with_suffix(path.suffix + ".tmp")
            tmp.write_text("", encoding="utf-8")
            os.chmod(tmp, 0o600)
            os.replace(tmp, path)
        _clear_atomic(scope_dir / "active.scope")
        _clear_atomic(scope_dir / "active.project")
        sys.stderr.write(f"ERROR: project directory {proj} is missing or not on a shared mount; refusing to start web-workbench in guest home\n")
        sys.exit(76)
else:
    os.chdir(guest_home)

def write_atomic(path, content):
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(content, encoding="utf-8")
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)

active_scope = desired_scope if (scope_matched and desired_scope) else ""
write_atomic(scope_dir / "active.scope", (active_scope + "\n") if active_scope else "")
write_atomic(scope_dir / "active.project", (active_proj + "\n") if active_proj else "")

env = dict(os.environ)
env["HOME"] = guest_home
env["USER"] = guest_user
env["LOGNAME"] = guest_user
env["WEB_WORKBENCH_ISOLATED"] = "1"
os.execve(
    "/usr/bin/setpriv",
    [
        "/usr/bin/setpriv",
        f"--reuid={pw.pw_uid}",
        f"--regid={pw.pw_gid}",
        "--init-groups",
        "--no-new-privs",
        "/usr/local/libexec/web-workbench-start", active_proj,
    ],
    env,
)
PYISOLATE
fi
if [ "$#" -gt 0 ]; then cd -- "$1" || exit 76; fi
export HOST=127.0.0.1
export PORT=3001
export SERVER_PORT=3001
export CLAUDE_CODE_UI_HOST=127.0.0.1
export CLAUDE_CODE_UI_PORT=3001
data_dir="${HOME}/.local/share/web-workbench"
mkdir -p -m 0700 "$data_dir"
export DATABASE_PATH="${data_dir}/auth.db"
export AUTH_DB_PATH="${data_dir}/auth.db"
bin=""
for candidate in "${HOME}/.local/bin/cloudcli" "/usr/local/bin/cloudcli" "${HOME}/.local/bin/claude-code-ui" "/usr/local/bin/claude-code-ui"; do
  if [ -x "$candidate" ]; then
    bin="$candidate"
    break
  fi
done
if [ -z "$bin" ]; then
  if command -v cloudcli >/dev/null 2>&1; then
    bin=$(command -v cloudcli)
  elif command -v claude-code-ui >/dev/null 2>&1; then
    bin=$(command -v claude-code-ui)
  fi
fi
if [ -z "$bin" ]; then
  echo "web-workbench binary (cloudcli) is not installed; install @cloudcli-ai/cloudcli first." >&2
  exit 127
fi
# CloudCLI accepts HOST via the environment and treats --host values as commands.
exec "$bin" --port 3001
SCRIPT
sudo chmod 0755 /usr/local/libexec/web-workbench-start
sudo tee /etc/systemd/system/web-workbench.service >/dev/null <<'UNIT'
[Unit]
Description=Local headless web workbench
[Service]
WorkingDirectory=/home/cage
RuntimeDirectory=web-workbench
RuntimeDirectoryMode=0700
RuntimeDirectoryPreserve=yes
Environment=HOME=/home/cage
Environment=HOST=127.0.0.1
Environment=PORT=3001
Environment=SERVER_PORT=3001
Environment=DATABASE_PATH=/home/cage/.local/share/web-workbench/auth.db
EnvironmentFile=/etc/workbench/environment
ExecStart=/usr/local/libexec/service-log /usr/local/libexec/web-workbench-start
LogNamespace=services
Restart=on-failure
RestartSec=3
TimeoutStopSec=15
UNIT
sudo tee /usr/local/libexec/browser-stack >/dev/null <<'SCRIPT'
#!/bin/sh
set -eu
action="${1:-status}"
case "$action" in
  start)
    sudo systemctl reset-failed browser-display browser-window-manager browser-session browser-web-viewer display-governor 2>/dev/null || true
    sudo systemctl start browser-web-viewer.socket
    sudo systemctl restart browser-display browser-window-manager browser-session
    exec sudo python3 /usr/local/lib/wait-services.py
    ;;
  stop)
    sudo systemctl stop browser-session browser-window-manager browser-display browser-web-viewer.socket browser-web-viewer.service 2>/dev/null || true
    ;;
  status)
    systemctl is-active browser-session.service
    ;;
  *)
    echo "usage: browser-stack start|stop|status" >&2
    exit 2
    ;;
esac
SCRIPT
sudo chmod 0755 /usr/local/libexec/browser-stack
sudo systemctl daemon-reload

if ! grep -q 'WORKBENCH_TERMINAL_PROMPT' /home/cage/.bashrc; then
  sudo tee -a /home/cage/.bashrc >/dev/null <<'PROMPT'
# WORKBENCH_TERMINAL_PROMPT
if [ "${WORKBENCH_TERMINAL:-}" = 1 ]; then
  PS1='\[\e[32m\]\u\[\e[0m\]:\[\e[34m\]\W\[\e[0m\]\$ '
fi
PROMPT
fi
