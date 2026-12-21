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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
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

var cbmRichRel = map[string]string{
	"CALLS":             RelCalls,
	"TESTS":             RelTests,
	"FILE_CHANGES_WITH": RelCoChange,
}

// cbmResult holds the file edges, code symbols, and symbol edges read from CBM.
type cbmResult struct {
	Edges       []memory.Edge
	Symbols     []state.Symbol
	SymbolEdges []state.SymbolEdge
}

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

// cleanupCBMCache removes CBM's SQLite index files (and WAL/SHM sidecars) once
// their data has been extracted into .cc JSON, unless CC_KEEP_CBM_DB=1.
func cleanupCBMCache(cacheDir string) {
	if os.Getenv("CC_KEEP_CBM_DB") == "1" {
		return
	}
	for _, pattern := range []string{"*.db", "*.db-wal", "*.db-shm"} {
		matches, _ := filepath.Glob(filepath.Join(cacheDir, pattern))
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
	_ = os.Remove(cacheDir) // only removes it if empty
}

// parseActiveCacheDir extracts the active daemon cache path from CBM's
// account-daemon cache mismatch error:
// "active account daemon uses a different cache directory (active cache <DIR>; requested cache ...)"
func parseActiveCacheDir(msg string) string {
	const prefix = "active cache "
	i := strings.Index(msg, prefix)
	if i < 0 {
		return ""
	}
	rest := msg[i+len(prefix):]
	end := strings.IndexAny(rest, ";)\n")
	if end < 0 {
		end = len(rest)
	}
	return strings.TrimSpace(rest[:end])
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
	res, err := cbmFetch(ctx, bin, root, cacheDir, scan)
	if err != nil {
		return nil, err
	}
	return res.Edges, nil
}

// cbmFetch indexes root with codebase-memory-mcp and reads file edges,
// code symbols, and symbol/co-change edges. If an active account daemon uses
// a different cache directory, it retries once against that active cache dir;
// if MCP still fails, it tries reading an existing local CBM SQLite DB read-only.
func cbmFetch(ctx context.Context, bin, root, cacheDir string, scan *ScanResult) (cbmResult, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return cbmResult{}, err
	}
	cache := resolveCBMCacheDir(abs, cacheDir)
	res, err := cbmFetchWithCache(ctx, bin, abs, cache, scan)
	if err == nil {
		return res, nil
	}
	active := parseActiveCacheDir(err.Error())
	if active != "" && filepath.Clean(active) != filepath.Clean(cache) {
		retryRes, retryErr := cbmFetchWithCache(ctx, bin, abs, active, scan)
		if retryErr == nil {
			cleanupCBMCache(cache)
			os.Remove(cache) // only removes it if empty
			return retryRes, nil
		}
		err = retryErr
	}
	// Last-resort read-only fallback: if a CBM SQLite DB for this repo already
	// exists in cache or active cache, read it directly without needing the daemon.
	for _, dir := range []string{cache, active} {
		if dir == "" {
			continue
		}
		if dbPath := findCBMDB(ctx, dir, "", abs); dbPath != "" {
			if dbRes, dbErr := readCBMSQLite(ctx, dbPath, scan, true); dbErr == nil && len(dbRes.Edges) > 0 {
				cleanupCBMCache(cache)
				if dir != cache {
					cleanupCBMCache(dir)
				}
				return dbRes, nil
			}
		}
	}
	return cbmResult{}, err
}

func cbmFetchWithCache(ctx context.Context, bin, abs, cache string, scan *ScanResult) (res cbmResult, err error) {
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return cbmResult{}, err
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
		return cbmResult{}, stderr.wrap(err)
	}
	defer func() {
		if err == nil {
			cleanupCBMCache(cache)
		}
	}()
	defer cs.Close()

	var idx struct {
		Project string `json:"project"`
	}
	if err := cbmCall(ctx, cs, "index_repository", map[string]any{"repo_path": abs}, &idx); err != nil {
		return cbmResult{}, stderr.wrap(err)
	}
	if idx.Project == "" {
		return cbmResult{}, errors.New("index_repository returned no project")
	}

	// Read file edges, symbols, and rich edges directly from CBM's SQLite
	// index in read-only mode when available (~100ms vs minutes of Cypher
	// pagination).
	dbPath := findCBMDB(ctx, cache, idx.Project, abs)
	if dbPath != "" {
		if dbRes, serr := readCBMSQLite(ctx, dbPath, scan, true); serr == nil {
			return dbRes, nil
		}
	}

	edgeRows, err := cbmQueryAll(ctx, cs, idx.Project, cbmEdgeQuery)
	if err != nil {
		return cbmResult{}, stderr.wrap(err)
	}
	res = cbmResult{Edges: mapCBMEdges(scan, edgeRows)}

	// Fallback: read symbols and CALLS/TESTS/FILE_CHANGES_WITH edges from SQLite
	// if the direct read above failed before producing them.
	if dbPath != "" {
		if dbRes, serr := readCBMSQLite(ctx, dbPath, scan, false); serr == nil {
			res.Symbols = dbRes.Symbols
			res.SymbolEdges = dbRes.SymbolEdges
			// Keep file-level context.json edges clean for 1-hop BFS; rich CALLS/TESTS/co-change
			// edges live in SymbolEdges (.cc/symbols.json) for PageRank (PR B) and cc spec (PR C).
		}
	}
	return res, nil
}

