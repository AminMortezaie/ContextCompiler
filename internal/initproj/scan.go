package initproj

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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
	Path         string   `json:"path"`
	Lang         string   `json:"lang"`
	Tokens       int      `json:"tokens"`
	Hash         string   `json:"hash"`
	ErrorStrings []string `json:"error_strings,omitempty"`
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
	sc := &scanContext{
		root:           root,
		maxBytes:       opts.maxFileBytes(),
		defaultIgnores: !opts.NoDefaultIgnores,
		loadedRules:    map[string]bool{},
	}

	var files []FileInfo
	if tracked, ok := gitTrackedFiles(root); ok {
		for _, rel := range tracked {
			dir := ""
			if i := strings.LastIndex(rel, "/"); i >= 0 {
				dir = rel[:i]
			}
			sc.loadRules(dir)
			if sc.skipPathDirs(rel) {
				continue
			}
			if info, keep := sc.consider(filepath.Join(root, filepath.FromSlash(rel)), rel); keep {
				files = append(files, info)
			}
		}
	} else {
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
				if sc.skipDir(rel, d.Name()) {
					return filepath.SkipDir
				}
				if rel != "" {
					if _, e := os.Lstat(filepath.Join(p, ".git")); e == nil {
						return filepath.SkipDir
					}
				}
				if data, e := os.ReadFile(filepath.Join(p, ".gitignore")); e == nil {
					sc.rules.add(rel, data)
				}
				return nil
			}
			if info, keep := sc.consider(p, rel); keep {
				files = append(files, info)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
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

type scanContext struct {
	root           string
	maxBytes       int64
	defaultIgnores bool
	rules          ignoreList
	loadedRules    map[string]bool
}

func (s *scanContext) skipDir(rel, name string) bool {
	if rel == "" {
		return false
	}
	return alwaysSkipDirs[name] ||
		(s.defaultIgnores && defaultNoiseDirs[name]) ||
		s.rules.ignored(rel, true)
}

func (s *scanContext) skipPathDirs(rel string) bool {
	parts := strings.Split(rel, "/")
	prefix := ""
	for i := 0; i < len(parts)-1; i++ {
		if prefix == "" {
			prefix = parts[i]
		} else {
			prefix += "/" + parts[i]
		}
		if s.skipDir(prefix, parts[i]) {
			return true
		}
	}
	return false
}

func (s *scanContext) loadRules(dir string) {
	s.loadRuleDir("")
	if dir == "" {
		return
	}
	path := ""
	for _, part := range strings.Split(dir, "/") {
		if path == "" {
			path = part
		} else {
			path += "/" + part
		}
		s.loadRuleDir(path)
	}
}

func (s *scanContext) loadRuleDir(rel string) {
	if s.loadedRules[rel] {
		return
	}
	s.loadedRules[rel] = true
	p := s.root
	if rel != "" {
		p = filepath.Join(s.root, filepath.FromSlash(rel))
	}
	if data, err := os.ReadFile(filepath.Join(p, ".gitignore")); err == nil {
		s.rules.add(rel, data)
	}
}

func (s *scanContext) consider(p, rel string) (FileInfo, bool) {
	fi, err := os.Lstat(p)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "cc init: skip %s: %v\n", p, err)
		}
		return FileInfo{}, false
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return FileInfo{}, false
	}
	if strings.EqualFold(filepath.Base(p), ".git") {
		// A .git file (worktree/submodule pointer) is never context.
		return FileInfo{}, false
	}
	if s.rules.ignored(rel, false) {
		return FileInfo{}, false
	}
	if s.defaultIgnores {
		name := strings.ToLower(filepath.Base(p))
		if defaultLockfiles[name] || isMinified(name) {
			return FileInfo{}, false
		}
		size := fi.Size()
		if s.maxBytes > 0 && size > s.maxBytes && cappedExts[extOf(rel)] {
			return FileInfo{}, false
		}
		if size > fixtureDataMaxBytes && fixtureDataExts[extOf(rel)] && isFixtureDataPath(rel) {
			return FileInfo{}, false
		}
	}
	info, ok, err := readFile(p, rel)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cc init: skip %s: %v\n", p, err)
		return FileInfo{}, false
	}
	return info, ok
}

// gitTrackedFiles returns tracked paths relative to root when root is inside a
// git work tree and git ls-files succeeds with at least one tracked file.
func gitTrackedFiles(root string) ([]string, bool) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		return nil, false
	}
	var files []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			files = append(files, filepath.ToSlash(p))
		}
	}
	if len(files) == 0 {
		return nil, false
	}
	return files, true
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
	src := string(content)
	return FileInfo{
		Path:         rel,
		Lang:         langOf(rel),
		Tokens:       tokens.Estimate(src),
		Hash:         hex.EncodeToString(sum[:]),
		ErrorStrings: extractErrorStrings(src),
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
