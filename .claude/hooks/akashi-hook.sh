#!/usr/bin/env bash
# Unified Claude Code and Cursor hook. The installer copies this file alone.
set +x
set -euo pipefail

# Keep the key out of the command line. curl reads its headers on fd 4.
key=${AKASHI_HOOKS_API_KEY:-}
if [[ -z "$key" && -f "$HOME/.akashi/hooks.key" ]]; then
  key=$(<"$HOME/.akashi/hooks.key")
fi
headers="Content-Type: application/json"
if [[ -n "$key" && "$key" != *$'\n'* && "$key" != *$'\r'* ]]; then
  headers+=$'\n'"X-Akashi-Hook-Key: $key"
fi
unset AKASHI_HOOKS_API_KEY

# The IDE event stays on fd 3. Isolated mode ignores Python paths in the
# workspace. Python 3 is already required by install-ide-hooks.sh.
exec python3 -I - 3<&0 4<<<"$headers" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

HOME = Path.home() / ".akashi"
URL = os.environ.get("AKASHI_URL", "http://localhost:8080").rstrip("/")
CONTINUE = {"continue": True, "suppressOutput": True}
RECOVERY = ("Check AKASHI_HOOKS_API_KEY and ~/.akashi/hooks.key. From the Akashi checkout, "
            "run `make install-hooks` then `docker compose -f docker-compose.complete.yml up -d --no-deps --force-recreate akashi`.")

TEST_PATH_RE = re.compile(
    r"(?:^|/)(?:tests?|__tests__|testdata|e2e)/|"
    r"(?:_test\.go|\.(?:test|spec)\.[a-z0-9]+|test_[^/]+\.py|_test\.py)$",
    re.I,
)
HIGH_SIGNAL_PATH_RE = re.compile(
    r"(?:^|/)(?:migrations?|adrs?|api|charts|config|configs|auth|authz|rbac|security|terraform|"
    r"docs/decisions|docs/requirements|\.github/workflows|\.cursor/rules|\.greptile)/|"
    r"(?:^|/)(?:adr-\d+|agents\.md|claude\.md|architecture\.md|glossary\.md|risks\.md|components\.yaml|"
    r"decisions\.md|requirements\.md|dockerfile(?:\.[^/]+)?|docker-compose[^/]*|makefile|go\.mod|"
    r"package\.json|pyproject\.toml|openapi[^/]*|schema[^/]*|atlas\.[^/]+|middleware[^/]*|\.env(?:\.[^/]+)?)$|"
    r"\.(?:sql|proto|graphql|tf|hcl)$",
    re.I,
)


def load_hook_scope():
    raw = os.environ.get("AKASHI_HOOK_SCOPE", "").strip().lower()
    if raw:
        return raw
    try:
        return (HOME / "hook-scope").read_text(encoding="utf-8").strip().lower()
    except OSError:
        return ""


def pause_flag_path():
    claude_dir = Path(os.environ.get("CLAUDE_CONFIG_DIR") or (Path.home() / ".claude"))
    for candidate in (HOME / "paused", claude_dir / "akashi-off"):
        if candidate.exists():
            return candidate
    return None


def notice_once(session_id, key, message):
    safe_session = re.sub(r"[^A-Za-z0-9._-]", "", session_id or "")[:120] or "nosession"
    safe_key = re.sub(r"[^A-Za-z0-9._-]", "", key)[:64]
    if not safe_key:
        return
    marker_dir = Path(tempfile.gettempdir()) / "akashi-hook-notices" / safe_session / safe_key
    try:
        marker_dir.parent.mkdir(parents=True, exist_ok=True)
        marker_dir.mkdir(exist_ok=False)
    except OSError:
        return
    print(message, file=sys.stderr)


HOOK_SCOPE = load_hook_scope()


def is_high_signal_edit(event):
    """Evaluate edit scope locally without forwarding file paths to the server."""
    args = event.get("tool_input")
    if not isinstance(args, dict):
        return True
    raw_path = args.get("file_path") or args.get("path")
    if not isinstance(raw_path, str) or not raw_path.strip():
        return True
    norm = raw_path.replace("\\", "/").strip()
    if TEST_PATH_RE.search(norm):
        return False
    return bool(HIGH_SIGNAL_PATH_RE.search(norm))


