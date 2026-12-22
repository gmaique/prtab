package ingest_test

import (
	"strings"
	"testing"
	"time"

	"github.com/gmaique/prtab/internal/ingest"
	"github.com/gmaique/prtab/internal/otlp"
)

var at = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func event(name string, attrs map[string]string) otlp.Event {
	return otlp.Event{Name: name, Time: at, Attrs: attrs}
}

func TestRequestMapping(t *testing.T) {
	requests, commits := ingest.FromEvents([]otlp.Event{
		event("api_request", map[string]string{
			"session.id": "s1", "request_id": "req_1", "model": "m", "user.email": "dev@example.com",
			"team.id": "core", "cost_usd_micros": "1234567", "cost_usd": "9.99",
			"input_tokens": "100", "output_tokens": "50", "cache_read_tokens": "7000", "cache_creation_tokens": "300",
			"vcs.owner.name": "Acme", "vcs.repository.name": "API",
		}),
		event("user_prompt", map[string]string{"session.id": "s1"}),
	}, ingest.Options{})
	if len(requests) != 1 || len(commits) != 0 {
		t.Fatalf("got %d requests, %d commits", len(requests), len(commits))
	}
	r := requests[0]
	if r.Key != "req_1" || r.CostMicros != 1234567 || r.Repo != "acme/api" || r.Team != "core" ||
		r.User != "dev@example.com" || r.Input != 100 || r.Output != 50 || r.CacheRead != 7000 || r.CacheCreate != 300 {
		t.Errorf("unexpected request: %+v", r)
	}
}

func TestCostFallsBackToUSD(t *testing.T) {
	requests, _ := ingest.FromEvents([]otlp.Event{event("api_request", map[string]string{"cost_usd": "0.0421"})}, ingest.Options{})
	if requests[0].CostMicros != 42100 {
		t.Errorf("cost = %d micros, want 42100", requests[0].CostMicros)
	}
}

func TestSessionStandInWhenSessionIDIsDisabled(t *testing.T) {
	alice := map[string]string{"user.email": "alice@example.com", "vcs.owner.name": "acme", "vcs.repository.name": "api", "cost_usd": "0.01"}
	bob := map[string]string{"user.email": "bob@example.com", "vcs.owner.name": "acme", "vcs.repository.name": "api", "cost_usd": "0.01"}
	aliceCommit := map[string]string{"success": "true", "vcs.ref.head.revision": "abc", "user.email": "alice@example.com",
		"vcs.owner.name": "acme", "vcs.repository.name": "api"}
	requests, commits := ingest.FromEvents([]otlp.Event{
		event("api_request", alice), event("api_request", bob), event("tool_result", aliceCommit),
	}, ingest.Options{HashUsers: true})
	if !strings.HasPrefix(requests[0].SessionID, "nosession-") || strings.Contains(requests[0].SessionID, "alice") {
		t.Errorf("stand-in = %q", requests[0].SessionID)
	}
	if requests[0].SessionID == requests[1].SessionID {
		t.Error("two users share a stand-in session")
	}
	if commits[0].SessionID != requests[0].SessionID {
		t.Error("a commit and a request of the same user and repository got different stand-ins")
	}
}

func TestKeyWithoutRequestIDIsStableAndDistinct(t *testing.T) {
	attrs := func(seq string) map[string]string {
		return map[string]string{"session.id": "s1", "event.sequence": seq, "cost_usd": "0.01"}
	}
	first, _ := ingest.FromEvents([]otlp.Event{event("api_request", attrs("1")), event("api_request", attrs("2"))}, ingest.Options{})
	again, _ := ingest.FromEvents([]otlp.Event{event("api_request", attrs("1"))}, ingest.Options{})
	if first[0].Key != again[0].Key {
		t.Error("same event produced different keys")
	}
	if first[0].Key == first[1].Key {
		t.Error("different events produced the same key")
	}
}

func TestEmptyRequestIsDropped(t *testing.T) {
	requests, _ := ingest.FromEvents([]otlp.Event{
		event("api_request", map[string]string{"session.id": "s1"}),
		event("api_request", map[string]string{"session.id": "s1", "output_tokens": "12"}),
	}, ingest.Options{})
	if len(requests) != 1 || requests[0].Output != 12 {
		t.Errorf("requests = %+v, want only the one that carries tokens", requests)
	}
}

func TestHashUsers(t *testing.T) {
	requests, _ := ingest.FromEvents([]otlp.Event{event("api_request", map[string]string{"user.email": "dev@example.com", "cost_usd": "0.01"})},
		ingest.Options{HashUsers: true})
	if user := requests[0].User; !strings.HasPrefix(user, "u_") || strings.Contains(user, "@") {
		t.Errorf("user = %q, want a hash", user)
	}
}

func TestRepoOf(t *testing.T) {
	cases := []struct {
		attrs map[string]string
		want  string
	}{
		{map[string]string{"vcs.owner.name": "acme", "vcs.repository.name": "api"}, "acme/api"},
		{map[string]string{"vcs.repository.url.full": "https://github.com/Acme/Api.git"}, "acme/api"},
		{map[string]string{"vcs.repository.url.full": "https://gitlab.example.com/group/sub/proj"}, "group/sub/proj"},
		{map[string]string{"vcs.repository.name": "solo"}, "solo"},
		{map[string]string{}, ""},
	}
	for _, tc := range cases {
		if got := ingest.RepoOf(tc.attrs); got != tc.want {
			t.Errorf("RepoOf(%v) = %q, want %q", tc.attrs, got, tc.want)
		}
	}
}

func TestCommitDetection(t *testing.T) {
	cases := []struct {
		name       string
		attrs      map[string]string
		sha, brnch string
		ok         bool
	}{
		{"vcs attributes", map[string]string{"success": "true", "vcs.ref.head.revision": "ABC123", "vcs.ref.head.name": "feat/x"}, "abc123", "feat/x", true},
		{"tool_parameters json", map[string]string{"success": "true", "tool_parameters": `{"bash_command":"git commit","git_commit_id":"def456","git_branch":"fix/y"}`}, "def456", "fix/y", true},
		{"failed tool", map[string]string{"success": "false", "vcs.ref.head.revision": "abc"}, "", "", false},
		{"not a commit", map[string]string{"success": "true", "tool_name": "Read"}, "", "", false},
		{"details redacted", map[string]string{"success": "true", "tool_parameters": "<REDACTED>"}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.attrs["session.id"] = "s1"
			_, commits := ingest.FromEvents([]otlp.Event{event("tool_result", tc.attrs)}, ingest.Options{})
			if (len(commits) == 1) != tc.ok {
				t.Fatalf("got %d commits, want ok=%v", len(commits), tc.ok)
			}
			if tc.ok && (commits[0].SHA != tc.sha || commits[0].Branch != tc.brnch || commits[0].SessionID != "s1") {
				t.Errorf("unexpected commit: %+v", commits[0])
			}
		})
	}
}
