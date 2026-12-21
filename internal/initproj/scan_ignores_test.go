package initproj

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

func writeScanTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func scanPaths(t *testing.T, root string, opts ScanOptions) []string {
	t.Helper()
	res, err := ScanWithOptions(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(res.Files))
	for i, f := range res.Files {
		got[i] = f.Path
	}
	sort.Strings(got)
	return got
}

func hasPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

func TestScanDefaultIgnores(t *testing.T) {
	big := strings.Repeat("a", 512001)
	fixtureBig := strings.Repeat("x", 64001)
	root := writeScanTree(t, map[string]string{
		"main.go":                   "package main\n",
		"config.json":               "{}\n",
		"app.js":                    "console.log(1)\n",
		"package-lock.json":         "{}\n",
		"yarn.lock":                 "x\n",
		"pnpm-lock.yaml":            "x\n",
		"go.sum":                    "x\n",
		"poetry.lock":               "x\n",
		"Cargo.lock":                "x\n",
		"uv.lock":                   "x\n",
		"node_modules/x.js":         "x\n",
		"_next/x.js":                "x\n",
		".next/x.js":                "x\n",
		"dist/x.js":                 "x\n",
		"build/x.txt":               "x\n",
		"target/x.class":            "x\n",
		"target/generated/Foo.java": "class Foo {}\n",
		"out/x.class":               "x\n",
		".gradle/x.bin":             "x\n",
		".mvn/wrapper.txt":          "x\n",
		".venv/lib/x.py":            "x\n",
		"__pycache__/x.py":          "x\n",
		"app.min.js":                "x\n",
		"app.min.css":               "x\n",
		"big.html":                  big,
		"fixtures/data.json":        fixtureBig,
		"fixtures/small.json":       "{}\n",
		"testdata/data.csv":         fixtureBig,
		"fixtures/data.py":          "x\n",
		"testdata/keep.txt":         "small\n",
	})

	got := scanPaths(t, root, ScanOptions{})
	for _, want := range []string{"main.go", "config.json", "app.js", "fixtures/small.json", "fixtures/data.py", "testdata/keep.txt"} {
		if !hasPath(got, want) {
			t.Fatalf("default scan missing %q; got %v", want, got)
		}
	}
	for _, bad := range []string{
		"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "go.sum", "poetry.lock", "Cargo.lock", "uv.lock",
		"node_modules/x.js", "_next/x.js", ".next/x.js", "dist/x.js", "build/x.txt",
		"target/x.class", "target/generated/Foo.java", "out/x.class", ".gradle/x.bin", ".mvn/wrapper.txt", ".venv/lib/x.py",
		"__pycache__/x.py",
		"app.min.js", "app.min.css", "big.html", "fixtures/data.json", "testdata/data.csv",
	} {
		if hasPath(got, bad) {
			t.Fatalf("default scan kept noise %q; got %v", bad, got)
		}
	}
}

func TestScanNoDefaultIgnores(t *testing.T) {
	fixtureBig := strings.Repeat("x", 64001)
	root := writeScanTree(t, map[string]string{
		"main.go":            "package main\n",
		"package-lock.json":  "{}\n",
		"go.sum":             "x\n",
		"node_modules/x.js":  "x\n",
		"dist/x.js":          "x\n",
		"build/x.txt":        "x\n",
		"__pycache__/x.py":   "x\n",
		"app.min.js":         "x\n",
		"app.min.css":        "x\n",
		"fixtures/data.json": fixtureBig,
		"testdata/data.csv":  fixtureBig,
	})

	got := scanPaths(t, root, ScanOptions{NoDefaultIgnores: true})
	for _, want := range []string{
		"main.go", "package-lock.json", "go.sum", "node_modules/x.js", "dist/x.js",
		"build/x.txt", "__pycache__/x.py", "app.min.js", "app.min.css",
		"fixtures/data.json", "testdata/data.csv",
	} {
		if !hasPath(got, want) {
			t.Fatalf("no-default-ignores missing %q; got %v", want, got)
		}
	}
}

func TestScanMaxFileBytes(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"small.js": strings.Repeat("a", 50),
		"big.js":   strings.Repeat("a", 150),
		"big.html": strings.Repeat("a", 150),
	})

	got := scanPaths(t, root, ScanOptions{MaxFileBytes: 100})
	if !hasPath(got, "small.js") || hasPath(got, "big.js") || hasPath(got, "big.html") {
		t.Fatalf("custom cap mismatch: %v", got)
	}

	got = scanPaths(t, root, ScanOptions{MaxFileBytes: -1})
	if !hasPath(got, "big.js") || !hasPath(got, "big.html") {
		t.Fatalf("disabled cap should keep big files: %v", got)
	}
}

func TestScanSkipsDotGitFile(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"main.go": "package main\n",
		".git":    "gitdir: ../real/.git\n",
	})
	for _, opts := range []ScanOptions{{}, {NoDefaultIgnores: true}} {
		got := scanPaths(t, root, opts)
		if hasPath(got, ".git") {
			t.Fatalf("worktree .git file should be skipped (opts=%+v): %v", opts, got)
		}
		if !hasPath(got, "main.go") {
			t.Fatalf("main.go should be kept (opts=%+v): %v", opts, got)
		}
	}
}

func TestScanFixtureDataBoundary(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"fixtures/exact.json": strings.Repeat("x", 64000),
		"fixtures/over.json":  strings.Repeat("x", 64001),
		"testdata/exact.txt":  strings.Repeat("x", 64000),
		"testdata/over.txt":   strings.Repeat("x", 64001),
	})
	got := scanPaths(t, root, ScanOptions{})
	if !hasPath(got, "fixtures/exact.json") || !hasPath(got, "testdata/exact.txt") {
		t.Fatalf("64000-byte fixture data should be kept: %v", got)
	}
	if hasPath(got, "fixtures/over.json") || hasPath(got, "testdata/over.txt") {
		t.Fatalf("64001-byte fixture data should be skipped: %v", got)
	}
}

func TestScanGitTrackedFilesOnly(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"tracked.go":     "package main\n",
		"backup/copy.go": "package backup\n",
		"nested/dup.go":  "package nested\n",
	})
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "tracked.go"},
	} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "nested", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := scanPaths(t, root, ScanOptions{})
	if !slices.Equal(got, []string{"tracked.go"}) {
		t.Fatalf("files = %v, want [tracked.go]", got)
	}
}

func TestScanNonGitSkipsNestedGitDir(t *testing.T) {
	root := writeScanTree(t, map[string]string{
		"main.go":          "package main\n",
		"nested/dup.go":    "package nested\n",
		"nested/.git/HEAD": "ref: refs/heads/main\n",
	})
	got := scanPaths(t, root, ScanOptions{})
	if !slices.Equal(got, []string{"main.go"}) {
		t.Fatalf("files = %v, want [main.go]", got)
	}
}
