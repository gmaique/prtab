// Package attrib assigns each API request to a branch, commit and pull request.
package attrib

import (
	"sort"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

// Basis says how a request was tied to a branch.
type Basis string

const (
	// BasisCommit: the request preceded a commit made in the same session.
	BasisCommit Basis = "commit"
	// BasisAfterCommit: the request came after the session's last commit (review
	// fixes not yet committed, pushing, opening the PR) and inherits that commit.
	BasisAfterCommit Basis = "after-commit"
	// BasisBranchHint: the session made no commit; the branch came from a
	// vcs.ref.head.name attribute on the request.
	BasisBranchHint Basis = "branch-hint"
	// BasisNone: nothing ties the request to a branch.
	BasisNone Basis = "none"
)

// AfterCommitWindow bounds how long after a session's last commit a request still
// inherits it. Review fixes, pushing and opening the pull request happen within hours;
// a session resumed the next day is new work, and charging it to yesterday's pull
// request would be a guess.
const AfterCommitWindow = 4 * time.Hour

// Item is a request with its attribution.
type Item struct {
	store.Request
	Branch string
	SHA    string
	PR     *store.PR
	Basis  Basis
}

// Index resolves commits and branches to pull requests.
type Index interface {
	ForCommit(repo, sha, branch string) (store.PR, bool)
	ForBranch(repo, branch string) (store.PR, bool)
}

// Attribute applies the attribution rule to every request.
//
// Work precedes its commit, so a request belongs to the next commit made in the
// same session. Requests after the last commit inherit it for AfterCommitWindow.
// A session can touch several branches; each stretch of requests follows the commit
// that closes it.
func Attribute(requests []store.Request, commits []store.Commit, index Index) []Item {
	bySession := map[string][]store.Commit{}
	for _, commit := range commits {
		bySession[commit.SessionID] = append(bySession[commit.SessionID], commit)
	}
	for _, sessionCommits := range bySession {
		sort.SliceStable(sessionCommits, func(a, b int) bool {
			return sessionCommits[a].Time.Before(sessionCommits[b].Time)
		})
	}

	items := make([]Item, 0, len(requests))
	for _, request := range requests {
		item := Item{Request: request, Basis: BasisNone}
		if commit, basis, ok := commitFor(request.Time, bySession[request.SessionID]); ok {
			item.Branch, item.SHA, item.Basis = commit.Branch, commit.SHA, basis
			if item.Repo == "" {
				item.Repo = commit.Repo
			}
		} else if request.BranchHint != "" {
			item.Branch, item.Basis = request.BranchHint, BasisBranchHint
		}
		item.PR = resolvePR(item, index)
		items = append(items, item)
	}
	return items
}

func commitFor(at time.Time, sessionCommits []store.Commit) (store.Commit, Basis, bool) {
	if len(sessionCommits) == 0 {
		return store.Commit{}, BasisNone, false
	}
	next := sort.Search(len(sessionCommits), func(i int) bool {
		return !sessionCommits[i].Time.Before(at)
	})
	if next < len(sessionCommits) {
		return sessionCommits[next], BasisCommit, true
	}
	last := sessionCommits[len(sessionCommits)-1]
	if at.Sub(last.Time) > AfterCommitWindow {
		return store.Commit{}, BasisNone, false
	}
	return last, BasisAfterCommit, true
}

func resolvePR(item Item, index Index) *store.PR {
	if index == nil || item.Repo == "" {
		return nil
	}
	if item.SHA != "" {
		if pr, ok := index.ForCommit(item.Repo, item.SHA, item.Branch); ok {
			return &pr
		}
	}
	if item.Branch != "" && !store.LongLivedBranch(item.Branch) {
		if pr, ok := index.ForBranch(item.Repo, item.Branch); ok {
			return &pr
		}
	}
	return nil
}

// Load reads requests in [since, until) and attributes them using stored commits and lookups.
func Load(st *store.Store, since, until time.Time) ([]Item, error) {
	requests, err := st.Requests(since, until)
	if err != nil {
		return nil, err
	}
	commits, err := st.Commits()
	if err != nil {
		return nil, err
	}
	index, err := st.PRIndex()
	if err != nil {
		return nil, err
	}
	return Attribute(requests, commits, index), nil
}
