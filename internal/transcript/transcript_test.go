package transcript_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gmaique/prtab/internal/transcript"
)

const session = `{"type":"user","sessionId":"s1","cwd":"/work/api","gitBranch":"feat/x","message":{"role":"user"}}
{"type":"assistant","sessionId":"s1","requestId":"req_1","timestamp":"2026-12-01T10:00:00.000Z","cwd":"/work/api","gitBranch":"feat/x","message":{"model":"claude-sonnet-5-6","usage":{"input_tokens":1000,"output_tokens":10,"cache_read_input_tokens":20000,"cache_creation_input_tokens":500}}}
{"type":"assistant","sessionId":"s1","requestId":"req_1","timestamp":"2026-12-01T10:00:02.000Z","cwd":"/work/api","gitBranch":"feat/x","message":{"model":"claude-sonnet-5-6","usage":{"input_tokens":1000,"output_tokens":400,"cache_read_input_tokens":20000,"cache_creation_input_tokens":500}}}
{"type":"assistant","sessionId":"s1","requestId":"req_2","timestamp":"2026-12-01T10:05:00.000Z","cwd":"/work/api","gitBranch":"main","isSidechain":true,"message":{"model":"claude-haiku-5-5","usage":{"input_tokens":50,"output_tokens":5}}}
{"type":"assistant","sessionId":"s1","requestId":"req_3","cwd":"/work/api","message":{"model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}
{"type":"assistant","sessionId":"s2","requestId":"req_4","timestamp":"2026-12-01T11:00:00.000Z","cwd":"/elsewhere","gitBranch":"wip","message":{"model":"claude-sonnet-5-6","usage":{"input_tokens":1,"output_tokens":1}}}
not json at all
{"type":"assistant","sessionId":"s1","timestamp":"2026-12-01T10:06:00.000Z","cwd":"/work/api","message":{"id":"msg_9","model":"claude-sonnet-5-6","usage":{"input_tokens":7,"output_tokens":3}}}
`

func options() transcript.Options {
	return transcript.Options{
		Only: "/work",
		User: "dev",
		Prices: map[string]transcript.Price{
			"claude-sonnet-5-6": {Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
		},
		RepoOf: func(dir string) string { return "acme" + dir[strings.LastIndex(dir, "/"):] },
	}
}

func TestRead(t *testing.T) {
	result, err := transcript.Read(strings.NewReader(session), options())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Requests) != 3 || result.Malformed != 1 {
		t.Fatalf("requests = %d, malformed = %d, want 3 and 1", len(result.Requests), result.Malformed)
	}
	first := result.Requests[0]
	// The repeated line of one response is merged, keeping the final output count:
	// 1000*3 + 400*15 + 20000*0.3 + 500*3.75 micro-dollars.
	if first.Key != "req_1" || first.Output != 400 || first.CostMicros != 16875 {
		t.Errorf("merged request = %+v", first)
	}
	if first.SessionID != "s1" || first.Repo != "acme/api" || first.BranchHint != "feat/x" || first.User != "dev" ||
		first.QuerySource != "main" || first.CacheRead != 20000 || first.CacheCreate != 500 || first.Time.Hour() != 10 {
		t.Errorf("fields = %+v", first)
	}
	second := result.Requests[1]
	if second.Key != "req_2" || second.QuerySource != "subagent" || second.CostMicros != 0 || second.BranchHint != "main" {
		t.Errorf("subagent request = %+v", second)
	}
	if result.Requests[2].Key != "msg_9" {
		t.Errorf("request without a request id should be keyed by message id: %+v", result.Requests[2])
	}
	if result.Unpriced["claude-haiku-5-5"] != 1 || len(result.Unpriced) != 1 {
		t.Errorf("unpriced = %v", result.Unpriced)
	}
}

func TestReadDirAndPrices(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "project-a")
	os.MkdirAll(nested, 0o755)
	os.WriteFile(filepath.Join(nested, "one.jsonl"), []byte(session), 0o644)
	os.WriteFile(filepath.Join(nested, "two.jsonl"), []byte(session), 0o644) // the same requests again
	os.WriteFile(filepath.Join(nested, "notes.txt"), []byte("ignored"), 0o644)
	pricePath := filepath.Join(root, "prices.json")
	os.WriteFile(pricePath, []byte(`{"claude-haiku-5-5":{"input":1,"output":5}}`), 0o644)

	prices, err := transcript.LoadPrices(pricePath)
	if err != nil {
		t.Fatal(err)
	}
	opts := options()
	opts.Prices = prices
	result, err := transcript.ReadDir(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Files != 2 || len(result.Requests) != 3 {
		t.Fatalf("files = %d, requests = %d, want 2 files and 3 requests (duplicates across files merged)", result.Files, len(result.Requests))
	}
	if result.Requests[1].CostMicros != 75 { // 50*1 + 5*5
		t.Errorf("haiku cost = %d", result.Requests[1].CostMicros)
	}
	if _, err := transcript.LoadPrices(filepath.Join(root, "missing.json")); err == nil {
		t.Error("missing price file accepted")
	}
}

func TestRepoFromRemote(t *testing.T) {
	cases := map[string]string{
		"git@github.com:Acme/Api.git":                 "acme/api",
		"https://github.com/acme/api":                 "acme/api",
		"https://user:secret@github.com/acme/api.git": "acme/api",
		"ssh://git@example.com:2222/group/sub/proj\n": "group/sub/proj",
		"": "",
	}
	for remote, want := range cases {
		if got := transcript.RepoFromRemote(remote); got != want {
			t.Errorf("RepoFromRemote(%q) = %q, want %q", remote, got, want)
		}
	}
}
