package ecloop

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// RepoFile is one compact file summary in the deterministic repo view.
type RepoFile struct {
	Path       string
	Signatures []string
	Score      int
}

// RepoView is the compact deterministic repository view shown to the advisor.
type RepoView struct {
	Files      []RepoFile
	TotalFiles int
	Text       string
	Hash       string
}

var sourceExts = map[string]bool{
	".go": true, ".py": true, ".js": true, ".jsx": true, ".ts": true, ".tsx": true,
	".java": true, ".kt": true, ".kts": true, ".scala": true, ".rs": true,
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true, ".cs": true,
	".rb": true, ".php": true, ".swift": true, ".m": true, ".mm": true,
	".lua": true, ".pl": true, ".r": true, ".sql": true, ".proto": true,
	".graphql": true, ".css": true, ".scss": true, ".html": true, ".vue": true,
	".svelte": true, ".sh": true, ".bash": true,
}

var skippedDirs = map[string]bool{
	".git": true, ".cc": true, "node_modules": true, "vendor": true,
	"third_party": true, "dist": true, "build": true, "target": true,
	".next": true, "coverage": true, ".idea": true, ".vscode": true,
	"__pycache__": true, ".pytest_cache": true, "testdata": true,
}

var testPathSegments = map[string]bool{
	"test": true, "tests": true, "__tests__": true, "testdata": true,
	"fixtures": true, "fixture": true, "examples": true, "example": true,
	"benchmarks": true, "benchmark": true, "mocks": true, "mock": true,
}

var identRE = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

var stopTerms = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "when": true, "should": true, "must": true, "into": true, "have": true,
	"will": true, "not": true, "are": true, "was": true, "were": true, "but": true,
	"use": true, "using": true, "can": true, "may": true, "all": true, "any": true,
	"new": true, "add": true, "fix": true, "issue": true, "bug": true, "error": true,
	"expected": true, "actual": true, "behavior": true, "behaviour": true, "test": true,
	"tests": true, "code": true, "file": true, "files": true, "function": true,
	"method": true, "value": true, "return": true, "returns": true, "change": true,
	"run": true, "running": true, "work": true, "working": true, "need": true,
	"please": true, "currently": true, "instead": true, "only": true, "after": true,
	"before": true, "also": true, "same": true, "other": true, "some": true,
}

// IsSourcePath reports whether a repo-relative path is production source code.
func IsSourcePath(rel string) bool {
	p := strings.TrimPrefix(filepath.ToSlash(rel), "./")
	if p == "" || isTestPath(p) {
		return false
	}
	ext := strings.ToLower(filepath.Ext(p))
	return sourceExts[ext]
}

func isTestPath(rel string) bool {
	s := strings.ToLower(filepath.ToSlash(rel))
	segs := strings.Split(s, "/")
	for _, seg := range segs[:len(segs)-1] {
		if testPathSegments[seg] {
			return true
		}
		if seg == "src" && len(segs) > 1 {
			// handled by later test segment
		}
	}
	base := segs[len(segs)-1]
	if strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".test.js") || strings.HasSuffix(base, ".test.jsx") ||
		strings.HasSuffix(base, ".spec.ts") || strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".spec.js") || strings.HasSuffix(base, ".spec.jsx") ||
		strings.HasSuffix(base, "test.java") || strings.HasSuffix(base, "tests.java") ||
		strings.HasSuffix(base, "test.cs") || strings.HasSuffix(base, "tests.cs") ||
		strings.HasSuffix(base, "_test.py") || strings.HasPrefix(base, "test_") {
		return true
	}
	return false
}

