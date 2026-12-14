#!/bin/bash
# Akashi session-start hook for Claude Code.
#
# Legacy reminder for existing registrations. For new installations,
# use akashi-hook.sh as shown in .claude/settings.json.example.

set -euo pipefail

echo "[akashi] Session started. Remember to use akashi_query for recent decisions and akashi_check before deciding." >&2

exit 0
