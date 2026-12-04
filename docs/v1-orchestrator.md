# v1 orchestrator (`cc`)

`cc` is the small Go CLI for the first ContextCompiler orchestration slice:
record field-log runs, compare them with a priced counterfactual baseline, ask a
strong planner to split a task, and run the resulting subtasks on a cheap worker
ladder. Go standard library only.

## Commands

```bash
go run ./cmd/cc log [flags]       # append one validated v2 row
go run ./cmd/cc report [flags]    # aggregate v1 + v2 rows
go run ./cmd/cc plan [flags]      # planner call + deterministic split decision
go run ./cmd/cc run [flags]       # execute a plan JSON on the worker ladder
```

`cc log` appends only under an exclusive lock, validates before any write,
keeps unknown values `null`, infers `tier`, and fills tokens/cost/time from
OpenCode `session` / `export` (`--session`, `--title`, `--export-json`) without
running a paid model to look up a session. It does not rewrite existing rows.

```bash
go run ./cmd/cc log \
  --agent davood --project context-compiler --item eng2 \
  --task-type bugfix --difficulty-est routine \
  --model opencode-go/deepseek-v4.1-flash --result pass \
  --context-strategy snippets --export-json internal/fieldlog/testdata/opencode-export-usage.json \
  --log /tmp/runs.jsonl
```

`cc report` tolerates old v1 rows. v1 rows used `0` where v2 uses `null`, so v1
token, cost, and wall values of `0` are counted as unknown rather than as free
work. Everything else is aggregated by model and by tier.

```bash
go run ./cmd/cc report --log /tmp/runs.jsonl
go run ./cmd/cc report --log /tmp/runs.jsonl --json
```

`cc plan` calls a strong planner through `opencode run` behind a small
`PlanFunc` seam (tests inject a fake). The default planner model is
`opencode-go/glm-5.3`. The planner returns subtasks with ids, descriptions,
exact target files, and token estimates. Go then applies this rule:

- split only when the target-file sets are pairwise disjoint, **and**
- the estimated split cost (each subtask's estimate plus per-agent overhead
  context) is strictly less than the estimated single-agent cost.

Otherwise the plan collapses to one subtask. `--dry-run` prints the planner
prompt and exits; `--draft FILE` builds the plan from an already-saved planner
draft without calling a model.

```bash
go run ./cmd/cc plan --task "Fix the parser and its tests" --dry-run
go run ./cmd/cc plan --task "..." --draft /tmp/draft.json --out /tmp/plan.json
```

`cc run` reads a plan JSON and executes each subtask on this ladder:

1. `opencode/deepseek-v4.1-flash-free`
2. `zai/glm-4.7-flash`
3. `opencode-go/deepseek-v4.1-flash`
4. `opencode-go/glm-5.3`
5. `opencode-go/kimi-k3.1-pro` only with `--allow-kimi`

The runner falls back on failure, creates one branch per subtask
(`cc/<run-id>/<subtask>`), and never pushes. A worker attempt passes only when
`opencode run` exits 0 and the branch has changes; a clean exit with no changes
is logged as `no_diff` and escalates. Every attempt is appended to the field log
through the same append/validate/baseline code as `cc log`, including
`escalated_to` on failed rungs. After a pass the subtask branch is merged back
into the base branch; a merge conflict is counted in `conflicts`, the merge is
aborted, and the branch is kept. OpenCode output is captured through a temp file
because its piped stdout truncates around 128KiB. Token and cost actuals are
filled from the just-finished session through the free `session`/`export` path,
with unknown values left `null`. Execution is behind a `Runner` interface;
`RunPlan` tests use a fake runner and the real `OpenCodeRunner` is tested with a
fake binary against throwaway local git repos. No network, remote, or live model
is used.

```bash
go run ./cmd/cc run --plan /tmp/plan.json --dry-run
go run ./cmd/cc run --plan /tmp/plan.json --dir . --base-branch main
```

## New log fields

All are optional and are `null` when unknown:

| Field | Meaning |
|-------|---------|
| `est_tokens` | Planner estimate for the task/subtask |
| `n_agents` | Number of agents/subtasks in the plan |
| `conflicts` | Conflict count observed during integration |
| `rework_rounds` | Rework/fallback rounds |
| `wall_time_s` | Wall time in seconds (in addition to `wall_min`) |
| `baseline` | `{model, est_cost_usd, est_time_s, method}` counterfactual |
| `savings_usd` | `baseline.est_cost_usd - cost_usd`, null if either is unknown |

Older v2 rows and the checked-in fixture still validate; the new fields are
simply missing on old lines.

## Measurement method

`actual` is what was recorded for the run(s): cost, tokens, and wall time.

`baseline` answers one question: *what would one big model (Claude Code) have
cost for the same token volume?* It is computed only from
[`configs/pricing.json`](../configs/pricing.json) and the run's token counts.
The baseline tokens are the task's actual tokens summed across attempts and
agents. They are priced at the baseline model's per-1M input and output rates.
No baseline model is called.

- If both `tokens_in` and `tokens_out` are known, they are priced separately;
  `tokens_cached` is priced at the model's cached-input rate when that rate is
  published. When filling from an OpenCode export, `tokens_out` is
  `info.tokens.output` plus `info.tokens.reasoning` (reasoning is reported
  separately; missing/null reasoning counts as 0).
- If only `est_tokens` is known, the estimate is treated as input tokens. This
  is conservative: it avoids inflating the counterfactual output bill.
- If neither is known, `baseline.est_cost_usd` stays `null`.
- `savings_usd = baseline.est_cost_usd - cost_usd`; it stays `null` when either
  side is unknown. The default baseline model is
  `anthropic/claude-sonnet-5.5`.

## Time heuristic

`baseline.est_time_s = output_tokens / output_tokens_per_s`. The throughput is a
labelled assumption in the pricing table (`output_tokens_per_s_assumed: true`);
it is not a published vendor number. When throughput or output tokens are
unknown, the time estimate stays `null`.

## Pricing table

`configs/pricing.json` is checked in and as-of **2026-12-04**. Each row carries
`source`, `as_of`, and `verified`.

- OpenCode paid rows: `opencode-go/deepseek-v4.1-flash` and
  `opencode-go/glm-5.3` use the **billed list rates**, not the 60%-off display
  prices the Zen page may show; session `info.cost` matches the list rates.
  `opencode/deepseek-v4.1-flash-free` is free and
  `opencode-go/kimi-k3.1-pro` has no discount shown.
- Claude baseline rows: current `anthropic/claude-sonnet-5.5` and
  `anthropic/claude-opus-5.5` list prices.

If a price cannot be confirmed, set `verified: false` and explain it in
`notes`; do not invent a number.

## Caveats

- This is a skeleton: the planner prompt, worker prompt, and ladder are v1
  choices, not a finished orchestration engine.
- `cc run` classifies a worker attempt by exit status and branch changes, then
  fills token/cost actuals from the matching OpenCode session export. If that
  free lookup fails, the actuals stay `null`.
- The split rule uses token estimates and input-token pricing, so it is a
  directional cost comparison, not an invoice.
- Field-log v1 has no `null`; its `0` token/cost values are treated as unknown.
- Tests make no live model, network, or remote-git calls.
