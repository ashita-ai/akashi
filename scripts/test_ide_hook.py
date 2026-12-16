"""Exercise the installed single-file IDE hook with local Git and curl stand-ins."""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
HOOK = ROOT / ".claude/hooks/akashi-hook.sh"
CURSOR = ROOT / ".cursor/hooks/akashi-hook.sh"
CONTINUE = {"continue": True, "suppressOutput": True}


class IDEHookTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.capture = self.home / "request.json"
        self.env = {
            "HOME": str(self.home),
            "PATH": os.pathsep.join((str(self.home), os.path.dirname(sys.executable), os.defpath)),
            "AKASHI_URL": "http://127.0.0.1:1",
            "AKASHI_API_KEY": "agent-one:dummy-token",
        }
        self.stub("git", """#!/bin/bash
case "$3" in
  remote) printf '%s' "$REMOTE" ;;
  log) printf '%s' "$SUBJECT" ;;
  *) exit 1 ;;
esac
""")
        self.stub("curl", """#!/usr/bin/env python3
import json, os, pathlib, sys
args = sys.argv[1:]
headers = pathlib.Path(args[args.index('-H') + 1][1:]).read_text()
assert args[args.index('-d') + 1] == '@-'
record = dict(headers=headers, args=args, body=json.load(sys.stdin))
pathlib.Path('request.json').write_text(json.dumps(record))
if os.getenv('STATUS') == 'offline':
    sys.exit(7)
print('{"continue":true,"systemMessage":"server reply"}')
print('__AKASHI_STATUS__' + os.getenv('STATUS', '200'), end='')
""")

    def stub(self, name, source):
        target = self.home / name
        target.write_text(source)
        target.chmod(0o700)

    def hook(self, event, script=HOOK, **env):
        self.capture.unlink(missing_ok=True)
        result = subprocess.run(
            ["/bin/bash", str(script)], cwd=self.home, text=True, capture_output=True, timeout=10,
            input=json.dumps(event) if not isinstance(event, str) else event,
            env={**self.env, **env},
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.request = json.loads(self.capture.read_text()) if self.capture.exists() else None
        self.errors = result.stderr
        return json.loads(result.stdout)

    def test_edit_gate_omits_file_contents_large_inputs_and_session_metadata(self):
        event = {
            "hook_event_name": "PreToolUse", "tool_name": "Edit", "cwd": str(self.home),
            "agent_id": "wrong", "session_id": "private", "transcript_path": "private",
            "tool_input": {"file_path": "private", "new_string": "private" * 100000},
            "tool_response": {"stdout": "private"}, "repo_url": "https://private@host/wrong.git",
        }
        reply = self.hook(event, REMOTE="https://user:password@host/team/example.git?token=private#private")
        self.assertEqual(reply["systemMessage"], "server reply")
        self.assertEqual(self.request["body"], {
            "tool_name": "Edit", "agent_id": "agent-one", "cwd": str(self.home), "repo_url": "example.git",
        })
        self.assertTrue(self.request["args"][-1].endswith("/hooks/pre-tool-use"))

    def test_cursor_check_strips_tool_response_and_mcp_arguments(self):
        self.assertTrue(CURSOR.samefile(HOOK))
        self.hook({"hook_event_name": "postToolUse", "tool_name": "mcp__akashi__akashi_check",
                   "cwd": str(self.home), "tool_response": {"content": ["private"]},
                   "tool_input": {"query": "private"}}, CURSOR, AKASHI_API_KEY="dummy-bare-secret")
        self.assertEqual(self.request["body"], {"tool_name": "mcp__akashi__akashi_check"})

    def test_trace_and_session_send_only_project_information_to_remote(self):
        event = {"cwd": str(self.home), "tool_name": "mcp__akashi__akashi_trace",
                 "tool_input": {"outcome": "private"}, "tool_response": "secret", "session_id": "private"}
        options = dict(AKASHI_URL="https://akashi.invalid/", REMOTE="git@host:team/widget.git")
        self.hook(event, AKASHI_HOOK_EVENT="sessionStart", **options)
        self.assertEqual(self.request["body"], {"repo_url": "widget.git"})
        self.assertTrue(self.request["args"][-1].endswith("/hooks/session-start"))
        self.hook(event, AKASHI_HOOK_EVENT="PostToolUse", **options)
        self.assertEqual(self.request["body"], {
            "tool_name": "mcp__akashi__akashi_trace", "repo_url": "widget.git", "agent_id": "agent-one",
        })

    def test_unrelated_commands_invalid_input_and_unmatched_events_make_no_request(self):
        for command in ("cat private", 'echo "git commit -m private"', "git status", 42):
            self.assertEqual(self.hook({"hook_event_name": "PostToolUse", "tool_name": "Bash",
                                       "tool_input": {"command": command}}), CONTINUE)
            self.assertIsNone(self.request)
        for event in ("bad JSON", None, {"hook_event_name": "afterFileEdit", "edits": ["private"]}):
            self.assertEqual(self.hook(event), CONTINUE)
            self.assertIsNone(self.request)

    def test_git_commit_sends_subject_without_other_shell_commands(self):
        self.hook({"hook_event_name": "PostToolUse", "tool_name": "Bash", "cwd": str(self.home),
                   "tool_input": {"command": "git add private && git commit --amend && echo private"},
                   "tool_response": {"stdout": "private"}}, SUBJECT="Fix the queue")
        self.assertEqual(self.request["body"]["tool_input"], {"command": 'git commit -m "Fix the queue"'})
        self.assertTrue(self.request["args"][-1].endswith("/hooks/post-tool-use"))
        self.assertNotIn("private", json.dumps(self.request))

    def test_fallback_commit_subject_omits_flags_body_and_substitutions(self):
        for command, marker in [
            ("TOKEN=private git  commit -a -m 'New title' -m 'private' && echo private", 'git commit -m "New title"'),
            ("git commit -m 'New title\n\nprivate'", 'git commit -m "New title"'),
            ('git commit -m "$(touch secret)"', "git commit"),
            ("git commit -m 'token=private'", "git commit"),
        ]:
            self.hook({"hook_event_name": "afterShellExecution", "command": command}, CURSOR)
            self.assertEqual(self.request["body"]["tool_input"], {"command": marker})
            self.assertFalse((self.home / "secret").exists())

    def test_no_failed_commit_or_literal_api_token(self):
        event = {"hook_event_name": "PostToolUse", "tool_name": "Bash",
                 "tool_input": {"command": "git commit -m 'literal dummy-token'"}}
        self.hook({**event, "tool_response": {"exit_code": 1}})
        self.assertIsNone(self.request)
        self.hook(event)
        self.assertEqual(self.request["body"]["tool_input"], {"command": "git commit"})
        self.assertNotIn("dummy-token", json.dumps(self.request))

    def test_key_precedence_and_403_edit_recovery(self):
        (self.home / ".akashi").mkdir()
        (self.home / ".akashi/hooks.key").write_text("file-key\n")
        event = {"hook_event_name": "preToolUse", "tool_name": "Write"}
        self.hook(event)
        self.assertIn("X-Akashi-Hook-Key: file-key", self.request["headers"])
        reply = self.hook(event, AKASHI_HOOKS_API_KEY="override-key", STATUS="403")
        self.assertIn("X-Akashi-Hook-Key: override-key", self.request["headers"])
        auth = reply["hookSpecificOutput"]
        self.assertEqual(auth["permissionDecision"], "deny")
        for text in (auth["permissionDecisionReason"], self.errors):
            self.assertIn("docker compose -f docker-compose.complete.yml up -d --no-deps --force-recreate akashi", text)
            self.assertNotIn("restart", text)
        self.assertNotIn("override-key", self.errors + json.dumps(reply) + json.dumps(self.request["args"]))

    def test_offline_check_is_private_and_agent_scoped(self):
        edit = {"hook_event_name": "PreToolUse", "tool_name": "MultiEdit"}
        check = {"hook_event_name": "PostToolUse", "tool_name": "mcp__akashi__akashi_check"}
        self.assertIn("hookSpecificOutput", self.hook(edit, STATUS="offline"))
        self.assertEqual(self.hook(check, STATUS="offline"), CONTINUE)
        self.assertEqual(self.hook(edit, STATUS="offline"), CONTINUE)
        self.assertIn("hookSpecificOutput", self.hook(edit, STATUS="offline", AKASHI_API_KEY="Agent-one:dummy"))
        self.hook(check, STATUS="offline", AKASHI_API_KEY="../unsafe:dummy")
        self.assertNotIn("agent_id", self.request["body"])

    def test_high_signal_scope_gates_architectural_files_and_skips_routine_edits(self):
        for routine in (
            "internal/compact/helper.go",
            "ui/src/components/Button.tsx",
            "internal/auth/hash_test.go",
            "migrations/118_add_index_test.go",
            "ui/src/pages/Conflicts.test.tsx",
            "scripts/test_ide_hook.py",
        ):
            event = {"hook_event_name": "PreToolUse", "tool_name": "Edit",
                     "cwd": str(self.home), "tool_input": {"file_path": routine}}
            reply = self.hook(event, AKASHI_HOOK_SCOPE="high-signal")
            self.assertEqual(reply, CONTINUE, routine)
            self.assertIsNone(self.request, routine)

        for high_signal in (
            "migrations/118_new_table.sql",
            "adrs/ADR-020-new-decision.md",
            "docs/decisions/001-storage.md",
            "ARCHITECTURE.md",
            "api/openapi.yaml",
            "internal/auth/tokens.go",
            "internal/server/middleware.go",
            "Dockerfile",
            ".github/workflows/ci.yml",
            ".greptile/config.json",
            "AGENTS.md",
            "go.mod",
        ):
            event = {"hook_event_name": "PreToolUse", "tool_name": "Edit",
                     "cwd": str(self.home), "tool_input": {"file_path": high_signal}}
            reply = self.hook(event, AKASHI_HOOK_SCOPE="high-signal")
            self.assertEqual(reply["systemMessage"], "server reply", high_signal)
            self.assertIsNotNone(self.request, high_signal)
            self.assertNotIn(high_signal, json.dumps(self.request["body"]))

    def test_hook_scope_file_fallback_and_env_override(self):
        (self.home / ".akashi").mkdir()
        (self.home / ".akashi/hook-scope").write_text("high-signal\n", encoding="utf-8")
        routine = {"hook_event_name": "PreToolUse", "tool_name": "Edit",
                   "cwd": str(self.home), "tool_input": {"file_path": "internal/compact/helper.go"}}
        self.assertEqual(self.hook(routine), CONTINUE)
        self.assertIsNone(self.request)
        # Explicit env var overrides ~/.akashi/hook-scope.
        reply = self.hook(routine, AKASHI_HOOK_SCOPE="all")
        self.assertEqual(reply["systemMessage"], "server reply")
        self.assertIsNotNone(self.request)

    def test_runtime_pause_flag_skips_requests_and_warns_once(self):
        (self.home / ".akashi").mkdir()
        (self.home / ".akashi/paused").write_text("", encoding="utf-8")
        sid = f"pause-test-{os.getpid()}-{id(self)}"
        edit = {"hook_event_name": "PreToolUse", "session_id": sid, "tool_name": "Edit",
                "cwd": str(self.home), "tool_input": {"file_path": "migrations/001.sql"}}
        self.assertEqual(self.hook(edit, STATUS="offline"), CONTINUE)
        self.assertIsNone(self.request)
        self.assertIn("Paused by", self.errors)
        # Second call in the same session stays quiet on stderr.
        self.assertEqual(self.hook(edit, STATUS="offline"), CONTINUE)
        self.assertEqual(self.errors, "")

        # Also respects ~/.claude/akashi-off.
        (self.home / ".akashi/paused").unlink()
        (self.home / ".claude").mkdir(exist_ok=True)
        (self.home / ".claude/akashi-off").write_text("", encoding="utf-8")
        sid2 = f"pause-claude-{os.getpid()}-{id(self)}"
        self.assertEqual(
            self.hook({"hook_event_name": "PreToolUse", "session_id": sid2, "tool_name": "Edit"}, STATUS="offline"),
            CONTINUE,
        )
        self.assertIn("akashi-off", self.errors)

    def test_http_5xx_distinguished_from_offline(self):
        edit = {"hook_event_name": "PreToolUse", "tool_name": "Edit"}
        reply = self.hook(edit, STATUS="502")
        reason = reply["hookSpecificOutput"]["permissionDecisionReason"]
        self.assertIn("HTTP 502", reason)
        self.assertIn("~/.akashi/paused", reason)


if __name__ == "__main__":
    unittest.main()
