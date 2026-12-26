---
id: ADR-002
title: Deterministic packet ordering in speccmd
status: accepted
scope: internal/speccmd/packet.go
---
decision: Sort all FileAnchor, SymbolAnchor, and NewFileTarget entries deterministically by path and symbol name before formatting.
why: Byte-identical spec packets are required for reproducible benchmarks and cache hits across retries.
invariant: Options may filter content but must never introduce Go map iteration non-determinism into packet output.
rejected: Unsorted map traversal or timestamped packet headers.
