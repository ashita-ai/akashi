# IDE hooks for Claude Code and Cursor

Run Akashi [with services](https://github.com/ashita-ai/akashi/blob/main/README.md#with-services) to use HTTP hooks for
recent decisions, precedent checks and commit records. The self-contained
binary uses MCP over stdio and has no HTTP hook endpoints.

## Choose a setup

The [hook script](https://github.com/ashita-ai/akashi/blob/main/.claude/hooks/akashi-hook.sh) uses Bash, Python 3, Git
and curl. The default server is `http://localhost:8080`. If you set
`AKASHI_URL` in the IDE environment, use a trusted server. Hooks send
repository metadata and may record commit subjects there.

- **Claude Code, all projects** — run `make install-hooks` from this checkout.
  The installer copies the script to `~/.claude/hooks/`, merges registrations
  into `~/.claude/settings.json` and removes obsolete Akashi registrations
  and scripts. It creates or reuses `~/.akashi/hooks.key` and syncs the key
  into this checkout's `.env` if that file exists. Reinstall after updating
  the hook script.
- **Claude Code, just this checkout** — merge the `hooks` section from
  [the settings example](https://github.com/ashita-ai/akashi/blob/main/.claude/settings.json.example) into project settings.
  Choose one registration method to avoid duplicate events.
- **Cursor** — this checkout includes [event registrations](https://github.com/ashita-ai/akashi/blob/main/.cursor/hooks.json),
  a link to the same script and [the workflow rule](https://github.com/ashita-ai/akashi/blob/main/.cursor/rules/akashi.md).
  Cursor setup does not require installing global Claude hooks.

Open a new IDE session after changing registrations. Keep the hook key and
`.env` out of source control.

## Connect the server

Loopback requests can use the endpoints without a key. Docker may present
the host as a bridge address. For non-loopback requests, the server requires
`X-Akashi-Hook-Key` matching its `AKASHI_HOOKS_API_KEY`. The client reads
the environment variable first, then `~/.akashi/hooks.key`. This key is
separate from the agent's `AKASHI_API_KEY`.

For a complete Docker stack with an existing `.env`, the global installer
syncs the key. If you prefer project settings, configure the same secret on
the client and server yourself. Apply changes to an already running stack
by recreating the Akashi service from the same checkout.

```sh
docker compose -f docker-compose.complete.yml up -d --no-deps --force-recreate akashi
```

If Compose runs only the Akashi server, use `docker-compose.yml` in that command.
For a server run directly on the host, restart the process with the new
environment. A 403 means the endpoint rejected the request. Verify the
destination, key and running service. The hook denies edits on this error.

| Server setting | Default | Effect |
| --- | --- | --- |
| `AKASHI_HOOKS_ENABLED` | `true` | Register the HTTP hook routes. Remove client registrations too if you want to stop local reminders. |
| `AKASHI_HOOKS_API_KEY` | Empty | Allow callers outside loopback with the matching shared key. |
| `AKASHI_AUTO_TRACE` | `true` | Queue an implementation trace on commit. Set to `false` for a reminder instead. |

| Client setting | Default | Effect |
| --- | --- | --- |
| `AKASHI_HOOK_SCOPE` (or `~/.akashi/hook-scope`) | `all` (unset) | Set to `high-signal` to gate `PreToolUse` edits only on migrations, schemas, ADRs/architecture docs, API specs, config/infra, and auth paths—staying silent on routine code and test edits. Evaluated locally; file paths are never sent to the server. Env var takes precedence over `~/.akashi/hook-scope`. |
| `~/.akashi/paused` (or `~/.claude/akashi-off`) | Absent | Runtime kill switch: create the file (`touch ~/.akashi/paused`) to pause hook calls and open the edit gate immediately in running sessions without restarting the IDE; remove it to resume. |

## Verify the workflow

| IDE event | HTTP POST | What to check |
| --- | --- | --- |
| `SessionStart` | `/hooks/session-start` | Up to five recent decisions and five open conflict groups from the past seven days. Older conflicts remain in the dashboard. |
| `PreToolUse` | `/hooks/pre-tool-use` | In a project with history, try an edit before checking. `Edit`, `Write` and `MultiEdit` can be denied. Call `akashi_check` and try again. |
| `PostToolUse` | `/hooks/post-tool-use` | Akashi tool calls refresh the ten-minute check window. Commit events trigger a trace or reminder. |

The check window is per agent when an agent ID is available. Older clients
without an ID share a recent-check fallback. A project seen as empty at
session start can skip the edit gate. The hook is a workflow reminder.
Use server roles and grants to control access.

The script sends the tool name, agent ID and relevant project metadata.
It omits file contents, MCP arguments, tool results and unrelated shell
commands. It derives the repository name from Git origin. A local server
can use the working directory to read the latest commit subject, body,
branch and changed paths. A container can use the repository name and
subject supplied by the hook. Keep sensitive information out of commit
messages. Automatic traces use the default organization, the `admin` agent
and confidence 0.5. Check the decision history to verify persistence.

If the service is unavailable, session start and commit events emit local
reminders. The edit gate falls back to a per-user marker under `~/.akashi/`,
scoped to the agent when known. The server maintains its own check window
when connectivity returns. Call `akashi_check` again if prompted.

## Test changes locally

```sh
python3 -m unittest discover -s scripts -p 'test_*hook*.py'
```

The tests use disposable settings and synthetic events. They leave the
developer's IDE configuration alone.
