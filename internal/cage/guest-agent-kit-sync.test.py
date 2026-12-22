import importlib.util
import os
from pathlib import Path
import tempfile
import unittest


def load_sync_module():
    path = Path(__file__).with_name("guest-agent-kit-sync.py")
    spec = importlib.util.spec_from_file_location("guest_agent_kit_sync", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class GuestAgentKitSyncTests(unittest.TestCase):
    def test_sync_links_agents_md_and_filters_host_only_skills(self):
        mod = load_sync_module()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            agent_kit = root / "ro-agent-kit"
            skills = root / "ro-skills"
            home = root / "guest-home"
            outside = root / "outside-secret"
            for d in (agent_kit, skills, home / ".gemini" / "config", outside):
                d.mkdir(parents=True, exist_ok=True)
            (agent_kit / "AGENTS.md").write_text("# Global Rules\n", encoding="utf-8")
            (outside / "secret.txt").write_text("do not read\n", encoding="utf-8")

            # Portable skill (should be linked to all 3 CLI homes)
            portable = skills / "orchestration"
            portable.mkdir()
            (portable / "SKILL.md").write_text("# Portable Skill\nPure text instructions.\n", encoding="utf-8")

            # Host-only: cua-driver (must be filtered out)
            cua = skills / "cua-driver"
            cua.mkdir()
            (cua / "SKILL.md").write_text("# Host GUI driver\n", encoding="utf-8")

            # Host-only: contains /Users/alice/ absolute path (must be filtered out)
            mac_skill = skills / "multi-agent-dispatch"
            mac_skill.mkdir()
            (mac_skill / "SKILL.md").write_text(
                "Run python3 /Users/alice/.cc-switch/skills/multi-agent-dispatch/run.py\n",
                encoding="utf-8",
            )

            # Host-only: symlink escaping skills root (must be filtered out)
            escape = skills / "bad-escape"
            escape.mkdir()
            (escape / "SKILL.md").write_text("# Escape\n", encoding="utf-8")
            (escape / "leak.txt").symlink_to(outside / "secret.txt")

            summary = mod.sync_agent_kit(agent_kit, skills, home)
            self.assertEqual(summary["skills_linked"], ["orchestration"])
            self.assertIn("cua-driver", summary["skills_skipped"])
            self.assertIn("multi-agent-dispatch", summary["skills_skipped"])
            self.assertIn("bad-escape", summary["skills_skipped"])

            # Verify AGENTS.md symlinked into Claude, Codex, Gemini
            for expected in (
                home / ".claude" / "CLAUDE.md",
                home / ".codex" / "AGENTS.md",
                home / ".gemini" / "AGENTS.md",
                home / ".gemini" / "config" / "AGENTS.md",
            ):
                self.assertTrue(expected.is_symlink(), f"missing symlink {expected}")
                self.assertEqual(expected.resolve(), (agent_kit / "AGENTS.md").resolve())

            # Verify portable skill linked, host-only skills absent
            for cli in (".claude", ".codex", ".gemini"):
                self.assertTrue((home / cli / "skills" / "orchestration").is_symlink())
                self.assertFalse((home / cli / "skills" / "cua-driver").exists())
                self.assertFalse((home / cli / "skills" / "multi-agent-dispatch").exists())
                self.assertFalse((home / cli / "skills" / "bad-escape").exists())

            # If a previously synced skill becomes host-only, stale symlinks are pruned
            (portable / "SKILL.md").write_text("Now calls /Users/alice/tool\n", encoding="utf-8")
            summary2 = mod.sync_agent_kit(agent_kit, skills, home)
            self.assertEqual(summary2["skills_linked"], [])
            self.assertEqual(summary2["stale_removed"], 3)
            for cli in (".claude", ".codex", ".gemini"):
                self.assertFalse(os.path.lexists(home / cli / "skills" / "orchestration"))

    def test_preserves_local_non_symlink_agents_md(self):
        mod = load_sync_module()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            agent_kit = root / "ro-agent-kit"
            skills = root / "ro-skills"
            home = root / "guest-home"
            agent_kit.mkdir()
            skills.mkdir()
            (home / ".claude").mkdir(parents=True)
            (agent_kit / "AGENTS.md").write_text("# Host\n", encoding="utf-8")
            local_file = home / ".claude" / "CLAUDE.md"
            local_file.write_text("# Local Override\n", encoding="utf-8")

            mod.sync_agent_kit(agent_kit, skills, home)
            self.assertFalse(local_file.is_symlink())
            self.assertEqual(local_file.read_text(encoding="utf-8"), "# Local Override\n")

    def test_preserves_existing_user_symlink_and_prunes_unmounted_managed_links(self):
        mod = load_sync_module()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            agent_kit = root / "ro-agent-kit"
            skills = root / "ro-skills"
            home = root / "guest-home"
            user_target = root / "user-custom.md"
            user_target.write_text("# User\n", encoding="utf-8")
            user_skill = root / "user-skill"
            user_skill.mkdir()
            agent_kit.mkdir()
            skills.mkdir()
            (home / ".claude" / "skills").mkdir(parents=True)
            (home / ".codex").mkdir(parents=True)
            (agent_kit / "AGENTS.md").write_text("# Host\n", encoding="utf-8")

            # Existing user symlink must NOT be overwritten when force=False.
            user_link = home / ".claude" / "CLAUDE.md"
            user_link.symlink_to(user_target)
            user_skill_link = home / ".claude" / "skills" / "my-skill"
            user_skill_link.symlink_to(user_skill)

            # Managed symlink in codex should be created, then pruned when unmounted.
            summary = mod.sync_agent_kit(agent_kit, skills, home, force=False)
            self.assertEqual(os.readlink(user_link), str(user_target))
            self.assertTrue(summary["conflicts"])
            self.assertEqual((home / ".codex" / "AGENTS.md").resolve(), (agent_kit / "AGENTS.md").resolve())

            # Simulate unmounted skills & agent-kit dirs (toggle off).
            dangling_skill = home / ".claude" / "skills" / "old-managed"
            dangling_skill.symlink_to(skills / "old-managed")
            (agent_kit / "AGENTS.md").unlink()
            skills.rmdir()
            summary_off = mod.sync_agent_kit(agent_kit, skills, home, force=False)
            self.assertGreaterEqual(summary_off["stale_removed"], 2)
            self.assertFalse(os.path.lexists(home / ".codex" / "AGENTS.md"))
            self.assertFalse(os.path.lexists(dangling_skill))
            # User symlinks remain untouched.
            self.assertEqual(os.readlink(user_link), str(user_target))
            self.assertEqual(os.readlink(user_skill_link), str(user_skill))

    def test_security_regex_and_symlink_skills(self):
        mod = load_sync_module()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            agent_kit = root / "ro-agent-kit"
            skills = root / "ro-skills"
            home = root / "guest-home"
            for d in (agent_kit, skills, home):
                d.mkdir(parents=True, exist_ok=True)

            web_sec = skills / "web-sec"
            web_sec.mkdir()
            (web_sec / "SKILL.md").write_text("Follow web security best practices.\n", encoding="utf-8")

            for name, body in {
                "kc-find": "security find-generic-password -s demo\n",
                "kc-bin": "Invoke /usr/bin/security list-keychains\n",
                "kc-cert": "Run security find-certificate -c dev\n",
                "kc-unlock": "Run security unlock-keychain login.keychain-db\n",
                "kc-import": "Run security import cert.p12 -k tmp.keychain\n",
                "kc-export": "security export -t certs -o archive.pem\n",
            }.items():
                d = skills / name
                d.mkdir()
                (d / "SKILL.md").write_text(body, encoding="utf-8")

            cua = skills / "cua-driver"
            cua.mkdir()
            (cua / "SKILL.md").write_text("# Plain helper\n", encoding="utf-8")
            smuggled = skills / "smuggled-cua"
            smuggled.mkdir()
            (smuggled / "SKILL.md").write_text("# Wrapper\n", encoding="utf-8")
            (smuggled / "helper").symlink_to(cua)

            shared = skills / "_shared"
            shared.mkdir()
            (shared / "safe.md").write_text("safe shared doc\n", encoding="utf-8")
            real_skill = skills / "real-skill"
            real_skill.mkdir()
            (real_skill / "SKILL.md").write_text("# Real\n", encoding="utf-8")
            (real_skill / "safe.md").symlink_to(shared / "safe.md")
            (skills / "alias-skill").symlink_to(real_skill)

            bad_ref = skills / "_host.md"
            bad_ref.write_text("uses /Users/alice/tool\n", encoding="utf-8")
            bad_internal = skills / "bad-internal"
            bad_internal.mkdir()
            (bad_internal / "SKILL.md").write_text("# Bad\n", encoding="utf-8")
            (bad_internal / "leak.md").symlink_to(bad_ref)

            cycle = skills / "cycle-skill"
            cycle.mkdir()
            (cycle / "SKILL.md").write_text("# Cycle\n", encoding="utf-8")
            (cycle / "self").symlink_to(cycle)

            summary = mod.sync_agent_kit(agent_kit, skills, home)
            self.assertIn("web-sec", summary["skills_linked"])
            self.assertIn("alias-skill", summary["skills_linked"])
            self.assertIn("real-skill", summary["skills_linked"])
            for skipped in ("kc-find", "kc-bin", "kc-cert", "kc-unlock", "kc-import", "kc-export", "cua-driver", "smuggled-cua", "bad-internal", "cycle-skill"):
                self.assertIn(skipped, summary["skills_skipped"])


if __name__ == "__main__":
    unittest.main()
