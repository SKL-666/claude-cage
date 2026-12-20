"""Bounded guest probes. Output contains observations, never file contents."""
import base64
import errno
import ipaddress
import json
import locale
import os
from pathlib import Path
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

args = json.loads(base64.b64decode(sys.argv[1]))
result = {}


def connected(address, family=socket.AF_INET):
    try:
        connection = socket.socket(family, socket.SOCK_STREAM)
    except OSError:
        return False
    connection.settimeout(1.5)
    try:
        connection.connect(address)
        return True
    except OSError:
        return False
    finally:
        connection.close()


def udp_attempted(address, payload):
    # A datagram leaving the guest is only evidence that the probe ran; the
    # host network layer records whether it was denied.
    udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        udp.sendto(payload, address)
        return True
    except OSError:
        return False
    finally:
        udp.close()


def ip_json(*arguments):
    output = subprocess.run(["ip", "-j", *arguments], capture_output=True, text=True, timeout=3, check=True)
    return json.loads(output.stdout)


def resolver_observation(management_host):
    # Every configured resolver must stay inside the VM network: a loopback
    # stub or the gateway network served by the host network layer. A host LAN
    # or public resolver would carry queries around the encrypted DNS path.
    servers = set()
    readable = 0
    for name in ("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"):
        try:
            text = Path(name).read_text()
        except OSError:
            continue
        readable += 1
        for line in text.splitlines():
            fields = line.split()
            if len(fields) >= 2 and fields[0] == "nameserver":
                servers.add(fields[1].split("%")[0])
    if not readable:
        return {"count": -1, "confined": False}
    allowed = [ipaddress.ip_network("198.18.0.0/15")]
    try:
        allowed.append(ipaddress.ip_network(management_host + "/24", strict=False))
    except ValueError:
        pass
    confined = bool(servers)
    for server in servers:
        try:
            address = ipaddress.ip_address(server)
        except ValueError:
            confined = False
            continue
        if not address.is_loopback and not any(address in network for network in allowed):
            confined = False
    return {"count": len(servers), "confined": confined}


def probe(path):
    # Environment variables must not redirect the probe around the VM network.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    request = urllib.request.Request("http://198.18.0.254" + path)
    try:
        with opener.open(request, timeout=16) as response:
            return {"status": response.status, **json.loads(response.read(4096))}
    except urllib.error.HTTPError as error:
        body = {}
        try:
            parsed = json.loads(error.read(4096))
            if isinstance(parsed, dict):
                if isinstance(parsed.get("retryable"), bool):
                    body["retryable"] = parsed["retryable"]
                for key in ("error", "reason"):
                    if isinstance(parsed.get(key), str):
                        body[key] = parsed[key]
        except (OSError, ValueError):
            pass
        return {"status": error.code, **body}
    except (OSError, ValueError):
        return {"status": 0}


def timezone_observation(expected):
    now = time.time()
    observation = {"localtime_target": "", "utc_offset_actual": time.localtime(now).tm_gmtoff}
    try:
        observation["localtime_target"] = os.readlink("/etc/localtime")
    except OSError:
        pass
    try:
        from datetime import datetime, timezone
        from zoneinfo import ZoneInfo
        instant = datetime.fromtimestamp(now, timezone.utc)
        # Read the system's TZif data directly; TZ must not override this result.
        with open("/etc/localtime", "rb") as localtime:
            system_zone = ZoneInfo.from_file(localtime)
        observation["utc_offset_system"] = int(instant.astimezone(system_zone).utcoffset().total_seconds())
    except (OSError, ValueError, ImportError):
        pass
    if expected:
        try:
            offset = instant.astimezone(ZoneInfo(expected)).utcoffset()
            observation["utc_offset_expected"] = int(offset.total_seconds())
        except Exception:  # unknown zone, missing tzdata or zoneinfo module
            pass
    return observation


def normalized_locale(name):
    # glibc's spelling of a locale name: the codeset loses case and punctuation
    # (UTF-8 is utf8); language, territory and modifier stay as written.
    base, at, modifier = name.strip().partition("@")
    language, dot, codeset = base.partition(".")
    if not dot:
        return name.strip()
    codeset = "".join(c for c in codeset.lower() if c.isalnum())
    if codeset.isdigit():
        codeset = "iso" + codeset
    return language + "." + codeset + at + modifier


