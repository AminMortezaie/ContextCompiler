package initproj

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestParseActiveCacheDir(t *testing.T) {
	cases := []struct {
		msg  string
		want string
	}{
		{
			msg:  "CBM could not start because the active account daemon uses a different cache directory (active cache /home/box/.cache/codebase-memory-mcp; requested cache /repo/.cc/cbm).",
			want: "/home/box/.cache/codebase-memory-mcp",
		},
		{
			msg:  "something failed (active cache /tmp/cbm-active)",
			want: "/tmp/cbm-active",
		},
		{
			msg:  "ordinary connection error",
			want: "",
		},
	}
	for _, tc := range cases {
		if got := parseActiveCacheDir(tc.msg); got != tc.want {
			t.Errorf("parseActiveCacheDir(%q) = %q, want %q", tc.msg, got, tc.want)
		}
	}
}

func createTestCBMDB(t *testing.T, dbPath, repoRoot string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	stmts := []string{
		`CREATE TABLE projects (name TEXT PRIMARY KEY, indexed_at TEXT NOT NULL, root_path TEXT NOT NULL)`,
		`CREATE TABLE nodes (id INTEGER PRIMARY KEY, project TEXT, label TEXT, name TEXT, qualified_name TEXT, file_path TEXT, start_line INTEGER, end_line INTEGER, properties TEXT)`,
		`CREATE TABLE edges (id INTEGER PRIMARY KEY, project TEXT, source_id INTEGER, target_id INTEGER, type TEXT, properties TEXT)`,
		`INSERT INTO projects VALUES ('demo', '2026-12-20T00:00:00Z', ?)`,
		`INSERT INTO nodes VALUES (1, 'demo', 'File', 'app.py', 'app.py', 'app.py', 1, 30, '{}')`,
		`INSERT INTO nodes VALUES (2, 'demo', 'File', 'util.py', 'util.py', 'util.py', 1, 20, '{}')`,
		`INSERT INTO nodes VALUES (3, 'demo', 'File', 'test_app.py', 'test_app.py', 'test_app.py', 1, 20, '{}')`,
		`INSERT INTO nodes VALUES (4, 'demo', 'Function', 'handle_request', 'app.handle_request', 'app.py', 10, 25, '{}')`,
		`INSERT INTO nodes VALUES (5, 'demo', 'Function', 'format_date', 'util.format_date', 'util.py', 5, 14, '{}')`,
		`INSERT INTO nodes VALUES (6, 'demo', 'Function', 'test_handle', 'test_app.test_handle', 'test_app.py', 3, 12, '{}')`,
		`INSERT INTO nodes VALUES (7, 'demo', 'Variable', 'ignored_var', 'app.ignored_var', 'app.py', 1, 1, '{}')`,
		`INSERT INTO edges VALUES (1, 'demo', 1, 2, 'IMPORTS', '{}')`,
		`INSERT INTO edges VALUES (2, 'demo', 4, 5, 'CALLS', '{}')`,
		`INSERT INTO edges VALUES (3, 'demo', 6, 4, 'TESTS', '{}')`,
		`INSERT INTO edges VALUES (4, 'demo', 1, 3, 'FILE_CHANGES_WITH', '{}')`,
	}
	for i, q := range stmts {
		if i == 3 {
			if _, err := db.Exec(q, repoRoot); err != nil {
				t.Fatalf("stmt %d: %v", i, err)
			}
			continue
		}
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("stmt %d: %v", i, err)
		}
	}
}

func TestReadCBMSQLiteAndSymbolsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "cbm", "demo.db")
	createTestCBMDB(t, dbPath, dir)

	scan := &ScanResult{
		Root: dir,
		Files: []FileInfo{
			{Path: "app.py", Lang: "python"},
			{Path: "util.py", Lang: "python"},
			{Path: "test_app.py", Lang: "python"},
		},
	}

	found := findCBMDB(context.Background(), filepath.Dir(dbPath), "", dir)
	if found != dbPath {
		t.Fatalf("findCBMDB = %q, want %q", found, dbPath)
	}

	res, err := readCBMSQLite(context.Background(), dbPath, scan, true)
	if err != nil {
		t.Fatalf("readCBMSQLite: %v", err)
	}
	if len(res.Symbols) != 3 {
		t.Fatalf("got %d symbols, want 3: %+v", len(res.Symbols), res.Symbols)
	}
	if len(res.SymbolEdges) != 3 {
		t.Fatalf("got %d symbol edges, want 3: %+v", len(res.SymbolEdges), res.SymbolEdges)
	}
	if len(res.Edges) == 0 {
		t.Fatalf("expected file-level edges, got 0")
	}

	outDir := filepath.Join(dir, ".cc")
	if err := WriteSymbols(outDir, res.Symbols, res.SymbolEdges); err != nil {
		t.Fatalf("WriteSymbols: %v", err)
	}
	loaded, err := ReadSymbols(filepath.Join(outDir, "symbols.json"))
	if err != nil {
		t.Fatalf("ReadSymbols: %v", err)
	}
	if len(loaded.Symbols) != 3 || len(loaded.Edges) != 3 {
		t.Fatalf("round-trip mismatch: symbols=%d edges=%d", len(loaded.Symbols), len(loaded.Edges))
	}
}

func TestCBMDaemonFailureFallsBackToExistingSQLiteDB(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, ".cc", "cbm")
	createTestCBMDB(t, filepath.Join(cacheDir, "demo.db"), dir)

	scan := &ScanResult{
		Root: dir,
		Files: []FileInfo{
			{Path: "app.py", Lang: "python"},
			{Path: "util.py", Lang: "python"},
			{Path: "test_app.py", Lang: "python"},
		},
	}

	// Fake CBM fails on index_repository, simulating an unavailable or
	// cache-conflicted daemon; cbmFetch should fall back to reading the
	// existing local SQLite index read-only.
	bin := useFakeCBM(t, "fail")
	res, err := cbmFetch(context.Background(), bin, dir, cacheDir, scan)
	if err != nil {
		t.Fatalf("cbmFetch fallback failed: %v", err)
	}
	if len(res.Symbols) != 3 || len(res.SymbolEdges) != 3 || len(res.Edges) == 0 {
		t.Fatalf("unexpected fallback result: syms=%d symEdges=%d edges=%d",
			len(res.Symbols), len(res.SymbolEdges), len(res.Edges))
	}
}
