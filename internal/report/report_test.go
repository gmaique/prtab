package report_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gmaique/prtab/internal/attrib"
	"github.com/gmaique/prtab/internal/report"
	"github.com/gmaique/prtab/internal/store"
)

func item(session, user, repo, branch, model string, cost int64, pr *store.PR, basis attrib.Basis) attrib.Item {
	return attrib.Item{
		Request: store.Request{SessionID: session, User: user, Repo: repo, Model: model, Team: "core",
			CostMicros: cost, Input: 1000, Output: 500, CacheRead: 20000},
		Branch: branch, PR: pr, Basis: basis,
	}
}

var pr7 = &store.PR{Repo: "acme/api", Number: 7, Title: "Add | retries", URL: "https://github.com/acme/api/pull/7", State: "open"}

var items = []attrib.Item{
	item("s1", "a@example.com", "acme/api", "feat/r", "opus", 3_000_000, pr7, attrib.BasisCommit),
	item("s1", "a@example.com", "acme/api", "feat/r", "haiku", 500_000, pr7, attrib.BasisAfterCommit),
	item("s2", "b@example.com", "acme/api", "feat/r", "opus", 500_000, pr7, attrib.BasisBranchHint),
	item("s3", "b@example.com", "acme/api", "wip", "opus", 250_000, nil, attrib.BasisBranchHint),
	item("s4", "", "acme/web", "", "opus", 100, nil, attrib.BasisNone),
	item("s5", "", "", "", "", 50, nil, attrib.BasisNone),
}

func keys(rows []report.Row) string {
	var out []string
	for _, row := range rows {
		out = append(out, row.Key)
	}
	return strings.Join(out, "; ")
}

func TestGroup(t *testing.T) {
	cases := map[string]string{
		"ticket":  "(no ticket)",
		"outcome": "open pull request; branch without pull request; not tied to a branch",
		"pr":      "acme/api#7; acme/api@wip (no PR); acme/web (unattributed); (no repository) (unattributed)",
		"repo":    "acme/api; acme/web; (no repository)",
		"branch":  "acme/api@feat/r; acme/api@wip; acme/web (unattributed); (no repository) (unattributed)",
		"user":    "a@example.com; b@example.com; (unknown)",
		"team":    "core",
		"model":   "opus; haiku; (unknown)",
	}
	for by, want := range cases {
		rows, err := report.Group(items, by)
		if err != nil {
			t.Fatalf("%s: %v", by, err)
		}
		if got := keys(rows); got != want {
			t.Errorf("by %s:\n got %s\nwant %s", by, got, want)
		}
	}
	if _, err := report.Group(items, "color"); err == nil {
		t.Error("unknown dimension accepted")
	}

	rows, _ := report.Group(items, "pr")
	top := rows[0]
	if top.CostMicros != 4_000_000 || top.Requests != 3 || top.Sessions != 2 || top.Users != 2 ||
		top.Input != 3000 || top.CacheRead != 60000 || top.Title != "Add | retries" {
		t.Errorf("top row = %+v", top)
	}
}

func TestFilters(t *testing.T) {
	if got := len(report.FilterRepo(items, "Acme/API")); got != 4 {
		t.Errorf("FilterRepo = %d items", got)
	}
	if got := len(report.FilterRepo(items, "")); got != len(items) {
		t.Errorf("empty filter dropped items: %d", got)
	}
	if got := len(report.FilterPR(items, "acme/api", 7)); got != 3 {
		t.Errorf("FilterPR = %d items", got)
	}
	if got := len(report.FilterPR(items, "acme/api", 8)); got != 0 {
		t.Errorf("FilterPR for another PR = %d items", got)
	}
}

func TestFormatting(t *testing.T) {
	money := map[int64]string{0: "$0.00", 100: "$0.0001", 132_400: "$0.1324", 999_999: "$1.0000", 1_000_000: "$1.00", 12_784_000: "$12.78"}
	for micros, want := range money {
		if got := report.USD(micros); got != want {
			t.Errorf("USD(%d) = %s, want %s", micros, got, want)
		}
	}
	counts := map[int64]string{0: "0", 999: "999", 1000: "1.0k", 12_340: "12.3k", 4_610_000: "4.61M"}
	for count, want := range counts {
		if got := report.Tokens(count); got != want {
			t.Errorf("Tokens(%d) = %s, want %s", count, got, want)
		}
	}
}

