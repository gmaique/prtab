// Package report aggregates attributed requests and renders them.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/gmaique/prtab/internal/attrib"
)

// Dimensions accepted by Group.
var Dimensions = []string{"pr", "outcome", "ticket", "repo", "branch", "user", "team", "model"}

// Row is one line of an aggregated report.
type Row struct {
	Key         string `json:"key"`
	Title       string `json:"title,omitempty"`
	URL         string `json:"url,omitempty"`
	CostMicros  int64  `json:"cost_micros"`
	Requests    int    `json:"requests"`
	Sessions    int    `json:"sessions"`
	Users       int    `json:"users"`
	Input       int64  `json:"input_tokens"`
	Output      int64  `json:"output_tokens"`
	CacheRead   int64  `json:"cache_read_tokens"`
	CacheCreate int64  `json:"cache_creation_tokens"`
}

type bucket struct {
	row      Row
	sessions map[string]struct{}
	users    map[string]struct{}
}

func label(item attrib.Item, by string) (key, title, url string, err error) {
	repo := item.Repo
	if repo == "" {
		repo = "(no repository)"
	}
	switch by {
	case "pr":
		switch {
		case item.PR != nil:
			return fmt.Sprintf("%s#%d", item.PR.Repo, item.PR.Number), item.PR.Title, item.PR.URL, nil
		case item.Branch != "":
			return fmt.Sprintf("%s@%s (no PR)", repo, item.Branch), "", "", nil
		default:
			return repo + " (unattributed)", "", "", nil
		}
	case "outcome":
		return Outcome(item), "", "", nil
	case "ticket":
		return Ticket(item), "", "", nil
	case "repo":
		return repo, "", "", nil
	case "branch":
		if item.Branch == "" {
			return repo + " (unattributed)", "", "", nil
		}
		return repo + "@" + item.Branch, "", "", nil
	case "user":
		return orUnknown(item.User), "", "", nil
	case "team":
		return orUnknown(item.Team), "", "", nil
	case "model":
		return orUnknown(item.Model), "", "", nil
	}
	return "", "", "", fmt.Errorf("unknown dimension %q (want one of %s)", by, strings.Join(Dimensions, ", "))
}

// Outcome names for the "outcome" dimension: what became of the work a request paid for.
const (
	OutcomeMerged     = "merged"
	OutcomeOpen       = "open pull request"
	OutcomeClosed     = "closed without merge"
	OutcomeNoPR       = "branch without pull request"
	OutcomeUnattached = "not tied to a branch"
)

// Outcome classifies a request by the state of the pull request it was attributed to.
// The state is as of the last sync, so a pull request merged since then still reads as open.
func Outcome(item attrib.Item) string {
	switch {
	case item.PR != nil && item.PR.Merged:
		return OutcomeMerged
	case item.PR != nil && item.PR.State == "open":
		return OutcomeOpen
	case item.PR != nil:
		return OutcomeClosed
	case item.Branch != "":
		return OutcomeNoPR
	}
	return OutcomeUnattached
}

var ticketKey = regexp.MustCompile(`[A-Za-z][A-Za-z0-9]+-[0-9]+`)

// NoTicket labels work whose branch and pull request title carry no tracker key.
const NoTicket = "(no ticket)"

// Ticket returns the issue-tracker key (PROJ-123) found in the branch name or,
// failing that, in the pull request title. Keys are uppercased, so feat/proj-123-x
// and "PROJ-123: fix" land on the same row.
func Ticket(item attrib.Item) string {
	if key := ticketKey.FindString(item.Branch); key != "" {
		return strings.ToUpper(key)
	}
	if item.PR != nil {
		if key := ticketKey.FindString(item.PR.Title); key != "" {
			return strings.ToUpper(key)
		}
	}
	return NoTicket
}

func orUnknown(value string) string {
	if value == "" {
		return "(unknown)"
	}
	return value
}

// Group sums items by one dimension, most expensive first.
func Group(items []attrib.Item, by string) ([]Row, error) {
	buckets := map[string]*bucket{}
	for _, item := range items {
		key, title, url, err := label(item, by)
		if err != nil {
			return nil, err
		}
		current, ok := buckets[key]
		if !ok {
			current = &bucket{
				row:      Row{Key: key, Title: title, URL: url},
				sessions: map[string]struct{}{},
				users:    map[string]struct{}{},
			}
			buckets[key] = current
		}
		current.row.CostMicros += item.CostMicros
		current.row.Requests++
		current.row.Input += item.Input
		current.row.Output += item.Output
		current.row.CacheRead += item.CacheRead
		current.row.CacheCreate += item.CacheCreate
		current.sessions[item.SessionID] = struct{}{}
		if item.User != "" {
			current.users[item.User] = struct{}{}
		}
	}
	rows := make([]Row, 0, len(buckets))
	for _, current := range buckets {
		current.row.Sessions = len(current.sessions)
		current.row.Users = len(current.users)
		rows = append(rows, current.row)
	}
	sort.Slice(rows, func(a, b int) bool {
		if rows[a].CostMicros != rows[b].CostMicros {
			return rows[a].CostMicros > rows[b].CostMicros
		}
		return rows[a].Key < rows[b].Key
	})
	return rows, nil
}

