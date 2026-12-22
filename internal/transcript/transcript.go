// Package transcript reads the session files Claude Code keeps on disk, so past
// work can be loaded without any telemetry having been exported.
package transcript

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gmaique/prtab/internal/store"
)

// Price is the cost of one model in USD per million tokens.
type Price struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Options controls an import.
type Options struct {
	// Only keeps sessions whose working directory starts with this path. Empty keeps all.
	Only string
	// User is recorded on every imported request; transcripts do not name one.
	User string
	// Prices maps a model id to its price. A model without a price is imported with
	// its tokens and a cost of zero: transcripts carry no cost.
	Prices map[string]Price
	// RepoOf resolves a working directory to "owner/name". It is called once per directory.
	RepoOf func(dir string) string
}

// Result summarizes an import.
type Result struct {
	Files     int
	Requests  []store.Request
	Unpriced  map[string]int // model -> requests imported without a price
	Malformed int            // lines that were not valid JSON
}

type line struct {
	Type        string `json:"type"`
	SessionID   string `json:"sessionId"`
	RequestID   string `json:"requestId"`
	Timestamp   string `json:"timestamp"`
	Cwd         string `json:"cwd"`
	GitBranch   string `json:"gitBranch"`
	IsSidechain bool   `json:"isSidechain"`
	Message     struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input       int64 `json:"input_tokens"`
			Output      int64 `json:"output_tokens"`
			CacheRead   int64 `json:"cache_read_input_tokens"`
			CacheCreate int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// LoadPrices reads a JSON object of model id to Price.
func LoadPrices(path string) (map[string]Price, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	prices := map[string]Price{}
	if err := json.Unmarshal(raw, &prices); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return prices, nil
}

// ReadDir imports every *.jsonl file under root.
func ReadDir(root string, opts Options) (Result, error) {
	result := Result{Unpriced: map[string]int{}}
	importer := &importer{opts: opts, byKey: map[string]int{}, repos: map[string]string{}, result: &result}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		result.Files++
		return importer.read(file)
	})
	return result, err
}

type importer struct {
	opts   Options
	byKey  map[string]int // request key -> index in result.Requests
	repos  map[string]string
	result *Result
}

// Read imports one transcript stream into a fresh result. It exists for tests and
// for callers that already hold the data.
func Read(r io.Reader, opts Options) (Result, error) {
	result := Result{Unpriced: map[string]int{}}
	imp := &importer{opts: opts, byKey: map[string]int{}, repos: map[string]string{}, result: &result}
	return result, imp.read(r)
}

func (i *importer) read(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 1<<20), 256<<20)
	for scanner.Scan() {
		var entry line
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			i.result.Malformed++
			continue
		}
		i.add(entry)
	}
	return scanner.Err()
}

func (i *importer) add(entry line) {
	usage := entry.Message.Usage
	if entry.Type != "assistant" || usage == nil || strings.HasPrefix(entry.Message.Model, "<") {
		return
	}
	if i.opts.Only != "" && !strings.HasPrefix(entry.Cwd, i.opts.Only) {
		return
	}
	key := entry.RequestID
	if key == "" {
		key = entry.Message.ID
	}
	if key == "" {
		return
	}
	at, _ := time.Parse(time.RFC3339Nano, entry.Timestamp)
	request := store.Request{
		Key:         key,
		SessionID:   entry.SessionID,
		Time:        at.UTC(),
		User:        i.opts.User,
		Repo:        i.repo(entry.Cwd),
		BranchHint:  entry.GitBranch,
		Model:       entry.Message.Model,
		QuerySource: "main",
		Input:       usage.Input,
		Output:      usage.Output,
		CacheRead:   usage.CacheRead,
		CacheCreate: usage.CacheCreate,
	}
	if entry.IsSidechain {
		request.QuerySource = "subagent"
	}
	// One API response is written as several lines, one per content block, each
	// repeating the usage. The last line carries the final output token count.
	if index, seen := i.byKey[key]; seen {
		if request.Output >= i.result.Requests[index].Output {
			request.CostMicros = i.cost(request, false)
			i.result.Requests[index] = request
		}
		return
	}
	request.CostMicros = i.cost(request, true)
	i.byKey[key] = len(i.result.Requests)
	i.result.Requests = append(i.result.Requests, request)
}

func (i *importer) repo(dir string) string {
	if dir == "" || i.opts.RepoOf == nil {
		return ""
	}
	if repo, ok := i.repos[dir]; ok {
		return repo
	}
	repo := i.opts.RepoOf(dir)
	i.repos[dir] = repo
	return repo
}

func (i *importer) cost(request store.Request, count bool) int64 {
	price, ok := i.opts.Prices[request.Model]
	if !ok {
		if count {
			i.result.Unpriced[request.Model]++
		}
		return 0
	}
	// Tokens times USD per million tokens is already micro-dollars.
	micros := float64(request.Input)*price.Input + float64(request.Output)*price.Output +
		float64(request.CacheRead)*price.CacheRead + float64(request.CacheCreate)*price.CacheWrite
	return int64(math.Round(micros))
}

// RepoFromRemote turns a git remote URL into "owner/name", lowercased.
// It understands https://host/owner/name(.git) and git@host:owner/name(.git).
func RepoFromRemote(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	path := remote
	if _, after, found := strings.Cut(remote, "://"); found {
		_, path, _ = strings.Cut(after, "/")
	} else if _, after, found := strings.Cut(remote, ":"); found {
		path = after
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(path, "/"), ".git"))
}
