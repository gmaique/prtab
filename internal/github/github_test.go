package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gmaique/prtab/internal/github"
	"github.com/gmaique/prtab/internal/store"
)

var ctx = context.Background()

const pullBody = `[{"number":12,"title":"Add retries","html_url":"https://github.com/acme/api/pull/12","state":"closed","merged_at":"2026-12-01T10:00:00Z","head":{"ref":"feat/retries"}}]`

func TestPullsForCommit(t *testing.T) {
	var gotPath, gotAuth, gotAccept string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotAccept = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Accept")
		io.WriteString(w, pullBody)
	}))
	defer hub.Close()
	prs, err := github.New(hub.URL+"/", "tok").PullsForCommit(ctx, "acme/api", "abc123")
	if err != nil {
		t.Fatal(err)
	}
	want := store.PR{Repo: "acme/api", Number: 12, Title: "Add retries", URL: "https://github.com/acme/api/pull/12", Head: "feat/retries", State: "closed", Merged: true}
	if len(prs) != 1 || prs[0] != want {
		t.Errorf("prs = %+v, want %+v", prs, want)
	}
	if gotPath != "/repos/acme/api/commits/abc123/pulls" || gotAuth != "Bearer tok" || gotAccept != "application/vnd.github+json" {
		t.Errorf("request: path=%q auth=%q accept=%q", gotPath, gotAuth, gotAccept)
	}
}

func TestPullsForBranchQuery(t *testing.T) {
	var query string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("head") + "|" + r.URL.Query().Get("state")
		io.WriteString(w, "[]")
	}))
	defer hub.Close()
	prs, err := github.New(hub.URL, "").PullsForBranch(ctx, "acme/api", "feat/a b")
	if err != nil || len(prs) != 0 {
		t.Fatalf("prs=%v err=%v", prs, err)
	}
	if query != "acme:feat/a b|all" {
		t.Errorf("query = %q", query)
	}
}

func TestStatusHandling(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		header      string
		wantLimited bool
		wantErr     bool
	}{
		{"unknown commit is not an error", http.StatusNotFound, "", false, false},
		{"unprocessable sha is not an error", http.StatusUnprocessableEntity, "", false, false},
		{"secondary rate limit", http.StatusTooManyRequests, "", true, true},
		{"primary rate limit", http.StatusForbidden, "0", true, true},
		{"plain forbidden", http.StatusForbidden, "57", false, true},
		{"server error", http.StatusBadGateway, "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("X-RateLimit-Remaining", tc.header)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"message":"nope"}`)
			}))
			defer hub.Close()
			prs, err := github.New(hub.URL, "").PullsForCommit(ctx, "acme/api", "abc")
			if (err != nil) != tc.wantErr || errors.Is(err, github.ErrRateLimited) != tc.wantLimited || len(prs) != 0 {
				t.Errorf("prs=%v err=%v", prs, err)
			}
		})
	}
}

