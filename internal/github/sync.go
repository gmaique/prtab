package github

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

// Lookup is the part of Client that Sync needs.
type Lookup interface {
	PullsForCommit(ctx context.Context, repo, sha string) ([]store.PR, error)
	PullsForBranch(ctx context.Context, repo, branch string) ([]store.PR, error)
	Pull(ctx context.Context, repo string, number int) (store.PR, bool, error)
}

// GiveUpAfter bounds how long an unresolved commit keeps being looked up.
const GiveUpAfter = 30 * 24 * time.Hour

// RefreshEvery is how often an open pull request is re-read to learn whether it merged.
const RefreshEvery = time.Hour

// SyncResult counts what a sync pass did.
type SyncResult struct {
	Checked   int // commits and branches looked up
	Resolved  int // of those, how many matched a pull request
	Refreshed int // open pull requests re-read
	Failed    int // lookups that failed and were set aside
	FirstErr  error
}

// Sync looks up the pull request of every commit that has none on record and is due
// (see Store.UnresolvedCommits for the backoff), does the same for branches that
// requests name directly, then re-reads open pull requests so reports know which merged.
//
// It asks by commit first; a commit GitHub has not seen in a pull request falls back to
// the pull request of its branch, unless the branch is a long-lived one. Commits older
// than GiveUpAfter are left alone.
//
// A lookup that fails (no access to that repository, a server error) is recorded as an
// attempt and does not stop the pass, so one unreadable repository cannot starve the
// others. Only a rate limit stops the pass, because every later call would fail too.
func Sync(ctx context.Context, st *store.Store, lookup Lookup, now time.Time, minInterval time.Duration) (SyncResult, error) {
	var result SyncResult
	commits, err := st.UnresolvedCommits(now, minInterval, now.Add(-GiveUpAfter))
	if err != nil {
		return result, err
	}
	for _, commit := range commits {
		prs, viaCommit, err := lookupCommit(ctx, lookup, commit)
		if errors.Is(err, ErrRateLimited) || ctx.Err() != nil {
			return result, firstNonNil(err, ctx.Err())
		}
		if err != nil {
			result.fail(fmt.Errorf("lookup %s@%s: %w", commit.Repo, commit.SHA, err))
			prs = nil
		}
		if err := st.SaveLookup(commit, prs, viaCommit, now); err != nil {
			return result, err
		}
		result.Checked++
		if len(prs) > 0 {
			result.Resolved++
		}
	}
	result, err = resolveBranches(ctx, st, lookup, now, minInterval, result)
	if err != nil {
		return result, err
	}
	return refreshOpen(ctx, st, lookup, now, result)
}

// resolveBranches finds pull requests for branches that requests name directly,
// which is all an imported session has: it carries a branch and no commit.
func resolveBranches(ctx context.Context, st *store.Store, lookup Lookup, now time.Time, minInterval time.Duration, result SyncResult) (SyncResult, error) {
	branches, err := st.UnresolvedBranches(now, minInterval, now.Add(-GiveUpAfter))
	if err != nil {
		return result, err
	}
	for _, branch := range branches {
		prs, err := lookup.PullsForBranch(ctx, branch.Repo, branch.Name)
		if errors.Is(err, ErrRateLimited) || ctx.Err() != nil {
			return result, firstNonNil(err, ctx.Err())
		}
		if err != nil {
			result.fail(fmt.Errorf("lookup %s@%s: %w", branch.Repo, branch.Name, err))
			prs = nil
		}
		if err := st.SaveBranchLookup(branch, prs, now); err != nil {
			return result, err
		}
		result.Checked++
		if len(prs) > 0 {
			result.Resolved++
		}
	}
	return result, nil
}

func refreshOpen(ctx context.Context, st *store.Store, lookup Lookup, now time.Time, result SyncResult) (SyncResult, error) {
	open, err := st.OpenPRs(now.Add(-RefreshEvery))
	if err != nil {
		return result, err
	}
	for _, known := range open {
		current, found, err := lookup.Pull(ctx, known.Repo, known.Number)
		if errors.Is(err, ErrRateLimited) || ctx.Err() != nil {
			return result, firstNonNil(err, ctx.Err())
		}
		if err != nil || !found {
			if err != nil {
				result.fail(fmt.Errorf("refresh %s#%d: %w", known.Repo, known.Number, err))
			}
			if err := st.TouchPR(known.Repo, known.Number, now); err != nil {
				return result, err
			}
			continue
		}
		if err := st.SavePR(current, now); err != nil {
			return result, err
		}
		result.Refreshed++
	}
	return result, nil
}

func (r *SyncResult) fail(err error) {
	r.Failed++
	if r.FirstErr == nil {
		r.FirstErr = err
	}
}

func firstNonNil(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func lookupCommit(ctx context.Context, lookup Lookup, commit store.Commit) ([]store.PR, bool, error) {
	prs, err := lookup.PullsForCommit(ctx, commit.Repo, commit.SHA)
	if err != nil || len(prs) > 0 || commit.Branch == "" || store.LongLivedBranch(commit.Branch) {
		return prs, true, err
	}
	prs, err = lookup.PullsForBranch(ctx, commit.Repo, commit.Branch)
	return prs, false, err
}