// BuildRepoView walks a repository and returns a ranked, signature-only view.
func BuildRepoView(repo, issue string, maxFiles, maxSigs int) (RepoView, error) {
	if maxFiles <= 0 {
		maxFiles = DefaultMaxRepoFiles
	}
	if maxSigs <= 0 {
		maxSigs = DefaultMaxSignatures
	}
	repoAbs, err := filepath.Abs(repo)
	if err != nil {
		return RepoView{}, err
	}
	terms := issueTerms(issue)
	var files []RepoFile
	total := 0
	err = filepath.WalkDir(repoAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != repoAbs && (skippedDirs[name] || strings.HasPrefix(name, ".") && name != ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(repoAbs, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !IsSourcePath(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		total++
		sigs, _ := fileSignatures(path, rel, maxSigs)
		rf := RepoFile{Path: rel, Signatures: sigs}
		rf.Score = scoreRepoFile(rf, terms)
		files = append(files, rf)
		return nil
	})
	if err != nil {
		return RepoView{}, err
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Score != files[j].Score {
			return files[i].Score > files[j].Score
		}
		return files[i].Path < files[j].Path
	})
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Repository files (showing %d of %d production files; path: signatures):\n", len(files), total)
	for _, f := range files {
		if len(f.Signatures) == 0 {
			fmt.Fprintf(&b, "- %s\n", f.Path)
			continue
		}
		fmt.Fprintf(&b, "- %s: %s\n", f.Path, strings.Join(f.Signatures, "; "))
	}
	text := b.String()
	if len(text) > DefaultMaxRepoViewSize {
		text = text[:DefaultMaxRepoViewSize]
		if nl := strings.LastIndexByte(text, '\n'); nl > 0 {
			text = text[:nl+1]
		}
	}
	sum := sha256.Sum256([]byte(text))
	return RepoView{Files: files, TotalFiles: total, Text: text, Hash: hex.EncodeToString(sum[:])}, nil
}

func issueTerms(issue string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range identRE.FindAllString(issue, -1) {
		for _, part := range splitCamel(m) {
			low := strings.ToLower(part)
			if len(low) < 3 || stopTerms[low] || seen[low] {
				continue
			}
			seen[low] = true
			out = append(out, low)
		}
	}
	sort.Strings(out)
	return out
}

func splitCamel(s string) []string {
	var out []string
	var cur []rune
	for i, r := range []rune(s) {
		if i > 0 && unicode.IsUpper(r) && len(cur) > 0 && !unicode.IsUpper(cur[len(cur)-1]) {
			out = append(out, string(cur))
			cur = nil
		}
		cur = append(cur, r)
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

func scoreRepoFile(f RepoFile, terms []string) int {
	path := strings.ToLower(f.Path)
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	sigs := strings.ToLower(strings.Join(f.Signatures, " "))
	score := 0
	for _, term := range terms {
		if term == base {
			score += 6
		} else if strings.Contains(path, term) {
			score += 2
		}
		if strings.Contains(sigs, term) {
			score += 3
		}
	}
	return score
}

func fileSignatures(abs, rel string, maxSigs int) ([]string, error) {
	if strings.EqualFold(filepath.Ext(rel), ".go") {
		return goSignatures(abs, maxSigs)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	out := make([]string, 0, maxSigs)
	ext := strings.ToLower(filepath.Ext(rel))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
			continue
		}
		if sig := nonGoSignature(ext, line); sig != "" {
			if len(sig) > 160 {
				sig = sig[:160]
			}
			out = append(out, sig)
			if len(out) >= maxSigs {
				break
			}
		}
	}
	return out, nil
}

func nonGoSignature(ext, line string) string {
	switch ext {
	case ".py":
		if strings.HasPrefix(line, "def ") || strings.HasPrefix(line, "async def ") || strings.HasPrefix(line, "class ") {
			return cleanSig(line)
		}
	case ".js", ".jsx", ".ts", ".tsx", ".vue", ".svelte":
		for _, pre := range []string{"export ", "export default ", "async function ", "function ", "class ", "interface ", "type ", "enum ", "const ", "let ", "var "} {
			if strings.HasPrefix(line, pre) {
				if strings.Contains(line, "=>") || strings.Contains(line, "function") || strings.Contains(line, "class") || strings.Contains(line, "interface") || strings.Contains(line, "type ") || strings.Contains(line, "enum") || strings.Contains(line, "(") {
					return cleanSig(line)
				}
			}
		}
	case ".rb":
		if strings.HasPrefix(line, "def ") || strings.HasPrefix(line, "class ") || strings.HasPrefix(line, "module ") {
			return cleanSig(line)
		}
	case ".php":
		if strings.Contains(line, "function ") || strings.Contains(line, "class ") || strings.Contains(line, "interface ") {
			return cleanSig(line)
		}
	default:
		if strings.Contains(line, "class ") || strings.Contains(line, "interface ") || strings.Contains(line, "struct ") || strings.Contains(line, "enum ") || strings.Contains(line, "trait ") || strings.Contains(line, "fn ") || strings.Contains(line, "func ") || strings.Contains(line, "fun ") || strings.Contains(line, "def ") {
			if !strings.HasSuffix(line, ";") || strings.Contains(line, "(") || strings.Contains(line, "{") {
				return cleanSig(line)
			}
		}
	}
	return ""
}

func cleanSig(line string) string {
	s := strings.Join(strings.Fields(line), " ")
	s = strings.TrimSuffix(s, "{")
	s = strings.TrimSpace(s)
	return s
}

func goSignatures(abs string, maxSigs int) ([]string, error) {
	src, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, abs, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, maxSigs)
	add := func(s string) bool {
		s = strings.Join(strings.Fields(s), " ")
		if s == "" {
			return len(out) >= maxSigs
		}
		out = append(out, s)
		return len(out) >= maxSigs
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			var fb bytes.Buffer
			_ = printer.Fprint(&fb, fset, d.Type)
			sig := strings.TrimSpace(fb.String())
			params := strings.TrimPrefix(sig, "func")
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv := renderTypeExpr(fset, d.Recv.List[0].Type)
				sig = "func (" + recv + ") " + d.Name.Name + params
			} else {
				sig = "func " + d.Name.Name + params
			}
			if add(sig) {
				return out, nil
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch ts := spec.(type) {
				case *ast.TypeSpec:
					sig := "type " + ts.Name.Name
					switch ts.Type.(type) {
					case *ast.StructType:
						sig += " struct"
					case *ast.InterfaceType:
						sig += " interface"
					default:
						sig += " " + renderTypeExpr(fset, ts.Type)
					}
					if add(sig) {
						return out, nil
					}
				case *ast.ValueSpec:
					if len(ts.Names) > 0 && (d.Tok == token.CONST || d.Tok == token.VAR) {
						if add(strings.ToLower(d.Tok.String()) + " " + ts.Names[0].Name) {
							return out, nil
						}
					}
				}
			}
		}
	}
	return out, nil
}

func renderTypeExpr(fset *token.FileSet, expr ast.Expr) string {
	var b bytes.Buffer
	_ = printer.Fprint(&b, fset, expr)
	return strings.Join(strings.Fields(b.String()), " ")
}

// IdentInText reports whether ident appears as a whole identifier in text.
func IdentInText(text, ident string) bool {
	if ident == "" {
		return false
	}
	pattern := `(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(ident) + `($|[^A-Za-z0-9_])`
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(text)
}
