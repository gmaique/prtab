# prtab

What did the coding agent cost on this pull request?

Claude Code can export telemetry over OpenTelemetry, and that telemetry answers "how much did each developer spend". It does not answer "how much did this pull request cost": there is no pull request attribute, the repository is opt-in, and the branch only shows up on the event of a `git commit`. Teams that want cost per PR end up assembling a collector, a metrics store, a log store and dashboards, and still have to write the join themselves.

prtab is that join in one binary. It receives the OTLP export directly, stores it in SQLite, works out which branch and commit each model call belongs to, asks GitHub which pull request contains that commit, and reports the result on the command line, over HTTP, or as a comment on the pull request.

```
$ prtab report --by pr
PR                                      COST     REQS  SESSIONS  USERS  INPUT   OUTPUT  CACHE READ  TITLE
acme/checkout-api#42                    $12.78   77    2         1      128.4k  77.3k   4.61M       Retry failed webhooks with backoff
acme/storefront (unattributed)          $2.66    14    1         1      23.5k   12.6k   909.1k
acme/storefront@feat/dark-mode (no PR)  $1.28    33    2         1      51.9k   34.8k   2.00M
acme/checkout-api#45                    $0.7053  17    1         1      30.0k   16.0k   1.25M       Fix half-cent rounding in refunds
acme/checkout-api#47                    $0.3436  9     1         1      15.6k   11.1k   433.2k      Bump dependencies
TOTAL                                   $17.77   150                    249.3k  151.9k  9.20M
```

That table is the output of `prtab demo`, which runs the whole pipeline on synthetic telemetry inside one process: a real receiver over HTTP, a fake GitHub API, and the reports. It needs no account, token or network.

## Status

This is a new project, and it has not ingested telemetry from a real Claude Code session yet. Everything in the test suite and the demo uses payloads built from the event names and attributes in the [Claude Code monitoring documentation](https://code.claude.com/docs/en/monitoring-usage), in both OTLP encodings. If a real exporter names a field differently from the documentation, prtab will miss it. Check the numbers from your first sessions against your provider's console, and please open an issue with a redacted payload if they disagree.

## Try it

```sh
go install github.com/gmaique/prtab/cmd/prtab@latest
prtab demo
```

## Run it

Start the server. It listens for OTLP/HTTP on 4318 and OTLP/gRPC on 4317, the standard ports.

```sh
export GITHUB_TOKEN=...            # read access to pull requests of the repositories involved
export PRTAB_INGEST_TOKEN=...      # optional: require this bearer token on ingestion
prtab serve --db /var/lib/prtab/prtab.db
```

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

`OTEL_LOG_TOOL_DETAILS=1` also makes Claude Code export Bash commands, tool inputs and MCP and skill names. prtab reads the commit SHA and branch from those events and stores nothing else from them, but the data does travel to wherever the exporter points, so send it only to a collector you control.

Then read the results:

```sh
prtab report                          # by pull request, last 30 days
prtab report --by repo --since 7d
prtab report --by model --format markdown
prtab report --server http://host:4318 --by team   # from another machine
```

`--by` takes `pr`, `repo`, `branch`, `user`, `team` or `model`. `--format` takes `table`, `markdown` or `json`. The server also has a small dashboard at `/` and Prometheus gauges at `/metrics`.

## The pull request comment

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

The comment counts contributors and never names them. [`examples/pr-cost-comment.yml`](examples/pr-cost-comment.yml) is a GitHub Actions workflow that runs it on every push to a pull request.

## How a model call finds its pull request

Three facts arrive separately, and prtab joins them.

1. **Cost.** Each `api_request` event carries `cost_usd_micros`, token counts, the model and the session.
2. **Repository.** With `OTEL_METRICS_INCLUDE_REPOSITORY=true` every event carries `vcs.owner.name` and `vcs.repository.name`, derived once per session from the `origin` remote.
3. **Commit.** With `OTEL_LOG_TOOL_DETAILS=1`, the `tool_result` of a successful `git commit` carries `vcs.ref.head.revision` and `vcs.ref.head.name`.

The rule: work precedes its commit, so **a request belongs to the next commit made in the same session**. Requests after the session's last commit inherit that commit, which covers pushing, opening the pull request and answering review. A session that moves between branches is split at each commit.

prtab then asks GitHub for the pull requests containing the commit (`GET /repos/{owner}/{repo}/commits/{sha}/pulls`). If GitHub does not know the commit, usually because it was amended or squashed before the push, prtab falls back to the pull request whose head is the commit's branch. Commits with no pull request yet are retried for 30 days, less often as they age (the wait between lookups is an eighth of the commit's age), so commits pushed straight to the default branch do not eat the API rate limit.

