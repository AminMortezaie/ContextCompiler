package initproj

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const (
	cbmSQLFileEdges = `
SELECT DISTINCT e.type, a.file_path, b.file_path, b.label
FROM edges e
JOIN nodes a ON e.source_id = a.id
JOIN nodes b ON e.target_id = b.id
WHERE e.type IN ('IMPORTS', 'REFERENCES_FILE', 'TESTS_FILE', 'TESTS')
`
	cbmSQLSymbols = `
SELECT label, name, file_path, start_line, end_line
FROM nodes
WHERE label IN ('Function', 'Method', 'Class', 'Struct', 'Interface', 'Type')
  AND start_line > 0
`
	cbmSQLRichEdges = `
SELECT DISTINCT e.type, a.file_path, a.name, b.file_path, b.name
FROM edges e
JOIN nodes a ON e.source_id = a.id
JOIN nodes b ON e.target_id = b.id
WHERE e.type IN ('CALLS', 'TESTS', 'FILE_CHANGES_WITH')
`
)

// cbmSQLiteDSN builds a read-only SQLite file URI for dbPath.
func cbmSQLiteDSN(dbPath string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_pragma", "busy_timeout(2000)")
	u.RawQuery = q.Encode()
	return u.String()
}

// findCBMDB locates the CBM SQLite database for absRoot inside cacheDir.
// If project is known (from index_repository), <cacheDir>/<project>.db is tried
// first; otherwise non-internal *.db files in cacheDir are checked for a
// matching projects.root_path row.
func findCBMDB(ctx context.Context, cacheDir, project, absRoot string) string {
	if project != "" {
		p := filepath.Join(cacheDir, project+".db")
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return ""
	}
	want := filepath.Clean(absRoot)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".db") || name == "_config.db" || name == "activity.db" {
			continue
		}
		p := filepath.Join(cacheDir, name)
		if cbmDBMatchesRoot(ctx, p, want) {
			return p
		}
	}
	return ""
}

func cbmDBMatchesRoot(ctx context.Context, dbPath, absRoot string) bool {
	db, err := sql.Open("sqlite", cbmSQLiteDSN(dbPath))
	if err != nil {
		return false
	}
	defer db.Close()
	var root string
	err = db.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE root_path = ? LIMIT 1", absRoot).Scan(&root)
	return err == nil && filepath.Clean(root) == absRoot
}

// readCBMSQLite reads symbols, rich edges, and (when includeFileEdges is true)
// file-level IMPORTS/REFERENCES_FILE/TESTS edges directly from CBM's SQLite DB
// in read-only mode.
func readCBMSQLite(ctx context.Context, dbPath string, scan *ScanResult, includeFileEdges bool) (cbmResult, error) {
	if dbPath == "" {
		return cbmResult{}, errors.New("empty cbm db path")
	}
	db, err := sql.Open("sqlite", cbmSQLiteDSN(dbPath))
	if err != nil {
		return cbmResult{}, err
	}
	defer db.Close()

	var res cbmResult
	if includeFileEdges {
		rows, err := queryStringRows(ctx, db, cbmSQLFileEdges, 4)
		if err != nil {
			return cbmResult{}, fmt.Errorf("sqlite file edges: %w", err)
		}
		for i := range rows {
			// Match mapCBMEdges's labels(b) format (e.g. "["Project"]").
			rows[i][3] = `["` + rows[i][3] + `"]`
		}
		res.Edges = mapCBMEdges(scan, rows)
	}

	symRows, err := queryStringRows(ctx, db, cbmSQLSymbols, 5)
	if err != nil {
		return res, fmt.Errorf("sqlite symbols: %w", err)
	}
	res.Symbols = mapCBMSymbols(scan, symRows)

	richRows, err := queryStringRows(ctx, db, cbmSQLRichEdges, 5)
	if err != nil {
		return res, fmt.Errorf("sqlite rich edges: %w", err)
	}
	res.SymbolEdges = mapCBMRichEdges(scan, richRows)
	return res, nil
}

func queryStringRows(ctx context.Context, db *sql.DB, query string, cols int) ([][]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out [][]string
	raw := make([]sql.NullString, cols)
	ptrs := make([]any, cols)
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		rec := make([]string, cols)
		for i := range raw {
			rec[i] = raw[i].String
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}
