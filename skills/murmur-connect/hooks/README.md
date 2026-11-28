# Claude Code memory hooks

Enable `MURMUR_AUTH=required` on the Murmur server and launch Claude Code through `murmur connect --agent NAME --workspace ID -- claude`. The launcher enrolls the agent, configures MCP, and exports `MURMUR_URL`, `MURMUR_KEY`, `MURMUR_WORKSPACE` and `MURMUR_TASK` (from `--task`) to Claude Code and its hooks, so you never set a key yourself; add `--claude-hooks` before `--` to attach these hooks for one session. Give every agent working on the same project the same workspace ID. Set `MURMUR_TASK` to include task memory. IDs start with an ASCII letter or digit and may also contain `.`, `_`, `@`, `:`, `/`, and `-`, up to 128 characters. Keep the key out of settings files and commits.

1. Copy the complete `skills/murmur-connect` directory to `.claude/skills/murmur-connect` in the project. Install `bash`, `curl`, and `jq`. The directory also holds `murmur-watch.sh`, the background message watcher that the skill starts with a watch token. It needs the same three tools.
2. Merge the hook entries and `"autoMemoryEnabled": false` from [hooks.json](hooks.json) into the project's `.claude/settings.json`. Keep existing settings and hooks. If you install the scripts elsewhere, adjust the command paths.
3. Start Claude Code from that project. Open `/hooks` to confirm the project hooks are loaded.

Set `MURMUR_NOTES_PATHS` to a colon-separated list of additional paths to protect, such as `docs/agent-notes:TEAM_NOTES.md`. Relative paths are resolved from the project root. Include any custom Claude Code `autoMemoryDirectory` there. The guard covers Write, Edit, NotebookEdit, and MultiEdit when available. A host that needs to enforce these rules against an untrusted agent must control shell and filesystem access separately.

| Event | Behavior |
|---|---|
| SessionStart | Fetches up to 50 workspace, optional task, and shared entries. The server puts promoted entries first before applying the limit. Promoted entries appear under Project facts with their original scope when available. Reported entries appear under Notes from other agents (unverified). |
| Stop | On the first successful check in a Claude session, looks for a manual write by this agent with the same session ID, including an explicit `none`. If there is no match, asks once for a useful note or a `none` entry. |
| PostToolUse | Captures a recognized successful foreground test, build, or lint command as `source: "capture"`. It stores allowlisted arguments and ignores other invocations, environment assignments, command output, and shell chains. |
| PreToolUse | Protects the project-root `MEMORY.md`, the per-project auto-memory directories under the Claude configuration directory, and configured notes paths. |

Use `MURMUR_CLAUDE_SESSION_ID` for a manual save from Bash when the hooks are installed. SessionStart exports it via Claude Code's session environment file. Use the exact `session_id` shown by the Stop hook for tool calls or when Bash lacks the variable. Automatic command captures do not satisfy this check. Resume and compaction keep the same session ID and preserve the first check. The hook stores a private marker in the temporary directory and removes old markers whose transcripts no longer exist. On a server outage, loading and capture quietly skip their work and the Stop hook warns and allows Claude to finish.

## Hook contracts and verification

Checked against the official [hooks reference](https://code.claude.com/docs/en/hooks) and [auto-memory settings](https://code.claude.com/docs/en/memory). SessionStart uses `hookSpecificOutput.additionalContext`. Stop uses `decision`, `reason`, and the `stop_hook_active` continuation flag. PreToolUse uses `hookSpecificOutput.permissionDecision` and `permissionDecisionReason`.

Claude Code uses PostToolUse for completed successful tools in project settings and a separate PostToolUseFailure event for failed tools. The documented Bash response has `stdout`, `stderr`, `interrupted`, and `isImage`. Capture accepts structured foreground results and also ignores explicit nonzero exit status when supplied. The documented project setting for disabling auto memory is `autoMemoryEnabled`.

Run the hook tests from the Murmur checkout with `go test ./skills/murmur-connect/hooks`. They use recorded event shapes and a local HTTP test server to check load, capture, stop, guard, and outage behavior.

The manual smoke test used Claude Code 2.1.332 with a scripted model endpoint and a live local Murmur. The CLI loaded a seeded note and captured `make test` before the first Stop. The hook still prompted for a manual write, and the guard denied a write to the project-root `MEMORY.md`. The session completed and resumed without a second prompt.
