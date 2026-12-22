package server_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/gmaique/prtab/internal/otlptest"
	"github.com/gmaique/prtab/internal/report"
	"github.com/gmaique/prtab/internal/server"
	"github.com/gmaique/prtab/internal/store"
)

var now = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

func batch(requestID string) *collogs.ExportLogsServiceRequest {
	at := now.Add(-time.Hour)
	return otlptest.Logs(
		map[string]any{"user.email": "dev@example.com", "vcs.owner.name": "acme", "vcs.repository.name": "api"},
		otlptest.Record{Name: "claude_code.api_request", Time: at, Attrs: map[string]any{
			"session.id": "s1", "request_id": requestID, "model": "opus", "cost_usd_micros": 2_500_000,
			"input_tokens": 1000, "output_tokens": 400,
		}},
		otlptest.Record{Name: "claude_code.tool_result", Time: at.Add(time.Minute), Attrs: map[string]any{
			"session.id": "s1", "success": "true", "vcs.ref.head.revision": "abc123", "vcs.ref.head.name": "feat/x",
		}},
		otlptest.Record{Name: "claude_code.user_prompt", Time: at, Attrs: map[string]any{"session.id": "s1"}},
	)
}

type fixture struct {
	st  *store.Store
	srv *server.Server
	url string
}

func start(t *testing.T, cfg server.Config) fixture {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Store, cfg.Now = st, func() time.Time { return now }
	srv := server.New(cfg)
	web := httptest.NewServer(srv)
	t.Cleanup(func() { web.Close(); st.Close() })
	return fixture{st: st, srv: srv, url: web.URL}
}

func send(t *testing.T, method, url, contentType string, body []byte, headers ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(text), resp.Header
}

func stored(t *testing.T, st *store.Store) int {
	t.Helper()
	requests, err := st.Requests(time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return len(requests)
}

func TestIngestOverHTTP(t *testing.T) {
	f := start(t, server.Config{})
	binary, _ := proto.Marshal(batch("req_pb"))
	text, _ := protojson.Marshal(batch("req_json"))
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	gzBody, _ := proto.Marshal(batch("req_gz"))
	zw.Write(gzBody)
	zw.Close()

	status, body, header := send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", binary)
	if status != 200 || body != "" || header.Get("Content-Type") != "application/x-protobuf" {
		t.Errorf("protobuf: %d %q %s", status, body, header.Get("Content-Type"))
	}
	status, body, _ = send(t, "POST", f.url+"/v1/logs", "application/json", text)
	if status != 200 || body != "{}" {
		t.Errorf("json: %d %q", status, body)
	}
	if status, _, _ = send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", zipped.Bytes(), "Content-Encoding", "gzip"); status != 200 {
		t.Errorf("gzip: %d", status)
	}
	// A retried batch is acknowledged and changes nothing.
	if status, _, _ = send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", binary); status != 200 {
		t.Errorf("retry: %d", status)
	}
	if got := stored(t, f.st); got != 3 {
		t.Fatalf("stored %d requests, want 3", got)
	}
	commits, _ := f.st.Commits()
	if len(commits) != 1 || commits[0].SHA != "abc123" || commits[0].Repo != "acme/api" {
		t.Errorf("commits = %+v", commits)
	}
}

func TestIngestRejections(t *testing.T) {
	f := start(t, server.Config{})
	cases := []struct {
		name, contentType string
		body              []byte
		headers           []string
		want              int
	}{
		{"unsupported media type", "text/plain", []byte("hi"), nil, http.StatusUnsupportedMediaType},
		{"malformed json", "application/json", []byte("{"), nil, http.StatusBadRequest},
		{"bad gzip", "application/json", []byte("not gzip"), []string{"Content-Encoding", "gzip"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		if status, _, _ := send(t, "POST", f.url+"/v1/logs", tc.contentType, tc.body, tc.headers...); status != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, status, tc.want)
		}
	}
	if status, _, _ := send(t, "GET", f.url+"/v1/logs", "", nil); status != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/logs: %d", status)
	}
	if got := stored(t, f.st); got != 0 {
		t.Errorf("stored %d requests from rejected batches", got)
	}
	_, metrics, _ := send(t, "GET", f.url+"/metrics", "", nil)
	if !strings.Contains(metrics, "prtab_rejected_batches_total 3") {
		t.Errorf("metrics:\n%s", metrics)
	}
}

func TestMetricsAndTracesAreAcknowledged(t *testing.T) {
	f := start(t, server.Config{})
	for _, path := range []string{"/v1/metrics", "/v1/traces"} {
		if status, body, _ := send(t, "POST", f.url+path, "application/json", []byte(`{"resourceMetrics":[]}`)); status != 200 || body != "{}" {
			t.Errorf("%s: %d %q", path, status, body)
		}
	}
}

