#!/usr/bin/env python3
"""Atomically update Claude Code managed permission policy and code-server defaults.

Preserves all unrelated keys in /etc/claude-code/managed-settings.json and
code-server's Machine/settings.json, reads back the saved value, and prints the
verified defaultMode to stdout.
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import sys
import tempfile

VALID_MODES = ("acceptEdits", "default", "bypassPermissions")


def atomic_write_json(path: Path, data: dict, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(data, fh, indent=2, ensure_ascii=False)
            fh.write("\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, path)
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def load_json_object(path: Path) -> dict:
    if not path.exists():
        return {}
    raw = path.read_text(encoding="utf-8").strip()
    if not raw:
        return {}
    parsed = json.loads(raw)
    if not isinstance(parsed, dict):
        raise ValueError(f"{path} must contain a JSON object")
    return parsed


def update_claude_mode(mode: str, managed_path: Path, editor_paths: list[Path] | None = None) -> str:
    if mode not in VALID_MODES:
        raise ValueError(f"unsupported mode {mode!r}; expected one of {', '.join(VALID_MODES)}")
    data = load_json_object(managed_path)
    perms = data.get("permissions")
    if not isinstance(perms, dict):
        perms = {}
    perms["defaultMode"] = mode
    data["permissions"] = perms
    data.setdefault("tui", "fullscreen")
    data.setdefault("channelsEnabled", True)
    atomic_write_json(managed_path, data, mode=0o644)

    for editor_path in editor_paths or []:
        if not editor_path.exists():
            continue
        edata = load_json_object(editor_path)
        edata["claudeCode.initialPermissionMode"] = mode
        edata["claudeCode.allowDangerouslySkipPermissions"] = mode == "bypassPermissions"
        atomic_write_json(editor_path, edata, mode=0o644)

    # Read back and verify persisted policy.
    verify = load_json_object(managed_path)
    actual = (verify.get("permissions") or {}).get("defaultMode")
    if actual != mode:
        raise RuntimeError(f"readback mismatch for {managed_path}: got {actual!r}, want {mode!r}")
    return actual


def default_editor_paths() -> list[Path]:
    paths: list[Path] = []
    home = os.environ.get("HOME")
    if home:
        paths.append(Path(home) / ".local" / "share" / "code-server" / "Machine" / "settings.json")
    sudo_user = os.environ.get("SUDO_USER")
    if sudo_user and sudo_user != "root":
        try:
            import pwd

            sudo_home = Path(pwd.getpwnam(sudo_user).pw_dir)
            candidate = sudo_home / ".local" / "share" / "code-server" / "Machine" / "settings.json"
            if candidate not in paths:
                paths.append(candidate)
        except KeyError:
            pass
    return paths


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1 or args[0] not in VALID_MODES:
        print("usage: set-claude-mode <acceptEdits|default|bypassPermissions>", file=sys.stderr)
        return 2
    mode = args[0]
    managed_path = Path(os.environ.get("CLAUDE_MANAGED_SETTINGS_PATH", "/etc/claude-code/managed-settings.json"))
    actual = update_claude_mode(mode, managed_path, default_editor_paths())
    print(actual)
    return 0


if __name__ == "__main__":
    sys.exit(main())