// FilterRepo keeps items of one repository; an empty repo keeps everything.
func FilterRepo(items []attrib.Item, repo string) []attrib.Item {
	if repo == "" {
		return items
	}
	wanted := strings.ToLower(repo)
	var out []attrib.Item
	for _, item := range items {
		if item.Repo == wanted {
			out = append(out, item)
		}
	}
	return out
}

// FilterPR keeps items attributed to one pull request.
func FilterPR(items []attrib.Item, repo string, number int) []attrib.Item {
	wanted := strings.ToLower(repo)
	var out []attrib.Item
	for _, item := range items {
		if item.PR != nil && item.PR.Repo == wanted && item.PR.Number == number {
			out = append(out, item)
		}
	}
	return out
}

// USD formats micro-dollars. Cents are not enough for cheap calls, so four decimals below a dollar.
func USD(micros int64) string {
	dollars := float64(micros) / 1e6
	if micros != 0 && dollars < 1 && dollars > -1 {
		return fmt.Sprintf("$%.4f", dollars)
	}
	return fmt.Sprintf("$%.2f", dollars)
}

// Tokens formats a token count compactly: 950, 12.3k, 4.56M.
func Tokens(count int64) string {
	switch {
	case count >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(count)/1e6)
	case count >= 1_000:
		return fmt.Sprintf("%.1fk", float64(count)/1e3)
	}
	return fmt.Sprintf("%d", count)
}

func total(rows []Row) Row {
	sum := Row{Key: "TOTAL"}
	for _, row := range rows {
		sum.CostMicros += row.CostMicros
		sum.Requests += row.Requests
		sum.Input += row.Input
		sum.Output += row.Output
		sum.CacheRead += row.CacheRead
		sum.CacheCreate += row.CacheCreate
	}
	return sum
}

// Table writes an aligned text table.
func Table(w io.Writer, rows []Row, by string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\tCOST\tREQS\tSESSIONS\tUSERS\tINPUT\tOUTPUT\tCACHE READ\tTITLE\n", strings.ToUpper(by))
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n", row.Key, USD(row.CostMicros), row.Requests,
			row.Sessions, row.Users, Tokens(row.Input), Tokens(row.Output), Tokens(row.CacheRead), row.Title)
	}
	sum := total(rows)
	fmt.Fprintf(tw, "%s\t%s\t%d\t\t\t%s\t%s\t%s\t\n", sum.Key, USD(sum.CostMicros), sum.Requests,
		Tokens(sum.Input), Tokens(sum.Output), Tokens(sum.CacheRead))
	return tw.Flush()
}

// Markdown writes a GitHub-flavored table.
func Markdown(w io.Writer, rows []Row, by string) error {
	fmt.Fprintf(w, "| %s | Cost | Requests | Sessions | Input | Output | Cache read |\n", strings.ToUpper(by[:1])+by[1:])
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|")
	for _, row := range rows {
		name := escapeCell(row.Key)
		if row.URL != "" {
			name = fmt.Sprintf("[%s](%s) %s", name, row.URL, escapeCell(row.Title))
		}
		fmt.Fprintf(w, "| %s | %s | %d | %d | %s | %s | %s |\n", strings.TrimSpace(name), USD(row.CostMicros),
			row.Requests, row.Sessions, Tokens(row.Input), Tokens(row.Output), Tokens(row.CacheRead))
	}
	sum := total(rows)
	_, err := fmt.Fprintf(w, "| **Total** | **%s** | %d | | %s | %s | %s |\n", USD(sum.CostMicros), sum.Requests,
		Tokens(sum.Input), Tokens(sum.Output), Tokens(sum.CacheRead))
	return err
}

func escapeCell(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "|", "\\|"), "\n", " ")
}

// JSON writes the rows as an indented array.
func JSON(w io.Writer, rows []Row) error {
	if rows == nil {
		rows = []Row{}
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(rows)
}

// Write renders rows in the named format.
func Write(w io.Writer, rows []Row, by, format string) error {
	switch format {
	case "", "table":
		return Table(w, rows, by)
	case "markdown", "md":
		return Markdown(w, rows, by)
	case "json":
		return JSON(w, rows)
	}
	return fmt.Errorf("unknown format %q (want table, markdown or json)", format)
}
