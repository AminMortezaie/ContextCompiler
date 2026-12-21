package initproj

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
)

// Recorded from codebase-memory-mcp 0.12.1 query_graph(cbmEdgeQuery) on
// testdata/repo1.
const cbmRecordedPage = `{"columns":["type(r)","a.file_path","b.file_path","labels(b)"],"rows":[
["IMPORTS","main.go","pkg/a","[\"Folder\"]"],["IMPORTS","pkg/a/main.go","pkg/b","[\"Folder\"]"],
["IMPORTS","pkg/b/b.go","pkg/a","[\"Folder\"]"],["IMPORTS","pyapp/core.py","lib/util.py","[\"Module\"]"],
["IMPORTS","pyapp/core.py","pyapp/helpers.py","[\"Variable\"]"]],"has_more":false}`

// TestMain keeps tests on the built-in graph unless a test opts in, and lets
// the test binary act as a fake codebase-memory-mcp server (CC_FAKE_CBM).
func TestMain(m *testing.M) {
	if mode := os.Getenv("CC_FAKE_CBM"); mode != "" {
		runFakeCBM(mode)
		return
	}
	os.Setenv("CC_CBM_BIN", "")
	os.Exit(m.Run())
}

// runFakeCBM serves index_repository and query_graph over stdio. Modes:
// "rows" returns cbmRecordedPage, "empty" returns no rows, "fail" logs to
// stderr while index_repository fails, and "queryfail" makes query_graph fail
// so tests can prove the SQLite fast path bypasses it.
func runFakeCBM(mode string) {
	s := mcp.NewServer(&mcp.Implementation{Name: "fake-cbm", Version: "0"}, nil)
	schema := map[string]any{"type": "object"}
	text := func(v string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: v}}}
	}
	s.AddTool(&mcp.Tool{Name: "index_repository", InputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if mode == "fail" {
			go func() {
				for i := 0; ; i++ {
					fmt.Fprintf(os.Stderr, "log line %d\n", i)
					time.Sleep(time.Millisecond)
				}
			}()
			time.Sleep(20 * time.Millisecond)
			res := text("boom")
			res.IsError = true
			return res, nil
		}
		return text(`{"project":"fake"}`), nil
	})
	s.AddTool(&mcp.Tool{Name: "query_graph", InputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if mode == "queryfail" {
			res := text("query_graph should not be called")
			res.IsError = true
			return res, nil
		}
		if mode == "empty" {
			return text(`{"rows":[],"has_more":false}`), nil
		}
		return text(cbmRecordedPage), nil
	})
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// useFakeCBM makes resolveCBMBin pick the test binary as a fake server.
func useFakeCBM(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CC_FAKE_CBM", mode)
	t.Setenv("CC_CBM_BIN", exe)
	unsetenv(t, "CBM_CACHE_DIR")
	return exe
}

func edgeKeys(edges []memory.Edge) map[string]bool {
	m := make(map[string]bool, len(edges))
	for _, e := range edges {
		m[e.FromID+"->"+e.ToID] = true
	}
	return m
}

