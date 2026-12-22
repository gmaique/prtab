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
	"os/signal"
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
)

var version = "dev"

const usage = `prtab - agent cost per pull request, from Claude Code telemetry

Usage:
  prtab serve    [--addr :4318] [--grpc-addr :4317] [--db prtab.db]   receive OTLP, serve reports
  prtab report   [--by pr|outcome|repo|branch|user|team|model]       print a cost report
  prtab sync     [--db prtab.db]                                      resolve commits to pull requests
  prtab comment  --repo owner/name --pr N [--dry-run]                 post the cost comment on a PR
  prtab demo                                                          run end to end on synthetic data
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
		"demo":    func([]string) error { return demo.Run(os.Stdout) },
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
	fmt.Printf("checked %d commits, %d resolved to a pull request, refreshed %d open pull requests\n",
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
