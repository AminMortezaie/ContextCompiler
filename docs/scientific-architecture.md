# ContextCompiler v0.2 — Scientific Architecture Specification

Status: implementation spec for `cc plan` + `cc run`. Scope: one large natural-language software engineering task; output is an execution DAG of small, optimal, conflict-free slices executed by cheap parallel sub-agents, gated by deterministic verification and merge.
North star: lower total USD and wall-clock cost while holding or improving pass rate versus a single strong agent. Never assume cheaper prompts mean cheaper runs.

## 1. Why Naive Context Injection and Naive Parallelism Fail

### 1.1 Upfront hunk injection

- **Context Has a Price** (arXiv:2611.22238; >20,000 runs on SWE-bench Verified, SWE-bench, Loc-Bench): under a 1/10 cached-input price, pre-injecting retrieved code cut read/search commands 18–34% but raised cost 33–42% with no measurable pass-rate gain.
- Removing old observations saved 19–36% without a cache discount but raised cost 38–116% with a tenth-price cache. Shorter prompts do not guarantee cheaper runs because agents take more steps.
- Local 5-task `cli/cli` A/B (`ab-cli-5task-report.md`, `deepseek-v4.1-flash`): `cc` cut steps 73→57 (-21.9%) but worker cost rose $0.07776→$0.08506 (+9.4%) and pass rate fell 4/5→3/5.
- Implication: compile compact, *targeted* context; measure cached/uncached/output cost and agent behavior, not prompt length. Do not dump raw hunks upfront.

### 1.2 Naive parallelism

- **When Are Parallel Subagents Effective?** (arXiv:2611.33893; NL2Repo, ProgramBench): random tasks gain only +1–5 pp hidden-test pass rate at 1.4–3.8× cost (2.6–3.8× on ProgramBench); at equal cost a single agent matches or beats parallel subagents. Hard-task gains trace to self-checking, fresh context, and modularity.
- **What Do Additional Agents Buy?** (arXiv:2612.28759): optimized single-agent systems match or beat every tested MAS on newer backbones (Sonnet 5, Gemini 3.8 Flash), up to 3× cheaper; MAS wins only on older/weaker backbones (Sonnet 4.6, Qwen3-235B) where fresh isolated contexts counteract early stopping or long-trajectory plateaus.
- Implication: parallelism must be earned by independent work, fresh-context benefit, and verified cost savings. Keep reasoning in the orchestrator; parallelize only disjoint DAG branches; use cheap workers where they help.

## 2. Five Scientific Pillars

### Pillar 1 — Cohesion-Aware Graph Partitioning

- **Co-Coder / When Parallelism Pays Off** (arXiv:2606.00953): static dependency graph, isolate structural hub files first, partition remaining files by community detection into low-coupling slices, schedule with a dependency-aware DAG. On 28 tasks from DevEval and CodeProjectEval: up to +14.0% pass rate, 2.10× wall-clock speedup, up to -35% API cost; largest gains on dependency-dense projects.
- `cc`: build weighted file graph from `.cc/context.json` (`entities`, `edges` with `imports`/`calls`/`tests`/`co_change` from `internal/initproj`) + `.cc/symbols.json`. Degree/betweenness above threshold → hub slice (serialize). Remaining files → deterministic community detection (label propagation/merge, path-order tie-breaks), capped by files/tokens. Build `PlanDAG` edges from cross-slice dependencies; execute only independent topological levels concurrently.
- **When to Use Subagents** (arXiv:2609.19759) / **Towards a Science of Scaling Agent Systems** (arXiv:2512.08296): measure candidate-subgraph modularity and cross-package bridge-edge sparsity before splitting. Tightly coupled work (low modularity Q < 0.25 or ≤2 coupled packages without a sparse cut) gets **one** `single` worker to avoid cold-start overhead.
- **Co-Coder** (arXiv:2606.00953): only sparse bridge-edge cuts justify multi-cluster slices; isolate cross-module in-hubs at stage 0, top-level out-hubs at the final stage, and merge tightly coupled files into coarse clusters that never fragment into 1-file micro-slices.
- **Pareto cap** (arXiv:2609.17464): flat `D=1`, at most `max_parallel` (default 4) parallel worker slices; merge smallest/most-coupled sibling clusters when over cap. `--all` / `--force-split` explicitly bypass this gate for full-repo partitioning.

