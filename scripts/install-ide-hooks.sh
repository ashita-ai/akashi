#!/bin/bash
# Install IDE hooks for akashi (Claude Code + Cursor).
#
# Copies the unified akashi-hook.sh to ~/.claude/hooks/ and registers it in
# ~/.claude/settings.json. Also reports Cursor configuration status.
#
# Generates an AKASHI_HOOKS_API_KEY on first run and writes it to:
#   ~/.akashi/hooks.key  (read by the hook script — no env var needed)
#   .env                 (read by the Docker server)
# This key is required when akashi runs in Docker because Docker's network
# translation means the server sees the gateway IP, not 127.0.0.1, so the
# localhostOnly guard would otherwise reject all hook requests with 403.
#
# Safe to run multiple times (idempotent).
#
# Usage: make install-hooks
#   or:  bash scripts/install-ide-hooks.sh

set -euo pipefail
: "${HOME:?Set HOME before installing hooks}"

PROJECT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
umask 077

echo "Installing akashi IDE hooks..."

# Keep the key out of shell traces, process arguments and installation logs.
python3 -I - "$PROJECT_DIR" <<'PYEOF'
import copy
import json
import os
import re
import secrets
import shlex
import sys
import tempfile
from pathlib import Path

project = Path(sys.argv[1])
home = Path.home()
key_path = home / ".akashi/hooks.key"
env_paths = [project / ".env", project / ".env.cloud"]
settings_path = home / ".claude/settings.json"
hooks_dir = home / ".claude/hooks"
script = hooks_dir / "akashi-hook.sh"
stale = [hooks_dir / f"akashi-{name}.sh" for name in ("trace-reminder", "precheck-gate", "check-marker")]


def replace_file(path, data, mode=0o600):
    """Publish complete files even if an update is interrupted."""
    tmp = tempfile.NamedTemporaryFile(dir=path.parent, delete=False)
    try:
        with tmp:
            tmp.write(data)
            os.fchmod(tmp.fileno(), mode)
        os.replace(tmp.name, path)
    except BaseException:
        Path(tmp.name).unlink(missing_ok=True)
        raise


def command_forms(path):
    # Older installers wrote the literal path even when it needed shell quoting.
    return {str(path), shlex.quote(str(path)), f'"{path}"'}


# Validate and merge settings before touching the installed hooks or credentials.
try:
    settings = json.loads(settings_path.read_text(encoding="utf-8"))
except FileNotFoundError:
    settings = {}
except (json.JSONDecodeError, UnicodeError):
    sys.exit(f"Cannot parse {settings_path}. Fix the JSON and rerun make install-hooks.")

if not isinstance(settings, dict) or not isinstance(settings.get("hooks", {}), dict):
    sys.exit(f"Expected an object for hooks in {settings_path}.")
before = copy.deepcopy(settings)
hooks = settings.setdefault("hooks", {})
specs = {
    "SessionStart": (None, 5),
    "PreToolUse": ("Edit|Write|MultiEdit", 10),
    "PostToolUse": ("Bash|mcp__akashi__.*", 15),
}
for event in specs:
    if not isinstance(hooks.setdefault(event, []), list):
        sys.exit(f"Expected an array for {event} hooks in {settings_path}.")

command = shlex.quote(str(script))
managed = command_forms(script)
obsolete = {form for path in stale for form in command_forms(path)}


def merge_event(event, entries):
    """Remove only Akashi's retired commands and migrate its edit gate."""
    updated = []
    present = False
    for entry in entries:
        if not isinstance(entry, dict) or not isinstance(entry.get("hooks"), list) or not entry["hooks"]:
            updated.append(entry)
            continue
        keep, migrate = [], []
        for hook in entry["hooks"]:
            cmd = hook.get("command") if isinstance(hook, dict) else None
            if isinstance(cmd, str) and cmd in obsolete:
                continue
            if isinstance(cmd, str) and cmd in managed:
                present = True
                hook["command"] = command
                # Never change the matcher of other commands sharing this entry.
                if event == "PreToolUse" and entry.get("matcher") == "Bash|Edit|Write|MultiEdit":
                    migrate.append(hook)
                    continue
            keep.append(hook)
        if keep:
            updated.append(dict(entry, hooks=keep))
        if migrate:
            updated.append(dict(entry, hooks=migrate, matcher=specs[event][0]))
    if event in specs and not present:
        matcher, timeout = specs[event]
        entry = {"hooks": [{"type": "command", "command": command, "timeout": timeout}]}
        if matcher:
            entry["matcher"] = matcher
        updated.append(entry)
    return updated


