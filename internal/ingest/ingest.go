// Package ingest turns Claude Code telemetry events into stored requests and commits.
package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/gmaique/prtab/internal/otlp"
	"github.com/gmaique/prtab/internal/store"
)

// Options controls how events are mapped.
type Options struct {
	// HashUsers stores a short SHA-256 of the user identity instead of the identity.
	HashUsers bool
	// TeamAttr is the attribute holding the team, usually set through OTEL_RESOURCE_ATTRIBUTES.
	TeamAttr string
}

const defaultTeamAttr = "team.id"

// FromEvents extracts API requests and agent-made commits. Other events are ignored.
func FromEvents(events []otlp.Event, opts Options) ([]store.Request, []store.Commit) {
	var requests []store.Request
	var commits []store.Commit
	for _, event := range events {
		switch event.Name {
		case "api_request":
			if request := toRequest(event, opts); !empty(request) {
				requests = append(requests, request)
			}
		case "tool_result":
			if commit, ok := toCommit(event); ok {
				commits = append(commits, commit)
			}
		}
	}
	return requests, commits
}

// empty reports a request that carries neither cost nor tokens. It would add a
// zero row to every report and nothing else.
func empty(r store.Request) bool {
	return r.CostMicros == 0 && r.Input == 0 && r.Output == 0 && r.CacheRead == 0 && r.CacheCreate == 0
}

func toRequest(event otlp.Event, opts Options) store.Request {
	attrs := event.Attrs
	teamAttr := opts.TeamAttr
	if teamAttr == "" {
		teamAttr = defaultTeamAttr
	}
	request := store.Request{
		SessionID:   sessionID(attrs),
		Time:        event.Time,
		User:        userOf(attrs, opts.HashUsers),
		Team:        attrs[teamAttr],
		Repo:        RepoOf(attrs),
		BranchHint:  attrs["vcs.ref.head.name"],
		Model:       attrs["model"],
		QuerySource: attrs["query_source"],
		CostMicros:  costMicros(attrs),
		Input:       intAttr(attrs, "input_tokens"),
		Output:      intAttr(attrs, "output_tokens"),
		CacheRead:   intAttr(attrs, "cache_read_tokens"),
		CacheCreate: intAttr(attrs, "cache_creation_tokens"),
	}
	request.Key = requestKey(event, request)
	return request
}

// toCommit recognizes the tool_result of a successful `git commit`. Claude Code only
// attaches the commit identity when OTEL_LOG_TOOL_DETAILS=1.
func toCommit(event otlp.Event) (store.Commit, bool) {
	attrs := event.Attrs
	if attrs["success"] != "true" {
		return store.Commit{}, false
	}
	sha, branch := attrs["vcs.ref.head.revision"], attrs["vcs.ref.head.name"]
	if sha == "" {
		var params struct {
			CommitID string `json:"git_commit_id"`
			Branch   string `json:"git_branch"`
		}
		if json.Unmarshal([]byte(attrs["tool_parameters"]), &params) == nil {
			sha = params.CommitID
			if branch == "" {
				branch = params.Branch
			}
		}
	}
	if sha == "" {
		return store.Commit{}, false
	}
	return store.Commit{
		SessionID: sessionID(attrs),
		SHA:       strings.ToLower(sha),
		Time:      event.Time,
		Repo:      RepoOf(attrs),
		Branch:    branch,
	}, true
}

// sessionID returns the session, or a stand-in when the exporter omits it
// (OTEL_METRICS_INCLUDE_SESSION_ID=false). The stand-in groups one user's work in
// one repository, which keeps commits from being matched to someone else's requests
// but merges that user's parallel sessions in the same repository.
func sessionID(attrs map[string]string) string {
	if id := attrs["session.id"]; id != "" {
		return id
	}
	identity := strings.Join([]string{userOf(attrs, false), RepoOf(attrs), attrs["terminal.type"]}, "|")
	sum := sha256.Sum256([]byte(identity))
	return "nosession-" + hex.EncodeToString(sum[:6])
}

func userOf(attrs map[string]string, hash bool) string {
	user := ""
	for _, key := range []string{"user.email", "user.account_uuid", "user.id"} {
		if attrs[key] != "" {
			user = attrs[key]
			break
		}
	}
	if !hash || user == "" {
		return user
	}
	sum := sha256.Sum256([]byte(user))
	return "u_" + hex.EncodeToString(sum[:6])
}

// RepoOf returns "owner/name" from the vcs.* attributes Claude Code sends when
// OTEL_METRICS_INCLUDE_REPOSITORY=true, falling back to the repository URL path.
func RepoOf(attrs map[string]string) string {
	owner, name := attrs["vcs.owner.name"], attrs["vcs.repository.name"]
	if owner != "" && name != "" {
		return strings.ToLower(owner + "/" + name)
	}
	parsed, err := url.Parse(attrs["vcs.repository.url.full"])
	if err != nil || parsed.Path == "" {
		return strings.ToLower(name)
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(parsed.Path, "/"), ".git"))
}

func costMicros(attrs map[string]string) int64 {
	if micros, err := strconv.ParseInt(attrs["cost_usd_micros"], 10, 64); err == nil {
		return micros
	}
	usd, err := strconv.ParseFloat(attrs["cost_usd"], 64)
	if err != nil {
		return 0
	}
	return int64(math.Round(usd * 1e6))
}

func intAttr(attrs map[string]string, key string) int64 {
	value, err := strconv.ParseFloat(attrs[key], 64)
	if err != nil {
		return 0
	}
	return int64(value)
}

// requestKey makes ingestion idempotent. The provider request id is unique; without
// it (cancelled calls) the session, sequence and timestamp identify the event.
func requestKey(event otlp.Event, request store.Request) string {
	for _, key := range []string{"request_id", "client_request_id"} {
		if id := event.Attrs[key]; id != "" {
			return id
		}
	}
	raw := strings.Join([]string{
		request.SessionID, event.Attrs["event.sequence"],
		strconv.FormatInt(event.Time.UnixNano(), 10), strconv.FormatInt(request.CostMicros, 10),
	}, "|")
	sum := sha256.Sum256([]byte(raw))
	return "h_" + hex.EncodeToString(sum[:12])
}
