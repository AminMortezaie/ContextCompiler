---
id: ADR-001
title: Immutable fixed-prefix ADR context for prompt-cache preservation
status: accepted
scope: internal/compilecmd, internal/mcp, internal/rederive
---
decision: Emit deterministically sorted ADR cards with no timestamps at the start of context via cc rederive compile and cc_adrs.
why: Mid-run context editing or trajectory compression broke LLM API prompt caching in Multi-SWE-bench Go benchmarks, raising USD cost even when raw tokens fell.
invariant: Never inject wall-clock timestamps, random IDs, or non-deterministic map iteration into the compiled ADR prefix.
rejected: Mid-run proxy pruning and per-turn summary rewriting.
