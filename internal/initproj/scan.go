package initproj

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

const (
	defaultMaxFileBytes int64 = 512000
	fixtureDataMaxBytes int64 = 64000
)

// ScanOptions controls default noise ignores and the size cap.
type ScanOptions struct {
	// NoDefaultIgnores disables lockfile/dir/minified/oversize/fixture skips.
	NoDefaultIgnores bool
	// MaxFileBytes caps large html/js/json/css/csv/txt/svg files. Zero uses the
	// default (512000); a negative value disables the cap.
	MaxFileBytes int64
}

func (o ScanOptions) maxFileBytes() int64 {
	switch {
	case o.MaxFileBytes == 0:
		return defaultMaxFileBytes
	case o.MaxFileBytes < 0:
		return 0
	default:
		return o.MaxFileBytes
	}
}

// FileInfo describes one kept file in the scanned repo.
type FileInfo struct {
	Path   string `json:"path"`
	Lang   string `json:"lang"`
	Tokens int    `json:"tokens"`
	Hash   string `json:"hash"`
}

// Module groups the kept files below one repo-relative directory.
type Module struct {
	Dir    string
	Files  []FileInfo
	Tokens int
}

// ScanResult is the repo scan output.
type ScanResult struct {
	Root    string
	Files   []FileInfo
	Modules []Module
}

var junkExts = []string{
	".png", ".jpg", ".gif", ".ico", ".pdf", ".zip", ".gz",
	".exe", ".dll", ".so", ".a", ".o", ".pyc", ".class", ".jar",
	".woff", ".woff2", ".ttf",
}

var alwaysSkipDirs = map[string]bool{
	".git": true, ".cc": true, "vendor": true,
}

var defaultNoiseDirs = map[string]bool{
	"_next": true, "node_modules": true, ".next": true,
	"dist": true, "build": true, "__pycache__": true,
	"target": true, "out": true, ".gradle": true, ".mvn": true, ".venv": true,
}

var defaultLockfiles = map[string]bool{
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
	"poetry.lock":       true,
	"cargo.lock":        true,
	"uv.lock":           true,
}

var cappedExts = map[string]bool{
	".html": true, ".htm": true, ".js": true, ".json": true,
	".css": true, ".csv": true, ".txt": true, ".svg": true,
}

var fixtureDataExts = map[string]bool{
	".json": true, ".csv": true, ".html": true, ".txt": true,
}

// Scan walks root with default noise ignores.
func Scan(root string) (*ScanResult, error) {
	return ScanWithOptions(root, ScanOptions{})
}

// ScanWithOptions walks root, honoring .gitignore files, and returns kept files
// grouped by directory. Binary/junk files, .git/.cc/vendor, and (unless
// disabled) lockfiles, build dirs, minified/oversize files, and large fixture
// data are skipped.
func ScanWithOptions(root string, opts ScanOptions) (*ScanResult, error) {
	root = filepath.Clean(root)
	maxBytes := opts.maxFileBytes()
	defaultIgnores := !opts.NoDefaultIgnores

	var rules ignoreList
	var files []FileInfo

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cc init: skip %s: %v\n", p, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "cc init: skip %s: %v\n", p, rerr)
			return nil
		}
		if rel == "." {
			rel = ""
		} else {
			rel = filepath.ToSlash(rel)
		}
		if d.IsDir() {
			if rel != "" {
				if alwaysSkipDirs[d.Name()] ||
					(defaultIgnores && defaultNoiseDirs[d.Name()]) ||
					rules.ignored(rel, true) {
					return filepath.SkipDir
				}
			}
			if data, e := os.ReadFile(filepath.Join(p, ".gitignore")); e == nil {
				rules.add(rel, data)
			}
			return nil
		}
		if d.Name() == ".git" {
			// A .git file (worktree/submodule pointer) is never context.
			return nil
		}
		if rules.ignored(rel, false) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if defaultIgnores {
			name := strings.ToLower(d.Name())
			if defaultLockfiles[name] || isMinified(name) {
				return nil
			}
			if fi, e := d.Info(); e == nil {
				size := fi.Size()
				if maxBytes > 0 && size > maxBytes && cappedExts[extOf(rel)] {
					return nil
				}
				if size > fixtureDataMaxBytes && fixtureDataExts[extOf(rel)] && isFixtureDataPath(rel) {
					return nil
				}
			}
		}
		info, ok, e := readFile(p, rel)
		if e != nil {
			fmt.Fprintf(os.Stderr, "cc init: skip %s: %v\n", p, e)
			return nil
		}
		if ok {
			files = append(files, info)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	byDir := map[string][]FileInfo{}
	for _, f := range files {
		dir := ""
		if i := strings.LastIndex(f.Path, "/"); i >= 0 {
			dir = f.Path[:i]
		}
		byDir[dir] = append(byDir[dir], f)
	}
	modules := make([]Module, 0, len(byDir))
	for dir, mf := range byDir {
		m := Module{Dir: dir, Files: mf}
		for _, f := range mf {
			m.Tokens += f.Tokens
		}
		modules = append(modules, m)
	}
	sort.Slice(modules, func(i, j int) bool { return modules[i].Dir < modules[j].Dir })

	return &ScanResult{Root: root, Files: files, Modules: modules}, nil
}

func readFile(p, rel string) (FileInfo, bool, error) {
	name := strings.ToLower(filepath.Base(p))
	for _, ext := range junkExts {
		if strings.HasSuffix(name, ext) {
			return FileInfo{}, false, nil
		}
	}
	content, err := os.ReadFile(p)
	if err != nil {
		return FileInfo{}, false, err
	}
	n := len(content)
	if n > 512 {
		n = 512
	}
	for _, b := range content[:n] {
		if b == 0 {
			return FileInfo{}, false, nil
		}
	}
	sum := sha256.Sum256(content)
	return FileInfo{
		Path:   rel,
		Lang:   langOf(rel),
		Tokens: tokens.Estimate(string(content)),
		Hash:   hex.EncodeToString(sum[:]),
	}, true, nil
}

func langOf(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "javascript"
	case ".ts", ".tsx":
		return "typescript"
	case ".java":
		return "java"
	case ".html", ".htm":
		return "html"
	default:
		return "other"
	}
}

func extOf(p string) string {
	return strings.ToLower(filepath.Ext(p))
}

func isMinified(name string) bool {
	return strings.HasSuffix(name, ".min.js") || strings.HasSuffix(name, ".min.css")
}

func isFixtureDataPath(rel string) bool {
	low := "/" + strings.ToLower(filepath.ToSlash(rel))
	return strings.Contains(low, "/fixtures/") || strings.Contains(low, "/testdata/")
}
