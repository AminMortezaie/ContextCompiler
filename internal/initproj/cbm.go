package initproj

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
)

// cbmEdgeQuery lists file-to-file import and reference edges from the
// codebase-memory-mcp graph. Targets may be symbols or folders; their
// file_path is mapped back onto scanned files or modules.
const cbmEdgeQuery = "MATCH (a:File)-[r:IMPORTS|REFERENCES_FILE]->(b) RETURN DISTINCT type(r), a.file_path, b.file_path"

func resolveCBMCacheDir(repoRoot, defaultCache string) (string, error) {
	v, ok := os.LookupEnv("CBM_CACHE_DIR")
	if !ok {
		return defaultCache, nil
	}
	if v == "" {
		return "", nil
	}
	if filepath.IsAbs(v) {
		return v, nil
	}
	return filepath.Join(repoRoot, v), nil
}

func cbmChildEnv(repoRoot, defaultCache string) ([]string, string, error) {
	resolved, err := resolveCBMCacheDir(repoRoot, defaultCache)
	if err != nil {
		return nil, "", err
	}
	const prefix = "CBM_CACHE_DIR="
	out := make([]string, 0, len(os.Environ())+1)
	replaced := false
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, prefix) {
			out = append(out, prefix+resolved)
			replaced = true
			continue
		}
		out = append(out, e)
	}
	if !replaced {
		out = append(out, prefix+resolved)
	}
	return out, resolved, nil
}

func cbmWrapErr(stderr *bytes.Buffer, err error) error {
	if err == nil {
		return nil
	}
	if stderr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
	}
	return err
}

// cbmEdges indexes root with the codebase-memory-mcp binary over MCP stdio
// and returns its import graph as cc edges.
func cbmEdges(ctx context.Context, bin, root, cacheDir string, scan *ScanResult) ([]memory.Edge, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	env, resolvedCache, err := cbmChildEnv(abs, cacheDir)
	if err != nil {
		return nil, err
	}
	if resolvedCache != "" {
		if err := os.MkdirAll(resolvedCache, 0o755); err != nil {
			return nil, err
		}
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = env
	cmd.Stderr = &stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "cc", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, cbmWrapErr(&stderr, err)
	}
	defer cs.Close()

	var idx struct {
		Project string `json:"project"`
	}
	if err := cbmCall(ctx, cs, "index_repository", map[string]any{"repo_path": abs}, &idx); err != nil {
		return nil, cbmWrapErr(&stderr, err)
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
			return nil, cbmWrapErr(&stderr, err)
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

// mapCBMEdges maps [rel, fromPath, toPath] rows onto scanned file/module IDs,
// dropping external, unscanned, and self edges.
func mapCBMEdges(scan *ScanResult, rows [][]string) []memory.Edge {
	files := make(map[string]bool, len(scan.Files))
	for _, f := range scan.Files {
		files[f.Path] = true
	}
	mods := make(map[string]bool, len(scan.Modules))
	for _, m := range scan.Modules {
		mods[m.Dir] = true
	}
	seen := make(map[string]memory.Edge)
	for _, r := range rows {
		if len(r) != 3 || !files[r[1]] || r[2] == "" {
			continue
		}
		from, to := "file:"+r[1], ""
		switch {
		case files[r[2]]:
			to = "file:" + r[2]
		case mods[r[2]]:
			to = moduleEntityID(r[2])
		default:
			continue
		}
		if to == from {
			continue
		}
		verb := " imports "
		if r[0] == "REFERENCES_FILE" {
			verb = " references "
		}
		addEdge(seen, from, to, verb)
	}
	return sortedEdges(seen)
}