def deny(reason):
    return {"hookSpecificOutput": {"hookEventName": "PreToolUse", "permissionDecision": "deny",
                                   "permissionDecisionReason": reason}}


def git(cwd, *args):
    if not cwd:
        return ""
    try:
        return subprocess.check_output(["git", "-C", cwd, *args], timeout=0.75,
                                       stderr=subprocess.DEVNULL).decode().strip()
    except (OSError, UnicodeError, subprocess.SubprocessError):
        return ""


def repo_name(remote):
    # The server accepts a plain basename. Drop userinfo, hosts, parent
    # paths and query strings even for scp-style remotes.
    try:
        path = urlsplit(remote).path
    except ValueError:
        return ""
    name = path.rstrip("/").rsplit("/", 1)[-1].rsplit(":", 1)[-1]
    return name if re.fullmatch(r"[\w.-]{1,255}", name) and name not in (".", "..") else ""


def commit_message(command):
    # Recognize a commit at a command boundary, including 'git add && git
    # commit'. Never run the tool input. Only keep a literal -m fallback.
    if not isinstance(command, str) or not re.search(r"\bgit\s+commit\b", command):
        return None
    lexer = shlex.shlex(command, posix=True, punctuation_chars=";&|\n")
    lexer.whitespace = " \t\r"
    lexer.whitespace_split = True
    words = []
    try:
        for word in lexer:
            if re.fullmatch(r"[;&|\n]+", word):
                if words[:2] == ["git", "commit"]:
                    break
                words = []
            elif words or not re.match(r"^[a-zA-Z_]\w*=", word):
                words.append(word)
    except ValueError:
        return None
    if words[:2] != ["git", "commit"]:
        return None
    if any(option in ("--dry-run", "--help", "-h") for option in words[2:]):
        return None
    for i, option in enumerate(words[2:], 2):
        if option == "--":
            break
        if option in ("-m", "--message") and i + 1 < len(words):
            return words[i + 1]
    return ""


def commit_marker(cwd, fallback, token):
    # Loopback servers read git log themselves. Supply the subject alone for
    # container installs where the server cannot read the host checkout.
    subject = git(cwd, "log", "-1", "--format=%s") or fallback
    subject = subject.partition("\n")[0].strip()
    if not subject or (token and token in subject):
        return "git commit"
    if re.search(r'[\x00-\x1f$`]|://[^/\s]*@|(?:token|password|secret|api[_-]?key)\s*[:=]', subject, re.I):
        return "git commit"
    # The Go fallback parser treats both ASCII quotes as delimiters.
    subject = subject[:500].replace("'", "’").replace('"', "”")
    return f'git commit -m "{subject}"'


def send(endpoint, payload):
    try:
        result = subprocess.run(
            ["curl", "-q", "-s", "--max-time", "3", "-H", "@/dev/fd/4",
             "-w", "\n__AKASHI_STATUS__%{http_code}", "-d", "@-", "--url", URL + endpoint],
            pass_fds=(4,), input=json.dumps(payload).encode(), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        )
    except OSError:
        return "", ""
    body, _, status = result.stdout.rpartition(b"\n__AKASHI_STATUS__")
    return status.decode(errors="replace"), body.decode(errors="replace")


