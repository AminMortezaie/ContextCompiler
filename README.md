# ContextCompiler

ContextCompiler is a small Go CLI and stdio MCP server (`cc`) that scans a
repository into a compact typed graph, compiles a task-specific slice of that
graph under a token budget, and runs the task on a cheapest-first model ladder.
Every run is recorded in a JSONL field log with actual token/cost data and a
counterfactual Sonnet baseline priced from a checked-in table — never by
running Claude. The repo also contains the original A/B/C experiment harness
and a `POST /v1/compile` HTTP service. It is not a trained model, not a memory
product, and not an agent framework.

## Goals

1. **Minimal token burn.** Compile compact, task-specific context from the
   repo graph instead of dumping whole files or the repository into a prompt.
2. **Cheapest capable model.** Route work down a ladder: free OpenCode models →
   `deepseek-v4.1-flash` → `glm-5.3` for short planning only → Kimi only with
   `--allow-kimi`.
3. **Split only when it pays.** Use multiple agents only when subtasks touch
   disjoint target files and the estimated split (including per-agent overhead)
   is strictly cheaper than one agent.
4. **Measure every run.** Append actual cost/tokens to a field log and compare
   against a Sonnet baseline computed from published prices in
   `configs/pricing.json`; never run Claude to get the baseline.
5. **Easy for any agent.** Expose the same operations through the `cc` CLI and
   a stdio MCP server.

### Non-goals

- Training or fine-tuning a model.
- A general memory database, GraphRAG clone, or agent framework.
- Sending a whole repository to a model as "context."
- Guessing prices or token counts that are not in the checked-in data.

## What's in it

### `cc` commands

