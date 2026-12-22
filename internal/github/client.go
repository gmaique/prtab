// Package github is the small slice of the GitHub REST API prtab needs.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

const DefaultBaseURL = "https://api.github.com"

// ErrRateLimited means the caller should stop and retry later.
var ErrRateLimited = errors.New("github rate limit reached")

type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func New(baseURL, token string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 20 * time.Second},
	}
}

type pullJSON struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	HTMLURL  string `json:"html_url"`
	State    string `json:"state"`
	MergedAt string `json:"merged_at"`
	Head     struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

func (p pullJSON) toPR(repo string) store.PR {
	return store.PR{
		Repo: repo, Number: p.Number, Title: p.Title, URL: p.HTMLURL,
		Head: p.Head.Ref, State: p.State, Merged: p.MergedAt != "",
	}
}

// PullsForCommit lists pull requests containing the commit. A commit GitHub does
// not know (never pushed, or rewritten before pushing) yields no pull requests.
func (c *Client) PullsForCommit(ctx context.Context, repo, sha string) ([]store.PR, error) {
	return c.listPulls(ctx, repo, fmt.Sprintf("/repos/%s/commits/%s/pulls?per_page=100", repo, url.PathEscape(sha)))
}

// PullsForBranch lists pull requests, open or closed, whose head is branch in the same repository.
func (c *Client) PullsForBranch(ctx context.Context, repo, branch string) ([]store.PR, error) {
	owner, _, _ := strings.Cut(repo, "/")
	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "per_page": {"100"}}
	return c.listPulls(ctx, repo, fmt.Sprintf("/repos/%s/pulls?%s", repo, query.Encode()))
}

// Pull returns the current state of one pull request. ok is false when it no longer exists.
func (c *Client) Pull(ctx context.Context, repo string, number int) (store.PR, bool, error) {
	var pull pullJSON
	status, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &pull)
	if status == http.StatusNotFound {
		return store.PR{}, false, nil
	}
	if err != nil {
		return store.PR{}, false, err
	}
	return pull.toPR(repo), true, nil
}

func (c *Client) listPulls(ctx context.Context, repo, path string) ([]store.PR, error) {
	var pulls []pullJSON
	status, err := c.do(ctx, http.MethodGet, path, nil, &pulls)
	if status == http.StatusNotFound || status == http.StatusUnprocessableEntity {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]store.PR, 0, len(pulls))
	for _, pull := range pulls {
		out = append(out, pull.toPR(repo))
	}
	return out, nil
}

type commentJSON struct {
	ID      int64  `json:"id"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
}

// UpsertComment creates the pull request comment carrying marker, or edits it in
// place if one exists, so repeated runs keep a single comment.
func (c *Client) UpsertComment(ctx context.Context, repo string, number int, marker, body string) (string, error) {
	var comments []commentJSON
	listPath := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100", repo, number)
	if _, err := c.do(ctx, http.MethodGet, listPath, nil, &comments); err != nil {
		return "", err
	}
	payload := map[string]string{"body": body}
	var saved commentJSON
	for _, comment := range comments {
		if !strings.Contains(comment.Body, marker) {
			continue
		}
		editPath := fmt.Sprintf("/repos/%s/issues/comments/%d", repo, comment.ID)
		_, err := c.do(ctx, http.MethodPatch, editPath, payload, &saved)
		return saved.HTMLURL, err
	}
	_, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", repo, number), payload, &saved)
	return saved.HTMLURL, err
}

func (c *Client) do(ctx context.Context, method, path string, payload, out any) (int, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "prtab")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0") {
		return resp.StatusCode, ErrRateLimited
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s: status %d: %s", method, path, resp.StatusCode, firstLine(raw))
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return resp.StatusCode, fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return resp.StatusCode, nil
}

func firstLine(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) > 200 {
		text = text[:200]
	}
	line, _, _ := strings.Cut(text, "\n")
	return line
}