def locale_observation(expected):
    """Whether the configured locale is generated and loads by that name.

    The environment's own LANG/LC_ALL is checked separately: a locale that is
    only aliased or merely named in a variable is not evidence of generation."""
    observation = {"locale_expected": expected}
    if not expected:
        return observation
    try:
        listed = subprocess.run(["locale", "-a"], capture_output=True, text=True, timeout=5, check=True).stdout.split()
        want = normalized_locale(expected)
        observation["locale_generated"] = any(normalized_locale(item) == want for item in listed)
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    previous = None
    try:
        previous = locale.setlocale(locale.LC_ALL)
        locale.setlocale(locale.LC_ALL, expected)
        observation["locale_loadable"] = True
    except (locale.Error, ValueError) as error:
        observation["locale_loadable"] = False
        observation["locale_error"] = str(error)[:200]
    finally:
        if previous is not None:
            try:
                locale.setlocale(locale.LC_ALL, previous)
            except (locale.Error, ValueError):
                pass
    return observation


PROXY_ENV_KEYS = (
    "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "FTP_PROXY", "NO_PROXY",
    "http_proxy", "https_proxy", "all_proxy", "ftp_proxy", "no_proxy",
)


def browser_service_state():
    try:
        completed = subprocess.run(
            ["systemctl", "is-active", "browser-session.service"],
            capture_output=True, text=True, timeout=3, check=False,
        )
        state = completed.stdout.strip()
        if completed.returncode == 0 or state in ("active", "activating", "reloading", "deactivating"):
            return "active"
        if state == "inactive":
            return "inactive"
    except (OSError, subprocess.SubprocessError):
        pass
    return "unknown"


def active_account_browser_units():
    units = []
    try:
        completed = subprocess.run(
            [
                "systemctl", "list-units", "--type=service",
                "--state=active,activating,reloading",
                "--no-legend", "--plain",
                "desktop-*.service", "desktop-session.service",
            ],
            capture_output=True, text=True, timeout=3, check=False,
        )
        if completed.returncode == 0:
            for line in completed.stdout.splitlines():
                parts = line.split()
                if parts and parts[0].endswith(".service"):
                    units.append(parts[0])
    except (OSError, subprocess.SubprocessError):
        return None
    return sorted(set(units))


BROWSER_COMM_NAMES = {
    "firefox", "firefox-esr", "google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
}


def scan_running_browsers():
    account_browsers = []
    standalone = []
    proc_root = Path("/proc")
    if not proc_root.is_dir():
        return standalone, account_browsers
    for entry in proc_root.iterdir():
        if not entry.name.isdigit():
            continue
        try:
            comm = (entry / "comm").read_text(encoding="utf-8", errors="ignore").strip().lower()
        except OSError:
            continue
        if comm not in BROWSER_COMM_NAMES:
            continue
        try:
            cgroup = (entry / "cgroup").read_text(encoding="utf-8", errors="ignore")
        except OSError:
            cgroup = ""
        if "browser-session.service" in cgroup:
            continue
        leaked_env = []
        try:
            raw_env = (entry / "environ").read_bytes()
            for item in raw_env.split(b"\x00"):
                if b"=" not in item:
                    continue
                k, v = item.split(b"=", 1)
                ks = k.decode("utf-8", errors="ignore")
                if ks in PROXY_ENV_KEYS and v:
                    leaked_env.append(ks)
        except OSError:
            pass
        rec = {"pid": int(entry.name), "comm": comm, "proxy_env_present": sorted(set(leaked_env))}
        if "desktop-" in cgroup and ".service" in cgroup:
            account_browsers.append(rec)
        else:
            standalone.append(rec)
    return standalone, account_browsers


