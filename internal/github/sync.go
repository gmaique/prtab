package github

import (
	"context"
	"fmt"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

// Lookup is the part of Client that Sync needs.
type Lookup interface {
	PullsForCommit(ctx context.Context, repo, sha string) ([]store.PR, error)
	PullsForBranch(ctx context.Context, repo, branch string) ([]store.PR, error)
}

// GiveUpAfter bounds how long an unresolved commit keeps being looked up.
const GiveUpAfter = 30 * 24 * time.Hour

// SyncResult counts what a sync pass did.
type SyncResult struct {
	Checked  int
	Resolved int
}

// Sync looks up the pull request of every commit that has none on record and is due
// (see Store.UnresolvedCommits for the backoff). It asks by commit first; a commit
// GitHub has not seen in a pull request falls back to the pull request of its branch.
// Commits older than GiveUpAfter are left alone: a branch that old without a pull
// request will not get one.
func Sync(ctx context.Context, st *store.Store, lookup Lookup, now time.Time, minInterval time.Duration) (SyncResult, error) {
	var result SyncResult
	commits, err := st.UnresolvedCommits(now, minInterval, now.Add(-GiveUpAfter))
	if err != nil {
		return result, err
	}
	for _, commit := range commits {
		prs, viaCommit, err := lookupCommit(ctx, lookup, commit)
		if err != nil {
			return result, fmt.Errorf("lookup %s@%s: %w", commit.Repo, commit.SHA, err)
		}
		if err := st.SaveLookup(commit, prs, viaCommit, now); err != nil {
			return result, err
		}
		result.Checked++
		if len(prs) > 0 {
			result.Resolved++
		}
	}
	return result, nil
}

func lookupCommit(ctx context.Context, lookup Lookup, commit store.Commit) ([]store.PR, bool, error) {
	prs, err := lookup.PullsForCommit(ctx, commit.Repo, commit.SHA)
	if err != nil || len(prs) > 0 || commit.Branch == "" {
		return prs, true, err
	}
	prs, err = lookup.PullsForBranch(ctx, commit.Repo, commit.Branch)
	return prs, false, err
}