def run(event):
    # Build an allowlist from handlers_hooks.go. Never forward the event,
    # tool_response, edit contents, MCP arguments or the original command.
    kind = os.getenv("AKASHI_HOOK_EVENT") or event.get("hook_event_name")
    session_id = event.get("session_id") if isinstance(event.get("session_id"), str) else ""
    paused = pause_flag_path()
    if paused is not None:
        notice_once(
            session_id,
            "paused",
            f"[akashi] Paused by {paused} — hook events are skipped and the edit gate is open. Remove that file to resume.",
        )
        return None if kind in ("SessionStart", "sessionStart") else CONTINUE
    tool = event.get("tool_name")
    api_key = os.environ.pop("AKASHI_API_KEY", "")
    prefix, _, secret = api_key.partition(":")
    agent = prefix if prefix and secret else event.get("agent_id")
    if not isinstance(agent, str) or not re.fullmatch(r"[a-zA-Z0-9._@-]{1,255}", agent):
        agent = ""
    cwd = event.get("cwd")
    if not isinstance(cwd, str) or "\0" in cwd or not os.path.isabs(cwd) or ".." in Path(cwd).parts:
        cwd = ""

    payload = {}
    if kind in ("SessionStart", "sessionStart"):
        endpoint = "/hooks/session-start"
    elif kind in ("PreToolUse", "preToolUse") and tool in ("Edit", "Write", "MultiEdit"):
        if HOOK_SCOPE in ("high-signal", "high_signal") and not is_high_signal_edit(event):
            return CONTINUE
        endpoint = "/hooks/pre-tool-use"
    elif kind in ("PostToolUse", "postToolUse", "afterShellExecution", "afterMCPExecution"):
        endpoint = "/hooks/post-tool-use"
        if kind == "afterShellExecution":
            tool = "Bash"
        if tool == "Bash":
            response = event.get("tool_response")
            result = response if isinstance(response, dict) else event
            if result.get("interrupted") is True or result.get("exit_code") not in (None, 0, "0"):
                return CONTINUE
            args = event.get("tool_input")
            command = args.get("command") if isinstance(args, dict) else event.get("command")
            fallback = commit_message(command)
            if fallback is None:
                return CONTINUE
            payload["tool_input"] = {"command": commit_marker(cwd, fallback, secret or api_key)}
        elif not isinstance(tool, str) or not re.fullmatch(r"mcp__akashi__\w{1,100}", tool):
            return CONTINUE
    else:
        return CONTINUE

    if endpoint != "/hooks/session-start":
        payload["tool_name"] = tool
        if agent:
            payload["agent_id"] = agent
    if endpoint != "/hooks/post-tool-use" or tool == "Bash" or "trace" in tool:
        repo = repo_name(git(cwd, "remote", "get-url", "origin"))
        if repo:
            payload["repo_url"] = repo
        # Only a loopback server can use the local path to enrich a trace.
        if cwd and urlsplit(URL).hostname in ("localhost", "127.0.0.1", "::1"):
            payload["cwd"] = cwd

    status, body = send(endpoint, payload)
    if re.fullmatch(r"2[0-9]{2}", status):
        sys.stdout.write(body)
        return None
    if status == "403":
        print("[akashi] Hook authentication failed (HTTP 403).", RECOVERY, file=sys.stderr)
        return deny("Akashi hook authentication failed. " + RECOVERY) if endpoint == "/hooks/pre-tool-use" else CONTINUE

    # Agent IDs can be 255 bytes or differ only by case. Hash the filename
    # to keep offline checks separate on case-insensitive filesystems too.
    marker = HOME / ("checked-" + hashlib.sha256(agent.encode()).hexdigest())
    server_err = bool(status and status != "000")
    if endpoint == "/hooks/pre-tool-use":
        try:
            if 0 <= time.time() - marker.stat().st_mtime < 600:
                return CONTINUE
        except OSError:
            pass
        reason_tail = f"Akashi server returned HTTP {status}" if server_err else "Akashi server offline"
        return deny(f"Call akashi_check before making changes ({reason_tail}). Remove block temporarily with `touch ~/.akashi/paused`.")
    if endpoint == "/hooks/session-start":
        if server_err:
            print(f"[akashi] Server returned HTTP {status}. Check server logs and AKASHI_URL.", file=sys.stderr)
        else:
            print("[akashi] Server not reachable. Check AKASHI_URL and the server.", file=sys.stderr)
    elif tool == "Bash":
        if server_err:
            print(f"[akashi] Server returned HTTP {status}. Call akashi_trace manually to record this commit.", file=sys.stderr)
        else:
            print("[akashi] Server offline. Call akashi_trace manually to record this commit.", file=sys.stderr)
    else:
        try:
            HOME.mkdir(mode=0o700, exist_ok=True)
            marker.touch(mode=0o600)
        except OSError:
            print("[akashi] Could not save the offline check marker.", file=sys.stderr)
    return CONTINUE


with os.fdopen(3) as stream:
    try:
        event = json.load(stream)
    except (ValueError, RecursionError):
        event = None
reply = run(event) if isinstance(event, dict) else CONTINUE
if reply is not None:
    print(json.dumps(reply))
PY
