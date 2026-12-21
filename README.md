# ContextCompiler (`cc`)

ContextCompiler compiles a repository and a natural-language task into a minimal, verified context packet — `files_to_edit`, `read_only_files`, and focused query-matched hunks — so AI coding agents stop burning tokens grepping huge repos. Use it via the `cc` CLI or a stdio MCP server from Claude Code, Cursor, or OpenCode.

## Install / Build

```bash
CGO_ENABLED=0 go build -o cc ./cmd/cc

# Optional: install the pinned codebase-memory-mcp used for richer symbol/edge extraction
cc install-cbm
```

Without `codebase-memory-mcp`, `cc init` falls back to its built-in import graph. Layer 1 (`cc init`, `cc spec`) runs with zero runtime dependencies.

## CLI Quickstart

```bash
# 1. Index the repo into .cc/ (context.json, symbols.json)
cc init .

# 2. Compile a verified spec packet as JSON
cc spec -repo . -task "Company page shows 0 open roles when filtered by country" \
  -verify -format json

# 3. Serve the same tools over stdio MCP
cc mcp
```

- `-verify` runs the Layer-2 hybrid verifier (default model `opencode-go/deepseek-v4.1-flash`, override with `-verify-model`); omit it for the instant $0 Layer-1 deterministic spec.
- `-format` accepts `openspec` (default), `speckit`, `kiro`, or `json`.
- `cc spec` auto-initializes `.cc/` if it is missing.
- Other commands: `cc compile`, `cc plan`, `cc run`, `cc do`, `cc log`, `cc report`, `cc install-cbm`.

## Verified Benchmarks

Five real repositories, non-trivial tasks/commits, **zero file paths in task prompts**, evaluated with `opencode-go/deepseek-v4.1-flash` and `cc spec -verify` (verified as of Dec 2026):

| Language / Repo | Tasks | Precision | Edit recall | Recall +RO | Noise | Fallbacks | Notes |
|---|---:|---:|---:|---:|---:|---:|---|
| Python (`kuchup`) | 10 hard tasks | 69.6% | 66.7% | 75.0% | 0.70 | 0/10 | |
| Go (`cli/cli`) | 5 commits | 80.0% | 61.5% | 84.6% | 0.40 | 0/5 | after Stage-2 retry fix |
| TypeScript (`vitejs/vite`) | 5 commits | 87.5% | 63.6% | 90.9% | 0.20 | 0/5 | after Stage-2 retry fix |
| Java (`netty/netty`) | 5 commits | 88.9% | 80.0% | 100.0% | 0.20 | 0/5 | 4,080 files; `cc init` 17s |
| Rust (`tokio-rs/tokio`) | 5 commits | 70.0% | 53.9% | 84.6% | 0.60 | 0/5 | 85.7% non-fallback precision; 0 FP on retry |

## MCP Setup

`cc mcp` speaks newline-delimited JSON-RPC 2.0 over stdio and takes no arguments.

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

Verified tools exposed by `tools/list`:

| Tool | Required args | Optional args |
|---|---|---|
| `cc_init` | `repo` | `out`, `log`, `no_summarize`, `force` |
| `cc_compile` | `task` | `repo`, `context`, `task_file`, `budget`, `out`, `audit` |
| `cc_spec` | `task` | `repo`, `context`, `task_file`, `budget`, `format`, `out`, `out_dir`, `verify`, `verify_model` |
| `cc_plan` | `task` | `task_file`, `context`, `out`, `draft`, `dry_run`, `pricing`, `planner_model`, `worker_model`, `agent_overhead_tokens`, `dir`, `opencode_bin` |
| `cc_log` | | flag names as keys (dashes or underscores) |
| `cc_report` | | `log`, `pricing`, `baseline_model`, `json` |

For agent loops, MCP/CLI setup details, cache hygiene, and troubleshooting, see [`docs/agent-adoption.md`](docs/agent-adoption.md).
