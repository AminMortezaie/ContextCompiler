---
id: ADR-003
title: CLI and MCP parity through shared internal commands
status: accepted
scope: cmd/cc/main.go, internal/mcp/readonly_tools.go, internal/mcp/tools.go
---
decision: cmd/cc/main.go and internal/mcp/tools.go both dispatch to the same internal package Command functions; readonly MCP mode exposes only discovery tools (cc_search, cc_outline, cc_impact, cc_adrs).
why: Prevents behavior drift between CLI and MCP agents while keeping --readonly safe and ultra-lean.
invariant: Adding a new cc subcommand requires updating cmd/cc/main.go; readonly MCP must never expose mutating tools like cc_init or cc_plan.
rejected: Separate business-logic implementations for CLI vs MCP.