for event, entries in hooks.items():
    if isinstance(entries, list):
        hooks[event] = merge_event(event, entries)

key_path.parent.mkdir(mode=0o700, exist_ok=True)
key_path.parent.chmod(0o700)
try:
    key = key_path.read_bytes().rstrip(b"\n")
except FileNotFoundError:
    key = secrets.token_hex(32).encode()
    with key_path.open("xb") as f:
        f.write(key)
    print(f"  [akashi] generated hooks key -> {key_path}")
if not key or key != key.strip() or any(c < 32 or c == 127 for c in key):
    sys.exit(f"Expected one nonempty line without surrounding whitespace in {key_path}.")
key_path.chmod(0o600)

synced_envs = []
for env_path in env_paths:
    if not env_path.is_file():
        continue
    # Compose interpolates dollar signs in unquoted and double-quoted values.
    value = key if re.fullmatch(rb"[a-zA-Z0-9._-]+", key) else b"'" + key.replace(b"'", b"\\'") + b"'"
    original = env_path.read_bytes()
    data, count = re.subn(
        rb"^([ \t]*(?:export[ \t]+)?AKASHI_HOOKS_API_KEY[ \t]*=[ \t]*)[^\r\n]*",
        lambda m: m[1] + value, original, flags=re.MULTILINE,
    )
    if not count:
        newline = b"\r\n" if b"\r\n" in original else b"\n"
        data += newline.join((b"", b"# Added by make install-hooks", b"AKASHI_HOOKS_API_KEY=" + value, b""))
    if data != original:
        replace_file(env_path.resolve(), data)
    synced_envs.append(env_path.name)
    print(f"  [akashi] synced AKASHI_HOOKS_API_KEY in {env_path.name}")
if not synced_envs:
    print("  [akashi] no .env found. For Docker, create it from .env.example and rerun make install-hooks.")

hooks_dir.mkdir(parents=True, exist_ok=True)
replace_file(script, (project / ".claude/hooks/akashi-hook.sh").read_bytes(), 0o700)
print(f"  [claude] hook script -> {script}")
if settings != before:
    replace_file(settings_path.resolve(), (json.dumps(settings, indent=2) + "\n").encode())
    print("  [claude] updated hook registrations in settings.json")
else:
    print("  [claude] settings.json -> all hooks already registered")
for path in stale:
    if path.is_file():
        path.unlink()
        print(f"  [clean] removed {path}")
PYEOF

# -- Cursor status ---------------------------------------------------------

if [ -d "$PROJECT_DIR/.cursor" ]; then
    echo "  [cursor] .cursor/ directory exists with:"
    [ -f "$PROJECT_DIR/.cursor/hooks.json" ] && echo "    - hooks.json (hook registration)"
    [ -f "$PROJECT_DIR/.cursor/mcp.json" ] && echo "    - mcp.json (MCP server config)"
    [ -f "$PROJECT_DIR/.cursor/rules/akashi.md" ] && echo "    - rules/akashi.md (workflow rule)"
    [ -L "$PROJECT_DIR/.cursor/hooks/akashi-hook.sh" ] && echo "    - hooks/akashi-hook.sh (symlink to unified script)"
    echo "  [cursor] No additional installation needed — Cursor reads .cursor/ from the project."
else
    echo "  [cursor] No .cursor/ directory found. Cursor integration not configured."
fi

echo ""
echo "Done. Hooks will be active in the next IDE session."
if [ -f "$PROJECT_DIR/.env" ]; then
  echo "To apply the key to a running Docker server, run this from the project directory:"
  echo "  docker compose -f docker-compose.complete.yml up -d --no-deps --force-recreate akashi"
fi
if [ -f "$PROJECT_DIR/.env.cloud" ]; then
  echo "For a cloud-backed deployment using .env.cloud, recreate the service with:"
  echo "  docker compose -p akashi-cloud --env-file .env.cloud -f docker-compose.yml up -d --no-deps --force-recreate akashi"
fi