### Pillar 2 — Isolated Git Worktrees + Test-Verified Merge

- **CAID / Effective Strategies for Asynchronous Software Engineering Agents** (arXiv:2603.21489): centralized task delegation, asynchronous isolated workspaces, branch-and-merge consolidation with executable test-based verification. +25.6% absolute on PaperBench, +14.7% on Commit0.
- `cc`: one `git worktree` per slice on branch `cc/<run>/<slice>` from `BaseSHA`; worker may write only `Slice.Files`; commit inside its worktree. Orchestrator applies/cherry-picks slices in DAG order onto base, then runs acceptance + regression tests. Conflicting diff or red test → no merge; escalate or re-plan. Zero shared-workspace conflicts.

### Pillar 3 — Cheap Parallel Sub-Agents + Structured Diagnostic Briefs + Timeout Cascade

- **Can Small Agents Collaborate?** (arXiv:2601.11327): orchestrator reasoning yields the largest gains; reasoning inside sub-agents gives limited/negative benefit; performance tracks orchestrator capacity. Decomposition stays in the orchestrator.
- Workers receive a compact structured `Brief` (goal, target symbols, interface contracts, acceptance test command, constraints) plus on-demand local search — never raw code hunk dumps.
- **SHERLOC** (arXiv:2606.24820): compact repository tools + diagnostic localization reaches 84.33% accuracy@1 on SWE-bench Lite and 81.27% recall@1 on SWE-bench Verified; injecting locations + diagnostic findings gains +5.95 pp repair and cuts localization/total tokens 36.7% / 23.1%. **ColGREP** (arXiv:2610.05099): <2B semantic-search agents cut CPU trajectory latency 44.1% and tokens 29.1% on SWE-bench Lite and Multi-SWE-bench Flash.
- **Delegent** (arXiv:2611.33098): frontier orchestrator delegates easy subtasks to an SLM; 27B FP8 cuts frontier coding cost 67% (agentic search 59%), 2B cuts coding cost 66%, no loss.
- **Timeout Cascades** (arXiv:2611.24324): small model first, escalate only on failure/timeout; up to 33% lower GPU-hour cost, -16.4% on all SWE-bench Verified, nearly matching an oracle router.
- `cc`: reuse `DefaultLadder` in `internal/orchestrate/runner.go`; per-slice timeout/attempt/USD budget; failed or timed-out slice escalates to the next ladder model, then planner/hub.

### Pillar 4 — Subtask-Tree Context Compilation & Prefix-Cache-Safe Pruning

- **Spine** (arXiv:2610.37224): `SpineTree` records subtask boundaries; just-in-time compilation keeps unfinished subtasks' interactions and replaces completed subtasks with their results while preserving prefix-cache reuse. +11.8% SWE-Milestone, -32.4% cost, +17.3% ProgramBench, and comparable SWE-Milestone to recursive subagents at 73.7% lower total cost.
- **CORVUS** (arXiv:2607.22711): decouple file-read actions from observations via a synchronized file registry, injecting current contents each reasoning cycle. -9–50% input tokens, -15–32% final prompt length, up to -37% reasoning cycles on SWE-POLYBENCH_VERIFIED and SWE-BENCH PRO, comparable pass rates.
- **JetBrains Observation Masking / The Complexity Trap** (arXiv:2508.21433, DL4C @ NeurIPS 2025): rolling observation masking halves cost versus raw history and matches or exceeds LLM summarization; hybrid masking+summary saves a further 7% / 11%.
- `cc`: compile each call from `PlanDAG` state. Stable system+plan prefix; append-only worker transcript; completed slices become one deterministic verified summary (result, diffstat, `AuditReceipt`, touched symbols). Keep unfinished slice interactions; inject current file contents from the registry; never re-read unchanged files. Mask raw tool outputs older than a fixed window; no LLM summarization on the hot path. Parallelize only truly independent branches.