func TestWriteFormats(t *testing.T) {
	rows, _ := report.Group(items, "pr")

	var table bytes.Buffer
	if err := report.Write(&table, rows, "pr", "table"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(table.String()), "\n")
	if len(lines) != len(rows)+2 || !strings.HasPrefix(lines[0], "PR ") || !strings.HasPrefix(lines[len(lines)-1], "TOTAL") {
		t.Errorf("table:\n%s", table.String())
	}
	if !strings.Contains(lines[len(lines)-1], "$4.25") {
		t.Errorf("total line = %q", lines[len(lines)-1])
	}

	var markdown bytes.Buffer
	report.Write(&markdown, rows, "pr", "markdown")
	if !strings.Contains(markdown.String(), `| [acme/api#7](https://github.com/acme/api/pull/7) Add \| retries | $4.00 | 3 | 2 |`) {
		t.Errorf("markdown:\n%s", markdown.String())
	}

	var encoded bytes.Buffer
	report.Write(&encoded, rows, "pr", "json")
	var decoded []report.Row
	if err := json.Unmarshal(encoded.Bytes(), &decoded); err != nil || len(decoded) != len(rows) || decoded[0].Key != "acme/api#7" {
		t.Errorf("json round trip: %v %+v", err, decoded)
	}
	var empty bytes.Buffer
	report.JSON(&empty, nil)
	if strings.TrimSpace(empty.String()) != "[]" {
		t.Errorf("empty json = %q, want []", empty.String())
	}
	if err := report.Write(&empty, rows, "pr", "xml"); err == nil {
		t.Error("unknown format accepted")
	}
}

func TestPRComment(t *testing.T) {
	body := report.PRComment(report.FilterPR(items, "acme/api", 7))
	for _, want := range []string{
		report.CommentMarker,
		"### Agent cost for this PR: $4.00",
		"| opus | $3.50 | 2 |",
		"| haiku | $0.5000 | 1 |",
		"2 sessions, 2 contributors.",
		"75% before a commit, 12% after the last commit, 12% by branch only",
		"not billing figures",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("comment misses %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "example.com") {
		t.Error("comment must not name users")
	}
	empty := report.PRComment(nil)
	if !strings.Contains(empty, report.CommentMarker) || !strings.Contains(empty, "no telemetry yet") {
		t.Errorf("empty comment:\n%s", empty)
	}
}

func TestOutcome(t *testing.T) {
	cases := []struct {
		item attrib.Item
		want string
	}{
		{attrib.Item{PR: &store.PR{State: "closed", Merged: true}}, report.OutcomeMerged},
		{attrib.Item{PR: &store.PR{State: "open"}}, report.OutcomeOpen},
		{attrib.Item{PR: &store.PR{State: "closed"}}, report.OutcomeClosed},
		{attrib.Item{Branch: "wip"}, report.OutcomeNoPR},
		{attrib.Item{}, report.OutcomeUnattached},
	}
	for _, tc := range cases {
		if got := report.Outcome(tc.item); got != tc.want {
			t.Errorf("Outcome(%+v) = %q, want %q", tc.item, got, tc.want)
		}
	}
}

func TestTicket(t *testing.T) {
	cases := []struct {
		branch, title, want string
	}{
		{"feat/PAY-123-retry-webhooks", "", "PAY-123"},
		{"fix/pay-77", "", "PAY-77"},
		{"feat/retries", "PAY-9: add retries", "PAY-9"},
		{"feat/PAY-1-x", "OPS-2 unrelated", "PAY-1"},
		{"feat/retries", "Add retries", report.NoTicket},
		{"release/2026-12", "", report.NoTicket},
		{"", "", report.NoTicket},
	}
	for _, tc := range cases {
		item := attrib.Item{Branch: tc.branch}
		if tc.title != "" {
			item.PR = &store.PR{Title: tc.title}
		}
		if got := report.Ticket(item); got != tc.want {
			t.Errorf("Ticket(%q, %q) = %q, want %q", tc.branch, tc.title, got, tc.want)
		}
	}
}
