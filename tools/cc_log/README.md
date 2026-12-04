# cc_log.py

Standalone Python 3 (standard library only) helper for appending ContextCompiler
field-log v2 runs to `runs.jsonl`. The rest of this repository is Go; this tool
is intentionally not part of the Go build.

- Append only: it opens the log with `>>` under an exclusive file lock and never
  rewrites or truncates existing lines (including old v1 lines).
- Schema v2 validation before writing. On any validation error the command exits
  non-zero and writes nothing.
- Unknown values stay `null`, never guessed or defaulted to `0`.
- Never log secrets or full API keys. `--key` takes a key *name* only (`KEY`,
  `KEY_3`).

## Schema v2

One JSON object per line, one line per attempt. Required fields are marked `*`;
everything else is `null` when unknown.

```json
{"v":2,"run_id":"*kio-20261204-0301-a1","parent_run_id":null,"ts":"*2026-12-04T03:01:00+04:00",
 "agent":"*kio","project":"*context-compiler","item":"*short task id",
 "task_type":"*css|logic|bugfix|refactor|test|review|design|docs|mgmt|research",
 "difficulty_est":"*trivial|routine|hard",
 "scope":{"files_touched":2,"loc_changed":40,"repo_files_total":null},
 "model":"*opencode-go/deepseek-v4.1-flash","tier":"*free|flash|mid|pro","key":"KEY_3",
 "context":{"strategy":"*hand_picked|full_files|snippets|summary|grep_hits|none",
   "files":["src/a.py"],"chars_total":0,"chars_task":0,"chars_files":0,
   "chars_history":0,"chars_rules":0},
 "attempt":1,"result":"*pass|fail|no_diff|timeout|error","fail_reason":null,
 "gates":{"tests":"pass|fail|n/a","lint":"pass|fail|n/a","ponytail":"pass|fail|n/a","overflow":"pass|fail|n/a"},
 "accepted_by_agent":true,"rework_needed":false,
 "tokens_in":0,"tokens_out":0,"tokens_cached":0,"cost_usd":0,"wall_min":0,
 "escalated_to":null,"notes":"one line"}
```

Required: `agent`, `project`, `item`, `task_type`, `difficulty_est`, `model`,
`result`, and `context.strategy` (via `--context-strategy`, `--context-json`,
or `--json`). `tier` is inferred from `--model` when omitted.

Filled automatically when omitted:

- `v=2`, `run_id=<agent>-<YYYYMMDD>-<HHMM>-<rand2>` (Asia/Yerevan, UTC+4)
- `ts` = ISO-8601 with `+04:00`, seconds precision
- `parent_run_id=null`, `attempt=1`
- `accepted_by_agent` / `rework_needed` = `null` (unknown, never invented)
- gates `tests`/`lint`/`ponytail`/`overflow` = `n/a`
- `scope` = nulls; `context.files=[]`, all `context.chars_*` = `null`
- `tokens_*`, `cost_usd`, `wall_min` = `null` unless provided or looked up

A retry or escalation is a **new** line with `parent_run_id` set to the previous
run's id. Never edit, reorder, or backfill earlier lines.

## Basic use

```bash
tools/cc_log/cc_log.py \
  --agent davood --project context-compiler --item cc-log-selftest \
  --task-type test --difficulty-est trivial \
  --model opencode-go/kimi-k3.1-pro --result pass \
  --context-strategy hand_picked
```

Use `--log PATH` to write somewhere other than the default
`/workspace/context-compiler-field-log/runs.jsonl` (required for tests).

## Tokens and cost from OpenCode

Pass `--session` or `--title` to fill `tokens_in`, `tokens_out`,
`tokens_cached`, `cost_usd`, and (if not passed) `wall_min` from a real
session. This only uses `session list` and `export`; it never starts a paid
`run`, and it never queries sqlite.

```bash
# newest session in this project
tools/cc_log/cc_log.py ... --session latest

# newest session whose title contains "item eng2" (case-sensitive)
tools/cc_log/cc_log.py ... --title "item eng2"
```

`--session <id>` beats `--title`. If both `--session latest` and `--title` are
given, `latest` wins.

Lookup uses cwd `--dir DIR` (default: current directory) and inherits the
environment, so set `XDG_DATA_HOME` the same way OpenCode was run. The binary is
`OPENCODE_BIN` (default `/home/box/.opencode/bin/opencode`).

Fallback when `export` fails: `--export-json PATH` reads an already-exported
session JSON and makes no OpenCode calls (the no-network fallback). A session
JSON file found under `$XDG_DATA_HOME/opencode` for that id is also used.
Explicit `--tokens-in`, `--tokens-out`, `--tokens-cached`, `--cost-usd`,
`--wall-min` override looked-up values. Unknown values stay `null`; they are
never defaulted to `0`.

## Calling it after an OpenCode run

A worker script can record each run once the session is available. `--tier` may
be omitted: it is inferred from `--model` (e.g.
`opencode-go/deepseek-v4.1-flash` → `flash`, a free/`opencode/` model → `free`).

```bash
tools/cc_log/cc_log.py \
  --dir "$WORKTREE" --session latest \
  --title "item eng2" \
  --agent davood --project context-compiler --item eng2 \
  --task-type bugfix --difficulty-est routine \
  --model opencode-go/deepseek-v4.1-flash --result pass \
  --context-strategy snippets
```

If OpenCode `export` is unavailable, add `--export-json PATH` to read a saved
session export instead; this makes no OpenCode calls.

## More fields

```bash
--parent-run-id <run_id> --attempt 2
--fail-reason test_fail --escalated-to opencode-go/kimi-k3.1-pro
--notes "one line" --key KEY_3
--accepted-by-agent true --rework-needed false
--scope-json '{"files_touched":2,"loc_changed":40,"repo_files_total":null}'
--context-json '{"files":["src/a.py"],"chars_total":1200,"chars_task":300,"chars_files":900,"chars_history":null,"chars_rules":null}'
--gates-json '{"tests":"pass","lint":"pass"}'
--json '{"agent":"davood","task_type":"test"}'
```

`--json` is merged in as a base object; explicit flags win over it. Enums are
validated before writing. On any validation error the command exits non-zero and
writes nothing.

## Output

On success it prints one line with `run_id`, `model`, `result`, `tokens_in`,
`tokens_out`, `cost_usd`. No secrets.

## Tests

```bash
cd tools/cc_log && python3 -m unittest
```

The tests are stdlib `unittest`, use temporary `--log` paths, and read a
synthetic fixture from `fixtures/`. They make no network or OpenCode calls.