---
id: ADR-004
title: DAG stage audit receipts and retry/fallback boundaries
status: accepted
scope: internal/orchestrate/plan_graph.go, internal/orchestrate/run_dag.go
---
decision: PlanDAG validates acyclicity before execution; RunDAG executes disjoint stages in isolated worktrees and records AuditReceipt and StageReport per stage.
why: Prevents parallel worker merge conflicts and ensures every stage failure or fallback is auditable in RunReport.
invariant: PlanDAG rejects dependency cycles before running any worker; AuditReceipt records remain immutable once emitted.
rejected: Shared working-tree concurrent edits without worktree isolation.
