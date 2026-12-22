package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func open(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestRequestsAreIdempotentAndWindowed(t *testing.T) {
	st := open(t)
	batch := []store.Request{
		{Key: "a", SessionID: "s", Time: t0, CostMicros: 10, Model: "m", Repo: "acme/api"},
		{Key: "b", SessionID: "s", Time: t0.Add(time.Hour), CostMicros: 20, Model: "m", Repo: "acme/api"},
	}
	for attempt, want := range []int{2, 0} {
		inserted, err := st.AddRequests(batch)
		if err != nil || inserted != want {
			t.Fatalf("attempt %d: inserted %d (err %v), want %d", attempt, inserted, err, want)
		}
	}
	all, _ := st.Requests(time.Time{}, time.Time{})
	recent, _ := st.Requests(t0.Add(time.Minute), time.Time{})
	early, _ := st.Requests(time.Time{}, t0.Add(time.Minute))
	if len(all) != 2 || len(recent) != 1 || recent[0].Key != "b" || len(early) != 1 || early[0].Key != "a" {
		t.Fatalf("all=%d recent=%v early=%v", len(all), recent, early)
	}
	if !all[0].Time.Equal(t0) {
		t.Errorf("time round trip: %v", all[0].Time)
	}
	totals, err := st.CostTotals()
	if err != nil || len(totals) != 1 || totals[0].CostMicros != 30 || totals[0].Requests != 2 {
		t.Errorf("totals = %+v, err %v", totals, err)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prtab.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.AddRequests([]store.Request{{Key: "a", SessionID: "s", Time: t0}})
	st.Close()
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if requests, _ := st.Requests(time.Time{}, time.Time{}); len(requests) != 1 {
		t.Fatalf("got %d requests after reopen", len(requests))
	}
}

func TestUnresolvedCommitLifecycle(t *testing.T) {
	st := open(t)
	commit := store.Commit{SessionID: "s", SHA: "abc", Time: t0, Repo: "acme/api", Branch: "feat/x"}
	noRepo := store.Commit{SessionID: "s", SHA: "nor", Time: t0}
	if err := st.AddCommits([]store.Commit{commit, noRepo, commit}); err != nil {
		t.Fatal(err)
	}
	pending := func(now time.Time, notBefore time.Time) int {
		t.Helper()
		commits, err := st.UnresolvedCommits(now, time.Minute, notBefore)
		if err != nil {
			t.Fatal(err)
		}
		return len(commits)
	}
	if got := pending(t0, time.Time{}); got != 1 {
		t.Fatalf("pending = %d, want 1 (commit without repo is skipped)", got)
	}
	if got := pending(t0, t0.Add(time.Hour)); got != 0 {
		t.Errorf("commit older than the cutoff should be left alone, pending = %d", got)
	}

	// A lookup that found nothing is not repeated right away.
	st.SaveLookup(commit, nil, true, t0.Add(time.Minute))
	if got := pending(t0.Add(90*time.Second), time.Time{}); got != 0 {
		t.Errorf("just checked, pending = %d", got)
	}
	if got := pending(t0.Add(2*time.Hour), time.Time{}); got != 1 {
		t.Errorf("recheck due, pending = %d", got)
	}

	// Branch-only match: the PR is known but the commit keeps being retried.
	pr := store.PR{Repo: "acme/api", Number: 7, Title: "T", URL: "u", Head: "feat/x", State: "open"}
	st.SaveLookup(commit, []store.PR{pr}, false, t0.Add(2*time.Hour))
	if got := pending(t0.Add(3*time.Hour), time.Time{}); got != 1 {
		t.Errorf("branch-only match should stay unresolved, pending = %d", got)
	}

	// The wait grows with the commit's age: at 8 days old, a lookup an hour ago is recent enough.
	st.SaveLookup(commit, []store.PR{pr}, false, t0.Add(8*24*time.Hour))
	if got := pending(t0.Add(8*24*time.Hour+time.Hour), time.Time{}); got != 0 {
		t.Errorf("old commit rechecked too soon, pending = %d", got)
	}
	if got := pending(t0.Add(9*24*time.Hour+6*time.Hour), time.Time{}); got != 1 {
		t.Errorf("old commit not rechecked after a day, pending = %d", got)
	}

	// Commit match settles it.
	st.SaveLookup(commit, []store.PR{pr}, true, t0.Add(10*24*time.Hour))
	if got := pending(t0.Add(20*24*time.Hour), time.Time{}); got != 0 {
		t.Errorf("resolved commit still pending = %d", got)
	}
}

func TestPRIndex(t *testing.T) {
	st := open(t)
	commit := store.Commit{SessionID: "s", SHA: "abc", Time: t0, Repo: "acme/api", Branch: "feat/x"}
	st.AddCommits([]store.Commit{commit})
	st.SaveLookup(commit, []store.PR{
		{Repo: "acme/api", Number: 3, Head: "release/1", Title: "backport"},
		{Repo: "acme/api", Number: 9, Head: "feat/x", Title: "feature", Merged: true},
	}, true, t0)
	st.SaveLookup(commit, []store.PR{{Repo: "acme/api", Number: 9, Head: "feat/x", Title: "feature renamed", Merged: true}}, true, t0)

	index, err := st.PRIndex()
	if err != nil {
		t.Fatal(err)
	}
	if pr, ok := index.ForCommit("acme/api", "abc", "feat/x"); !ok || pr.Number != 9 || pr.Title != "feature renamed" || !pr.Merged {
		t.Errorf("ForCommit with matching head = %+v, %v", pr, ok)
	}
	if pr, ok := index.ForCommit("acme/api", "abc", "elsewhere"); !ok || pr.Number != 3 {
		t.Errorf("ForCommit without matching head = %+v, want the oldest", pr)
	}
	if _, ok := index.ForCommit("acme/api", "unknown", ""); ok {
		t.Error("unknown commit resolved")
	}
	if pr, ok := index.ForBranch("acme/api", "feat/x"); !ok || pr.Number != 9 {
		t.Errorf("ForBranch = %+v, %v", pr, ok)
	}
	if _, ok := index.ForBranch("acme/web", "feat/x"); ok {
		t.Error("branch resolved in the wrong repository")
	}
	if _, ok := index.Get("acme/api", 3); !ok {
		t.Error("Get(3) missing")
	}
}

func TestLongLivedBranch(t *testing.T) {
	for _, name := range []string{"main", "Master", "develop", "release/2.4", "Releases/2026.12", "production"} {
		if !store.LongLivedBranch(name) {
			t.Errorf("%q should be long-lived", name)
		}
	}
	for _, name := range []string{"feat/main-menu", "fix/release-notes", "hotfix/1.2.1", "developer-docs", ""} {
		if store.LongLivedBranch(name) {
			t.Errorf("%q should not be long-lived", name)
		}
	}
}

func TestOpenPRRefreshQueue(t *testing.T) {
	st := open(t)
	st.SavePR(store.PR{Repo: "acme/api", Number: 1, State: "open"}, t0)
	st.SavePR(store.PR{Repo: "acme/api", Number: 2, State: "closed", Merged: true}, t0)
	due, _ := st.OpenPRs(t0.Add(time.Minute))
	if len(due) != 1 || due[0].Number != 1 {
		t.Fatalf("due = %+v, want only the open one", due)
	}
	if notYet, _ := st.OpenPRs(t0); len(notYet) != 0 {
		t.Errorf("refreshed at t0, asked before t0: %+v", notYet)
	}
	st.TouchPR("acme/api", 1, t0.Add(time.Hour))
	if after, _ := st.OpenPRs(t0.Add(time.Minute)); len(after) != 0 {
		t.Errorf("touched pull request still due: %+v", after)
	}
}

func TestPrune(t *testing.T) {
	st := open(t)
	st.AddRequests([]store.Request{
		{Key: "old", SessionID: "s", Time: t0, CostMicros: 1},
		{Key: "new", SessionID: "s", Time: t0.Add(48 * time.Hour), CostMicros: 1},
	})
	oldCommit := store.Commit{SessionID: "s", SHA: "old", Time: t0, Repo: "acme/api", Branch: "feat/a"}
	newCommit := store.Commit{SessionID: "s", SHA: "new", Time: t0.Add(48 * time.Hour), Repo: "acme/api", Branch: "feat/a"}
	st.AddCommits([]store.Commit{oldCommit, newCommit})
	pr := store.PR{Repo: "acme/api", Number: 1, Head: "feat/a"}
	st.SaveLookup(oldCommit, []store.PR{pr}, true, t0)
	st.SaveLookup(newCommit, []store.PR{pr}, true, t0)

	removed, err := st.Prune(t0.Add(24 * time.Hour))
	if err != nil || removed != 1 {
		t.Fatalf("removed = %d, err = %v", removed, err)
	}
	requests, _ := st.Requests(time.Time{}, time.Time{})
	commits, _ := st.Commits()
	if len(requests) != 1 || requests[0].Key != "new" || len(commits) != 1 || commits[0].SHA != "new" {
		t.Errorf("after prune: requests = %+v, commits = %+v", requests, commits)
	}
	index, _ := st.PRIndex()
	if _, ok := index.ForCommit("acme/api", "old", "feat/a"); ok {
		t.Error("link of a pruned commit survived")
	}
	if _, ok := index.ForCommit("acme/api", "new", "feat/a"); !ok {
		t.Error("link of a kept commit was removed")
	}
}
