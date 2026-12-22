// Package store persists ingested telemetry and GitHub lookups in SQLite.
package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Request is one model API call reported by an agent.
type Request struct {
	Key         string
	SessionID   string
	Time        time.Time
	User        string
	Team        string
	Repo        string // "owner/name", empty when the agent did not report one
	BranchHint  string // branch reported on the request itself, if any
	Model       string
	QuerySource string
	CostMicros  int64
	Input       int64
	Output      int64
	CacheRead   int64
	CacheCreate int64
}

// Commit is a git commit made by an agent during a session.
type Commit struct {
	SessionID string
	SHA       string
	Time      time.Time
	Repo      string
	Branch    string
}

// PR is a pull request as returned by the code host.
type PR struct {
	Repo   string
	Number int
	Title  string
	URL    string
	Head   string
	State  string
	Merged bool
}

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS requests (
  key TEXT PRIMARY KEY,
  session_id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  user TEXT NOT NULL DEFAULT '',
  team TEXT NOT NULL DEFAULT '',
  repo TEXT NOT NULL DEFAULT '',
  branch_hint TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  query_source TEXT NOT NULL DEFAULT '',
  cost_micros INTEGER NOT NULL DEFAULT 0,
  input INTEGER NOT NULL DEFAULT 0,
  output INTEGER NOT NULL DEFAULT 0,
  cache_read INTEGER NOT NULL DEFAULT 0,
  cache_create INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS requests_ts ON requests(ts);
CREATE TABLE IF NOT EXISTS commits (
  session_id TEXT NOT NULL,
  sha TEXT NOT NULL,
  ts INTEGER NOT NULL,
  repo TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL DEFAULT '',
  checked_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, sha)
);
CREATE TABLE IF NOT EXISTS commit_prs (
  repo TEXT NOT NULL,
  sha TEXT NOT NULL,
  number INTEGER NOT NULL,
  PRIMARY KEY (repo, sha, number)
);
CREATE TABLE IF NOT EXISTS prs (
  repo TEXT NOT NULL,
  number INTEGER NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  head TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT '',
  merged INTEGER NOT NULL DEFAULT 0,
  refreshed_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (repo, number)
);
CREATE TABLE IF NOT EXISTS branch_checks (
  repo TEXT NOT NULL,
  branch TEXT NOT NULL,
  checked_at INTEGER NOT NULL,
  PRIMARY KEY (repo, branch)
);`

// Open opens (and creates if needed) the database at path. Use ":memory:" for tests.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// One connection keeps writes serialized and makes ":memory:" a single database.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;" + schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	// Databases created before refreshed_at existed get the column here; on a current
	// database the statement fails with "duplicate column", which is the expected case.
	_, _ = db.Exec(`ALTER TABLE prs ADD COLUMN refreshed_at INTEGER NOT NULL DEFAULT 0`)
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// AddRequests inserts requests, ignoring keys already present (OTLP exporters retry).
func (s *Store) AddRequests(requests []Request) (int, error) {
	if len(requests) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO requests
	 (key, session_id, ts, user, team, repo, branch_hint, model, query_source, cost_micros, input, output, cache_read, cache_create)
	 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	inserted := 0
	for _, r := range requests {
		result, err := stmt.Exec(r.Key, r.SessionID, r.Time.UnixMilli(), r.User, r.Team, r.Repo, r.BranchHint,
			r.Model, r.QuerySource, r.CostMicros, r.Input, r.Output, r.CacheRead, r.CacheCreate)
		if err != nil {
			return 0, fmt.Errorf("insert request %s: %w", r.Key, err)
		}
		affected, _ := result.RowsAffected()
		inserted += int(affected)
	}
	return inserted, tx.Commit()
}

func (s *Store) AddCommits(commits []Commit) error {
	if len(commits) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range commits {
		_, err := tx.Exec(`INSERT OR IGNORE INTO commits (session_id, sha, ts, repo, branch) VALUES (?,?,?,?,?)`,
			c.SessionID, c.SHA, c.Time.UnixMilli(), c.Repo, c.Branch)
		if err != nil {
			return fmt.Errorf("insert commit %s: %w", c.SHA, err)
		}
	}
	return tx.Commit()
}

// Requests returns requests with since <= time < until, oldest first.
// A zero since or until leaves that side open.
func (s *Store) Requests(since, until time.Time) ([]Request, error) {
	low, high := int64(0), int64(1<<62)
	if !since.IsZero() {
		low = since.UnixMilli()
	}
	if !until.IsZero() {
		high = until.UnixMilli()
	}
	rows, err := s.db.Query(`SELECT key, session_id, ts, user, team, repo, branch_hint, model, query_source,
	 cost_micros, input, output, cache_read, cache_create FROM requests WHERE ts >= ? AND ts < ? ORDER BY ts, key`, low, high)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		var r Request
		var ts int64
		if err := rows.Scan(&r.Key, &r.SessionID, &ts, &r.User, &r.Team, &r.Repo, &r.BranchHint, &r.Model,
			&r.QuerySource, &r.CostMicros, &r.Input, &r.Output, &r.CacheRead, &r.CacheCreate); err != nil {
			return nil, err
		}
		r.Time = time.UnixMilli(ts).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Commits() ([]Commit, error) {
	return s.queryCommits(`SELECT session_id, sha, ts, repo, branch FROM commits ORDER BY ts, sha`)
}

// UnresolvedCommits returns commits with a known repository and no pull request on
// record that are due for a lookup. Open branches get a PR later, so they are retried,
// but less often as they age: the wait between lookups is an eighth of the commit's age
// and never less than minInterval. Commits older than notBefore are left alone.
func (s *Store) UnresolvedCommits(now time.Time, minInterval time.Duration, notBefore time.Time) ([]Commit, error) {
	return s.queryCommits(`SELECT c.session_id, c.sha, c.ts, c.repo, c.branch FROM commits c
	 WHERE c.repo != '' AND c.ts >= ?
	 AND (c.checked_at = 0 OR (? - c.checked_at) >= MAX(?, (? - c.ts) / 8))
	 AND NOT EXISTS (SELECT 1 FROM commit_prs p WHERE p.repo = c.repo AND p.sha = c.sha)
	 ORDER BY c.ts, c.sha`, notBefore.UnixMilli(), now.UnixMilli(), minInterval.Milliseconds(), now.UnixMilli())
}

func (s *Store) queryCommits(query string, args ...any) ([]Commit, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Commit
	for rows.Next() {
		var c Commit
		var ts int64
		if err := rows.Scan(&c.SessionID, &c.SHA, &ts, &c.Repo, &c.Branch); err != nil {
			return nil, err
		}
		c.Time = time.UnixMilli(ts).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// SaveLookup records the pull requests found for a commit and marks it as checked.
// viaCommit says the PRs contain the commit itself, as opposed to merely sharing its branch.
func (s *Store) SaveLookup(commit Commit, prs []PR, viaCommit bool, checkedAt time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, pr := range prs {
		_, err := tx.Exec(upsertPR, pr.Repo, pr.Number, pr.Title, pr.URL, pr.Head, pr.State, pr.Merged, checkedAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("save pr %s#%d: %w", pr.Repo, pr.Number, err)
		}
		if !viaCommit {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO commit_prs (repo, sha, number) VALUES (?,?,?)`,
			commit.Repo, commit.SHA, pr.Number); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE commits SET checked_at = ? WHERE repo = ? AND sha = ?`,
		checkedAt.UnixMilli(), commit.Repo, commit.SHA); err != nil {
		return err
	}
	return tx.Commit()
}

// LongLivedBranch reports whether a branch name is one that outlives pull requests.
// A commit on such a branch says nothing about which pull request it belongs to: the
// branch has been the head of many (release and back-merge pull requests), so it is
// never used to guess one.
func LongLivedBranch(name string) bool {
	switch strings.ToLower(name) {
	case "main", "master", "trunk", "develop", "development", "dev", "staging", "production", "prod":
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "release/") || strings.HasPrefix(lower, "releases/")
}

// OpenPRs returns pull requests last seen open and not refreshed since before.
func (s *Store) OpenPRs(before time.Time) ([]PR, error) {
	rows, err := s.db.Query(`SELECT repo, number, title, url, head, state, merged FROM prs
	 WHERE state = 'open' AND refreshed_at < ? ORDER BY repo, number`, before.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PR
	for rows.Next() {
		var pr PR
		if err := rows.Scan(&pr.Repo, &pr.Number, &pr.Title, &pr.URL, &pr.Head, &pr.State, &pr.Merged); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, rows.Err()
}

// SavePR stores the current state of a pull request.
func (s *Store) SavePR(pr PR, refreshedAt time.Time) error {
	_, err := s.db.Exec(upsertPR, pr.Repo, pr.Number, pr.Title, pr.URL, pr.Head, pr.State, pr.Merged, refreshedAt.UnixMilli())
	return err
}

// TouchPR records that a refresh was attempted, so a pull request that cannot be read
// is not asked for again on every pass.
func (s *Store) TouchPR(repo string, number int, at time.Time) error {
	_, err := s.db.Exec(`UPDATE prs SET refreshed_at = ? WHERE repo = ? AND number = ?`, at.UnixMilli(), repo, number)
	return err
}

const upsertPR = `INSERT INTO prs (repo, number, title, url, head, state, merged, refreshed_at) VALUES (?,?,?,?,?,?,?,?)
 ON CONFLICT(repo, number) DO UPDATE SET title=excluded.title, url=excluded.url, head=excluded.head,
 state=excluded.state, merged=excluded.merged, refreshed_at=excluded.refreshed_at`

// Branch is a repository branch that requests were made on.
type Branch struct {
	Repo, Name string
}

// UnresolvedBranches returns branches named on requests (a branch hint, as imported
// sessions and wrapped clients provide) that have no pull request on record and are due
// for a lookup. The wait between lookups follows the same rule as for commits, measured
// from the branch's most recent request. Long-lived branches are never returned.
func (s *Store) UnresolvedBranches(now time.Time, minInterval time.Duration, notBefore time.Time) ([]Branch, error) {
	rows, err := s.db.Query(`SELECT r.repo, r.branch_hint FROM requests r
	 LEFT JOIN branch_checks b ON b.repo = r.repo AND b.branch = r.branch_hint
	 WHERE r.repo != '' AND r.branch_hint != ''
	 AND NOT EXISTS (SELECT 1 FROM prs p WHERE p.repo = r.repo AND p.head = r.branch_hint)
	 GROUP BY r.repo, r.branch_hint
	 HAVING MAX(r.ts) >= ?
	 AND (b.checked_at IS NULL OR (? - b.checked_at) >= MAX(?, (? - MAX(r.ts)) / 8))
	 ORDER BY r.repo, r.branch_hint`, notBefore.UnixMilli(), now.UnixMilli(), minInterval.Milliseconds(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Branch
	for rows.Next() {
		var branch Branch
		if err := rows.Scan(&branch.Repo, &branch.Name); err != nil {
			return nil, err
		}
		if !LongLivedBranch(branch.Name) {
			out = append(out, branch)
		}
	}
	return out, rows.Err()
}

// SaveBranchLookup records the pull requests found for a branch and when it was checked.
func (s *Store) SaveBranchLookup(branch Branch, prs []PR, checkedAt time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, pr := range prs {
		if _, err := tx.Exec(upsertPR, pr.Repo, pr.Number, pr.Title, pr.URL, pr.Head, pr.State, pr.Merged, checkedAt.UnixMilli()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO branch_checks (repo, branch, checked_at) VALUES (?,?,?)
	 ON CONFLICT(repo, branch) DO UPDATE SET checked_at = excluded.checked_at`, branch.Repo, branch.Name, checkedAt.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// PRIndex answers which pull request a commit or branch belongs to.
