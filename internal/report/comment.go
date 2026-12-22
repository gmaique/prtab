package report

import (
	"fmt"
	"strings"

	"github.com/gmaique/prtab/internal/attrib"
)

// CommentMarker identifies the comment prtab owns on a pull request.
const CommentMarker = "<!-- prtab:cost -->"

// PRComment renders the sticky pull request comment. It names no user: a cost
// figure next to a person's name in a review thread invites the wrong conversation.
func PRComment(items []attrib.Item) string {
	var b strings.Builder
	b.WriteString(CommentMarker + "\n")
	if len(items) == 0 {
		b.WriteString("### Agent cost for this PR: no telemetry yet\n\n")
		b.WriteString("prtab has not received agent telemetry attributed to this pull request.\n")
		return b.String()
	}
	byModel, _ := Group(items, "model")
	sum := total(byModel)
	fmt.Fprintf(&b, "### Agent cost for this PR: %s\n\n", USD(sum.CostMicros))
	b.WriteString("| Model | Cost | Requests | Input | Output | Cache read |\n|---|---:|---:|---:|---:|---:|\n")
	for _, row := range byModel {
		fmt.Fprintf(&b, "| %s | %s | %d | %s | %s | %s |\n", escapeCell(row.Key), USD(row.CostMicros), row.Requests,
			Tokens(row.Input), Tokens(row.Output), Tokens(row.CacheRead))
	}

	sessions, users := map[string]struct{}{}, map[string]struct{}{}
	basisCost := map[attrib.Basis]int64{}
	for _, item := range items {
		sessions[item.SessionID] = struct{}{}
		if item.User != "" {
			users[item.User] = struct{}{}
		}
		basisCost[item.Basis] += item.CostMicros
	}
	fmt.Fprintf(&b, "\n%s, %s. Attribution: %s.\n\n", plural(len(sessions), "session"),
		plural(len(users), "contributor"), basisSummary(basisCost, sum.CostMicros))
	b.WriteString("<sub>Estimated by [prtab](https://github.com/gmaique/prtab) from Claude Code telemetry. " +
		"These are client-side estimates, not billing figures.</sub>\n")
	return b.String()
}

func plural(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

func basisSummary(basisCost map[attrib.Basis]int64, totalMicros int64) string {
	labels := []struct {
		basis attrib.Basis
		text  string
	}{
		{attrib.BasisCommit, "before a commit"},
		{attrib.BasisAfterCommit, "after the last commit"},
		{attrib.BasisBranchHint, "by branch only"},
	}
	var parts []string
	for _, entry := range labels {
		cost := basisCost[entry.basis]
		if cost == 0 || totalMicros == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%.0f%% %s", 100*float64(cost)/float64(totalMicros), entry.text))
	}
	if len(parts) == 0 {
		return "n/a"
	}
	return strings.Join(parts, ", ")
}