func TestMapCBMEdges(t *testing.T) {
	_, scan, _, builtin := loadGraphFixture(t)
	var page struct {
		Rows [][]string `json:"rows"`
	}
	if err := json.Unmarshal([]byte(cbmRecordedPage), &page); err != nil {
		t.Fatal(err)
	}
	got := edgeKeys(mapCBMEdges(scan, page.Rows))
	want := edgeKeys(builtin)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("recorded page: got %v, want %v", got, want)
	}

	rows := [][]string{
		{"REFERENCES_FILE", "main.go", "pkg/a", `["Folder"]`}, // loses to IMPORTS below
		{"TESTS", "pyapp/core.py", "pyapp/helpers.py", `["Function"]`},
		{"IMPORTS", "main.go", "pkg/a", `["Folder"]`},
		{"IMPORTS", "pkg/b/b.go", "{}", `["Project"]`}, // repo-root package
		{"TESTS_FILE", "lib/util.py", "pyapp/core.py", `["File"]`},
		{"IMPORTS", "pkg/b/b.go", "pkg/b/b.go", `["File"]`}, // self
		{"IMPORTS", "main.go", "", `["Package"]`},           // null target
		{"IMPORTS", "main.go", "fmt", `["Package"]`},        // external
		{"IMPORTS", "vendor/x.go", "pkg/a", `["Folder"]`},   // unscanned source
		{"CALLS", "main.go", "pkg/b/b.go", `["File"]`},      // unmapped relation
		{"IMPORTS", "main.go"},                              // short row
	}
	edges := mapCBMEdges(scan, rows)
	facts := map[string]string{}
	for _, e := range edges {
		facts[e.FromID+"->"+e.ToID] = e.Fact
	}
	wantFacts := map[string]string{
		"file:main.go->module:pkg/a":                "file:main.go imports module:pkg/a",
		"file:pyapp/core.py->file:pyapp/helpers.py": "file:pyapp/core.py tests file:pyapp/helpers.py",
		"file:pkg/b/b.go->module:.":                 "file:pkg/b/b.go imports module:.",
		"file:lib/util.py->file:pyapp/core.py":      "file:lib/util.py tests file:pyapp/core.py",
	}
	if fmt.Sprint(facts) != fmt.Sprint(wantFacts) {
		t.Fatalf("got %v\nwant %v", facts, wantFacts)
	}
}

func TestRunUsesResolvedCBM(t *testing.T) {
	// Run with zero CBM options is what `cc do` and `cc mcp` use.
	t.Setenv("CC_KEEP_CBM_DB", "")
	useFakeCBM(t, "rows")
	opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true}
	if err := Run(context.Background(), "testdata/repo1", opts); err != nil {
		t.Fatal(err)
	}
	cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cf.GraphBackend != "codebase-memory-mcp" || len(cf.Edges) != 5 {
		t.Fatalf("graph_backend = %q, edges = %d", cf.GraphBackend, len(cf.Edges))
	}
	if _, err := os.Stat(filepath.Join(opts.Out, "cbm")); !os.IsNotExist(err) {
		t.Fatalf("cbm cache dir left behind: %v", err)
	}

	opts.NoCBM = true // -cbm "" beats CC_CBM_BIN
	st, err := run(context.Background(), "testdata/repo1", opts)
	if err != nil || st.graphBackend != "internal" {
		t.Fatalf("NoCBM: backend %q, err %v", st.graphBackend, err)
	}
}

func TestRunFallsBack(t *testing.T) {
	_, _, _, builtin := loadGraphFixture(t)
	for _, tc := range []struct{ name, bin, mode string }{
		{"missing binary", "/nonexistent/codebase-memory-mcp", ""},
		{"zero edges", "", "empty"},
		{"tool error", "", "fail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true, CBMBin: tc.bin}
			if tc.mode != "" {
				opts.CBMBin = useFakeCBM(t, tc.mode)
			}
			st, err := run(context.Background(), "testdata/repo1", opts)
			if err != nil {
				t.Fatal(err)
			}
			if st.graphBackend != "internal" || st.edges != len(builtin) {
				t.Fatalf("backend %q edges %d, want internal %d", st.graphBackend, st.edges, len(builtin))
			}
			cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
			if err != nil || cf.GraphBackend != "internal" {
				t.Fatalf("context graph_backend = %v, %v", cf, err)
			}
			if _, err := os.Stat(filepath.Join(opts.Out, "cbm")); !os.IsNotExist(err) {
				t.Fatalf("empty cbm dir left behind: %v", err)
			}
		})
	}
}

func TestCBMFetchWithCacheReadsFileEdgesFromSQLite(t *testing.T) {
	t.Setenv("CC_KEEP_CBM_DB", "")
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

	bin := useFakeCBM(t, "queryfail")
	res, err := cbmFetchWithCache(context.Background(), bin, dir, cacheDir, scan)
	if err != nil {
		t.Fatalf("cbmFetchWithCache: %v", err)
	}
	if len(res.Symbols) != 3 || len(res.SymbolEdges) != 3 {
		t.Fatalf("symbols=%d symbol edges=%d, want 3 and 3", len(res.Symbols), len(res.SymbolEdges))
	}
	got := edgeKeys(res.Edges)
	for _, want := range []string{"file:app.py->file:util.py", "file:test_app.py->file:app.py"} {
		if !got[want] {
			t.Fatalf("missing SQLite file edge %s in %v", want, got)
		}
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "demo.db")); !os.IsNotExist(err) {
		t.Fatalf("cbm db left after fetch: %v", err)
	}
}

func TestCleanupCBMCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep bool
	}{
		{"default", false},
		{"keep", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.keep {
				t.Setenv("CC_KEEP_CBM_DB", "1")
			} else {
				t.Setenv("CC_KEEP_CBM_DB", "")
			}
			dir := filepath.Join(t.TempDir(), "cbm")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			names := []string{"demo.db", "demo.db-wal", "demo.db-shm"}
			for _, name := range names {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cleanupCBMCache(dir)
			for _, name := range names {
				_, err := os.Stat(filepath.Join(dir, name))
				if tc.keep {
					if err != nil {
						t.Fatalf("%s should be preserved: %v", name, err)
					}
				} else if !os.IsNotExist(err) {
					t.Fatalf("%s should be removed: %v", name, err)
				}
			}
			if !tc.keep {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("empty cache dir should be removed: %v", err)
				}
			}
		})
	}
}

func TestCBMEdgesStderrOneLine(t *testing.T) {
	bin := useFakeCBM(t, "fail")
	_, scan, _, _ := loadGraphFixture(t)
	_, err := cbmEdges(context.Background(), bin, "testdata/repo1", t.TempDir(), scan)
	if err == nil || !strings.Contains(err.Error(), "boom") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("err = %v", err)
	}
	if len(err.Error()) > 700 {
		t.Fatalf("stderr not capped: %d bytes", len(err.Error()))
	}
}

func TestResolveCBMCacheDir(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", "/default"},
		{"/custom/cbm", "/custom/cbm"},
		{".cc/cbm", "/repo/.cc/cbm"},
	} {
		t.Setenv("CBM_CACHE_DIR", tc.env)
		if got := resolveCBMCacheDir("/repo", "/default"); got != tc.want {
			t.Fatalf("CBM_CACHE_DIR=%q: got %q, want %q", tc.env, got, tc.want)
		}
	}
	t.Setenv("CBM_CACHE_DIR", "/old")
	n := 0
	for _, e := range cbmChildEnv("/new") {
		if strings.HasPrefix(e, "CBM_CACHE_DIR=") {
			n++
			if e != "CBM_CACHE_DIR=/new" {
				t.Fatalf("child env %q", e)
			}
		}
	}
	if n != 1 {
		t.Fatalf("CBM_CACHE_DIR entries = %d", n)
	}
}

func TestCBMEdgesRealBinary(t *testing.T) {
	bin, err := exec.LookPath("codebase-memory-mcp")
	if fi, statErr := os.Stat(bin); err != nil || statErr != nil || fi.Size() < 64*1024 {
		t.Skip("codebase-memory-mcp release binary not on PATH")
	}
	isolateCBMLookup(t)
	_, scan, _, builtin := loadGraphFixture(t)
	edges, err := cbmEdges(context.Background(), bin, "testdata/repo1", filepath.Join(t.TempDir(), "cbm"), scan)
	if err != nil {
		t.Fatal(err)
	}
	got := edgeKeys(edges)
	for k := range edgeKeys(builtin) {
		if !got[k] {
			t.Fatalf("missing edge %s in %v", k, got)
		}
	}
	opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true, CBMBin: bin}
	if _, err := run(context.Background(), "testdata/repo1", opts); err != nil {
		t.Fatal(err)
	}
	cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
	if err != nil || cf.GraphBackend != "codebase-memory-mcp" {
		t.Fatalf("graph_backend = %v, %v", cf, err)
	}
	if dbs, _ := filepath.Glob(filepath.Join(opts.Out, "cbm", "*.db")); len(dbs) != 0 {
		t.Fatalf("*.db left under %s/cbm: %v", opts.Out, dbs)
	}
}
