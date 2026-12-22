// Package server is the OTLP/HTTP receiver and the read API.
package server

import (
	"compress/gzip"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gmaique/prtab/internal/attrib"
	"github.com/gmaique/prtab/internal/ingest"
	"github.com/gmaique/prtab/internal/otlp"
	"github.com/gmaique/prtab/internal/report"
	"github.com/gmaique/prtab/internal/store"
)

const maxBody = 32 << 20

// Config configures a Server.
type Config struct {
	Store *store.Store
	// IngestToken, when set, is required as "Authorization: Bearer <token>" on /v1/*.
	IngestToken string
	// ReadToken, when set, is required on the report API and dashboard.
	ReadToken string
	Ingest    ingest.Options
	Logger    *slog.Logger
	Now       func() time.Time
}

type Server struct {
	cfg      Config
	mux      *http.ServeMux
	accepted atomic.Int64
	rejected atomic.Int64
}

func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/logs", s.auth(cfg.IngestToken, s.handleLogs))
	// Claude Code exports metrics and traces to the same endpoint. Cost lives in the
	// log events, so these are acknowledged and dropped instead of failing the exporter.
	s.mux.HandleFunc("POST /v1/metrics", s.auth(cfg.IngestToken, s.handleDiscard))
	s.mux.HandleFunc("POST /v1/traces", s.auth(cfg.IngestToken, s.handleDiscard))
	s.mux.HandleFunc("GET /api/report", s.auth(cfg.ReadToken, s.handleReport))
	s.mux.HandleFunc("GET /api/comment", s.auth(cfg.ReadToken, s.handleComment))
	s.mux.HandleFunc("GET /metrics", s.auth(cfg.ReadToken, s.handleMetrics))
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	s.mux.HandleFunc("GET /{$}", s.auth(cfg.ReadToken, s.handleDashboard))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) auth(token string, next http.HandlerFunc) http.HandlerFunc {
	if token == "" {
		return next
	}
	want := []byte("Bearer " + token)
	return func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	var reader io.Reader = http.MaxBytesReader(w, r.Body, maxBody)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		unzipped, err := gzip.NewReader(reader)
		if err != nil {
			return nil, fmt.Errorf("gzip: %w", err)
		}
		defer unzipped.Close()
		reader = io.LimitReader(unzipped, maxBody)
	}
	return io.ReadAll(reader)
}

// writeOTLPSuccess sends an empty Export*ServiceResponse in the request's encoding.
func writeOTLPSuccess(w http.ResponseWriter, contentType string) {
	if otlp.IsProtobuf(contentType) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}

