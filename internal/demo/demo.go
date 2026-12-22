// Package demo runs prtab end to end on synthetic telemetry: a real receiver over
// HTTP, a fake GitHub API, and the reports. Nothing leaves the process.
package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/gmaique/prtab/internal/attrib"
	"github.com/gmaique/prtab/internal/github"
	"github.com/gmaique/prtab/internal/otlptest"
	"github.com/gmaique/prtab/internal/report"
	"github.com/gmaique/prtab/internal/server"
	"github.com/gmaique/prtab/internal/store"
)

var base = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type step struct {
	requests int    // API requests made before the commit
	commit   string // SHA committed after them; empty for trailing work
	branch   string
}

type session struct {
	id, user, team, repo string
	model                string
	start                time.Duration
	branchHint           string
	steps                []step
}

var sessions = []session{
	{id: "s-alice-1", user: "alice@example.com", team: "payments", repo: "acme/checkout-api", model: "claude-opus-5-6",
		steps: []step{{38, "a1f0c3d", "feat/retry-webhooks"}, {21, "b7e2a91", "feat/retry-webhooks"}, {6, "", ""}}},
	{id: "s-bob-1", user: "bob@example.com", team: "payments", repo: "acme/checkout-api", model: "claude-sonnet-5-6",
		start: 2 * time.Hour,
		steps: []step{{17, "c93d5e0", "fix/rounding"}, {9, "d0a4f77", "chore/bump-deps"}}},
	{id: "s-alice-2", user: "alice@example.com", team: "payments", repo: "acme/checkout-api", model: "claude-haiku-5-5",
		start: 26 * time.Hour,
		steps: []step{{12, "e55b0c2", "feat/retry-webhooks"}}},
	{id: "s-carol-1", user: "carol@example.com", team: "web", repo: "acme/storefront", model: "claude-sonnet-5-6",
		start: 3 * time.Hour,
		steps: []step{{25, "f6c1d38", "feat/dark-mode"}}},
	{id: "s-carol-2", user: "carol@example.com", team: "web", repo: "acme/storefront", model: "claude-sonnet-5-6",
		start: 27 * time.Hour, branchHint: "feat/dark-mode",
		steps: []step{{8, "", ""}}},
	{id: "s-alice-3", user: "alice@example.com", team: "payments", repo: "acme/storefront", model: "claude-opus-5-6",
		start: 30 * time.Hour,
		steps: []step{{14, "", ""}}},
}

// pullsByCommit and pullsByBranch are what the fake GitHub knows. d0a4f77 was
// amended before the push, so GitHub only finds its pull request through the branch.
var pullsByCommit = map[string]int{"a1f0c3d": 42, "b7e2a91": 42, "e55b0c2": 42, "c93d5e0": 45}
var pullsByBranch = map[string]int{"chore/bump-deps": 47}
var pullTitles = map[int][2]string{
	42: {"Retry failed webhooks with backoff", "feat/retry-webhooks"},
	45: {"Fix half-cent rounding in refunds", "fix/rounding"},
	47: {"Bump dependencies", "chore/bump-deps"},
}

// pullStates is what each pull request turned into: 42 merged, 45 is still open,
// 47 was closed without merging.
var pullStates = map[int][2]string{
	42: {"closed", "2026-12-02T15:00:00Z"},
	45: {"open", ""},
	47: {"closed", ""},
}

var price = map[string][2]float64{ // USD per million input, output tokens (illustrative)
	"claude-opus-5-6":   {15, 75},
	"claude-sonnet-5-6": {3, 15},
	"claude-haiku-5-5":  {1, 5},
}

func records(s session, rng *rand.Rand) []otlptest.Record {
	var out []otlptest.Record
	at := base.Add(s.start)
	sequence := 0
	for _, st := range s.steps {
		for i := 0; i < st.requests; i++ {
			at = at.Add(time.Duration(20+rng.Intn(70)) * time.Second)
			input, output := int64(400+rng.Intn(2600)), int64(150+rng.Intn(1800))
			cacheRead := int64(20000 + rng.Intn(90000))
			rate := price[s.model]
			cost := (float64(input)*rate[0] + float64(output)*rate[1] + float64(cacheRead)*rate[0]*0.1) / 1e6
			attrs := map[string]any{
				"session.id": s.id, "model": s.model, "query_source": "main",
				"request_id":      fmt.Sprintf("req_%s_%03d", s.id, sequence),
				"cost_usd_micros": int64(cost * 1e6), "input_tokens": input, "output_tokens": output,
				"cache_read_tokens": cacheRead, "event.sequence": sequence,
			}
			if s.branchHint != "" {
				attrs["vcs.ref.head.name"] = s.branchHint
			}
			out = append(out, otlptest.Record{Name: "claude_code.api_request", Time: at, Attrs: attrs})
			sequence++
		}
		if st.commit == "" {
			continue
		}
		at = at.Add(5 * time.Second)
		out = append(out, otlptest.Record{Name: "claude_code.tool_result", Time: at, Attrs: map[string]any{
			"session.id": s.id, "tool_name": "Bash", "success": "true",
			"vcs.ref.head.revision": st.commit, "vcs.ref.head.name": st.branch, "vcs.ref.head.type": "branch",
		}})
	}
	return out
}

