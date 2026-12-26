---
id: ADR-005
title: Zero-dependency Go static scan with optional CBM enrichment
status: accepted
scope: internal/initproj/cbm.go, internal/rederive/scan.go
---
decision: Use Go stdlib go/parser and lightweight polyglot regex scanning as the zero-dependency default; codebase-memory-mcp (CBM) is strictly optional with CC_CBM_TIMEOUT fallback.
why: Keeps scans sub-second and portable on any Linux/macOS box without requiring external daemons or API calls.
invariant: cc rederive scan must always run in 0 LLM tokens ($0) and gracefully degrade if git history or CBM is unavailable.
rejected: Mandatory external language-server or tree-sitter daemon.
