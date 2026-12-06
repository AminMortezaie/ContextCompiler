package initproj

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func TestScanRepo1(t *testing.T) {
	root := filepath.Join("testdata", "repo1")
	res, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if res.Root != filepath.Clean(root) {
		t.Fatalf("Root = %q, want %q", res.Root, filepath.Clean(root))
	}

	wantFiles := []string{
		".gitignore",
		"go.mod",
		"keep.log",
		"lib/util.py",
		"main.go",
		"pkg/.gitignore",
		"pkg/a/a.go",
		"pkg/a/main.go",
		"pkg/b/b.go",
		"pkg/rootonly.txt",
		"pyapp/__init__.py",
		"pyapp/core.py",
		"pyapp/helpers.py",
		"pyapp/scratch.tmp",
	}
	gotFiles := make([]string, len(res.Files))
	for i, f := range res.Files {
		gotFiles[i] = f.Path
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("files = %v, want %v", gotFiles, wantFiles)
	}

	wantLang := map[string]string{
		"lib/util.py":       "python",
		"main.go":           "go",
		"pkg/a/a.go":        "go",
		"pkg/a/main.go":     "go",
		"pkg/b/b.go":        "go",
		"pyapp/__init__.py": "python",
		"pyapp/core.py":     "python",
		"pyapp/helpers.py":  "python",
	}
	hexRe := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, f := range res.Files {
		if !hexRe.MatchString(f.Hash) {
			t.Fatalf("%s hash %q is not 64 hex chars", f.Path, f.Hash)
		}
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if f.Tokens != tokens.Estimate(string(content)) {
			t.Fatalf("%s tokens = %d, want %d", f.Path, f.Tokens, tokens.Estimate(string(content)))
		}
		sum := sha256.Sum256(content)
		if f.Hash != hex.EncodeToString(sum[:]) {
			t.Fatalf("%s hash does not match content", f.Path)
		}
		want := "other"
		if l, ok := wantLang[f.Path]; ok {
			want = l
		}
		if f.Lang != want {
			t.Fatalf("%s lang = %q, want %q", f.Path, f.Lang, want)
		}
	}

	for _, bad := range []string{
		"build/out.txt",
		"debug.log",
		"rootonly.txt",
		"pkg/a/scratch.tmp",
		"pkg/generated/skip.go",
		"logo.png",
		"app.min.js",
		"raw.dat",
		"vendor/dep/dep.go",
		"node_modules/x.js",
	} {
		if slices.Contains(gotFiles, bad) {
			t.Fatalf("skipped file %q was scanned", bad)
		}
	}
	if !slices.Contains(gotFiles, "keep.log") {
		t.Fatal("negated keep.log should be scanned")
	}
	if !slices.Contains(gotFiles, "pyapp/scratch.tmp") {
		t.Fatal("pkg/.gitignore *.tmp must not leak into pyapp")
	}

	wantDirs := []string{"", "lib", "pkg", "pkg/a", "pkg/b", "pyapp"}
	gotDirs := make([]string, len(res.Modules))
	for i, m := range res.Modules {
		gotDirs[i] = m.Dir
	}
	if !slices.Equal(gotDirs, wantDirs) {
		t.Fatalf("module dirs = %v, want %v", gotDirs, wantDirs)
	}
	for _, m := range res.Modules {
		var sum int
		for j, f := range m.Files {
			if j > 0 && m.Files[j-1].Path >= f.Path {
				t.Fatalf("module %q files not sorted: %v", m.Dir, m.Files)
			}
			sum += f.Tokens
		}
		if m.Tokens != sum {
			t.Fatalf("module %q tokens = %d, want %d", m.Dir, m.Tokens, sum)
		}
	}
}

func TestScanSkipsSymlinksAndSpecialFiles(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main\n")
	write("keep.txt", "kept\n")
	write("realdir/inner.go", "package inner\n")

	if err := os.Symlink(filepath.Join(root, "realdir"), filepath.Join(root, "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}

	unreadable := os.Geteuid() != 0
	if unreadable {
		write("secret.txt", "secret\n")
		if err := os.Chmod(filepath.Join(root, "secret.txt"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "secret.txt"), 0o644) })
	}

	res, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(res.Files))
	for i, f := range res.Files {
		got[i] = f.Path
	}
	want := []string{"keep.txt", "main.go", "realdir/inner.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	bad := []string{"linked", "linked/inner.go", "pipe"}
	if unreadable {
		bad = append(bad, "secret.txt")
	}
	for _, p := range bad {
		if slices.Contains(got, p) {
			t.Fatalf("skipped entry %q was scanned: %v", p, got)
		}
	}
}

func TestScanSkipsDotGit(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main\n")
	write("keep.txt", "kept\n")
	write(".git/config", "secret\n")

	res, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(res.Files))
	for i, f := range res.Files {
		got[i] = f.Path
	}
	if want := []string{"keep.txt", "main.go"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
}