type PRIndex struct {
	prs      map[string]PR    // "repo#number"
	byCommit map[string][]int // "repo@sha"
	byHead   map[string]int   // "repo@branch" -> highest PR number
}

func prKey(repo string, number int) string { return fmt.Sprintf("%s#%d", repo, number) }

func (s *Store) PRIndex() (*PRIndex, error) {
	index := &PRIndex{prs: map[string]PR{}, byCommit: map[string][]int{}, byHead: map[string]int{}}
	rows, err := s.db.Query(`SELECT repo, number, title, url, head, state, merged FROM prs ORDER BY repo, number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pr PR
		if err := rows.Scan(&pr.Repo, &pr.Number, &pr.Title, &pr.URL, &pr.Head, &pr.State, &pr.Merged); err != nil {
			return nil, err
		}
		index.prs[prKey(pr.Repo, pr.Number)] = pr
		if pr.Head != "" {
			index.byHead[pr.Repo+"@"+pr.Head] = pr.Number
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	links, err := s.db.Query(`SELECT repo, sha, number FROM commit_prs ORDER BY repo, sha, number`)
	if err != nil {
		return nil, err
	}
	defer links.Close()
	for links.Next() {
		var repo, sha string
		var number int
		if err := links.Scan(&repo, &sha, &number); err != nil {
			return nil, err
		}
		index.byCommit[repo+"@"+sha] = append(index.byCommit[repo+"@"+sha], number)
	}
	return index, links.Err()
}

// ForCommit returns the pull request containing sha. When a commit is in several
// (a stacked or backported change), the one whose head is branch wins, then the oldest.
func (i *PRIndex) ForCommit(repo, sha, branch string) (PR, bool) {
	numbers := i.byCommit[repo+"@"+sha]
	if len(numbers) == 0 {
		return PR{}, false
	}
	for _, number := range numbers {
		if pr := i.prs[prKey(repo, number)]; pr.Head == branch {
			return pr, true
		}
	}
	return i.prs[prKey(repo, numbers[0])], true
}

// ForBranch returns the newest pull request whose head is branch.
func (i *PRIndex) ForBranch(repo, branch string) (PR, bool) {
	number, ok := i.byHead[repo+"@"+branch]
	if !ok {
		return PR{}, false
	}
	return i.prs[prKey(repo, number)], true
}

// Get returns a pull request by number.
func (i *PRIndex) Get(repo string, number int) (PR, bool) {
	pr, ok := i.prs[prKey(repo, number)]
	return pr, ok
}

// Prune deletes requests and commits older than before and returns how many requests went.
// Pull requests are kept: they are few, and a later commit may still point at them.
func (s *Store) Prune(before time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`DELETE FROM requests WHERE ts < ?`, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM commits WHERE ts < ?`, before.UnixMilli()); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM commit_prs WHERE NOT EXISTS
	 (SELECT 1 FROM commits c WHERE c.repo = commit_prs.repo AND c.sha = commit_prs.sha)`); err != nil {
		return 0, err
	}
	removed, _ := result.RowsAffected()
	return removed, tx.Commit()
}

// CostTotal is a cost sum for one repository and model.
type CostTotal struct {
	Repo, Model string
	CostMicros  int64
	Requests    int64
}

func (s *Store) CostTotals() ([]CostTotal, error) {
	rows, err := s.db.Query(`SELECT repo, model, SUM(cost_micros), COUNT(*) FROM requests GROUP BY repo, model ORDER BY repo, model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CostTotal
	for rows.Next() {
		var total CostTotal
		if err := rows.Scan(&total.Repo, &total.Model, &total.CostMicros, &total.Requests); err != nil {
			return nil, err
		}
		out = append(out, total)
	}
	return out, rows.Err()
}