func resource(s session) map[string]any {
	owner, name, _ := strings.Cut(s.repo, "/")
	return map[string]any{
		"service.name": "claude-code", "user.email": s.user, "team.id": s.team,
		"vcs.provider.name": "github", "vcs.owner.name": owner, "vcs.repository.name": name,
		"vcs.repository.url.full": "https://github.com/" + s.repo,
	}
}

func fakeGitHub() *httptest.Server {
	pull := func(repo string, number int) map[string]any {
		meta := pullTitles[number]
		out := map[string]any{
			"number": number, "title": meta[0], "state": pullStates[number][0],
			"html_url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
			"head":     map[string]any{"ref": meta[1]},
		}
		if mergedAt := pullStates[number][1]; mergedAt != "" {
			out["merged_at"] = mergedAt
		}
		return out
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		pulls := []map[string]any{}
		if len(parts) >= 4 {
			repo := parts[1] + "/" + parts[2]
			if parts[3] == "commits" && len(parts) == 6 {
				if number, ok := pullsByCommit[parts[4]]; ok {
					pulls = append(pulls, pull(repo, number))
				}
			}
			if parts[3] == "pulls" && len(parts) == 5 {
				number, _ := strconv.Atoi(parts[4])
				json.NewEncoder(w).Encode(pull(repo, number))
				return
			}
			if parts[3] == "pulls" {
				_, branch, _ := strings.Cut(r.URL.Query().Get("head"), ":")
				if number, ok := pullsByBranch[branch]; ok {
					pulls = append(pulls, pull(repo, number))
				}
			}
		}
		json.NewEncoder(w).Encode(pulls)
	}))
}

func post(url, contentType string, body []byte) error {
	resp, err := http.Post(url, contentType, bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("receiver answered %d: %s", resp.StatusCode, text)
	}
	return nil
}

// Run executes the demo and writes the reports to w. With a dbPath the data is kept
// in that file, so `prtab serve --db` can show it in the dashboard.
func Run(w io.Writer, dbPath string) error {
	if dbPath == "" {
		dbPath = ":memory:"
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := base.Add(48 * time.Hour)
	receiver := httptest.NewServer(server.New(server.Config{Store: st, Now: func() time.Time { return now }}))
	defer receiver.Close()
	hub := fakeGitHub()
	defer hub.Close()

	rng := rand.New(rand.NewSource(7))
	sent := 0
	for i, s := range sessions {
		batch := otlptest.Logs(resource(s), records(s, rng)...)
		sent += len(batch.ResourceLogs[0].ScopeLogs[0].LogRecords)
		contentType, encode := "application/x-protobuf", proto.Marshal
		if i%2 == 1 {
			contentType, encode = "application/json", protojson.Marshal
		}
		body, err := encode(batch)
		if err != nil {
			return err
		}
		// Every batch is sent twice, as a retrying exporter would. The second is ignored.
		for attempt := 0; attempt < 2; attempt++ {
			if err := post(receiver.URL+"/v1/logs", contentType, body); err != nil {
				return err
			}
		}
	}
	result, err := github.Sync(context.Background(), st, github.New(hub.URL, ""), now, 0)
	if err != nil {
		return err
	}
	items, err := attrib.Load(st, time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "sent %d log records over OTLP/HTTP (each batch twice), stored %d API requests\n", sent, len(items))
	fmt.Fprintf(w, "looked up %d commits and branches on GitHub, %d resolved to a pull request\n", result.Checked, result.Resolved)
	for _, by := range []string{"outcome", "pr", "repo", "model"} {
		rows, err := report.Group(items, by)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "\n$ prtab report --by %s\n", by)
		if err := report.Table(w, rows, by); err != nil {
			return err
		}
	}
	fmt.Fprintf(w, "\n$ prtab comment --repo acme/checkout-api --pr 42 --dry-run\n")
	_, err = io.WriteString(w, report.PRComment(report.FilterPR(items, "acme/checkout-api", 42)))
	return err
}
