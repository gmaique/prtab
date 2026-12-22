# prtab

What did the coding agents' spend buy?

prtab is for a team that pays for Claude Code by the token and already knows how much each developer spends. It answers the next question: how much of that went into pull requests that merged, how much into ones that were closed, and how much into work that never reached a branch.

```
$ prtab report --by outcome
OUTCOME                      COST     REQS  SESSIONS  USERS  INPUT   OUTPUT  CACHE READ
merged                       $12.78   77    2         1      128.4k  77.3k   4.61M
not tied to a branch         $2.66    14    1         1      23.5k   12.6k   909.1k
branch without pull request  $1.28    33    2         1      51.9k   34.8k   2.00M
open pull request            $0.7053  17    1         1      30.0k   16.0k   1.25M
closed without merge         $0.3436  9     1         1      15.6k   11.1k   433.2k
TOTAL                        $17.77   150                    249.3k  151.9k  9.20M

$ prtab report --by pr
PR                                      COST     REQS  SESSIONS  USERS  INPUT   OUTPUT  CACHE READ  TITLE
acme/checkout-api#42                    $12.78   77    2         1      128.4k  77.3k   4.61M       Retry failed webhooks with backoff
acme/storefront (unattributed)          $2.66    14    1         1      23.5k   12.6k   909.1k
acme/storefront@feat/dark-mode (no PR)  $1.28    33    2         1      51.9k   34.8k   2.00M
acme/checkout-api#45                    $0.7053  17    1         1      30.0k   16.0k   1.25M       Fix half-cent rounding in refunds
acme/checkout-api#47                    $0.3436  9     1         1      15.6k   11.1k   433.2k      Bump dependencies
TOTAL                                   $17.77   150                    249.3k  151.9k  9.20M
```

It is one Go binary. It receives Claude Code's OpenTelemetry export directly, stores it in SQLite, ties each model call to a commit, asks GitHub which pull request contains that commit, and reports. Nothing is installed on developer machines beyond the telemetry settings Claude Code already supports.

Those tables are the output of `prtab demo`, which runs the whole pipeline on synthetic telemetry in one process, with a fake GitHub API.

## Status: what has and has not been run on real data

There are two ways in, and only one has seen real data.

