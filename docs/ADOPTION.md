# Adopting ContextCompiler (`cc`) in AI Agents

This guide gives copy-pasteable setups for integrating `cc` via **CLI** or **MCP** in Claude Code, Cursor, and OpenCode.

---

## 1. Install the `cc` Binary

```bash
git clone https://github.com/AminMortezaie/ContextCompiler.git
cd ContextCompiler
CGO_ENABLED=0 go build -o /usr/local/bin/cc ./cmd/cc
cc --help
```

- Zero runtime dependencies for Layer 1 (`cc spec`, `cc compile`, `cc init`, `cc mcp`).
- For Layer 2 (`cc spec -verify`), `cc` uses `opencode` on `PATH` (default model `opencode-go/deepseek-v4.1-flash`) or falls back to `OPENAI_API_KEY` / `GROQ_API_KEY`, and gracefully degrades to Layer 1 if no model backend is configured.
- Language coverage: **Java** (Maven/Gradle multi-module `src/main/java` + `src/test/java`), **Go**, **Python**, and **JS/TS**.

---

## 2. CLI Usage

### Layer 1 — Deterministic Spec ($0, <0.5s warm)

Best for fast local exploration, CI/scripts, or when you already know the rough area of the codebase:

```bash
cc spec --repo /path/to/repo "Add retry backoff on HTTP 429 in describe worker"
```

- Auto-initializes `.cc/` on first run and caches the active-surface manifest, import/HTTP/Java flow graph, and git co-change graph in `.cc/surface-flow-cache.json` keyed by `git rev-parse HEAD` (**722 ms cold → 355 ms warm** on a 1,400+ file repo).
- Supported `--format` values: `openspec` (default), `speckit`, `kiro`, `json`.
- Emits **Edit Targets** (full enclosing function bodies), **Read-Only Context**, **Files to Create** (`new_files`), repo rules (`AGENTS.md` / `CLAUDE.md`), coupled `?v=` cache-bust chains, and language-scoped **Verification** commands.
- Directory walk skips `build/`, `target/`, `.gradle/`, `.mvn/`, `out/`, `dist/`, `node_modules/`, `.venv/`, and `vendor/`.

### Layer 2 — Hybrid M5 Verified Spec (~$0.006/task)

Best before dispatching a cheap coding worker (`deepseek-v4.1-flash`, `qwen`, etc.) on an unfamiliar or multi-layer bug:

```bash
cc spec --repo /path/to/repo -verify "Company page shows 0 open roles when filtered by country"
```

- **Stage 1 (High Recall):** 7-channel conflict-free union (BM25+PPR, literal grep, module routing, 1-hop imports, HTTP/cross-layer flow, git co-change, filename/stem boost) capped at 36 candidates. PR #32 lifted Stage-1 pool recall on reachable gold files from **84.2% to 91.2%**.
- **Stage 2 (High Precision):** Lean evidence-grounded verifier (file index + brief reason), parallel snippet extraction, shared-helper root-cause bias, companion promotion, test-to-source pairing (`test_foo.py` / `FooTest.java` / `foo_test.go` → production file; tests stay in Verification), 180s timeout + automatic single half-snippet retry, and Layer-1 fallback on error.
- Override model with `-verify-model <provider/model>`.

---

## 3. MCP Server Setup

`cc mcp` exposes `cc_spec`, `cc_compile`, `cc_init`, `cc_plan`, `cc_log`, and `cc_report` over stdio JSON-RPC.

### Claude Code (`.mcp.json` or `~/.claude.json`)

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

### Cursor (`.cursor/mcp.json`)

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

### OpenCode (`opencode.json`)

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

---

## 4. Recommended Agent Tooling Pattern

When your agent receives a bug report or feature request:

1. **Quick orientation ($0, <0.5s):** Call `cc_spec` with `{"repo": ".", "task": "<issue>", "verify": false}` (or `cc_compile` for raw ranked context).
2. **Before editing / delegating to a cheap worker (~$0.006):** Call `cc_spec` with `{"repo": ".", "task": "<issue>", "verify": true, "budget": 4000}`.
3. **Pass ONLY the compiled spec** to the coding worker. Because noisy files are stripped (30-task avg **0.64 noise files** vs 11+ unverified) and full bodies of Edit Targets are included, cheap models edit the exact file on the first try.
4. **Verify & log:** Run the scoped commands from the spec's `Verification` section, then optionally record cost/savings with `cc_log` and `cc_report`.

---

## 5. Verified Benchmark Evidence (Kuchup, Zero Spoilers)

### 30-Task Progression

| Stage | Source Precision | Notes |
|---|---:|---|
| Baseline `cc spec` (pre-PR #28) | 8.3% | 11.0 avg noise files |
| **PR #31 Hybrid M5 (`cc spec -verify`)** | **56.9%** all-30 | **67.3%** on 28/30 non-fallback; **0.64** avg noise; **11/30** exact |
| **PR #32** co-change + `Files to Create` | Stage-1 recall **84.2% → 91.2%** | Reachable gold files |
| **PR #33** cross-layer & backend multi-layer flow | — | Handler → template → JS/CSS; routes/service/repository/types; `ChG_stem` |

### 5-Task Hard Bakeoff (historical)

| Method | Source Precision | Source Recall (`+RO`) | F1 | Avg Noise Files | Cost / Task |
|---|---:|---:|---:|---:|---:|
| Baseline `cc spec` (M0) | 8.3% | 50.0% | 14.3% | 11.0 | $0 |
| Agentless-style (M1) | 37.5% | 30.0% | 33.3% | 1.0 | $0.0017 |
| `cc` Top-50 + Reranker (M2) | 40.0% | 40.0% (60.0%) | 40.0% | 1.2 | $0.0017 |
| Living Module Specs (M3) | 45.5% | 50.0% | 47.6% | 1.2 | $0.0046 |
| Living Spec + Grep + 1-Hop (M4) | 62.5% | 50.0% | 55.6% | 0.6 | $0.0034 |
| **Hybrid M5 (`cc spec -verify`)** | **87.5%** | **70.0% (80.0%)** | **77.8%** | **0.20** | **$0.0057** |

### Live E2E Worker Results (`deepseek-v4.1-flash`, Hidden Ground-Truth Tests)

PR #31 solved **4/4 unseen** tasks:

- **#727 (`company-cross-country-roles`):** hidden tests **14/14 passed**.
- **#611:** hidden tests **5/5 passed** in 45s for $0.0166.
- **#673:** hidden tests **30/30 passed** for $0.0413.
- **#732:** hidden tests **1/1 passed** for $0.0262.

Earlier bakeoff E2E:

- **#727:** `cc spec -verify` selected `company_roles.py` (1/1, 0 noise) → worker flipped hidden tests from **2 failed / 12 passed** to **14/14 passed (100%)** for $0.049.
- **#610 (`salary-unittext-from-amount`):** `cc spec -verify` selected `catalog/service.py` (1/1, 0 noise) → worker flipped hidden tests from **28 failed / 31 passed** to **56 passed / 3 failed** (25/27 salary tests fixed) in 58s for $0.012.
- **#730 (`badge-object-dates`):** `cc spec -verify` ran in 22s (down from 94s) and surfaced `board/render.js` (Edit) + `utils.js` (Read-Only); hidden test stayed 1 failed / 3 passed because the regression required adding `toString()` on the `utils.js` return object.