What this cannot attribute, and where it goes instead:

| Situation | Reported as |
|---|---|
| Session made no commit (exploration, review, a commit made by hand) | `owner/repo (unattributed)` |
| Commit on a branch with no pull request yet | `owner/repo@branch (no PR)`, until one appears |
| No `origin` remote, or repository attributes disabled | `(no repository)` |

For sessions where the developer commits by hand, you can supply the branch yourself. A request carrying `vcs.ref.head.name` is attributed to that branch when its session has no commit:

```sh
alias claude='OTEL_RESOURCE_ATTRIBUTES="vcs.ref.head.name=$(git branch --show-current)" claude'
```

That value is read once at startup, so it is wrong after a branch switch inside the session.

## Limits

- **Estimates, not invoices.** `cost_usd` is Claude Code's client-side estimate. It will not match the provider's bill to the cent, and subscription plans are not billed per token at all.
- **Attribution is a rule, not a measurement.** A long session that explores three ideas and commits one charges all three to that commit. The pull request comment states how much of the total came from each basis so a reader can judge it.
- **`/clear` starts a new session.** Claude Code replaces the session id on `/clear`, so work done before it is not tied to a commit made after it.
- **Session id.** With `OTEL_METRICS_INCLUDE_SESSION_ID=false`, events carry no session. prtab then groups by user and repository, which merges that user's parallel sessions in the same repository.
- **Claude Code only, GitHub only.** Other agents and other code hosts need their own mapping. The storage and reports do not depend on either.
- **One node.** SQLite with a single writer. That is plenty for a team's telemetry and the wrong design for a company-wide service.
- **Metrics and traces are accepted and dropped.** Claude Code sends them to the same endpoint; prtab acknowledges them so the exporter does not log errors.

## Privacy

prtab stores, per model call: session id, timestamp, user identity (`user.email`, or the account id when there is no e-mail), team, repository, model, cost and token counts. It stores commit SHA and branch per commit. It does not store prompts, responses, commands, file paths or tool inputs, including when the exporter sends them.

`prtab serve --hash-users` stores a truncated SHA-256 of the user identity instead of the identity. Set `PRTAB_READ_TOKEN` to require a bearer token on the reports, the dashboard and `/metrics`.

## How it compares

- [`ccusage`](https://github.com/ccusage/ccusage) reads the local session logs of one machine. It is the right tool for one person's usage and has no team or pull request view.
- Claude Code's own analytics show spend per user. They carry no repository or pull request.
- An OpenTelemetry Collector with Prometheus, Loki and Grafana gives you cost per developer and per team with more flexibility than prtab, and leaves the repository and pull request join to you.
- LLM gateways (LiteLLM, Bifrost and others) meter and cap spend per key. They sit in the request path and do not know about commits.

prtab does one thing those do not: it ties cost to the pull request. If you already run a collector, add prtab as a second OTLP log exporter and keep the rest.

## Development

```sh
make test    # go test -race ./...
make lint    # gofmt + go vet
make demo
```

Layout: `internal/otlp` decodes the export, `internal/ingest` maps events to requests and commits, `internal/store` is SQLite, `internal/attrib` holds the attribution rule, `internal/github` resolves commits, `internal/report` renders, `internal/server` is the HTTP and gRPC surface. Design notes are in [`docs/design.md`](docs/design.md).

## License

MIT
