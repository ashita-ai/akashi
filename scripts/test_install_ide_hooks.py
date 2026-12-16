"""Run the installer against disposable Claude settings and a synthetic project."""

import json
import os
import shlex
import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path


class InstallIDEHooksTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.project = self.root / "project with spaces"
        self.home = self.root / "developer's home $USER"
        self.settings = self.home / ".claude/settings.json"
        self.hooks = self.home / ".claude/hooks"
        self.key = self.home / ".akashi/hooks.key"
        self.env = self.project / ".env"
        self.installer = self.project / "scripts/install-ide-hooks.sh"
        self.installer.parent.mkdir(parents=True)
        shutil.copyfile(Path(__file__).with_name(self.installer.name), self.installer)
        source = self.project / ".claude/hooks/akashi-hook.sh"
        source.parent.mkdir(parents=True)
        source.write_text("#!/bin/sh\nexit 0\n")
        self.home.mkdir()

    def install(self, *, success=True):
        result = subprocess.run(
            ["bash", "-x", str(self.installer)],
            cwd=self.root,
            env={"HOME": str(self.home), "PATH": os.environ["PATH"]},
            capture_output=True,
            text=True,
        )
        output = result.stdout + result.stderr
        if self.key.is_file():
            for part in self.key.read_text().splitlines():
                if part:
                    self.assertNotIn(part, output)
        self.assertEqual(result.returncode == 0, success, output)
        return result.stdout

    def test_first_run_is_private_and_repeatable_without_env(self):
        output = self.install()
        self.assertFalse(self.env.exists())
        self.assertIn("make install-hooks", output)
        key = self.key.read_text()
        self.assertRegex(key, r"^[a-f0-9]{64}$")
        self.assertEqual(stat.S_IMODE(self.key.stat().st_mode), 0o600)
        script = self.hooks / "akashi-hook.sh"
        self.assertTrue(os.access(script, os.X_OK))
        original = self.settings.read_bytes()
        hooks = json.loads(original)["hooks"]
        self.assertEqual(set(hooks), {"SessionStart", "PreToolUse", "PostToolUse"})
        root = Path(__file__).resolve().parents[1]
        example = json.loads((root / ".claude/settings.json.example").read_text())["hooks"]
        cursor = json.loads((root / ".cursor/hooks.json").read_text())["hooks"]
        for name, entries in hooks.items():
            entry = entries[0]
            target = entry["hooks"][0]
            self.assertEqual(target["command"], shlex.quote(str(script)))
            target["command"] = example[name][0]["hooks"][0]["command"]
            cursor_entry = cursor[name[0].lower() + name[1:]][0]
            self.assertEqual(entry.get("matcher"), cursor_entry.get("matcher"))
            self.assertEqual(target["timeout"], cursor_entry["timeout"])
        self.assertEqual(hooks, example)
        self.install()
        self.assertEqual(self.key.read_text(), key)
        self.assertEqual(self.settings.read_bytes(), original)

    def test_compose_sync_replaces_or_appends_without_exposing_key(self):
        self.key.parent.mkdir()
        self.key.write_text("local&key|with$literal\n")
        self.env.write_bytes(b"# keep\r\nOTHER=untouched\r\nAKASHI_HOOKS_API_KEY=old\r\n")
        output = self.install()
        self.assertIn("docker compose -f docker-compose.complete.yml up -d --no-deps --force-recreate akashi", output)
        self.assertNotIn("compose restart", output)
        self.assertEqual(
            self.env.read_bytes(),
            b"# keep\r\nOTHER=untouched\r\nAKASHI_HOOKS_API_KEY='local&key|with$literal'\r\n",
        )
        self.env.write_text("OTHER=kept")
        self.install()
        first = self.env.read_text()
        self.assertTrue(first.startswith("OTHER=kept\n"))
        self.assertIn("AKASHI_HOOKS_API_KEY='local&key|with$literal'\n", first)
        self.install()
        self.assertEqual(self.env.read_text(), first)

    def test_syncs_env_cloud_alongside_env_without_exposing_key(self):
        self.key.parent.mkdir()
        self.key.write_text("cloud-secret-value\n")
        env_cloud = self.project / ".env.cloud"
        env_cloud.write_text("DATABASE_URL=postgres://example\nAKASHI_HOOKS_API_KEY=stale\n")
        output = self.install()
        self.assertIn("synced AKASHI_HOOKS_API_KEY in .env.cloud", output)
        self.assertIn("--env-file .env.cloud", output)
        self.assertEqual(
            env_cloud.read_text(),
            "DATABASE_URL=postgres://example\nAKASHI_HOOKS_API_KEY=cloud-secret-value\n",
        )
        # Re-running is idempotent.
        self.install()
        self.assertEqual(
            env_cloud.read_text(),
            "DATABASE_URL=postgres://example\nAKASHI_HOOKS_API_KEY=cloud-secret-value\n",
        )

    def test_rejects_multiline_key_before_editing_env(self):
        self.key.parent.mkdir()
        self.key.write_text("fake-key\nOTHER=malformed\n")
        self.env.write_text("OTHER=original\n")
        self.install(success=False)
        self.assertEqual(self.env.read_text(), "OTHER=original\n")

    def test_stale_cleanup_alone_persists_without_losing_other_settings(self):
        self.install()
        settings = json.loads(self.settings.read_text())
        settings["theme"] = "dark"
        other = {"type": "command", "command": "notify"}
        stale = self.hooks / "akashi-trace-reminder.sh"
        stale.touch()
        settings["hooks"]["Stop"] = [
            {"hooks": [{"command": str(stale)}]},
            {"matcher": "custom", "hooks": [other, {"command": shlex.quote(str(stale))}]},
            {"hooks": []},
        ]
        self.settings.write_text(json.dumps(settings))
        self.install()
        self.assertFalse(stale.exists())
        settings["hooks"]["Stop"] = [{"matcher": "custom", "hooks": [other]}, {"hooks": []}]
        self.assertEqual(json.loads(self.settings.read_text()), settings)

    def test_legacy_command_quoting_and_matcher_only_change_akashi(self):
        self.install()
        settings = json.loads(self.settings.read_text())
        entry = settings["hooks"]["PreToolUse"][0]
        old = "Bash|Edit|Write|MultiEdit"
        entry["matcher"] = old
        entry["hooks"][0]["command"] = str(self.hooks / "akashi-hook.sh")
        other = {"type": "command", "command": "notify", "timeout": 8}
        entry["hooks"].append(other)
        self.settings.write_text(json.dumps(settings))
        self.install()
        pre = json.loads(self.settings.read_text())["hooks"]["PreToolUse"]
        self.assertEqual(len(pre), 2)
        self.assertIn({"matcher": old, "hooks": [other]}, pre)
        own = next(e for e in pre if e["matcher"] == "Edit|Write|MultiEdit")
        self.assertEqual(len(own["hooks"]), 1)
        self.assertEqual(shlex.split(own["hooks"][0]["command"]), [str(self.hooks / "akashi-hook.sh")])

    def test_symlinked_dotfiles_keep_their_links(self):
        self.settings.parent.mkdir()
        settings_target = self.root / "dotfiles.json"
        settings_target.write_text('{"theme": "dark"}')
        self.settings.symlink_to(settings_target)
        env_target = self.root / "local.env"
        env_target.write_text("OTHER=value\n")
        self.env.symlink_to(env_target)
        self.install()
        self.assertTrue(self.settings.is_symlink())
        self.assertTrue(self.env.is_symlink())
        self.assertEqual(json.loads(settings_target.read_text())["theme"], "dark")
        self.assertIn("SessionStart", json.loads(settings_target.read_text())["hooks"])
        self.assertIn("AKASHI_HOOKS_API_KEY=" + self.key.read_text(), env_target.read_text())

    def test_invalid_settings_are_never_overwritten(self):
        self.settings.parent.mkdir()
        self.settings.write_text('{"hooks":')
        self.install(success=False)
        self.assertEqual(self.settings.read_text(), '{"hooks":')


if __name__ == "__main__":
    unittest.main()