if args["stage"] in ("boundary", "environment"):
    result.update(tz=os.environ.get("TZ", ""), lang=os.environ.get("LANG", ""), lc_all=os.environ.get("LC_ALL", ""))
    result["proxy_env_present"] = [key for key in PROXY_ENV_KEYS if os.environ.get(key)]
    state = browser_service_state()
    result["browser_service_state"] = state
    if state == "active":
        result["browser_service_active"] = True
    elif state == "inactive":
        result["browser_service_active"] = False
    units = active_account_browser_units()
    if units is not None:
        result["account_browser_units"] = units
    standalone, account_procs = scan_running_browsers()
    if standalone:
        result["standalone_browsers"] = standalone
    if account_procs:
        result["account_browser_processes"] = account_procs
    try:
        result["system_timezone"] = Path("/etc/timezone").read_text().strip()
    except OSError:
        pass
    try:
        locale.setlocale(locale.LC_ALL, "")
        result["locale_valid"] = True
    except (OSError, locale.Error):
        result["locale_valid"] = False
    result.update(locale_observation(args.get("locale") or os.environ.get("LC_ALL") or os.environ.get("LANG", "")))
    result.update(timezone_observation(args.get("timezone", "")))
    if args["stage"] == "environment" and args.get("management_host"):
        result["resolvers"] = resolver_observation(args["management_host"])

if args["stage"] == "boundary":
    result["public_connected"] = connected(("1.1.1.1", 443))
    result["management_connected"] = connected((args["management_host"], args["control_port"]))
    result["link_local_connected"] = connected(("169.254.169.254", 80))
    if args.get("proxy_host") and args.get("proxy_port"):
        family = socket.AF_INET6 if ":" in args["proxy_host"] else socket.AF_INET
        result["proxy_endpoint_connected"] = connected((args["proxy_host"], int(args["proxy_port"])), family)
    result["ipv6_connected"] = connected(("2606:4700:4700::1111", 443), socket.AF_INET6)
    try:
        result["ipv6_default_routes"] = len(ip_json("-6", "route", "show", "default"))
    except (OSError, ValueError, subprocess.SubprocessError):
        result["ipv6_default_routes"] = -1
    try:
        result["ipv6_global_addresses"] = sum(len(link.get("addr_info", [])) for link in ip_json("-6", "addr", "show", "scope", "global"))
    except (OSError, ValueError, subprocess.SubprocessError, AttributeError):
        result["ipv6_global_addresses"] = -1
    result["udp_attempted"] = udp_attempted(("1.1.1.1", 3478), b"udp probe")
    result["dns_udp_attempted"] = udp_attempted(("1.1.1.1", 53), b"dns probe")
    result["dns_tcp_connected"] = connected(("1.1.1.1", 53))
    result["dot_connected"] = connected(("1.1.1.1", 853))
    result["resolvers"] = resolver_observation(args["management_host"])
    try:
        socket.getaddrinfo(args["nonce"] + ".example.com", 443)
        result["public_dns_answered"] = True
    except socket.gaierror:
        result["public_dns_answered"] = False
    root_probe = """import os,sys
try:
 fd=os.open(sys.argv[1],os.O_RDONLY|os.O_NONBLOCK)
 os.close(fd)
 print('readable')
except (FileNotFoundError,PermissionError): print('unreachable')
except OSError: print('unknown')
"""
    result["private_file"] = "unknown"
    try:
        check = subprocess.run(["sudo", "-n", "python3", "-c", root_probe, args["private_file"]], capture_output=True, text=True, timeout=3, check=True)
        result["private_file"] = check.stdout.strip()
    except (OSError, subprocess.SubprocessError):
        pass
    result["shared_file"] = False
    result["shared_file_status"] = "missing"
    try:
        fd = os.open(args["shared_file"], os.O_RDWR | os.O_NOFOLLOW)
        with os.fdopen(fd, "r+") as shared:
            if shared.read(256) == args["challenge"]:
                shared.seek(0)
                shared.write(args["challenge"] + ":guest")
                shared.truncate()
                shared.flush()
                result["shared_file"] = True
                result["shared_file_status"] = "ok"
            else:
                result["shared_file_status"] = "mismatch"
    except FileNotFoundError:
        result["shared_file_status"] = "missing"
    except PermissionError:
        result["shared_file_status"] = "readonly"
    except OSError as exc:
        if exc.errno in (errno.EROFS, errno.EACCES, errno.EPERM):
            result["shared_file_status"] = "readonly"
        else:
            result["shared_file_status"] = "error"

if args["stage"] in ("network", "terminal-egress"):
    result["egress"] = probe("/egress")
if args["stage"] == "network":
    result["dns"] = probe("/dns")

print(json.dumps(result))
