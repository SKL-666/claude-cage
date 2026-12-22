#!/usr/bin/env python3
"""Sync read-only host AGENTS.md and portable skills into guest CLI homes.

Filters out host-only skills (cua-driver, macOS /Users/<name>/ paths,
/Library/Application Support/, osascript) and symlink escapes outside the
read-only mount. Never modifies mounted host directories.
"""
from __future__ import annotations

import argparse
import os
from pathlib import Path
import re
import stat
import sys

DEFAULT_AGENT_KIT_DIR = Path("/mnt/host-agent-kit/shared")
DEFAULT_SKILLS_DIR = Path("/mnt/host-skills")

HOST_ONLY_SKILL_NAMES = {"cua-driver"}
HOST_PATH_PATTERNS = (
    re.compile(r"(?<![A-Za-z0-9_])/Users/[^/\s'\"`)]+/"),
    re.compile(r"/Library/Application Support/"),
    re.compile(r"~/Library/"),
    re.compile(r"/Applications/"),
    re.compile(r"\bosascript\b"),
    re.compile(r"\bcua-driver\b", re.IGNORECASE),
    re.compile(r"\bpbcopy\b"),
    re.compile(
        r"(?:/usr/bin/security\b|\bsecurity\s+(?:find|add|delete|dump|unlock|lock|create|list|show|import|export)"
        r"(?:-(?:generic-password|internet-password|keychain|keychains|certificates|identity|cms|db))?\b)"
    ),
)
TEXT_EXTENSIONS = {
    ".md", ".txt", ".json", ".yaml", ".yml", ".toml", ".sh", ".bash", ".zsh",
    ".py", ".js", ".mjs", ".cjs", ".ts", ".applescript",
}
SECRET_FILE_NAMES = {
    "cc-switch.db", "auth.json", "credentials.json", ".credentials.json",
    "id_rsa", "id_ed25519", ".env",
}
MANAGED_AGENT_KIT_PREFIX = str(DEFAULT_AGENT_KIT_DIR) + os.sep
MANAGED_SKILLS_PREFIX = str(DEFAULT_SKILLS_DIR) + os.sep
MAX_SCAN_BYTES = 256 * 1024


def is_within(child: Path, root: Path, allow_equal: bool = True) -> bool:
    try:
        rel = child.resolve(strict=True).relative_to(root.resolve(strict=True))
        return allow_equal or rel != Path(".")
    except (OSError, ValueError):
        return False


def _is_rejected_target(target: Path, resolved_root: Path) -> bool:
    try:
        rel = target.relative_to(resolved_root)
    except ValueError:
        return True
    if not rel.parts:
        return True
    if rel.parts[0].lower() in HOST_ONLY_SKILL_NAMES:
        return True
    return any(part.lower() in (".git", "node_modules", "__pycache__") for part in rel.parts)


def _scan_text_file(fp: Path, *names: str) -> tuple[bool, str]:
    check_text = False
    for n in names:
        if n.lower() in SECRET_FILE_NAMES:
            return True, f"secret-like file rejected: {n}"
        ext = Path(n).suffix.lower()
        if ext == "" or ext in TEXT_EXTENSIONS:
            check_text = True
    if not check_text:
        return False, ""
    try:
        raw = fp.read_bytes()[:MAX_SCAN_BYTES]
        if b"\x00" in raw:
            return False, ""
        text = raw.decode("utf-8", errors="ignore")
    except OSError:
        return True, f"unreadable skill file: {fp.name}"
    for pat in HOST_PATH_PATTERNS:
        if pat.search(text):
            return True, f"host-specific reference matched in {names[0]}"
    return False, ""