// cbmQueryAll runs a paginated query_graph call against CBM.
// ponytail: 10k rows per page keeps each frame well under the SDK's 16 MiB line cap.
func cbmQueryAll(ctx context.Context, cs *mcp.ClientSession, project, query string) ([][]string, error) {
	args := map[string]any{"project": project, "query": query, "format": "json", "max_rows": 10000}
	var rows [][]string
	for {
		var page struct {
			Rows       [][]string `json:"rows"`
			HasMore    bool       `json:"has_more"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := cbmCall(ctx, cs, "query_graph", args, &page); err != nil {
			return nil, err
		}
		rows = append(rows, page.Rows...)
		if !page.HasMore || page.NextCursor == "" {
			break
		}
		args["cursor"] = page.NextCursor
	}
	return rows, nil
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

// mapCBMSymbols maps [labels, name, file_path, start_line, end_line] rows onto
// scanned files, dropping invalid ranges and duplicates.
func mapCBMSymbols(scan *ScanResult, rows [][]string) []state.Symbol {
	files := make(map[string]bool, len(scan.Files))
	for _, f := range scan.Files {
		files[f.Path] = true
	}
	type key struct {
		file, name, kind string
		start, end       int
	}
	seen := make(map[key]bool, len(rows))
	out := make([]state.Symbol, 0, len(rows))
	for _, r := range rows {
		if len(r) != 5 {
			continue
		}
		kind := parseCBMLabel(r[0])
		name := strings.TrimSpace(r[1])
		file := strings.TrimSpace(r[2])
		if kind == "" || name == "" || !files[file] {
			continue
		}
		start, err1 := strconv.Atoi(strings.TrimSpace(r[3]))
		end, err2 := strconv.Atoi(strings.TrimSpace(r[4]))
		if err1 != nil || err2 != nil || start <= 0 || end < start {
			continue
		}
		k := key{file: file, name: name, kind: kind, start: start, end: end}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, state.Symbol{
			Name:      name,
			Kind:      kind,
			File:      file,
			StartLine: start,
			EndLine:   end,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		if out[i].EndLine != out[j].EndLine {
			return out[i].EndLine < out[j].EndLine
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func parseCBMLabel(raw string) string {
	var labels []string
	if err := json.Unmarshal([]byte(raw), &labels); err == nil && len(labels) > 0 {
		return labels[0]
	}
	return strings.Trim(strings.TrimSpace(raw), `[]" `)
}

// mapCBMRichEdges maps [type, fromFile, fromName, toFile, toName] rows from
// CALLS|TESTS|FILE_CHANGES_WITH into sorted symbol-level edges.
func mapCBMRichEdges(scan *ScanResult, rows [][]string) []state.SymbolEdge {
	files := make(map[string]bool, len(scan.Files))
	for _, f := range scan.Files {
		files[f.Path] = true
	}
	seenSym := make(map[state.SymbolEdge]bool, len(rows))
	symOut := make([]state.SymbolEdge, 0, len(rows))

	for _, r := range rows {
		if len(r) != 5 {
			continue
		}
		rel, ok := cbmRichRel[r[0]]
		if !ok {
			continue
		}
		fromFile, fromName := strings.TrimSpace(r[1]), strings.TrimSpace(r[2])
		toFile, toName := strings.TrimSpace(r[3]), strings.TrimSpace(r[4])
		if !files[fromFile] || !files[toFile] {
			continue
		}
		se := state.SymbolEdge{
			Rel:      rel,
			FromFile: fromFile,
			FromName: fromName,
			ToFile:   toFile,
			ToName:   toName,
		}
		if !seenSym[se] {
			seenSym[se] = true
			symOut = append(symOut, se)
		}
	}
	sort.Slice(symOut, func(i, j int) bool {
		if symOut[i].Rel != symOut[j].Rel {
			return symOut[i].Rel < symOut[j].Rel
		}
		if symOut[i].FromFile != symOut[j].FromFile {
			return symOut[i].FromFile < symOut[j].FromFile
		}
		if symOut[i].FromName != symOut[j].FromName {
			return symOut[i].FromName < symOut[j].FromName
		}
		if symOut[i].ToFile != symOut[j].ToFile {
			return symOut[i].ToFile < symOut[j].ToFile
		}
		return symOut[i].ToName < symOut[j].ToName
	})
	return symOut
}
