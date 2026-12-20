import importlib.util
import json
from pathlib import Path
import tempfile
import unittest


def load_mod():
    path = Path(__file__).with_name("guest-set-claude-mode.py")
    spec = importlib.util.spec_from_file_location("guest_set_claude_mode", path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class SetClaudeModeTests(unittest.TestCase):
    def test_preserves_unrelated_keys_and_syncs_editor_settings(self):
        mod = load_mod()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            managed = root / "managed-settings.json"
            editor = root / "Machine" / "settings.json"
            editor.parent.mkdir(parents=True)
            managed.write_text(
                json.dumps(
                    {
                        "permissions": {"defaultMode": "bypassPermissions", "allow": ["Read"]},
                        "tui": "fullscreen",
                        "channelsEnabled": True,
                        "customKey": {"keep": 42},
                    }
                ),
                encoding="utf-8",
            )
            editor.write_text(
                json.dumps(
                    {
                        "claudeCode.allowDangerouslySkipPermissions": True,
                        "claudeCode.initialPermissionMode": "bypassPermissions",
                        "editor.fontSize": 14,
                    }
                ),
                encoding="utf-8",
            )
            actual = mod.update_claude_mode("acceptEdits", managed, [editor])
            self.assertEqual(actual, "acceptEdits")
            saved = json.loads(managed.read_text(encoding="utf-8"))
            self.assertEqual(saved["permissions"]["defaultMode"], "acceptEdits")
            self.assertEqual(saved["permissions"]["allow"], ["Read"])
            self.assertEqual(saved["customKey"], {"keep": 42})
            self.assertTrue(saved["channelsEnabled"])

            esaved = json.loads(editor.read_text(encoding="utf-8"))
            self.assertEqual(esaved["claudeCode.initialPermissionMode"], "acceptEdits")
            self.assertFalse(esaved["claudeCode.allowDangerouslySkipPermissions"])
            self.assertEqual(esaved["editor.fontSize"], 14)

            with self.assertRaises(ValueError):
                mod.update_claude_mode("invalidMode", managed, [editor])


if __name__ == "__main__":
    unittest.main()