def _scan_skill_dir(cur: Path, resolved_root: Path, visited: set[Path]) -> tuple[bool, str]:
    if cur in visited or len(visited) > 32:
        return True, f"symlink cycle detected: {cur.name}"
    visited.add(cur)
    try:
        for p in cur.iterdir():
            name = p.name
            if name.lower() in SECRET_FILE_NAMES:
                return True, f"secret-like file rejected: {name}"
            try:
                lst = os.lstat(p)
            except OSError:
                return True, f"unreadable entry: {name}"
            if stat.S_ISLNK(lst.st_mode):
                try:
                    target = p.resolve(strict=True)
                    st = os.stat(target)
                except OSError:
                    return True, f"broken symlink: {name}"
                if _is_rejected_target(target, resolved_root):
                    return True, f"internal symlink escapes or targets excluded skill: {name}"
                if stat.S_ISDIR(st.st_mode):
                    skip, reason = _scan_skill_dir(target, resolved_root, visited)
                    if skip:
                        return True, reason
                elif stat.S_ISREG(st.st_mode):
                    skip, reason = _scan_text_file(target, name, target.name)
                    if skip:
                        return True, reason
                else:
                    return True, f"non-regular special file rejected: {name}"
                continue
            if stat.S_ISDIR(lst.st_mode):
                if name.lower() in (".git", "node_modules", "__pycache__"):
                    continue
                skip, reason = _scan_skill_dir(p, resolved_root, visited)
                if skip:
                    return True, reason
            elif stat.S_ISREG(lst.st_mode):
                skip, reason = _scan_text_file(p, name)
                if skip:
                    return True, reason
            else:
                return True, f"non-regular special file rejected: {name}"
    finally:
        visited.discard(cur)
    return False, ""


def skill_is_host_only(skill_dir: Path, skills_root: Path) -> tuple[bool, str]:
    name = skill_dir.name.lower()
    if name in HOST_ONLY_SKILL_NAMES:
        return True, f"excluded host-only skill: {skill_dir.name}"
    if not is_within(skill_dir, skills_root, allow_equal=False):
        return True, f"symlink escapes skills root: {skill_dir.name}"
    resolved_root = skills_root.resolve(strict=True)
    resolved_skill = skill_dir.resolve(strict=True)
    if _is_rejected_target(resolved_skill, resolved_root):
        return True, f"excluded host-only skill target: {skill_dir.name}"
    return _scan_skill_dir(resolved_skill, resolved_root, set())


def _is_managed_target(raw_target: str, prefixes: tuple[str, ...]) -> bool:
    return any(raw_target.startswith(p) for p in prefixes if p)


def ensure_symlink(
    link_path: Path,
    target: Path,
    force: bool = False,
    managed_prefixes: tuple[str, ...] = (),
    conflicts: list[str] | None = None,
) -> bool:
    link_path.parent.mkdir(parents=True, exist_ok=True)
    if link_path.is_symlink():
        try:
            raw_target = os.readlink(link_path)
            if raw_target == str(target):
                return False
        except OSError:
            raw_target = ""
        # Preserve pre-existing user symlinks unless --force or already managed by us.
        if not force and not _is_managed_target(raw_target, managed_prefixes):
            if conflicts is not None:
                conflicts.append(f"{link_path} -> {raw_target}")
            return False
        link_path.unlink()
    elif link_path.exists():
        if not force:
            if conflicts is not None:
                conflicts.append(f"{link_path} (existing file)")
            return False
        if link_path.is_dir():
            if conflicts is not None:
                conflicts.append(f"{link_path} (existing directory)")
            return False
        link_path.unlink()
    link_path.symlink_to(target)
    return True


def prune_stale_links(dest_paths: list[Path], prefixes: tuple[str, ...], active_names: set[str] | None = None) -> int:
    removed = 0
    for entry in dest_paths:
        if not entry.is_symlink():
            continue
        if active_names is not None and entry.name in active_names:
            continue
        try:
            raw_target = os.readlink(entry)
        except OSError:
            continue
        if _is_managed_target(raw_target, prefixes):
            try:
                entry.unlink()
                removed += 1
            except OSError:
                pass
    return removed


def prune_stale_skill_links(dest_skills_dir: Path, skills_root: Path, active_names: set[str]) -> int:
    if not dest_skills_dir.is_dir():
        return 0
    prefixes = (
        str(skills_root) + os.sep,
        (str(skills_root.resolve()) + os.sep) if skills_root.exists() else "",
        MANAGED_SKILLS_PREFIX,
    )
    return prune_stale_links(list(dest_skills_dir.iterdir()), prefixes, active_names)


