# Design notes

## Why logs and not metrics

Claude Code exports cost twice: as the `claude_code.cost.usage` counter and as the `cost_usd` attribute of each `api_request` log event. The counter is aggregated per export interval, so it cannot be placed before or after a commit inside a session. The event has a timestamp and a request id. prtab uses the events and discards the metrics.

The request id also makes ingestion idempotent. OTLP exporters retry on timeout, and a retried batch must not double the cost. Events without a request id (cancelled calls) are keyed by session, event sequence, timestamp and cost.

## Why attribution happens at read time

The stored facts are requests, commits and GitHub lookups. Which pull request a request belongs to is computed when a report is asked for. A pull request opened a day after the work, or a commit amended and re-pushed, changes the answer without rewriting anything. It also means the rule can change without a migration.

The cost is that every report loads the requests of its window into memory. For a team that is thousands to a few hundred thousand rows. Past that, the right move is a materialized attribution table refreshed on sync, not a different rule.

## The rule, and what was rejected

A request belongs to the next commit in its session; requests after the last commit inherit it for four hours. The cap exists because sessions are resumed: without it, work done the next day keeps charging yesterday's pull request.

- **Attribute the whole session to its branch.** Simpler, and wrong for sessions that touch more than one branch, which is common when an agent is asked to fix something "while you are there".
- **Attribute by wall-clock proximity to a commit, across sessions.** Two developers working in the same repository at the same time would pay for each other's commits.
- **Read the branch from a hook on every prompt.** More accurate for hand-made commits, but it needs something installed on every machine. The `vcs.ref.head.name` resource attribute is the lightweight version of this and is supported as a fallback.

## Commit first, branch second

GitHub's "pull requests for a commit" endpoint is exact, including for merged pull requests and for commits that sit in more than one. It fails for a commit that was rewritten before it was pushed. The branch lookup covers that case but is ambiguous when a branch name is reused, so it is only a fallback, it is recorded as a branch match and not as a commit match, and the commit stays in the retry queue. Long-lived branches (`main`, `develop`, `release/*`) are excluded from the fallback altogether: they have been the head of many pull requests, and a commit pushed straight to one of them belongs to none.

A lookup that fails for one repository (no access, a server error) is recorded as an attempt and backs off like any other. Only a rate limit stops a pass. An earlier version returned on the first error, which let a single unreadable repository block every commit behind it.

## Storage

SQLite through `modernc.org/sqlite`, which is pure Go, so the binary is static and cross-compiles without a C toolchain. One connection serializes writes. Timestamps are Unix milliseconds; money is integer micro-dollars so sums are exact.

## What is deliberately missing

- Budgets and enforcement. prtab observes; it is not in the request path. Gateways do that.
- Prompt or response storage. Nothing prtab reports needs it, and not storing it removes a class of risk.
- A price table. Transcripts carry tokens and no cost, and a built-in table would be wrong within months; `import --prices` takes yours.
- A query language. Eight groupings and three formats; anything else is `--format json` and `jq`.