func (s *Server) handleDiscard(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxBody))
	writeOTLPSuccess(w, r.Header.Get("Content-Type"))
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	contentType := r.Header.Get("Content-Type")
	body, err := readBody(w, r)
	if err != nil {
		s.rejected.Add(1)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	events, err := otlp.Decode(contentType, body)
	if err != nil {
		s.rejected.Add(1)
		status := http.StatusBadRequest
		if errors.Is(err, otlp.ErrUnsupportedMediaType) {
			status = http.StatusUnsupportedMediaType
		}
		http.Error(w, err.Error(), status)
		return
	}
	if err := s.Ingest(events); err != nil {
		// 503 is retryable under the OTLP/HTTP spec; the exporter will send the batch again.
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	writeOTLPSuccess(w, contentType)
}

// Ingest stores the API requests and commits found in a batch of events.
func (s *Server) Ingest(events []otlp.Event) error {
	requests, commits := ingest.FromEvents(events, s.cfg.Ingest)
	stamp(requests, commits, s.cfg.Now().UTC())
	inserted, err := s.cfg.Store.AddRequests(requests)
	if err == nil {
		err = s.cfg.Store.AddCommits(commits)
	}
	if err != nil {
		s.cfg.Logger.Error("store batch", "err", err)
		return err
	}
	s.accepted.Add(int64(inserted))
	s.cfg.Logger.Debug("ingested", "events", len(events), "requests", inserted, "commits", len(commits))
	return nil
}

// IngestToken is the bearer token required on ingestion, empty when open.
func (s *Server) IngestToken() string { return s.cfg.IngestToken }

// stamp gives records without a timestamp the arrival time, so they still sort.
func stamp(requests []store.Request, commits []store.Commit, now time.Time) {
	for i := range requests {
		if requests[i].Time.IsZero() {
			requests[i].Time = now
		}
	}
	for i := range commits {
		if commits[i].Time.IsZero() {
			commits[i].Time = now
		}
	}
}

// ParseSince accepts a duration with a day unit ("30d", "12h", "90m") or "all".
func ParseSince(value string, now time.Time) (time.Time, error) {
	if value == "" || value == "all" {
		return time.Time{}, nil
	}
	if days, ok := strings.CutSuffix(value, "d"); ok {
		count, err := strconv.ParseFloat(days, 64)
		if err != nil || count < 0 {
			return time.Time{}, fmt.Errorf("invalid since %q", value)
		}
		return now.Add(-time.Duration(count * 24 * float64(time.Hour))), nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 0 {
		return time.Time{}, fmt.Errorf("invalid since %q (examples: 30d, 12h, all)", value)
	}
	return now.Add(-duration), nil
}

func (s *Server) items(r *http.Request, defaultSince string) ([]attrib.Item, error) {
	sinceParam := r.URL.Query().Get("since")
	if sinceParam == "" {
		sinceParam = defaultSince
	}
	since, err := ParseSince(sinceParam, s.cfg.Now())
	if err != nil {
		return nil, err
	}
	items, err := attrib.Load(s.cfg.Store, since, time.Time{})
	if err != nil {
		return nil, err
	}
	return report.FilterRepo(items, r.URL.Query().Get("repo")), nil
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	by, format := query.Get("by"), query.Get("format")
	if by == "" {
		by = "pr"
	}
	if format == "" {
		format = "json"
	}
	items, err := s.items(r, "30d")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rows, err := report.Group(items, by)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if err := report.Write(w, rows, by, format); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

func (s *Server) handleComment(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	number, err := strconv.Atoi(r.URL.Query().Get("pr"))
	if repo == "" || err != nil {
		http.Error(w, "repo and pr are required", http.StatusBadRequest)
		return
	}
	items, err := attrib.Load(s.cfg.Store, time.Time{}, time.Time{})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	io.WriteString(w, report.PRComment(report.FilterPR(items, repo, number)))
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	totals, err := s.cfg.Store.CostTotals()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintln(w, "# HELP prtab_ingested_requests_total API requests stored since this process started.")
	fmt.Fprintln(w, "# TYPE prtab_ingested_requests_total counter")
	fmt.Fprintf(w, "prtab_ingested_requests_total %d\n", s.accepted.Load())
	fmt.Fprintln(w, "# HELP prtab_rejected_batches_total OTLP batches rejected as malformed since this process started.")
	fmt.Fprintln(w, "# TYPE prtab_rejected_batches_total counter")
	fmt.Fprintf(w, "prtab_rejected_batches_total %d\n", s.rejected.Load())
	fmt.Fprintln(w, "# HELP prtab_cost_usd Estimated agent cost stored, by repository and model.")
	fmt.Fprintln(w, "# TYPE prtab_cost_usd gauge")
	for _, t := range totals {
		fmt.Fprintf(w, "prtab_cost_usd{repo=%s,model=%s} %g\n", strconv.Quote(t.Repo), strconv.Quote(t.Model), float64(t.CostMicros)/1e6)
	}
	fmt.Fprintln(w, "# HELP prtab_requests Stored API requests, by repository and model.")
	fmt.Fprintln(w, "# TYPE prtab_requests gauge")
	for _, t := range totals {
		fmt.Fprintf(w, "prtab_requests{repo=%s,model=%s} %d\n", strconv.Quote(t.Repo), strconv.Quote(t.Model), t.Requests)
	}
}

var dashboard = template.Must(template.New("dashboard").Funcs(template.FuncMap{
	"usd": report.USD, "tokens": report.Tokens,
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>prtab</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
body{font:14px/1.5 system-ui,sans-serif;margin:2rem auto;max-width:1100px;padding:0 1rem;color:#1b1f24;background:#fff}
@media (prefers-color-scheme:dark){body{color:#e6edf3;background:#0d1117}th,td{border-color:#30363d!important}a{color:#79b8ff}}
h1{font-size:1.3rem}h2{font-size:1rem;margin-top:2rem}
table{border-collapse:collapse;width:100%}th,td{padding:.35rem .6rem;border-bottom:1px solid #d8dee4;text-align:left}
td.n,th.n{text-align:right;font-variant-numeric:tabular-nums}
nav a{margin-right:.8rem}.muted{opacity:.65}
</style></head><body>
<h1>Agent cost, last {{.Since}}: {{usd .Total}}</h1>
<nav>{{range .Windows}}<a href="?since={{.}}">{{.}}</a>{{end}}</nav>
{{range .Sections}}<h2>By {{.By}}</h2>
<table><tr><th>{{.By}}</th><th class="n">Cost</th><th class="n">Requests</th><th class="n">Sessions</th><th class="n">Input</th><th class="n">Output</th><th class="n">Cache read</th></tr>
{{range .Rows}}<tr><td>{{if .URL}}<a href="{{.URL}}">{{.Key}}</a> <span class="muted">{{.Title}}</span>{{else}}{{.Key}}{{end}}</td>
<td class="n">{{usd .CostMicros}}</td><td class="n">{{.Requests}}</td><td class="n">{{.Sessions}}</td>
<td class="n">{{tokens .Input}}</td><td class="n">{{tokens .Output}}</td><td class="n">{{tokens .CacheRead}}</td></tr>
{{else}}<tr><td colspan="7" class="muted">No telemetry in this window.</td></tr>{{end}}</table>{{end}}
<p class="muted">Client-side estimates from Claude Code telemetry, not billing figures.</p>
</body></html>`))

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	items, err := s.items(r, "30d")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	type section struct {
		By   string
		Rows []report.Row
	}
	data := struct {
		Since    string
		Total    int64
		Windows  []string
		Sections []section
	}{Since: r.URL.Query().Get("since"), Windows: []string{"1d", "7d", "30d", "90d", "all"}}
	if data.Since == "" {
		data.Since = "30d"
	}
	for _, by := range []string{"outcome", "pr", "repo", "model"} {
		rows, _ := report.Group(items, by)
		sort.SliceStable(rows, func(a, b int) bool { return rows[a].CostMicros > rows[b].CostMicros })
		data.Sections = append(data.Sections, section{By: by, Rows: rows})
	}
	for _, item := range items {
		data.Total += item.CostMicros
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := dashboard.Execute(w, data); err != nil {
		s.cfg.Logger.Error("render dashboard", "err", err)
	}
}