| Command | What it does | Key flags | Output |
|---|---|---|---|
| `cc log` | Validate and append one v2 field-log row; can fill token/cost/time from an OpenCode session export. | `-log`, `-pricing`, `-baseline-model`, `-agent`, `-project`, `-item`, `-task-type`, `-difficulty-est`, `-model`, `-tier`, `-result`, `-context-strategy`, `-tokens-in`, `-tokens-out`, `-tokens-cached`, `-cost-usd`, `-est-tokens`, `-n-agents`, `-conflicts`, `-rework-rounds`, `-session`, `-title`, `-export-json` | One JSONL row; prints `logged run_id=...` |
| `cc report` | Aggregate v1/v2 field-log rows without treating unknown values as zero. | `-log`, `-pricing`, `-baseline-model`, `-json` | Text report or JSON: actual, baseline, savings, by model/tier, accept/rework rates |
| `cc plan` | Ask the planner for subtasks, then apply the disjoint-files-and-cheaper rule. | `-task`, `-task-file`, `-context`, `-out`, `-pricing`, `-planner-model`, `-worker-model`, `-agent-overhead-tokens`, `-draft`, `-dry-run`, `-dir`, `-opencode-bin` | Plan `Spec` JSON |
| `cc run` | Execute a plan on the worker ladder. | `-plan`, `-log`, `-pricing`, `-baseline-model`, `-agent`, `-project`, `-task-type`, `-difficulty-est`, `-dir`, `-base-branch`, `-allow-kimi`, `-start-model`, `-dry-run`, `-opencode-bin` | Per-attempt log rows; stdout `subtask=... model=... result=...` |
| `cc init <repo>` | Scan files, build the import/reference/test graph with [codebase-memory-mcp](https://github.com/DeusData/codebase-memory-mcp) when it is installed (otherwise the built-in parser, with a warning), build modules/entities/edges, and cache module summaries. Prints `graph: <backend>`. | `-out`, `-log`, `-no-summarize`, `-force`, `-cbm` (binary; `-cbm ""` = built-in) | `.cc/context.json`, `.cc/cache.json`, `.cc/cbm/`, `.cc/.gitignore`; one `cc-init` log row |
| `cc install-cbm [dir]` | Download the pinned codebase-memory-mcp (sha256-checked) into `<dir>/third_party/codebase-memory-mcp/` (default: the `cc` checkout if it has `third_party/`, else the user cache). | none | Installed binary path |
| `cc compile` | Compile `.cc/context.json` for a task under a token budget. | `-repo`, `-context`, `-task`, `-task-file`, `-budget`, `-out` | Result JSON: `compiled_context`, `selected_ids`, `excluded_ids`, `audit`, `budget_usage`, `sufficiency`, `selected_edges` |
| `cc spec` | Compile a deterministic Layer-1 spec packet ($0, <1s, auto-inits `.cc/` if missing) with symbol anchors, `AGENTS.md`/`CLAUDE.md` rules, `?v=` asset chains, surgical code slices, and runnable verify commands. | `-repo`, `-context`, `-task`, `-task-file`, `-budget`, `-format` (`openspec\|speckit\|kiro\|json`), `-out`, `-out-dir` | Spec Markdown, multi-file spec dir, or `SpecPacket` JSON |
| `cc mcp` | Serve init/compile/spec/plan/log/report over stdio MCP. | none | Newline-delimited JSON-RPC 2.0 |
| `cc do <task>` | Init-if-stale → compile → plan → run → cost report. | `-repo`, `-budget`, `-draft`, `-dry-run`, `-log`, `-pricing`, `-planner-model`, `-worker-model`, `-agent-overhead-tokens`, `-baseline-model`, `-base-branch`, `-opencode-bin`, `-dir`, `-task-file` | Runs the loop; prints actual cost, Sonnet baseline, and savings |

`cc run`'s actual ladder is
`opencode/deepseek-v4.1-flash-free` → `zai/glm-4.7-flash` →
`opencode-go/deepseek-v4.1-flash` → `opencode-go/glm-5.3`; Kimi is appended
only with `-allow-kimi`. `cc plan` defaults to `opencode-go/glm-5.3` as planner;
`cc do` defaults to the free `opencode/deepseek-v4.1-flash-free` and takes
`-planner-model` to override.

### Default paths

- Field log: `$CC_FIELD_LOG` if set, otherwise `$HOME/.cc/runs.jsonl`.
- Pricing: `$CC_PRICING` if set, otherwise `configs/pricing.json`, a
  `pricing.json` / `configs/pricing.json` next to the binary, or the embedded
  copy of the checked-in table.
- `-log` and `-pricing` override both.

### Files written by `cc init`

Under the output directory (default `<repo>/.cc`):

- `.cc/context.json` — `{root, graph_backend, files, modules, entities, edges}`.
  `graph_backend` is `codebase-memory-mcp` or `internal`; `files` carry path,
  language, tokens, and hash; `modules` carry dir, tokens, file count, and
  summary; entities are `{id, kind, title, text, ref_ids, meta}`; edges are
  import/reference/test edges `{id, from_id, to_id, rel, fact}`.
- `.cc/cbm/` — the codebase-memory-mcp SQLite index (only with that backend;
  override with `CBM_CACHE_DIR`, relative to the repo root).
- `.cc/cache.json` — per-module `{hash, summary, model}` cache, written when
  summaries run and reused unless `-force` or the module hash changes.
- `.cc/.gitignore` — contains `*`, keeping generated context out of git.

### HTTP API (`cmd/api`)

```bash
go run ./cmd/api -addr :8080
```

Routes: `GET /healthz` and `POST /v1/compile`. The request body is
`{task_contract, state, budget, permissions, retrieve}`:

- `state`: `handle`, `entities`, or `context_path` (reads a `.cc/context.json`).
- `budget`: `{token_budget}`.
- `permissions`: `{allow_kinds, deny_kinds}`.
- `retrieve`: optional `{topk, hops}` (defaults 32 and 1).

The response is the same compile `Result` JSON returned by `cc compile`. The
server ships with the `day0` fixture handle. See
[`docs/phase-b-graph-compile.md`](docs/phase-b-graph-compile.md) for graph
compile details.

### `cc spec` quickstart

```bash
# Single-command deterministic spec ($0, auto-inits .cc/ if missing)
cc spec -repo . -task "Fix company role detail load flash" -format openspec

# Write multi-file OpenSpec / Spec Kit / Kiro artifacts
cc spec -repo . -task "Add job tag filters to MCP search" -format openspec -out-dir openspec/changes/mcp-tags
cc spec -repo . -task "Add job tag filters to MCP search" -format json -budget 4000
```

### MCP tools

`cc mcp` exposes five tools, each wrapping the matching CLI command:

| Tool | Purpose |
|---|---|
| `cc_init` | Scan a repo into `.cc/context.json`. |
| `cc_compile`, `cc_spec` | Compile that context for a task under a budget. |
| `cc_plan` | Ask the planner for a split and apply the cost rule. |
| `cc_log` | Append one validated field-log row. |
| `cc_report` | Aggregate a field log into cost/savings stats. |

There is no `cc_do` or `cc_run` MCP tool. Tool failures return a normal result
with `"isError": true` and the CLI error text in `content`.

### `configs/pricing.json`

Prices are USD per 1,000,000 tokens. The table has `as_of`, `unit`, `notes`,
and a `models` map keyed by model id. Each row has `input_per_mtok`,
`output_per_mtok`, `cached_input_per_mtok`, `cached_write_per_mtok`,
`output_tokens_per_s`, `output_tokens_per_s_assumed`, `source`, `as_of`,
`verified`, and `notes`. Checked-in rows:

| Model | Input | Output |
|---|---:|---:|
| `opencode/deepseek-v4.1-flash-free` | $0 | $0 |
| `opencode-go/deepseek-v4.1-flash` | $0.15 | $0.60 |
| `opencode-go/glm-5.3` | $1.40 | $4.40 |
| `opencode-go/kimi-k3.1-pro` | $2.00 | $10.00 |
| `anthropic/claude-sonnet-5.5` | $2.00 | $10.00 |
| `anthropic/claude-opus-5.5` | $4.00 | $20.00 |

The table is as-of `2026-12-04`. The Sonnet row is the default baseline model;
`output_tokens_per_s` is a labelled assumption, not a published rate.

### Field-log row format

Rows are schema v2. Required or auto-filled: `v=2`, `run_id`, `ts`, `agent`,
`project`, `item`, `task_type`, `difficulty_est`, `model`, `tier`, `result`,
`context.strategy`, `context.files`, `gates.{tests,lint,ponytail,overflow}`, and
`attempt`. Optional values stay `null` when unknown:

```text
parent_run_id, scope{files_touched,loc_changed,repo_files_total}, key,
fail_reason, accepted_by_agent, rework_needed, tokens_in, tokens_out,
tokens_cached, cost_usd, wall_min, escalated_to, notes, est_tokens, n_agents,
conflicts, rework_rounds, wall_time_s,
baseline{model,est_cost_usd,est_time_s,method}, savings_usd
```

Allowed `task_type`: `css`, `logic`, `bugfix`, `refactor`, `test`, `review`,
`design`, `docs`, `mgmt`, `research`. Difficulty: `trivial`, `routine`, `hard`.
Tier: `free`, `flash`, `mid`, `pro`. Result: `pass`, `fail`, `no_diff`,
`timeout`, `error`. `savings_usd = baseline.est_cost_usd - cost_usd`; it is
`null` if either side is unknown.

## Repo layout

```text
cmd/api/               # HTTP entrypoint: GET /healthz, POST /v1/compile
cmd/bench/             # A/B/C bakeoff; -suite / -ablations for the Phase 3 suite
cmd/cc/                # cc CLI dispatch: init, compile, log, report, plan, run, do, mcp
configs/               # pricing.json, checked-in token prices for cost baselines
docs/                  # v1 orchestrator, Phase B graph compile, Phase A notes, systems/
internal/              # Go packages, one line each below
migrations/            # 001_init.sql (pgvector schema)
testdata/              # saved live bakeoff logs
Makefile               # test, api, bench, bench-multitask, db-up/down, migrate
docker-compose.yml     # optional pgvector/pgvector:pg16 service
VISION.md              # original experiment brief

internal/api/          # HTTP request/response types and handler
internal/arms/         # A (full-dump), B (RAG), C (compiler) bench arms
internal/compilecmd/   # cc compile: context.json -> task slice
internal/compiler/     # hybrid gather -> expand -> rank -> pack + sufficiency
internal/embed/        # hash-bow-384 embedder (deterministic, offline)
internal/eval/         # single-task and multi-task evaluation harness
internal/fieldlog/     # v2 row schema, validation, append, baseline pricing
internal/fieldreport/  # field-log aggregation for cc report
internal/fixture/      # synthetic Day-0 org state and Scale(...) rungs
internal/initproj/     # cc init: scan, import graph, summaries, context/cache output
internal/llm/          # LLM client interface, mock, OpenAI-compatible client
internal/mcp/          # stdio JSON-RPC MCP server and tool catalogue
internal/memory/       # in-memory Layer and GraphStore; pgvector lives in internal/store
internal/orchestrate/  # cc plan/run/do: split rule, worker ladder, cost report
internal/permissions/  # allow/deny entity-kind policy hook
internal/pricing/      # load pricing.json; cost and time estimates
internal/state/        # org entity kinds and in-memory entity store
internal/store/        # vector store: Postgres/pgvector or in-memory fallback
internal/tokens/       # labelled chars/4 token estimator
```

Further reading: [`docs/v1-orchestrator.md`](docs/v1-orchestrator.md) covers
command details, log schema, and the measurement method;
[`docs/phase-b-graph-compile.md`](docs/phase-b-graph-compile.md) covers
graph-aware compile; [`docs/phase-a-memory-systems.md`](docs/phase-a-memory-systems.md)
and [`docs/systems/`](docs/systems/) hold the research notes; [`VISION.md`](VISION.md)
is the original experiment brief.

## Quick start

Optional env vars (LLM keys, CBM settings, field log) are listed in
`.env.example`. `cc` reads `.env` next to its executable and
`~/.config/contextcompiler/.env`, never the current directory; shell variables
win, and a `.env` can never set `CC_CBM_BIN` or any `*_BASE_URL`.

```bash
# Build the CLI.
go build -o cc ./cmd/cc

# Scan a repo (offline; deterministic summaries unless OpenCode env is set).
./cc init /path/to/repo

# Compile a task slice from the scanned graph (offline).
./cc compile -repo /path/to/repo -task "Fix the parser and its tests" -budget 2000

# Run the whole loop. This calls models unless you pass -dry-run.
./cc do "Fix the parser and its tests" --repo /path/to/repo
```

`-dry-run` prints the planner prompt; `-dry-run -draft FILE` is fully offline.
`-draft` alone skips only the planner call; the worker ladder still runs.

MCP client config:

```json
{ "mcpServers": { "contextcompiler": { "command": "cc", "args": ["mcp"] } } }
```

## codebase-memory-mcp

`cc init` builds its graph with
[codebase-memory-mcp](https://github.com/DeusData/codebase-memory-mcp) when it
finds the binary, and otherwise uses the built-in parser and prints a warning.
Install the pinned release (sha256 values are embedded in `cc`):

```bash
./scripts/install-cbm.sh   # = go run ./cmd/cc install-cbm <this checkout>
```

Or put the binary on `PATH` (e.g. `~/.local/bin`). Lookup order: `-cbm`, then
`CC_CBM_BIN`, then `PATH`, then `third_party/codebase-memory-mcp/` next to the
`cc` executable, then the user cache (`cc install-cbm` default). The current
directory is never searched. `-cbm ""` or `CC_CBM_BIN=` forces the built-in
parser. Downloads happen only with `cc install-cbm` or `CC_CBM_AUTO_DOWNLOAD=1`.
`CC_CBM_TIMEOUT` (default `5m`) bounds indexing; on timeout or error init falls
back to the built-in parser. The index lives in `<out>/cbm` (default
`<repo>/.cc/cbm`). Building the C server from source is not covered here; see
the upstream repo.

## Measured results

As of **2026-12-05**:

- **Compile test:** naïve whole-file context **108,148 tokens** vs **1,364
  compiled tokens**.
- **Field log** (`cc report`, 137 runs): actual **$4.04** vs Sonnet-5.5
  baseline **$16.81**, savings **$11.24** (73 runs with known cost, 64
  unknown).
- **By tier:** free tier 65 runs **$0**; flash 51 runs **$0.25**; glm-5.3 14
  runs **$3.78** (more than its **$2.99** baseline: long manager sessions are
  costly).

## Status and limitations

- This is a v1 skeleton. The planner prompt, worker prompt, and ladder are v1
  choices, not a finished orchestration engine.
- The import graph parses Go and Python only. Other files are scanned as text
  but do not produce import edges.
- The default embedder is **hash-bow-384** (deterministic bag-of-words), not a
  neural embedding model. Bench fixtures are synthetic, not production data.
- Costs are list-price estimates, not vendor invoices. The planner call is not
  logged and is excluded from both actual and baseline.
- `cc run` classifies a worker attempt by exit status and branch changes; token
  and cost actuals come from the OpenCode session export and stay `null` if that
  lookup fails.
- The split rule uses token estimates and input-token pricing, so it is a
  directional cost comparison, not a guarantee.
- The compile measurement above is a single test run, not a production
  project. MCP is stdio-only; there is no HTTP transport or auth.
- `cc run` creates local branches and merges into the base branch; it never
  pushes. A merge conflict is counted, the merge is aborted, and the branch is
  kept.

### Roadmap

- **Next step:** run the first real `cc init` and measurement on a real
  project.
- Add import parsers for more languages (currently Go and Python).
- Replace the labelled chars/4 estimator with a real tokenizer.
- Broaden the checked-in pricing table and baseline choices.
- Harden orchestration: planner prompts, retry policy, and cost-aware splitting.