func TestUpsertComment(t *testing.T) {
	const marker = "<!-- marker -->"
	cases := []struct {
		name       string
		existing   string
		wantMethod string
		wantPath   string
	}{
		{"creates when absent", `[{"id":1,"body":"unrelated"}]`, http.MethodPost, "/repos/acme/api/issues/5/comments"},
		{"edits its own comment", `[{"id":1,"body":"unrelated"},{"id":77,"body":"<!-- marker -->\nold"}]`, http.MethodPatch, "/repos/acme/api/issues/comments/77"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var method, path, sent string
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					io.WriteString(w, tc.existing)
					return
				}
				var payload map[string]string
				json.NewDecoder(r.Body).Decode(&payload)
				method, path, sent = r.Method, r.URL.Path, payload["body"]
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"id":77,"html_url":"https://github.com/acme/api/pull/5#issuecomment-77"}`)
			}))
			defer hub.Close()
			link, err := github.New(hub.URL, "tok").UpsertComment(ctx, "acme/api", 5, marker, marker+"\nnew")
			if err != nil {
				t.Fatal(err)
			}
			if method != tc.wantMethod || path != tc.wantPath || !strings.HasSuffix(sent, "new") || !strings.HasSuffix(link, "issuecomment-77") {
				t.Errorf("method=%s path=%s body=%q link=%q", method, path, sent, link)
			}
		})
	}
}

type fakeLookup struct {
	byCommit, byBranch map[string][]store.PR
	branchCalls        int
	pullCalls          int
	current            map[int]store.PR
	failSHA            map[string]error
	fail               error
}

func (f *fakeLookup) PullsForCommit(_ context.Context, repo, sha string) ([]store.PR, error) {
	if err := f.failSHA[sha]; err != nil {
		return nil, err
	}
	return f.byCommit[sha], f.fail
}

func (f *fakeLookup) Pull(_ context.Context, repo string, number int) (store.PR, bool, error) {
	f.pullCalls++
	pr, ok := f.current[number]
	return pr, ok, nil
}

func (f *fakeLookup) PullsForBranch(_ context.Context, repo, branch string) ([]store.PR, error) {
	f.branchCalls++
	return f.byBranch[branch], nil
}

func TestSync(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st.AddCommits([]store.Commit{
		{SessionID: "s", SHA: "pushed", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "feat/a"},
		{SessionID: "s", SHA: "amended", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "feat/b"},
		{SessionID: "s", SHA: "orphan", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "wip"},
		{SessionID: "s", SHA: "ancient", Time: now.Add(-github.GiveUpAfter - time.Hour), Repo: "acme/api", Branch: "feat/a"},
	})
	lookup := &fakeLookup{
		byCommit: map[string][]store.PR{"pushed": {{Repo: "acme/api", Number: 1, Head: "feat/a"}}},
		byBranch: map[string][]store.PR{"feat/b": {{Repo: "acme/api", Number: 2, Head: "feat/b"}}},
	}
	result, err := github.Sync(ctx, st, lookup, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.Checked != 3 || result.Resolved != 2 {
		t.Errorf("result = %+v, want 3 checked (the ancient commit is skipped), 2 resolved", result)
	}
	if lookup.branchCalls != 2 {
		t.Errorf("branch lookups = %d, want 2 (only commits GitHub does not know)", lookup.branchCalls)
	}
	index, _ := st.PRIndex()
	if pr, ok := index.ForCommit("acme/api", "pushed", "feat/a"); !ok || pr.Number != 1 {
		t.Errorf("pushed commit: %+v %v", pr, ok)
	}
	if _, ok := index.ForCommit("acme/api", "amended", "feat/b"); ok {
		t.Error("a branch-only match must not be recorded as containing the commit")
	}
	if pr, ok := index.ForBranch("acme/api", "feat/b"); !ok || pr.Number != 2 {
		t.Errorf("amended commit should resolve through its branch: %+v %v", pr, ok)
	}

	// Nothing is due again until the recheck time moves past the last check.
	if again, _ := github.Sync(ctx, st, lookup, now, 0); again.Checked != 0 {
		t.Errorf("second pass checked %d commits", again.Checked)
	}
	if later, _ := github.Sync(ctx, st, lookup, now.Add(time.Hour), time.Minute); later.Checked != 2 {
		t.Errorf("later pass checked %d commits, want the 2 without a commit match", later.Checked)
	}
}

func TestSyncStopsOnError(t *testing.T) {
	st, _ := store.Open(":memory:")
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st.AddCommits([]store.Commit{{SessionID: "s", SHA: "a", Time: now, Repo: "acme/api"}})
	_, err := github.Sync(ctx, st, &fakeLookup{fail: github.ErrRateLimited}, now, 0)
	if !errors.Is(err, github.ErrRateLimited) {
		t.Fatalf("err = %v", err)
	}
	if pending, _ := st.UnresolvedCommits(now, 0, time.Time{}); len(pending) != 1 {
		t.Error("a failed lookup must leave the commit pending")
	}
}

func TestSyncSetsAsideAFailingCommit(t *testing.T) {
	st, _ := store.Open(":memory:")
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st.AddCommits([]store.Commit{
		{SessionID: "s", SHA: "forbidden", Time: now.Add(-2 * time.Hour), Repo: "locked/repo", Branch: "feat/a"},
		{SessionID: "s", SHA: "fine", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "feat/b"},
	})
	lookup := &fakeLookup{
		failSHA:  map[string]error{"forbidden": errors.New("status 403: Resource protected by organization SAML enforcement")},
		byCommit: map[string][]store.PR{"fine": {{Repo: "acme/api", Number: 1, Head: "feat/b", State: "open"}}},
	}
	result, err := github.Sync(ctx, st, lookup, now, time.Minute)
	if err != nil {
		t.Fatalf("a failing repository must not fail the pass: %v", err)
	}
	if result.Checked != 2 || result.Resolved != 1 || result.Failed != 1 || result.FirstErr == nil {
		t.Errorf("result = %+v", result)
	}
	// The failed commit backs off like any other instead of being retried on every pass.
	if again, _ := github.Sync(ctx, st, lookup, now.Add(time.Minute), time.Minute); again.Checked != 0 {
		t.Errorf("failed commit retried immediately: %+v", again)
	}
}

func TestSyncSkipsBranchFallbackOnLongLivedBranches(t *testing.T) {
	st, _ := store.Open(":memory:")
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st.AddCommits([]store.Commit{
		{SessionID: "s", SHA: "direct", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "main"},
		{SessionID: "s", SHA: "rel", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "release/2.4"},
	})
	lookup := &fakeLookup{byBranch: map[string][]store.PR{"main": {{Repo: "acme/api", Number: 9, Head: "main"}}}}
	result, err := github.Sync(ctx, st, lookup, now, 0)
	if err != nil || result.Checked != 2 || result.Resolved != 0 || lookup.branchCalls != 0 {
		t.Errorf("result = %+v, branch lookups = %d, err = %v", result, lookup.branchCalls, err)
	}
}

func TestSyncRefreshesOpenPullRequests(t *testing.T) {
	st, _ := store.Open(":memory:")
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	st.AddCommits([]store.Commit{{SessionID: "s", SHA: "abc", Time: now.Add(-time.Hour), Repo: "acme/api", Branch: "feat/a"}})
	open := store.PR{Repo: "acme/api", Number: 5, Head: "feat/a", State: "open", Title: "Feature"}
	lookup := &fakeLookup{
		byCommit: map[string][]store.PR{"abc": {open}},
		current:  map[int]store.PR{5: {Repo: "acme/api", Number: 5, Head: "feat/a", State: "closed", Merged: true, Title: "Feature"}},
	}
	if result, err := github.Sync(ctx, st, lookup, now, 0); err != nil || result.Refreshed != 0 {
		t.Fatalf("a pull request just read should not be refreshed: %+v %v", result, err)
	}
	later := now.Add(github.RefreshEvery + time.Minute)
	result, err := github.Sync(ctx, st, lookup, later, 0)
	if err != nil || result.Refreshed != 1 {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	index, _ := st.PRIndex()
	if pr, ok := index.Get("acme/api", 5); !ok || !pr.Merged || pr.State != "closed" {
		t.Errorf("pull request after refresh = %+v", pr)
	}
	// Once closed it is left alone.
	if again, _ := github.Sync(ctx, st, lookup, later.Add(2*github.RefreshEvery), 0); again.Refreshed != 0 {
		t.Errorf("closed pull request refreshed again: %+v", again)
	}
}

func TestPull(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/api/pulls/12" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		io.WriteString(w, strings.Trim(pullBody, "[]"))
	}))
	defer hub.Close()
	client := github.New(hub.URL, "")
	pr, ok, err := client.Pull(ctx, "acme/api", 12)
	if err != nil || !ok || pr.Number != 12 || !pr.Merged {
		t.Errorf("pr = %+v ok = %v err = %v", pr, ok, err)
	}
	if _, ok, err := client.Pull(ctx, "acme/api", 13); ok || err != nil {
		t.Errorf("missing pull request: ok = %v err = %v", ok, err)
	}
}

func TestSyncResolvesBranchesNamedOnRequests(t *testing.T) {
	st, _ := store.Open(":memory:")
	defer st.Close()
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	st.AddRequests([]store.Request{
		{Key: "a", SessionID: "s", Time: recent, Repo: "acme/api", BranchHint: "feat/imported", CostMicros: 1},
		{Key: "b", SessionID: "s", Time: recent, Repo: "acme/api", BranchHint: "feat/imported", CostMicros: 1},
		{Key: "c", SessionID: "s", Time: recent, Repo: "acme/api", BranchHint: "main", CostMicros: 1},
		{Key: "d", SessionID: "s", Time: recent, Repo: "acme/api", BranchHint: "feat/nothing", CostMicros: 1},
		{Key: "e", SessionID: "s", Time: recent, BranchHint: "feat/no-repo", CostMicros: 1},
		{Key: "f", SessionID: "s", Time: now.Add(-github.GiveUpAfter - time.Hour), Repo: "acme/api", BranchHint: "feat/ancient", CostMicros: 1},
	})
	lookup := &fakeLookup{byBranch: map[string][]store.PR{
		"feat/imported": {{Repo: "acme/api", Number: 3, Head: "feat/imported", State: "open"}},
	}}
	result, err := github.Sync(ctx, st, lookup, now, time.Minute)
	if err != nil || result.Checked != 2 || result.Resolved != 1 || lookup.branchCalls != 2 {
		t.Fatalf("result = %+v, branch lookups = %d, err = %v (want the two short-lived branches of a known repo)", result, lookup.branchCalls, err)
	}
	index, _ := st.PRIndex()
	if pr, ok := index.ForBranch("acme/api", "feat/imported"); !ok || pr.Number != 3 {
		t.Errorf("branch not resolved: %+v %v", pr, ok)
	}
	// A branch with a pull request on record is done; one without backs off.
	again, _ := github.Sync(ctx, st, lookup, now.Add(time.Minute), time.Minute)
	if again.Checked != 0 {
		t.Errorf("second pass looked up %d branches", again.Checked)
	}
	later, _ := github.Sync(ctx, st, lookup, now.Add(3*time.Hour), time.Minute)
	if later.Checked != 1 {
		t.Errorf("later pass looked up %d branches, want only the one still without a pull request", later.Checked)
	}
}