- **`prtab import` (local session files): run on real sessions.** On 2026-12-22 it read 143 transcript files written by Claude Code 2.1.355 on the author's machine: 1,274 model calls in 15 sessions over five weeks, 4 repositories resolved from their git remotes, a branch on every call, and nothing duplicated on a second run. Every one of those sessions was on a default branch, so none mapped to a pull request; this exercised parsing, deduplication and repository resolution, not pull request attribution. Transcripts carry tokens and no cost, so dollars depend on a price file you supply.
- **The OTLP receiver (team telemetry): not yet.** It has not ingested telemetry from a real Claude Code session. The test suite and the demo use payloads built from the event names and attributes in the [Claude Code monitoring documentation](https://code.claude.com/docs/en/monitoring-usage), in both OTLP encodings. If a real exporter names a field differently from the documentation, prtab will miss it.

The number that matters and is still unknown: on a real team, what share of spend ends up attributed to a pull request. Through telemetry, prtab can only see commits the agent made itself (see [Limits](#limits)), so that share depends on how your developers work. Run it for a week, read `--by outcome`, and compare the total with your provider's console before trusting it.

## Should you use this or something else?

Cost per pull request for coding agents already exists in commercial products. Check these first; all were read from their own documentation in December 2026, none was run:

| Product | What it reports | How it links a session to a pull request |
|---|---|---|
| [LangSmith](https://docs.langchain.com/langsmith/coding-agents) | cost per merged PR, cost per PR by state, top PRs by cost, for several agents | a plugin per agent records repository and branch |
| [LangWatch](https://langwatch.ai/docs/coding-agents/pull-requests) | what each pull request cost, across sessions and contributors | the session reports its branch; branch maps to pull requests |
| [Coralogix](https://coralogix.com/docs/user-guides/ai/code-agents/roi/) | attributed cost per PR and per epic | Claude Code hooks tie the session's branch to pull requests |
| [nOps](https://www.nops.io/blog/ai-cost-per-pull-request-pr-cost/) | a comment with the AI cost on each merged or closed PR | exact when work ran through its agent, otherwise estimated from the author's spend |
| [Dash0](https://www.dash0.com/docs/dash0/ai-sdlc/insights/track-cost) | cost per merged assisted PR, as total spend divided by merged PRs | a ratio, not per-PR attribution |

Closer to home:

- [codeburn](https://github.com/getagentseal/codeburn) (MIT) reads the session files on one machine and shows spend by branch and by pull request for that developer. If you want your own numbers and not a team's, use it; it needs no server.
- [ccusage](https://github.com/ccusage/ccusage) does the same for usage and cost without the pull request view.
- [Claude Code analytics](https://code.claude.com/docs/en/analytics) on Team and Enterprise plans attributes merged pull requests to Claude Code. It shows no cost per pull request, and the contribution metrics are not available to API customers.

Where prtab is different: it is open source and self-hosted, it covers the whole team from one place, and it needs no plugin, hook or wrapper on developer machines. The price of that last point is real. Products that install a hook see the branch on every turn; prtab only learns the branch when the agent itself runs `git commit`.

If you already run one of the products above, turn on their feature. If you cannot send this data to a vendor, or do not want to roll a plugin out to every laptop, prtab is the option.

## Try it

Download a binary for Linux, macOS or Windows from the [releases page](https://github.com/gmaique/prtab/releases), or build it with Go 1.26 or newer:

```sh
go install github.com/gmaique/prtab/cmd/prtab@latest
```

Then, with no server and no configuration, on the sessions already on your disk:

```sh
prtab import                          # reads ~/.claude/projects into ./prtab.db
prtab report --since all --by branch
```

or on synthetic data, to see every kind of row:

```sh
prtab demo
```

### Import from local sessions

`prtab import` reads the session transcripts Claude Code keeps under `~/.claude/projects`. It needs nothing exported and nothing enabled: each model call in a transcript carries its working directory, git branch, model and token counts. The repository comes from the `origin` remote of the working directory, and the branch is used directly, so this path does not depend on the agent making the commit.

```sh
prtab import --only ~/work --user alice --prices prices.json
GITHUB_TOKEN=... prtab sync           # looks up the pull request of each imported branch
```

- Transcripts hold no cost. Pass `--prices` with a JSON file of model id to USD per million tokens ([`examples/prices.example.json`](examples/prices.example.json) shows the shape); without it requests are imported with their tokens and a cost of zero. prtab ships no price table because it would go stale.
- It is local and per machine. For a team view, every developer would have to run it against a shared database, which is what the telemetry path avoids.
- Importing twice stores nothing twice, and a call that also arrived by telemetry is stored once.
- Imported sessions carry a branch and no commit, so `prtab sync` looks up the pull request by branch name. That is less exact than the commit lookup when a branch name is reused, and sessions on `main` or another long-lived branch stay "branch without pull request".

## Run it

```sh
export GITHUB_TOKEN=...            # read access to pull requests of the repositories involved
export PRTAB_INGEST_TOKEN=...      # optional: require this bearer token on ingestion
prtab serve --db /var/lib/prtab/prtab.db
```

It listens for OTLP/HTTP on 4318 and OTLP/gRPC on 4317. With Docker, [`examples/docker-compose.yml`](examples/docker-compose.yml) builds the image from this repository and keeps the database in a volume:

```sh
docker compose -f examples/docker-compose.yml up -d
```

prtab does not terminate TLS. Put it behind a reverse proxy that does if telemetry crosses a network you do not control.

Point Claude Code at it. These go in managed settings, user settings or the shell; Claude Code ignores OTLP exporter variables set in a repository's own `.claude/settings.json`. A complete file is in [`examples/claude-code-settings.json`](examples/claude-code-settings.json).

| Variable | Why prtab needs it |
|---|---|
| `CLAUDE_CODE_ENABLE_TELEMETRY=1` | turns telemetry on |
| `OTEL_LOGS_EXPORTER=otlp` | cost is carried by the `api_request` log event, not by a metric |
| `OTEL_EXPORTER_OTLP_ENDPOINT=http://host:4318` | where prtab listens |
| `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` | `http/json` and `grpc` (port 4317) also work |
| `OTEL_METRICS_INCLUDE_REPOSITORY=true` | adds the `vcs.*` repository attributes; without it there is no repository to group by |
| `OTEL_LOG_TOOL_DETAILS=1` | adds the commit SHA and branch to the `tool_result` of a `git commit`; without it nothing can be tied to a commit |
| `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer <token>` | only if `PRTAB_INGEST_TOKEN` is set |
| `OTEL_RESOURCE_ATTRIBUTES=team.id=payments` | optional, enables `--by team` |

**Read this before enabling `OTEL_LOG_TOOL_DETAILS=1`.** That setting makes Claude Code export every Bash command, tool input, and MCP and skill name, for every developer. prtab reads the commit SHA and branch from those events and stores nothing else from them, but the data leaves the developer's machine and travels to wherever the exporter points. For many security teams this is the deciding factor. Send it only to a collector you control.

To check your setup, [`examples/otlp-logs.json`](examples/otlp-logs.json) is a minimal batch with the two events prtab uses:

```sh
curl -X POST http://localhost:4318/v1/logs -H 'Content-Type: application/json' --data @examples/otlp-logs.json
prtab report --since all
```

## Reports

```sh
prtab report --by outcome             # merged, open, closed, no pull request, no branch
prtab report                          # by pull request, last 30 days
prtab report --by repo --since 7d
prtab report --by model --format markdown
prtab report --server http://host:4318 --by team   # from another machine
prtab report --by ticket              # PROJ-123 taken from the branch name, then the PR title
prtab sync                            # resolve commits and refresh pull request states now
prtab prune --older-than 180d         # delete old requests and commits
```

`--by` takes `pr`, `outcome`, `ticket`, `repo`, `branch`, `user`, `team` or `model`. `--format` takes `table`, `markdown` or `json`. `prtab serve` runs the sync on a timer; `prtab sync` runs it once against a local database. The server has a small dashboard at `/` and Prometheus gauges at `/metrics`.

Outcome reflects each pull request as of the last sync. Open pull requests are re-read hourly. `prtab serve --retention 180d` prunes daily; without it everything is kept.

The dashboard, here on the demo data (`prtab demo --db demo.db`, then `prtab serve --db demo.db`):

![prtab dashboard showing cost by outcome, pull request, repository and model](docs/dashboard.png)

### The pull request comment

```sh
prtab comment --repo acme/checkout-api --pr 42
```

posts this, and edits the same comment on later runs:

> ### Agent cost for this PR: $12.78
>
> | Model | Cost | Requests | Input | Output | Cache read |
> |---|---:|---:|---:|---:|---:|
> | claude-opus-5-6 | $12.65 | 65 | 113.2k | 66.5k | 3.97M |
> | claude-haiku-5-5 | $0.1324 | 12 | 15.2k | 10.7k | 635.2k |
>
> 2 sessions, 1 contributor. Attribution: 91% before a commit, 9% after the last commit.

The comment counts contributors and never names them. It is optional; [`examples/pr-cost-comment.yml`](examples/pr-cost-comment.yml) is a GitHub Actions workflow that runs it on every push to a pull request, and it needs the prtab server to be reachable from the runner.

## How a model call finds its pull request

Three facts arrive separately, and prtab joins them.

1. **Cost.** Each `api_request` event carries `cost_usd_micros` (and `cost_usd`; prtab reads the integer and falls back to the float), token counts, the model and the session.
2. **Repository.** With `OTEL_METRICS_INCLUDE_REPOSITORY=true` every event carries `vcs.owner.name` and `vcs.repository.name`, derived once per session from the `origin` remote.
3. **Commit.** With `OTEL_LOG_TOOL_DETAILS=1`, the `tool_result` of a successful `git commit` carries `vcs.ref.head.revision` and `vcs.ref.head.name`.

The rule: work precedes its commit, so **a request belongs to the next commit made in the same session**. Requests after the session's last commit inherit it for four hours, which covers pushing, opening the pull request and answering review; later than that, a resumed session is treated as new work. A session that moves between branches is split at each commit.

prtab then asks GitHub for the pull requests containing the commit (`GET /repos/{owner}/{repo}/commits/{sha}/pulls`). If GitHub does not know the commit, usually because it was amended or squashed before the push, prtab falls back to the pull request whose head is the commit's branch. It does not do that for long-lived branches (`main`, `master`, `develop`, `release/*` and the like), because such a branch has been the head of many pull requests and picking one would be a guess. Commits with no pull request yet are retried for 30 days, less often as they age. A repository GitHub will not let the token read is set aside and retried later, without holding up the others.

What this cannot attribute, and where it goes instead:

| Situation | `--by pr` | `--by outcome` |
|---|---|---|
| Session made no commit (exploration, review, a commit made by hand) | `owner/repo (unattributed)` | not tied to a branch |
| Commit on a branch with no pull request yet | `owner/repo@branch (no PR)` | branch without pull request |
| Commit pushed straight to a long-lived branch | `owner/repo@main (no PR)` | branch without pull request |
| No `origin` remote, or repository attributes disabled | `(no repository)` | not tied to a branch |

For sessions where the developer commits by hand, you can supply the branch yourself. A request carrying `vcs.ref.head.name` is attributed to that branch when its session has no commit:

```sh
alias claude='OTEL_RESOURCE_ATTRIBUTES="vcs.ref.head.name=$(git branch --show-current)" claude'
```

That value is read once at startup, so it is wrong after a branch switch inside the session.

## Limits

- **Only commits the agent makes are seen.** If developers usually commit by hand after an agent session, most of their spend lands in "not tied to a branch". This is the main limit of the no-install approach.
- **Estimates, not invoices.** `cost_usd` is Claude Code's client-side estimate. It will not match the provider's bill to the cent, and subscription plans are not billed per token at all.
- **Attribution is a rule, not a measurement.** A long session that explores three ideas and commits one charges all three to that commit. The pull request comment states how much of the total came from each basis.
- **Cost per pull request is a poor target.** Teams whose work is exploration or infrastructure spend more per pull request for good reasons. Use the numbers to find surprises, not to rank people or teams.
- **`/clear` starts a new session.** Claude Code replaces the session id on `/clear`, so work done before it is not tied to a commit made after it.
- **Session id.** With `OTEL_METRICS_INCLUDE_SESSION_ID=false`, events carry no session. prtab then groups by user and repository, which merges that user's parallel sessions in the same repository.
- **Abbreviated commit ids.** Claude Code may report a shortened SHA for a commit that is not the session's `HEAD`. prtab passes it to GitHub as received; whether every such lookup resolves has not been verified.
- **Reports recompute on every call.** Attribution is derived from the stored requests each time a report or the comment is asked for. Keep the database small with `--retention` if that gets slow.
- **Trust.** User, team and repository are whatever the client reports. There is one ingest token and one read token, and the read token exposes per-user spend.
- **Claude Code only, GitHub only.** `GITHUB_API_URL` points it at GitHub Enterprise Server, untested. Tickets are read from branch names and pull request titles by pattern; there is no tracker integration and no epic rollup.
- **One node.** SQLite with a single writer.
- **Metrics and traces are accepted and dropped.** Claude Code sends them to the same endpoint; prtab acknowledges them so the exporter does not log errors.

## Privacy

prtab stores, per model call: session id, timestamp, user identity (`user.email`, or the account id when there is no e-mail), team, repository, model, cost and token counts. It stores commit SHA and branch per commit. It does not store prompts, responses, commands, file paths or tool inputs, including when the exporter sends them.

`prtab serve --hash-users` stores a truncated SHA-256 of the user identity instead of the identity. Set `PRTAB_READ_TOKEN` to require a bearer token on the reports, the dashboard and `/metrics`.

## Development

```sh
make test    # go test -race ./...
make lint    # gofmt + go vet
make demo
```

Layout: `internal/otlp` decodes the export, `internal/ingest` maps events to requests and commits, `internal/store` is SQLite, `internal/attrib` holds the attribution rule, `internal/github` resolves commits, `internal/report` renders, `internal/server` is the HTTP and gRPC surface. Design notes are in [`docs/design.md`](docs/design.md).

## License

MIT