### Pillar 5 — Deterministic State Machine + Independent Auditor Gate

- **Model Specializer** (arXiv:2612.25603): state-gated verification and preconditions blocked unsound requests; response auditing cut failures from 15% to 5% across 150 adversarial runs; held-out performance improved in 76% of 50 runs. Verification guidance beats trusting the actor.
- `cc`: explicit states `DRAFT → PLANNED → RUNNING → AUDITING → MERGED | ESCALATED`. A cheap worker's "pass" is advisory only. An independent deterministic Auditor re-runs the real sandbox from base + slice commit, checks diff ⊆ `Slice.Files`, runs `TestCmd` plus regression checks, and validates interface contracts. It writes `AuditReceipt`; merge requires `Verdict == "pass"`. Fail closed: scope violation, non-zero exit, or regression → no merge and escalation/re-plan.

## 3. Minimal Go Implementation Plan (`cc plan` + `cc run`)

Existing seams to reuse:

- `internal/initproj`: writes `.cc/context.json` (`ContextFile`: files, modules, entities, edges) and `.cc/symbols.json`; relations `imports`, `calls`, `tests`, `co_change`.
- `internal/compiler`: deterministic hybrid gather → typed expand → rank → budget pack → sufficiency. `internal/speccmd`: Layer-1 deterministic spec (`FilesToEdit`, `NewFiles`, `Tests`, `Verification`) and optional Stage-1/Stage-2 verifier.
- `internal/orchestrate`: `PlanDraft`/`BuildSpec` cost gate, `DefaultLadder`, `Runner`, `OpenCodeRunner`, per-subtask branch and `Integrate`. v0.2 extends this package.
- `internal/state` symbols, `internal/tokens`, `internal/fieldlog`/`pricing` cost rows, `internal/eval` harness.

### Data schemas

```go
type PlanDAG struct {
	Version   string  `json:"version"`
	Task      string  `json:"task"`
	Repo      string  `json:"repo"`
	BaseSHA   string  `json:"base_sha"`
	PlanModel string  `json:"planner_model,omitempty"`
	Slices    []Slice `json:"slices"`
	Edges     []Dep   `json:"edges,omitempty"`
}

type Dep struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type Slice struct {
	ID          string      `json:"id"`
	Kind        string      `json:"kind"`
	Files       []string    `json:"target_files"`
	ReadFiles   []string    `json:"read_only,omitempty"`
	Deps        []string    `json:"deps,omitempty"`
	Symbols     []SymbolRef `json:"symbols,omitempty"`
	Brief       Brief       `json:"brief"`
	EstTokens   int         `json:"est_tokens"`
	MaxUSD      float64     `json:"max_usd,omitempty"`
}

type SymbolRef struct {
	File string `json:"file"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
	Line int    `json:"line,omitempty"`
}

type Brief struct {
	Goal        string      `json:"goal"`
	Symbols     []SymbolRef `json:"symbols,omitempty"`
	Interfaces  []string    `json:"interfaces,omitempty"`
	TestCmd     string      `json:"test_cmd"`
	Constraints []string    `json:"constraints,omitempty"`
}

type AuditReceipt struct {
	SliceID    string       `json:"slice_id"`
	RunID      string       `json:"run_id"`
	Worktree   string       `json:"worktree,omitempty"`
	Branch     string       `json:"branch"`
	BaseSHA    string       `json:"base_sha"`
	HeadSHA    string       `json:"head_sha"`
	DiffFiles  []string     `json:"diff_files"`
	Command    string       `json:"command"`
	ExitCode   int          `json:"exit_code"`
	DurationMS int64        `json:"duration_ms"`
	StdoutHash string       `json:"stdout_hash,omitempty"`
	Checks     []AuditCheck `json:"checks"`
	Verdict    string       `json:"verdict"`
	Auditor    string       `json:"auditor"`
}

type AuditCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}
```

CLI contracts:

- `cc plan --repo . --task ... --out plan.json` emits `PlanDAG` (deterministic partition and briefs; strong planner may refine wording/symbols, never widen file scope).
- `cc run --plan plan.json --repo . --jobs N --worktrees .cc/worktrees` executes the DAG, writes receipts to `.cc/receipts/<run>.jsonl`, and merges only audited slices.

### Milestones

- **M1 — Planner/divider:** `internal/orchestrate/plan_graph.go` builds weighted file graph from `ContextFile` + `SymbolsFile`, isolates hubs, runs deterministic communities, emits `PlanDAG` + `Brief`s. Tests: synthetic graph + `cli/cli`; slices disjoint, DAG acyclic, no raw hunks in `Brief`, deterministic repeat bytes.
- **M2 — Executor/Auditor:** per-slice `git worktree`, parallel DAG levels, timeout ladder, deterministic Auditor (`git apply`/commit, diff-scope check, focused `TestCmd`, regressions), test-gated `Integrate`, receipt persistence. Tests: concurrent slices never share a worktree; out-of-slice edit fails audit; failing slice escalates; only passing slices merge.
- **M3 — Prove economics:** A/B on 5–10 real multi-file tasks (Multi-SWE-bench Go subset) comparing Arm A single agent vs Arm B `cc` decomposed cheap parallel workers. Gate: equal/higher pass rate at lower total USD and wall time on multi-file tasks; log tokens/cached tokens/USD via `fieldlog`. Abandon or retune partitions where the gate fails.

Non-negotiables: no LLM in the compile hot path; deterministic IDs/ordering; one writer per file; no merge without independent test verification; prefix-cache-safe prompts; fail closed.

## Round 2 Empirical & Scientific Upgrades (v0.6)

Verified fixes for Wall 1 (pass rate) and Wall 2 (prefix-cache dollar cost), grounded in `science-round2-passrate-and-cache.md`:

- **Byte-exact shared static prefix (`arXiv:2612.00909`, `arXiv:2611.22238`).** `PlanDAG.SharedPrefix` is computed once per plan (offline rules + exact task prompt + deterministic repo context) and prepended byte-identically to every slice worker prompt before its small trailing slice delta. Keeping the immutable shared prefix out of eviction costs no extra per-session memory and protects tool/command-format adherence (+10–22 pp), while avoiding the 33–42% retrieval and 38–116% pruning penalties measured under cached-input pricing. Worker histories stay append-only.
- **AST-derived cross-slice contract (`arXiv:2408.02232` SpecRover, `arXiv:2407.01489` Agentless, `arXiv:2502.02747` PatchPilot).** For multi-slice plans, exported types, interfaces, and function/method signatures from target and parent Go packages are extracted with `go/parser` (zero LLM tokens, <=40 compact lines) so parallel workers agree on repository types and conventions before coding. Localization, contract emission, repair, and validation remain distinct deterministic phases.
- **Graph-derived test-impact map (`arXiv:2603.17973` TDAD, `arXiv:2510.23761` TDFlow).** Exact `*_test.go` files, test packages, and direct importer packages covering localized packages are listed (<=15 compact lines, zero LLM tokens). No generic "do TDD" procedural instructions are emitted, since generic TDD prose raised regressions (6.08% → 9.94%) while targeted impact context cut them 70%. Reproducing and validating tests remains the gated bottleneck.
- **Sparse expert routing and candidate validation (`arXiv:2602.22124` SWE-Protégé, `arXiv:2612.28038` LazySweep).** `ab_multiswe.py` supports separate `--model` and `--arm-b-model` routing so cheap/free parallel workers can be compared fairly against same-model A/B, and records cached vs uncached tokens from OpenCode stream JSON. Deferred boundary sweeps preserve the shared prefix; expert calls are budgeted sparsely.
