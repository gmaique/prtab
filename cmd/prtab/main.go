// Command prtab receives Claude Code telemetry and reports agent cost per pull request.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gmaique/prtab/internal/attrib"
	"github.com/gmaique/prtab/internal/demo"
	"github.com/gmaique/prtab/internal/github"
	"github.com/gmaique/prtab/internal/ingest"
	"github.com/gmaique/prtab/internal/report"
	"github.com/gmaique/prtab/internal/server"
	"github.com/gmaique/prtab/internal/store"
	"github.com/gmaique/prtab/internal/transcript"
)

var version = "dev"

const usage = `prtab - agent cost per pull request, from Claude Code telemetry

Usage:
  prtab serve    [--addr :4318] [--grpc-addr :4317] [--db prtab.db]   receive OTLP, serve reports
  prtab report   [--by pr|outcome|repo|branch|user|team|model]       print a cost report
  prtab sync     [--db prtab.db]                                      resolve commits to pull requests
  prtab comment  --repo owner/name --pr N [--dry-run]                 post the cost comment on a PR
  prtab import   [--path ~/.claude/projects] [--prices prices.json]   load past sessions from local transcripts
  prtab prune    --older-than 180d                                    delete old requests and commits
  prtab demo     [--db demo.db]                                       run end to end on synthetic data
  prtab version

report and comment read a local --db, or a running server with --server URL.
Environment: GITHUB_TOKEN, GITHUB_API_URL, PRTAB_INGEST_TOKEN, PRTAB_READ_TOKEN.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	commands := map[string]func([]string) error{
		"serve": runServe, "report": runReport, "sync": runSync, "comment": runComment,
		"import": runImport, "prune": runPrune, "demo": runDemo,
		"version": func([]string) error { fmt.Println(version); return nil },
	}
	command, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := command(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "prtab:", err)
		os.Exit(1)
	}
}

func runDemo(args []string) error {
	flags := flag.NewFlagSet("demo", flag.ExitOnError)
	dbPath := flags.String("db", "", "keep the demo data in this SQLite file, to browse it with `prtab serve --db`")
	flags.Parse(args)
	return demo.Run(os.Stdout, *dbPath)
}

func runPrune(args []string) error {
	flags := flag.NewFlagSet("prune", flag.ExitOnError)
	dbPath := flags.String("db", "prtab.db", "SQLite database path")
	olderThan := flags.String("older-than", "", "delete requests and commits older than this: 180d, 720h")
	flags.Parse(args)
	if *olderThan == "" || *olderThan == "all" {
		return errors.New("--older-than is required, for example --older-than 180d")
	}
	before, err := server.ParseSince(*olderThan, time.Now())
	if err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	removed, err := st.Prune(before)
	fmt.Printf("deleted %d requests older than %s\n", removed, before.Format("2006-01-02"))
	return err
}

func gitRemoteRepo(dir string) string {
	out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return transcript.RepoFromRemote(string(out))
}

func runImport(args []string) error {
	home, _ := os.UserHomeDir()
	flags := flag.NewFlagSet("import", flag.ExitOnError)
	dbPath := flags.String("db", "prtab.db", "SQLite database path")
	root := flags.String("path", filepath.Join(home, ".claude", "projects"), "directory holding Claude Code session transcripts")
	only := flags.String("only", "", "import only sessions whose working directory starts with this path")
	pricePath := flags.String("prices", "", "JSON file of model id to USD per million tokens; without it cost is zero")
	user := flags.String("user", "", "user to record on imported requests")
	flags.Parse(args)

	opts := transcript.Options{Only: *only, User: *user, RepoOf: gitRemoteRepo}
	if *pricePath != "" {
		prices, err := transcript.LoadPrices(*pricePath)
		if err != nil {
			return err
		}
		opts.Prices = prices
	}
	result, err := transcript.ReadDir(*root, opts)
	if err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	inserted, err := st.AddRequests(result.Requests)
	if err != nil {
		return err
	}
	fmt.Printf("read %d transcript files, found %d requests, stored %d new\n", result.Files, len(result.Requests), inserted)
	for model, count := range result.Unpriced {
		fmt.Printf("no price for %s: %d requests imported with tokens and zero cost\n", model, count)
	}
	return nil
}

func githubClient() *github.Client {
	return github.New(os.Getenv("GITHUB_API_URL"), os.Getenv("GITHUB_TOKEN"))
}

func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("addr", ":4318", "OTLP/HTTP and report API listen address")
	grpcAddr := flags.String("grpc-addr", ":4317", "OTLP/gRPC listen address; empty disables it")
	dbPath := flags.String("db", "prtab.db", "SQLite database path")
	hashUsers := flags.Bool("hash-users", false, "store a hash of the user identity instead of the e-mail")
	teamAttr := flags.String("team-attr", "team.id", "telemetry attribute that holds the team")
	syncEvery := flags.Duration("sync-interval", 5*time.Minute, "how often to resolve commits on GitHub; needs GITHUB_TOKEN")
	retention := flags.String("retention", "", "delete requests and commits older than this, checked daily: 180d (default: keep everything)")
	verbose := flags.Bool("verbose", false, "log every ingested batch")
	flags.Parse(args)

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	srv := server.New(server.Config{
		Store:       st,
		IngestToken: os.Getenv("PRTAB_INGEST_TOKEN"),
		ReadToken:   os.Getenv("PRTAB_READ_TOKEN"),
		Ingest:      ingest.Options{HashUsers: *hashUsers, TeamAttr: *teamAttr},
		Logger:      logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 2)

	httpServer := &http.Server{Addr: *addr, Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	go func() { failed <- httpServer.ListenAndServe() }()
	logger.Info("listening", "http", *addr, "grpc", *grpcAddr, "db", *dbPath)

	grpcServer := server.NewGRPC(srv)
	if *grpcAddr != "" {
		listener, err := net.Listen("tcp", *grpcAddr)
		if err != nil {
			return fmt.Errorf("listen grpc: %w", err)
		}
		go func() { failed <- grpcServer.Serve(listener) }()
	}

	if *retention != "" {
		if _, err := server.ParseSince(*retention, time.Now()); err != nil || *retention == "all" {
			return fmt.Errorf("invalid --retention %q", *retention)
		}
		go pruneLoop(ctx, st, *retention, logger)
	}

	if os.Getenv("GITHUB_TOKEN") == "" {
		logger.Warn("GITHUB_TOKEN not set: commits will not be resolved to pull requests")
	} else {
		go syncLoop(ctx, st, *syncEvery, logger)
	}

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	grpcServer.GracefulStop()
	return httpServer.Shutdown(shutdownCtx)
}

func syncLoop(ctx context.Context, st *store.Store, every time.Duration, logger *slog.Logger) {
	client := githubClient()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		now := time.Now()
		result, err := github.Sync(ctx, st, client, now, every)
		switch {
		case errors.Is(err, github.ErrRateLimited):
			logger.Warn("github rate limit reached, will retry", "checked", result.Checked)
		case err != nil:
			logger.Error("sync", "err", err)
		case result.Checked > 0 || result.Refreshed > 0 || result.Failed > 0:
			logger.Info("sync", "checked", result.Checked, "resolved", result.Resolved,
				"refreshed", result.Refreshed, "failed", result.Failed, "first_error", result.FirstErr)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func pruneLoop(ctx context.Context, st *store.Store, retention string, logger *slog.Logger) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		before, _ := server.ParseSince(retention, time.Now())
		if removed, err := st.Prune(before); err != nil {
			logger.Error("prune", "err", err)
		} else if removed > 0 {
			logger.Info("prune", "deleted_requests", removed)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runSync(args []string) error {
	flags := flag.NewFlagSet("sync", flag.ExitOnError)
	dbPath := flags.String("db", "prtab.db", "SQLite database path")
	flags.Parse(args)
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now()
	result, err := github.Sync(context.Background(), st, githubClient(), now, 0)
	fmt.Printf("checked %d commits and branches, %d resolved to a pull request, refreshed %d open pull requests\n",
		result.Checked, result.Resolved, result.Refreshed)
	if result.Failed > 0 {
		fmt.Printf("%d lookups failed and will be retried later; first: %v\n", result.Failed, result.FirstErr)
	}
	return err
}

// source is where report and comment read from: a local database or a running server.
type source struct {
	dbPath, serverURL *string
}

func addSource(flags *flag.FlagSet) source {
	return source{
		dbPath:    flags.String("db", "prtab.db", "SQLite database path"),
		serverURL: flags.String("server", "", "URL of a running prtab server; read from it instead of --db"),
	}
}

func (s source) remote(path string, query url.Values) (string, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(*s.serverURL, "/")+path+"?"+query.Encode(), nil)
	if err != nil {
		return "", err
	}
	if token := os.Getenv("PRTAB_READ_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("server answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

func (s source) items(since time.Time) ([]attrib.Item, error) {
	if _, err := os.Stat(*s.dbPath); err != nil {
		return nil, fmt.Errorf("database %s not found (start `prtab serve`, or pass --server)", *s.dbPath)
	}
	st, err := store.Open(*s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	return attrib.Load(st, since, time.Time{})
}

func runReport(args []string) error {
	flags := flag.NewFlagSet("report", flag.ExitOnError)
	src := addSource(flags)
	by := flags.String("by", "pr", "group by: "+strings.Join(report.Dimensions, ", "))
	since := flags.String("since", "30d", "time window: 7d, 12h, all")
	format := flags.String("format", "table", "table, markdown or json")
	repo := flags.String("repo", "", "only this repository (owner/name)")
	flags.Parse(args)

	if *src.serverURL != "" {
		query := url.Values{"by": {*by}, "since": {*since}, "format": {*format}, "repo": {*repo}}
		text, err := src.remote("/api/report", query)
		fmt.Print(text)
		return err
	}
	from, err := server.ParseSince(*since, time.Now())
	if err != nil {
		return err
	}
	items, err := src.items(from)
	if err != nil {
		return err
	}
	rows, err := report.Group(report.FilterRepo(items, *repo), *by)
	if err != nil {
		return err
	}
	return report.Write(os.Stdout, rows, *by, *format)
}

func runComment(args []string) error {
	flags := flag.NewFlagSet("comment", flag.ExitOnError)
	src := addSource(flags)
	repo := flags.String("repo", "", "repository (owner/name)")
	number := flags.Int("pr", 0, "pull request number")
	dryRun := flags.Bool("dry-run", false, "print the comment instead of posting it")
	flags.Parse(args)
	if *repo == "" || *number <= 0 {
		return errors.New("--repo and --pr are required")
	}

	var body string
	if *src.serverURL != "" {
		text, err := src.remote("/api/comment", url.Values{"repo": {*repo}, "pr": {strconv.Itoa(*number)}})
		if err != nil {
			return err
		}
		body = text
	} else {
		items, err := src.items(time.Time{})
		if err != nil {
			return err
		}
		body = report.PRComment(report.FilterPR(items, *repo, *number))
	}
	if *dryRun {
		fmt.Print(body)
		return nil
	}
	if os.Getenv("GITHUB_TOKEN") == "" {
		return errors.New("GITHUB_TOKEN is required to post the comment (or use --dry-run)")
	}
	link, err := githubClient().UpsertComment(context.Background(), strings.ToLower(*repo), *number, report.CommentMarker, body)
	if err != nil {
		return err
	}
	fmt.Println(link)
	return nil
}