def sync_agent_kit(agent_kit_dir: Path, skills_dir: Path, home: Path, force: bool = False) -> dict:
    summary = {
        "agents_md_linked": [],
        "skills_linked": [],
        "skills_skipped": {},
        "conflicts": [],
        "stale_removed": 0,
    }
    agent_kit_prefixes = (
        str(agent_kit_dir) + os.sep,
        (str(agent_kit_dir.resolve()) + os.sep) if agent_kit_dir.exists() else "",
        MANAGED_AGENT_KIT_PREFIX,
    )
    skills_prefixes = (
        str(skills_dir) + os.sep,
        (str(skills_dir.resolve()) + os.sep) if skills_dir.exists() else "",
        MANAGED_SKILLS_PREFIX,
    )
    agent_targets = [
        home / ".claude" / "CLAUDE.md",
        home / ".codex" / "AGENTS.md",
        home / ".gemini" / "AGENTS.md",
    ]
    if (home / ".gemini" / "config").is_dir():
        agent_targets.append(home / ".gemini" / "config" / "AGENTS.md")
    else:
        cfg_agents = home / ".gemini" / "config" / "AGENTS.md"
        if cfg_agents.is_symlink():
            agent_targets.append(cfg_agents)

    agents_src = agent_kit_dir / "AGENTS.md"
    if agents_src.is_file() and is_within(agents_src, agent_kit_dir):
        for dst in agent_targets:
            if ensure_symlink(dst, agents_src, force=force, managed_prefixes=agent_kit_prefixes, conflicts=summary["conflicts"]):
                summary["agents_md_linked"].append(str(dst))
    else:
        # Remove dangling managed AGENTS.md/CLAUDE.md symlinks when unmounted / toggled off.
        summary["stale_removed"] += prune_stale_links(agent_targets, agent_kit_prefixes, active_names=None)

    dest_skill_roots = [
        home / ".claude" / "skills",
        home / ".codex" / "skills",
        home / ".gemini" / "skills",
    ]
    active_names: set[str] = set()
    if skills_dir.is_dir():
        for entry in sorted(skills_dir.iterdir(), key=lambda p: p.name):
            if entry.name.startswith(".") or not entry.is_dir():
                continue
            if not (entry / "SKILL.md").is_file():
                continue
            skip, reason = skill_is_host_only(entry, skills_dir)
            if skip:
                summary["skills_skipped"][entry.name] = reason
                continue
            active_names.add(entry.name)
            for dst_root in dest_skill_roots:
                ensure_symlink(
                    dst_root / entry.name,
                    entry,
                    force=force,
                    managed_prefixes=skills_prefixes,
                    conflicts=summary["conflicts"],
                )
            summary["skills_linked"].append(entry.name)
    # Always prune dangling managed skill symlinks, even when skills_dir is unmounted.
    for dst_root in dest_skill_roots:
        if dst_root.is_dir():
            summary["stale_removed"] += prune_stale_links(list(dst_root.iterdir()), skills_prefixes, active_names)
    return summary


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="Sync read-only host AGENTS.md and portable skills.")
    parser.add_argument("--agent-kit-dir", type=Path, default=DEFAULT_AGENT_KIT_DIR)
    parser.add_argument("--skills-dir", type=Path, default=DEFAULT_SKILLS_DIR)
    parser.add_argument("--home", type=Path, default=Path.home())
    parser.add_argument("--force", action="store_true")
    parser.add_argument("--quiet", action="store_true")
    ns = parser.parse_args(argv)
    summary = sync_agent_kit(ns.agent_kit_dir, ns.skills_dir, ns.home, force=ns.force)
    if not ns.quiet and (summary["agents_md_linked"] or summary["skills_linked"] or summary["stale_removed"]):
        print(
            f"synced AGENTS.md ({len(summary['agents_md_linked'])}), "
            f"skills ({len(summary['skills_linked'])}), "
            f"skipped ({len(summary['skills_skipped'])}), "
            f"pruned ({summary['stale_removed']})"
        )
    return 0


if __name__ == "__main__":
    sys.exit(main())
