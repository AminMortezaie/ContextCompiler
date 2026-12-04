package initproj

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// FileInfo describes one kept file in the scanned repo.
type FileInfo struct {
	Path   string
	Lang   string
	Tokens int
	Hash   string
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
	".woff", ".woff2", ".ttf", ".min.js", ".min.css",
}

var skipDirs = map[string]bool{
	".git": true, ".cc": true, "vendor": true, "node_modules": true,
}

// Scan walks root, honoring .gitignore files, and returns kept files grouped
// by directory. Binary/junk files and vendor/.git/node_modules are skipped.
func Scan(root string) (*ScanResult, error) {
	root = filepath.Clean(root)
	var rules ignoreList
	var files []FileInfo

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			rel = ""
		} else {
			rel = filepath.ToSlash(rel)
		}
		if d.IsDir() {
			if rel != "" {
				if skipDirs[d.Name()] || rules.ignored(rel, true) {
					return filepath.SkipDir
				}
			}
			if data, e := os.ReadFile(filepath.Join(p, ".gitignore")); e == nil {
				rules.add(rel, data)
			}
			return nil
		}
		if d.Name() == ".git" {
			return nil
		}
		if rules.ignored(rel, false) {
			return nil
		}
		info, ok, e := readFile(p, rel)
		if e != nil {
			return e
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
	default:
		return "other"
	}
}
