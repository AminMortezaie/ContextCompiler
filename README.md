# ContextCompiler (`cc`)

**ContextCompiler** is a single-binary Go CLI and stdio MCP server that turns a repository and a natural-language task into a **compact, surgical, token-budgeted spec** — so cheap coding models (like `deepseek-v4.1-flash`) fix real bugs without burning tokens on noisy files or whole-repo dumps.

- **Layer 1 (`cc spec`, $0, <0.5s warm):** Deterministic BM25 + Personalized PageRank + HEAD-keyed active-surface & import/HTTP flow graph cache (`.cc/surface-flow-cache.json`). Emits tiered **Edit Targets** (full enclosing function bodies), **Read-Only Context**, repo rules, coupled cache-bust chains, and scoped verification commands in `openspec`, `speckit`, `kiro`, or `json`.
- **Layer 2 (`cc spec -verify`, ~$0.006/task):** Hybrid M5 2-stage verifier — 5-channel conflict-free recall union (cap 36) followed by an evidence-grounded code-snippet verifier (180s timeout + half-snippet retry, graceful Layer-1 fallback). Cuts noisy files by **27–55×** and boosts source file precision by **~10×**.
- **Agent-native:** Works identically via CLI or stdio MCP (`cc mcp`) in Claude Code, Cursor, and OpenCode. See [`docs/ADOPTION.md`](docs/ADOPTION.md) for copy-paste configs.

---

## Quick Start

```bash
# Build a static binary (zero runtime deps)
CGO_ENABLED=0 go build -o /usr/local/bin/cc ./cmd/cc

# Layer 1 — instant $0 deterministic spec (<0.5s warm, auto-inits .cc/ on first run)
cc spec --repo /path/to/repo "Company page shows 0 open roles when filtered by country"

# Layer 2 — Hybrid M5 verified spec (~$0.006/task, surgical Edit Targets)
cc spec --repo /path/to/repo -verify "Company page shows 0 open roles when filtered by country"

# Output formats: openspec (default) | speckit | kiro | json
cc spec --repo /path/to/repo --format json --budget 4000 "Fix salary unitText parsing"

# Start stdio MCP server for Claude Code / Cursor / OpenCode
cc mcp
```

Full MCP setup snippets (Claude Code, Cursor, OpenCode) and agent workflow recipes live in **[docs/ADOPTION.md](docs/ADOPTION.md)**.

---

## Verified Real-Repo Benchmarks

All benchmarks were measured on real production PRs from a 1,400+ file polyglot repo (Python, JS/TSX, HTML, SQL, Go) checked out at `<commit>~1` with **zero file spoilers** and evaluated against hidden ground-truth diffs and unit tests using `opencode-go/deepseek-v4.1-flash`.

### Localization Precision & Noise Reduction (5-Task Hard Bakeoff)

| Method | Source Precision | Source Recall (`+RO`) | F1 | Avg Noise Files | API Cost / Task |
|---|---:|---:|---:|---:|---:|
| **M0** — Baseline `cc spec` | 8.3% | 50.0% | 14.3% | 11.0 | $0 |
| **M1** — Agentless-style tree | 37.5% | 30.0% | 33.3% | 1.0 | $0.0017 |
| **M2** — `cc` Top-50 + Reranker | 40.0% | 40.0% (60.0%) | 40.0% | 1.2 | $0.0017 |
| **M3** — Living Module Specs | 45.5% | 50.0% | 47.6% | 1.2 | $0.0046 |
| **M4** — Living Spec + Grep + 1-Hop | 62.5% | 50.0% | 55.6% | 0.6 | $0.0034 |
| **M5 — Hybrid 5-Channel + Code Verifier (`cc spec -verify`)** | **87.5%** | **70.0% (80.0%)** | **77.8%** | **0.20** | **$0.0057** |

On 10-task generalization (5 bakeoff + 5 unseen tasks across Python, JS, SQL, TSX, Go): **94.7% Stage-1 recall union (18/19 gold files)**, **73.3% precision**, **0.40 avg noise files** (27–55× less noise than baseline), **$0.0065/task**.

### Live End-to-End Worker Tests (`cc spec -verify` → `deepseek-v4.1-flash` → Hidden Tests)

| Task | `cc spec -verify` Edit Target | Worker Cost / Time | Hidden Tests Before | Hidden Tests After |
|---|---|---:|---|---|
| **#727** `company-cross-country-roles` | `company_roles.py` (1/1 exact, 0 noise) | $0.049 / 251s | 2 failed, 12 passed | **14/14 passed (100%)** |
| **#610** `salary-unittext-from-amount` | `catalog/service.py` (1/1 exact, 0 noise) | $0.012 / 58s | 28 failed, 31 passed | **56 passed, 3 failed** (25/27 salary tests fixed) |
| **#730** `badge-object-dates` | `board/render.js` (caller; `utils.js` in RO) | 65s (22s verify) | 1 failed, 3 passed | 1 failed, 3 passed *(subtle `toString()` hardening in `utils.js`)* |

**HEAD-keyed surface/flow cache speedup** (`.cc/surface-flow-cache.json` on 1,400+ files): **722 ms cold → 355 ms warm (2.03× faster)**, auto-invalidated whenever `git rev-parse HEAD` changes.

---

## Command Reference

| Command | Purpose | Key Flags |
|---|---|---|
| `cc spec <task>` | Compile a surgical task spec (Layer 1 $0 or Layer 2 `-verify`) | `--repo`, `--budget`, `--format`, `-verify`, `-verify-model`, `--out`, `--out-dir` |
| `cc compile` | Compile `.cc/context.json` into a raw token-budgeted context | `--repo`, `--task`, `--budget`, `--out` |
| `cc init <repo>` | Index repo graph (`.cc/context.json`, `symbols.json`) | `--out`, `--no-summarize`, `--force`, `--cbm` |
| `cc mcp` | Serve all `cc_*` tools over stdio MCP | *(none)* |
| `cc plan` | Split multi-file tasks only when disjoint & cheaper | `--task`, `--context`, `--pricing`, `--dry-run` |
| `cc run` | Execute a plan on the cheapest-first worker ladder | `--plan`, `--log`, `--allow-kimi` |
| `cc log` / `cc report` | Record v2 JSONL field-log runs & compute Sonnet savings | `--log`, `--pricing`, `--json` |

## Development

```bash
gofmt -l .
go test -count=1 ./...
CGO_ENABLED=0 go build ./cmd/cc
```
