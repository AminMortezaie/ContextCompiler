package initproj

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
)

// Recorded from codebase-memory-mcp 0.12.1 query_graph(cbmEdgeQuery) on
// testdata/repo1, plus rows that must be dropped.
const cbmRecordedPage = `{"columns":["type(r)","a.file_path","b.file_path"],"rows":[
["IMPORTS","main.go","pkg/a"],["IMPORTS","pyapp/core.py","lib/util.py"],
["IMPORTS","pyapp/core.py","pyapp/helpers.py"],["IMPORTS","pkg/a/main.go","pkg/b"],
["IMPORTS","pkg/b/b.go","pkg/a"],["IMPORTS","pkg/b/b.go","pkg/b/b.go"],
["IMPORTS","main.go",null],["IMPORTS","main.go","fmt"],["IMPORTS","vendor/x.go","pkg/a"]],
"has_more":false}`

// TestMain keeps Command tests on the built-in graph so they stay fast and
// do not index temp dirs into the codebase-memory-mcp cache.
func TestMain(m *testing.M) {
	os.Setenv("CC_CBM_BIN", "")
	os.Exit(m.Run())
}

func edgeKeys(edges []memory.Edge) map[string]bool {
	m := make(map[string]bool, len(edges))
	for _, e := range edges {
		m[e.FromID+"->"+e.ToID] = true
	}
	return m
}

func TestMapCBMEdgesMatchesBuiltin(t *testing.T) {
	_, scan, _, builtin := loadGraphFixture(t)
	var page struct {
		Rows [][]string `json:"rows"`
	}
	if err := json.Unmarshal([]byte(cbmRecordedPage), &page); err != nil {
		t.Fatal(err)
	}
	got, want := edgeKeys(mapCBMEdges(scan, page.Rows)), edgeKeys(builtin)
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("missing edge %s in %v", k, got)
		}
	}
}

func cbmHostBinary(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("codebase-memory-mcp")
	if err != nil {
		t.Skip("codebase-memory-mcp not installed")
	}
	fi, err := os.Stat(bin)
	if err != nil || fi.Size() < 64*1024 || !isCBM(bin) {
		t.Skip("codebase-memory-mcp on PATH is not a release binary")
	}
	return bin
}

func TestCBMEdgesRealBinary(t *testing.T) {
	hostBin := cbmHostBinary(t)
	isolateCBMLookup(t)
	bin := hostBin
	_, scan, _, builtin := loadGraphFixture(t)
	cbmOut := filepath.Join(t.TempDir(), "cbm")
	edges, err := cbmEdges(context.Background(), bin, "testdata/repo1", cbmOut, scan)
	if err != nil {
		t.Fatal(err)
	}
	got, want := edgeKeys(edges), edgeKeys(builtin)
	for k := range want {
		if !got[k] {
			t.Fatalf("missing edge %s in %v", k, got)
		}
	}
	opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true, CBMBin: bin}
	if _, err := run(context.Background(), "testdata/repo1", opts); err != nil {
		t.Fatal(err)
	}
	cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cf.GraphBackend != "codebase-memory-mcp" {
		t.Fatalf("graph_backend = %q, want codebase-memory-mcp", cf.GraphBackend)
	}
	dbs, err := filepath.Glob(filepath.Join(opts.Out, "cbm", "*.db"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dbs) == 0 {
		t.Fatalf("no *.db under %s/cbm", opts.Out)
	}
}

func TestCBMCacheDirEnvPreservesUser(t *testing.T) {
	t.Setenv("CBM_CACHE_DIR", "/custom/cbm")
	env, resolved, err := cbmChildEnv("/ignored", "/default")
	if err != nil {
		t.Fatal(err)
	}
	if resolved != "/custom/cbm" {
		t.Fatalf("resolved = %q", resolved)
	}
	for _, e := range env {
		if strings.HasPrefix(e, "CBM_CACHE_DIR=") && e != "CBM_CACHE_DIR=/custom/cbm" {
			t.Fatalf("unexpected %q", e)
		}
	}
}

func TestResolveCBMCacheDirRelative(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "myrepo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CBM_CACHE_DIR", ".cc/cbm")
	got, err := resolveCBMCacheDir(repo, "/default/abs")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(repo, ".cc/cbm")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRunFallsBackWhenCBMMissing(t *testing.T) {
	_, _, _, builtin := loadGraphFixture(t)
	opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true, CBMBin: "/nonexistent/codebase-memory-mcp"}
	st, err := run(context.Background(), "testdata/repo1", opts)
	if err != nil {
		t.Fatal(err)
	}
	if st.edges != len(builtin) {
		t.Fatalf("fallback edges = %d, want %d", st.edges, len(builtin))
	}
	cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cf.GraphBackend != "internal" {
		t.Fatalf("graph_backend = %q, want internal", cf.GraphBackend)
	}
	if st.graphBackend != "internal" {
		t.Fatalf("run stats graph_backend = %q, want internal", st.graphBackend)
	}
}

func TestFindCBMLookupOrder(t *testing.T) {
	t.Chdir(t.TempDir())
	binDir := isolateCBMLookup(t)

	if p := findCBM(); p != "" {
		t.Fatalf("no binary: got %q", p)
	}

	sidecar := filepath.Join("third_party", "codebase-memory-mcp", "codebase-memory-mcp")
	if err := os.MkdirAll(filepath.Dir(sidecar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sidecar, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if p := findCBM(); p != want {
		t.Fatalf("cwd sidecar: got %q, want %q", p, want)
	}

	onPath := filepath.Join(binDir, "codebase-memory-mcp")
	if err := os.WriteFile(onPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p := findCBM(); p != onPath {
		t.Fatalf("PATH should win: got %q, want %q", p, onPath)
	}

	t.Setenv("CC_CBM_BIN", "/explicit/cbm")
	if p := resolveCBMBin(context.Background(), "", false); p != "/explicit/cbm" {
		t.Fatalf("env should win: got %q", p)
	}
	t.Setenv("CC_CBM_BIN", "")
	if p := resolveCBMBin(context.Background(), "", false); p != "" {
		t.Fatalf("empty env should force built-in, got %q", p)
	}
}
