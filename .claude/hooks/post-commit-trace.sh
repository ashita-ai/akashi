#!/bin/bash
# Legacy commit reminder. For new installations, use akashi-hook.sh
# as shown in .claude/settings.json.example.

set -euo pipefail

INPUT=$(cat)

# Only act on Bash tool calls that look like git commits.
COMMAND=$(echo "$INPUT" | jq -r '.tool_input.command // ""')
if ! echo "$COMMAND" | grep -q 'git commit'; then
  exit 0
fi

# Extract commit info from the repo.
COMMIT_MSG=$(git log -1 --format='%s' 2>/dev/null || echo "")
if [ -z "$COMMIT_MSG" ]; then
  exit 0
fi

FILES_CHANGED=$(git diff-tree --no-commit-id --name-only -r HEAD 2>/dev/null | head -20 | tr '\n' ', ' | sed 's/,$//')
FILE_COUNT=$(git diff-tree --no-commit-id --name-only -r HEAD 2>/dev/null | wc -l | tr -d ' ')

# Suggest a manual trace. The agent chooses the confidence.
REASONING="Committed ${FILE_COUNT} file(s): ${FILES_CHANGED}"

echo "[akashi] Consider tracing this commit: ${COMMIT_MSG}" >&2

jq -n \
  --arg msg "$COMMIT_MSG" \
  --arg reasoning "$REASONING" \
  '{
    hookSpecificOutput: {
      hookEventName: "PostToolUse",
      message: ("akashi: to trace this commit, call akashi_trace with decision_type=\"implementation\", outcome=\"" + $msg + "\", reasoning=\"" + $reasoning + "\" and your own confidence estimate")
    }
  }'
