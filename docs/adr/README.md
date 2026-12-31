# Architecture Decision Records

Each file records one decision that was expensive to make and would be expensive to reverse.

| ADR | Title | Status |
|---|---|---|
| [0001](0001-initial-decisions.md) | Initial technology and scope decisions | accepted |
| [0002](0002-m1-implementation-decisions.md) | M1 implementation decisions | accepted |
| [0003](0003-toolchain-linter-and-client-ip.md) | Toolchain, linter and client-IP decisions | accepted |
| [0004](0004-m2-delivery.md) | M2 delivery, recovery and trust boundaries | accepted |
| [0005](0005-m3-retry-policy.md) | M3 retry policy, terminal reasons and recovery | accepted |
| [0006](0006-m4-replay-and-inspection.md) | M4 replay accounting, inspection and browser access | accepted; merged with successful local/branch/main CI |
| [0007](0007-m5-tenancy-keys-limits-and-rotation.md) | M5 tenancy, API keys, admission and secret rotation | accepted before implementation; supersedes 0002 decisions 2, 3 and 7 |
| [0008](0008-m5-go-security-patch.md) | M5 Go security patch | accepted for local implementation; supersedes 0007 toolchain pin |
| [0009](0009-m6-production-contract.md) | M6 tracing, capacity, ordering and delivered retention | proposed; M6 planning only |
| [0010](0010-m6-delivered-retention.md) | Bounded delivered-event retention | accepted for local implementation; ER-035 portion of 0009 |
| [0011](0011-m6-durable-capacity.md) | Durable pending capacity and ingest buffering | accepted for local implementation; ER-032 portion of 0009 |
| [0012](0012-m6-bounded-tracing.md) | Optional bounded event tracing | accepted for local implementation; ER-031 portion of 0009 |
| [0013](0013-m6-sdk-resource-export-boundary.md) | Enforce resource allowlist at tracing export | accepted; clarifies SDK environment handling in 0012 |
| [0014](0014-m6-ordered-sender-progression.md) | Opt-in ordered sender progression | accepted; resolves ER-033 and the PLAN ordering/stretch conflict |

New ADRs are numbered sequentially and never edited after acceptance. A changed mind gets a new ADR
that supersedes the old one.