func TestTokens(t *testing.T) {
	f := start(t, server.Config{IngestToken: "in", ReadToken: "rd"})
	body, _ := proto.Marshal(batch("req_1"))
	if status, _, _ := send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", body); status != http.StatusUnauthorized {
		t.Errorf("ingest without token: %d", status)
	}
	if status, _, _ := send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", body, "Authorization", "Bearer rd"); status != http.StatusUnauthorized {
		t.Errorf("ingest with the read token: %d", status)
	}
	if status, _, _ := send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", body, "Authorization", "Bearer in"); status != 200 {
		t.Errorf("ingest with token: %d", status)
	}
	for _, path := range []string{"/api/report", "/api/comment?repo=acme/api&pr=1", "/metrics", "/"} {
		if status, _, _ := send(t, "GET", f.url+path, "", nil); status != http.StatusUnauthorized {
			t.Errorf("GET %s without token: %d", path, status)
		}
		if status, _, _ := send(t, "GET", f.url+path, "", nil, "Authorization", "Bearer rd"); status != 200 {
			t.Errorf("GET %s with token: %d", path, status)
		}
	}
	if status, _, _ := send(t, "GET", f.url+"/healthz", "", nil); status != 200 {
		t.Errorf("healthz should stay open: %d", status)
	}
}

func TestReadAPI(t *testing.T) {
	f := start(t, server.Config{})
	body, _ := proto.Marshal(batch("req_1"))
	send(t, "POST", f.url+"/v1/logs", "application/x-protobuf", body)
	commit := store.Commit{SessionID: "s1", SHA: "abc123", Repo: "acme/api", Branch: "feat/x"}
	f.st.SaveLookup(commit, []store.PR{{Repo: "acme/api", Number: 8, Title: "Feature X", URL: "https://github.com/acme/api/pull/8", Head: "feat/x", State: "open"}}, true, now)

	status, text, header := send(t, "GET", f.url+"/api/report", "", nil)
	var rows []report.Row
	if err := json.Unmarshal([]byte(text), &rows); err != nil || status != 200 || header.Get("Content-Type") != "application/json" {
		t.Fatalf("report: %d %v %s", status, err, text)
	}
	if len(rows) != 1 || rows[0].Key != "acme/api#8" || rows[0].CostMicros != 2_500_000 || rows[0].Title != "Feature X" {
		t.Errorf("rows = %+v", rows)
	}

	checks := []struct {
		path string
		want string
		code int
	}{
		{"/api/report?by=repo&format=table", "acme/api  $2.50", 200},
		{"/api/report?by=model&format=markdown", "| opus | $2.50 |", 200},
		{"/api/report?since=10m", "[]", 200},
		{"/api/report?repo=acme/other", "[]", 200},
		{"/api/report?by=color", "unknown dimension", 400},
		{"/api/report?since=soon", "invalid since", 400},
		{"/api/report?format=xml", "unknown format", 400},
		{"/api/comment?repo=acme/api&pr=8", "### Agent cost for this PR: $2.50", 200},
		{"/api/comment?repo=acme/api&pr=9", "no telemetry yet", 200},
		{"/api/comment?repo=acme/api", "repo and pr are required", 400},
		{"/metrics", `prtab_cost_usd{repo="acme/api",model="opus"} 2.5`, 200},
		{"/metrics", "prtab_ingested_requests_total 1", 200},
		{"/", "acme/api#8", 200},
		{"/", "open pull request", 200},
		{"/?since=7d", "Agent cost, last 7d: $2.50", 200},
		{"/healthz", "ok", 200},
	}
	for _, check := range checks {
		status, text, _ := send(t, "GET", f.url+check.path, "", nil)
		if status != check.code || !strings.Contains(text, check.want) {
			t.Errorf("GET %s: %d, missing %q in:\n%s", check.path, status, check.want, text)
		}
	}
}

func TestParseSince(t *testing.T) {
	cases := map[string]time.Duration{"30d": 30 * 24 * time.Hour, "0.5d": 12 * time.Hour, "12h": 12 * time.Hour, "90m": 90 * time.Minute}
	for input, want := range cases {
		got, err := server.ParseSince(input, now)
		if err != nil || now.Sub(got) != want {
			t.Errorf("ParseSince(%q) = %v, %v", input, got, err)
		}
	}
	for _, open := range []string{"", "all"} {
		if got, err := server.ParseSince(open, now); err != nil || !got.IsZero() {
			t.Errorf("ParseSince(%q) = %v, %v", open, got, err)
		}
	}
	for _, bad := range []string{"soon", "-3d", "-1h", "d"} {
		if _, err := server.ParseSince(bad, now); err == nil {
			t.Errorf("ParseSince(%q) accepted", bad)
		}
	}
}

func TestIngestOverGRPC(t *testing.T) {
	f := start(t, server.Config{IngestToken: "in"})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := server.NewGRPC(f.srv)
	go grpcServer.Serve(listener)
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logs := collogs.NewLogsServiceClient(conn)

	if _, err := logs.Export(ctx, batch("req_grpc")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("without token: %v", err)
	}
	authed := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer in")
	if _, err := logs.Export(authed, batch("req_grpc")); err != nil {
		t.Fatal(err)
	}
	if _, err := colmetrics.NewMetricsServiceClient(conn).Export(authed, &colmetrics.ExportMetricsServiceRequest{}); err != nil {
		t.Errorf("metrics export: %v", err)
	}
	if got := stored(t, f.st); got != 1 {
		t.Errorf("stored %d requests, want 1", got)
	}
}
