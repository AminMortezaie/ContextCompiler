# Adopting `cc` in AI Coding Agents

Operational guide for wiring ContextCompiler into an agent loop. Every command, flag, and MCP tool below matches the current `cmd/cc/` and `internal/mcp/` implementation.

## When to Use `cc` vs Skip It

- **Use `cc`** on any multi-file task, unfamiliar repository, or bug report described without file paths. It narrows the search to a small edit set plus read-only interfaces before a coding worker starts.
- **Skip `cc`** when you already know the exact single file and line to change; the lookup overhead is not worth it.

## Standard Agent Loop (CLI)

1. **Ensure the index exists.** If `.cc/context.json` is missing or stale (large branch switch), run:

   ```bash
   cc init .
   ```

2. **Compile a verified spec packet.** Use a plain task description with no file spoilers:

   ```bash
   cc spec -repo . \
     -task "<plain task description>" \
     -verify -format json \
     -verify-model opencode-go/deepseek-v4.1-flash
   ```

   Drop `-verify` for the instant $0 deterministic Layer-1 packet.

3. **Hand the packet to the coding worker.** Parse the JSON output and put it directly in the worker brief so it edits immediately instead of searching:
   - `files_to_edit`: primary edit targets; each entry has `path`, optional `reason`, and optional `symbols` (`name`, `kind`, `start_line`, `end_line`).
   - `read_only_files`: interfaces/callers for context; do not edit these.
   - `surgical_context`: focused query-matched hunks — full enclosing symbol bodies for edit targets and compact signatures for read-only files.
   - `new_files`: source files to create, when applicable.
   - `tests` and `verification`: scoped test files and runnable verification commands.
   - `guardrails` and `repo_rules`: repository constraints and standing rules.

## Standard Agent Loop (MCP)

`cc mcp` serves the same commands over stdio. It takes no arguments and supports `initialize`, `ping`, `tools/list`, and `tools/call`.

Claude Code / Cursor config (`.mcp.json`, `~/.claude.json`, or `.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "context-compiler": {
      "command": "/usr/local/bin/cc",
      "args": ["mcp"]
    }
  }
}
```

OpenCode (`opencode.json`):

```json
{
  "mcp": {
    "context-compiler": {
      "type": "local",
      "command": ["/usr/local/bin/cc", "mcp"],
      "enabled": true
    }
  }
}
```

Verified MCP tools and arguments:

| Tool | Required args | Optional args |
|---|---|---|
| `cc_init` | `repo` | `out`, `log`, `no_summarize`, `force` |
| `cc_compile` | `task` | `repo`, `context`, `task_file`, `budget`, `out`, `audit` |
| `cc_spec` | `task` | `repo`, `context`, `task_file`, `budget`, `format`, `out`, `out_dir`, `verify`, `verify_model` |
| `cc_plan` | `task` | `task_file`, `context`, `out`, `draft`, `dry_run`, `pricing`, `planner_model`, `worker_model`, `agent_overhead_tokens`, `dir`, `opencode_bin` |
| `cc_log` | | flag names as keys (dashes or underscores) |
| `cc_report` | | `log`, `pricing`, `baseline_model`, `json` |

Typical MCP call sequence: `cc_spec` with `{"repo": ".", "task": "<plain task description>", "verify": true, "format": "json", "verify_model": "opencode-go/deepseek-v4.1-flash"}` (or set `"repo"` once, or use `"context"` for an explicit `context.json`), then give `files_to_edit`, `read_only_files`, and `surgical_context` to the worker.

## Disk & Cache Hygiene

- `.cc/` is gitignored automatically: `cc init` writes a `.cc/.gitignore` containing `*`.
- `.cc/cbm/*.db` (and `-wal`/`-shm` sidecars) are removed automatically after edge extraction. Set `CC_KEEP_CBM_DB=1` only when debugging.
- `.cc/surface-flow-cache.json` is keyed by `git rev-parse HEAD` and refreshes automatically on mismatch.
- `.cc/symbols.json` is present only when the codebase-memory-mcp graph was used.

## Troubleshooting

- **Missing `codebase-memory-mcp`:** run `cc install-cbm`, or let `cc init` use the built-in import graph; set `CC_CBM_AUTO_DOWNLOAD=1` to auto-download during `cc init`.
- **`-verify` unavailable or empty output:** ensure `opencode` is on `PATH` and authenticated (for example with `OPENCODE_API_KEY` in the environment). If `opencode` is missing, `cc` tries `OPENAI_API_KEY` / `GROQ_API_KEY`; with neither, it warns and falls back to Layer 1.
- **Stale context after a large branch switch:** re-run `cc init .`, then re-run `cc spec`.
- **Missing `.cc/context.json`:** `cc spec` auto-initializes `.cc/`, but running `cc init .` explicitly first makes indexing failures visible.
