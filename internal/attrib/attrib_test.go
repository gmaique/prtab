package attrib_test

import (
	"testing"
	"time"

	"github.com/gmaique/prtab/internal/attrib"
	"github.com/gmaique/prtab/internal/store"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func at(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }

type fakeIndex struct {
	byCommit map[string]store.PR
	byBranch map[string]store.PR
}

func (f fakeIndex) ForCommit(repo, sha, _ string) (store.PR, bool) {
	pr, ok := f.byCommit[repo+"@"+sha]
	return pr, ok
}

func (f fakeIndex) ForBranch(repo, branch string) (store.PR, bool) {
	pr, ok := f.byBranch[repo+"@"+branch]
	return pr, ok
}

func TestAttributionRule(t *testing.T) {
	commits := []store.Commit{
		{SessionID: "s1", SHA: "bbb", Time: at(30), Repo: "acme/api", Branch: "fix/b"}, // deliberately out of order
		{SessionID: "s1", SHA: "aaa", Time: at(10), Repo: "acme/api", Branch: "feat/a"},
		{SessionID: "other", SHA: "zzz", Time: at(1), Repo: "acme/api", Branch: "feat/z"},
	}
	index := fakeIndex{
		byCommit: map[string]store.PR{"acme/api@aaa": {Repo: "acme/api", Number: 1}},
		byBranch: map[string]store.PR{
			"acme/api@fix/b":   {Repo: "acme/api", Number: 2},
			"acme/api@feat/h":  {Repo: "acme/api", Number: 3},
			"acme/api@feat/a":  {Repo: "acme/api", Number: 99},
			"acme/api@main":    {Repo: "acme/api", Number: 77},
			"acme/web@feat/zz": {Repo: "acme/web", Number: 4},
		},
	}
	cases := []struct {
		name    string
		request store.Request
		branch  string
		sha     string
		basis   attrib.Basis
		pr      int
	}{
		{"before the first commit", store.Request{SessionID: "s1", Time: at(5), Repo: "acme/api"}, "feat/a", "aaa", attrib.BasisCommit, 1},
		{"same instant as the commit", store.Request{SessionID: "s1", Time: at(10), Repo: "acme/api"}, "feat/a", "aaa", attrib.BasisCommit, 1},
		{"between commits goes to the next one", store.Request{SessionID: "s1", Time: at(20), Repo: "acme/api"}, "fix/b", "bbb", attrib.BasisCommit, 2},
		{"after the last commit inherits it", store.Request{SessionID: "s1", Time: at(45), Repo: "acme/api"}, "fix/b", "bbb", attrib.BasisAfterCommit, 2},
		{"long after the last commit is not inherited", store.Request{SessionID: "s1", Time: at(30 + 5*60), Repo: "acme/api"}, "", "", attrib.BasisNone, 0},
		{"long after the last commit falls back to the hint", store.Request{SessionID: "s1", Time: at(30 + 5*60), Repo: "acme/api", BranchHint: "feat/h"}, "feat/h", "", attrib.BasisBranchHint, 3},
		{"long-lived branch never guesses a pull request", store.Request{SessionID: "s2", Time: at(5), Repo: "acme/api", BranchHint: "main"}, "main", "", attrib.BasisBranchHint, 0},
		{"repo taken from the commit", store.Request{SessionID: "s1", Time: at(5)}, "feat/a", "aaa", attrib.BasisCommit, 1},
		{"no commit, branch hint", store.Request{SessionID: "s2", Time: at(5), Repo: "acme/api", BranchHint: "feat/h"}, "feat/h", "", attrib.BasisBranchHint, 3},
		{"commit beats the hint", store.Request{SessionID: "s1", Time: at(5), Repo: "acme/api", BranchHint: "feat/h"}, "feat/a", "aaa", attrib.BasisCommit, 1},
		{"no commit, no hint", store.Request{SessionID: "s2", Time: at(5), Repo: "acme/api"}, "", "", attrib.BasisNone, 0},
		{"branch without a pull request", store.Request{SessionID: "s2", Time: at(5), Repo: "acme/api", BranchHint: "wip"}, "wip", "", attrib.BasisBranchHint, 0},
		{"same branch name in another repo", store.Request{SessionID: "s2", Time: at(5), Repo: "acme/api", BranchHint: "feat/zz"}, "feat/zz", "", attrib.BasisBranchHint, 0},
		{"no repository", store.Request{SessionID: "s2", Time: at(5), BranchHint: "feat/h"}, "feat/h", "", attrib.BasisBranchHint, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := attrib.Attribute([]store.Request{tc.request}, commits, index)
			item := items[0]
			if item.Branch != tc.branch || item.SHA != tc.sha || item.Basis != tc.basis {
				t.Errorf("got branch=%q sha=%q basis=%q, want %q %q %q", item.Branch, item.SHA, item.Basis, tc.branch, tc.sha, tc.basis)
			}
			got := 0
			if item.PR != nil {
				got = item.PR.Number
			}
			if got != tc.pr {
				t.Errorf("pr = %d, want %d", got, tc.pr)
			}
		})
	}
}

func TestAttributeWithoutIndex(t *testing.T) {
	items := attrib.Attribute([]store.Request{{SessionID: "s", Time: at(1), Repo: "acme/api", BranchHint: "x"}}, nil, nil)
	if items[0].PR != nil || items[0].Branch != "x" {
		t.Errorf("unexpected item: %+v", items[0])
	}
}
