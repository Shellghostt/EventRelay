# ADR 0008 — M5 Go security patch

- Status: accepted for local implementation
- Date: 2026-12-21
- Supersedes: ADR 0007's Go 1.26.11 toolchain pin only

## Context

The resumed M5 `govulncheck -test ./...` reports GO-2026-7052, GO-2026-7051,
GO-2026-7049, GO-2026-7039 and GO-2026-7037 in Go 1.26.11, all fixed in Go 1.26.12.
The original November clean scan predates these December advisories.
See [Go release history](https://go.dev/doc/devel/release#go1.26) and the
[Go advisory database](https://pkg.go.dev/vuln/GO-2026-7039).

## Decision

Use Go 1.26.12 for the toolchain directive and Docker builder. Retain the Go 1.26.0
language/module floor and the existing dependency graph. CI follows the module toolchain.
Leave accepted ADR 0007 unchanged. Record fresh local test/race/lint/build, browser,
packaging and vulnerability results before declaring the updated branch locally verified.

## Consequences

This is a patch toolchain change with no intended API or data-model changes. Original
measurements remain historical; final CI still requires separate publication authorization.
