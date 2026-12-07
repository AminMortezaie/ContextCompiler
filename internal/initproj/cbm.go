package initproj

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
)

// cbmEdgeQuery lists file-level import, reference, and test edges from the
// codebase-memory-mcp graph. Targets may be symbols, folders, or the Project
// node (a repo-root package); file_path and labels map them back onto scanned
// files or modules. TESTS edges start at test functions; their file_path is
// the test file.
const cbmEdgeQuery = "MATCH (a)-[r:IMPORTS|REFERENCES_FILE|TESTS_FILE|TESTS]->(b) RETURN DISTINCT type(r), a.file_path, b.file_path, labels(b)"

// cbmRelOrder decides which relation names an edge when a file pair has
// several; lower wins.
var cbmRelOrder = map[string]int{"IMPORTS": 0, "REFERENCES_FILE": 1, "TESTS_FILE": 2, "TESTS": 3}

var cbmVerb = map[string]string{"IMPORTS": " imports ", "REFERENCES_FILE": " references ", "TESTS_FILE": " tests ", "TESTS": " tests "}

const cbmDefaultTimeout = 5 * time.Minute

// cbmTimeout bounds one index+query session (env CC_CBM_TIMEOUT, e.g. "10m").
func cbmTimeout() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("CC_CBM_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return cbmDefaultTimeout
}

// resolveCBMCacheDir returns CBM_CACHE_DIR (relative to the repo root) or
// defaultCache when it is unset or empty.
func resolveCBMCacheDir(repoRoot, defaultCache string) string {
	v := os.Getenv("CBM_CACHE_DIR")
	switch {
	case v == "":
		return defaultCache
	case filepath.IsAbs(v):
		return v
	default:
		return filepath.Join(repoRoot, v)
	}
}

func cbmChildEnv(cacheDir string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CBM_CACHE_DIR=") {
			env = append(env, e)
		}
	}
	return append(env, "CBM_CACHE_DIR="+cacheDir)
}

// tailWriter keeps the last 512 bytes written; safe for the exec copy
// goroutine and a concurrent reader.
type tailWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if len(w.buf) > 512 {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-512:]...)
	}
	return len(p), nil
}

// wrap appends the child's recent stderr, collapsed to one line, to err.
func (w *tailWriter) wrap(err error) error {
	w.mu.Lock()
	msg := strings.Join(strings.Fields(string(w.buf)), " ")
	w.mu.Unlock()
	if msg == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, msg)
}

// cbmEdges indexes root with the codebase-memory-mcp binary over MCP stdio
// and returns its graph as cc edges. cacheDir is the default index location.
func cbmEdges(ctx context.Context, bin, root, cacheDir string, scan *ScanResult) ([]memory.Edge, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	cache := resolveCBMCacheDir(abs, cacheDir)
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cbmTimeout())
	defer cancel()

	stderr := &tailWriter{}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = cbmChildEnv(cache)
	cmd.Stderr = stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "cc", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, stderr.wrap(err)
	}
	defer cs.Close()

	var idx struct {
		Project string `json:"project"`
	}
	if err := cbmCall(ctx, cs, "index_repository", map[string]any{"repo_path": abs}, &idx); err != nil {
		return nil, stderr.wrap(err)
	}
	if idx.Project == "" {
		return nil, errors.New("index_repository returned no project")
	}

	// ponytail: 10k rows per page keeps each frame well under the SDK's 16 MiB line cap.
	args := map[string]any{"project": idx.Project, "query": cbmEdgeQuery, "format": "json", "max_rows": 10000}
	var rows [][]string
	for {
		var page struct {
			Rows       [][]string `json:"rows"`
			HasMore    bool       `json:"has_more"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := cbmCall(ctx, cs, "query_graph", args, &page); err != nil {
			return nil, stderr.wrap(err)
		}
		rows = append(rows, page.Rows...)
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		args["cursor"] = page.NextCursor
	}
	return mapCBMEdges(scan, rows), nil
}

func cbmCall(ctx context.Context, cs *mcp.ClientSession, tool string, args map[string]any, out any) error {
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err
	}
	var text string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			text = t.Text
			break
		}
	}
	if res.IsError {
		return errors.New(tool + ": " + text)
	}
	return json.Unmarshal([]byte(text), out)
}

// mapCBMEdges maps [rel, fromPath, toPath, labels] rows onto scanned file and
// module IDs, dropping external, unscanned, and self edges. When a pair has
// several relations the one first in cbmRelOrder names it.
func mapCBMEdges(scan *ScanResult, rows [][]string) []memory.Edge {
	files := make(map[string]bool, len(scan.Files))
	for _, f := range scan.Files {
		files[f.Path] = true
	}
	mods := make(map[string]bool, len(scan.Modules))
	for _, m := range scan.Modules {
		mods[m.Dir] = true
	}
	rows = append([][]string(nil), rows...)
	rank := func(r []string) int {
		if len(r) == 0 {
			return len(cbmRelOrder)
		}
		return cbmRelOrder[r[0]]
	}
	sort.SliceStable(rows, func(i, j int) bool { return rank(rows[i]) < rank(rows[j]) })
	seen := make(map[string]memory.Edge)
	for _, r := range rows {
		verb, ok := "", false
		if len(r) == 4 {
			verb, ok = cbmVerb[r[0]]
		}
		if !ok || !files[r[1]] {
			continue
		}
		from, to := "file:"+r[1], ""
		switch {
		case strings.Contains(r[3], `"Project"`): // import of the repo-root package
			if mods[""] {
				to = moduleEntityID("")
			}
		case files[r[2]]:
			to = "file:" + r[2]
		case r[2] != "" && mods[r[2]]:
			to = moduleEntityID(r[2])
		}
		if to == "" || to == from {
			continue
		}
		addEdge(seen, from, to, verb)
	}
	return sortedEdges(seen)
}
