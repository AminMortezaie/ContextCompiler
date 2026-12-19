package initproj

import (
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Parser extracts raw import paths from one source file.
type Parser interface {
	ParseImports(path string, src []byte) ([]string, error)
}

// GoParser extracts import paths using the standard library parser.
type GoParser struct{}

func (GoParser) ParseImports(filename string, src []byte) ([]string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), filename, src, parser.ImportsOnly)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(f.Imports))
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// PythonParser extracts imports from single-line import statements.
type PythonParser struct{}

func (PythonParser) ParseImports(_ string, src []byte) ([]string, error) {
	var out []string
	for _, line := range strings.Split(string(src), "\n") {
		out = append(out, parsePythonLine(line)...)
	}
	return out, nil
}

func parsePythonLine(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}
	if i := strings.Index(line, "#"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	switch {
	case strings.HasPrefix(line, "import "):
		rest := strings.TrimSpace(strings.TrimPrefix(line, "import "))
		var out []string
		for _, part := range strings.Split(rest, ",") {
			p := strings.TrimSpace(part)
			if i := strings.Index(p, " as "); i >= 0 {
				p = strings.TrimSpace(p[:i])
			}
			if p != "" {
				out = append(out, p)
			}
		}
		return out
	case strings.HasPrefix(line, "from "):
		rest := strings.TrimSpace(strings.TrimPrefix(line, "from "))
		fields := strings.Fields(rest)
		if len(fields) == 0 || fields[0] == "" {
			return nil
		}
		return []string{fields[0]}
	}
	return nil
}

// JavaScriptParser extracts ES import / dynamic import / CommonJS require
// specifiers. It is regex-based so it also handles .jsx/.ts/.tsx files.
type JavaScriptParser struct{}

var jsSpecRe = regexp.MustCompile(`(?m)(?:(?:import|export)\s+(?:[^'"();]*?\s+from\s+)?|require\s*\(\s*|import\s*\(\s*)["']([^"']+)["']`)

func (JavaScriptParser) ParseImports(_ string, src []byte) ([]string, error) {
	matches := jsSpecRe.FindAllStringSubmatch(string(src), -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) > 1 && m[1] != "" {
			out = append(out, m[1])
		}
	}
	return out, nil
}

// HTMLParser extracts relative <script src> and <link href> asset references.
type HTMLParser struct{}

var (
	htmlScriptRe = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc\s*=\s*["']([^"']+)["']`)
	htmlLinkRe   = regexp.MustCompile(`(?i)<link\b[^>]*\bhref\s*=\s*["']([^"']+)["']`)
)

func (HTMLParser) ParseImports(_ string, src []byte) ([]string, error) {
	s := string(src)
	var out []string
	for _, re := range []*regexp.Regexp{htmlScriptRe, htmlLinkRe} {
		for _, m := range re.FindAllStringSubmatch(s, -1) {
			if len(m) > 1 && m[1] != "" {
				out = append(out, m[1])
			}
		}
	}
	return out, nil
}

// ParserFor returns the parser for a scanned language.
func ParserFor(lang string) (Parser, bool) {
	switch lang {
	case "go":
		return GoParser{}, true
	case "python":
		return PythonParser{}, true
	case "javascript", "typescript":
		return JavaScriptParser{}, true
	case "html":
		return HTMLParser{}, true
	}
	return nil, false
}

// ParseAll parses imports for every supported file in scan.
func ParseAll(root string, scan *ScanResult) (map[string][]string, error) {
	return parseImports(root, scan, nil)
}

// ParseAssetImports parses HTML/JS/TS asset and ES-module references so they
// can augment external graph backends (like cbm) that miss static ?v= chains.
func ParseAssetImports(root string, scan *ScanResult) (map[string][]string, error) {
	return parseImports(root, scan, func(lang string) bool {
		return lang == "html" || lang == "javascript" || lang == "typescript"
	})
}

func parseImports(root string, scan *ScanResult, allow func(string) bool) (map[string][]string, error) {
	out := make(map[string][]string)
	for _, f := range scan.Files {
		if allow != nil && !allow(f.Lang) {
			continue
		}
		p, ok := ParserFor(f.Lang)
		if !ok {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path)))
		if err != nil {
			return nil, err
		}
		raws, err := p.ParseImports(f.Path, src)
		if err != nil {
			return nil, err
		}
		if len(raws) > 0 {
			out[f.Path] = raws
		}
	}
	return out, nil
}

type resolver struct {
	goModule string
	files    map[string]bool
	modules  map[string]bool
}

func newResolver(root string, scan *ScanResult) *resolver {
	r := &resolver{
		goModule: readGoModule(root),
		files:    make(map[string]bool, len(scan.Files)),
		modules:  make(map[string]bool, len(scan.Modules)),
	}
	for _, f := range scan.Files {
		r.files[f.Path] = true
	}
	for _, m := range scan.Modules {
		r.modules[m.Dir] = true
	}
	return r
}

func readGoModule(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`")
		}
	}
	return ""
}

func (r *resolver) resolve(importer, raw string) (string, bool) {
	switch langOf(importer) {
	case "go":
		return r.resolveGo(raw)
	case "python":
		return r.resolvePython(importer, raw)
	case "javascript", "typescript":
		return r.resolveJS(importer, raw)
	case "html":
		return r.resolveHTML(importer, raw)
	}
	return "", false
}

func (r *resolver) resolveGo(raw string) (string, bool) {
	mod := r.goModule
	if mod == "" || raw == "" {
		return "", false
	}
	if raw == mod {
		return r.moduleTarget("")
	}
	if strings.HasPrefix(raw, mod+"/") {
		return r.moduleTarget(strings.TrimPrefix(raw, mod+"/"))
	}
	return "", false
}

func (r *resolver) moduleTarget(dir string) (string, bool) {
	dir = path.Clean(strings.Trim(dir, "/"))
	if dir == "." || dir == "/" {
		dir = ""
	}
	if !r.modules[dir] {
		return "", false
	}
	if dir == "" {
		return "module:.", true
	}
	return "module:" + dir, true
}

func (r *resolver) resolvePython(importer, raw string) (string, bool) {
	dots := 0
	for dots < len(raw) && raw[dots] == '.' {
		dots++
	}
	rest := raw[dots:]

	base := ""
	if dots > 0 {
		base = path.Dir(importer)
		for i := 1; i < dots; i++ {
			if base == "." || base == "" {
				return "", false
			}
			base = path.Dir(base)
		}
		if base == "." {
			base = ""
		}
	}

	if rest == "" {
		return r.packageTarget(base)
	}

	rel := strings.ReplaceAll(rest, ".", "/")
	candidate := strings.Trim(path.Clean(path.Join(base, rel)), "/")
	if candidate == "" || candidate == "." {
		return "", false
	}
	if file := candidate + ".py"; r.files[file] {
		return "file:" + file, true
	}
	return r.packageTarget(candidate)
}

var jsResolveExts = []string{".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx"}

func (r *resolver) resolveJS(importer, raw string) (string, bool) {
	raw = strings.TrimSpace(stripQuery(raw))
	if raw == "" {
		return "", false
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return r.resolveRootRelative(importer, strings.TrimPrefix(raw, "/"), true)
	}
	if !strings.HasPrefix(raw, "./") && !strings.HasPrefix(raw, "../") {
		return "", false
	}
	base := path.Clean(path.Join(path.Dir(importer), raw))
	if base == "." || strings.HasPrefix(base, "../") {
		return "", false
	}
	return r.fileOrIndex("file:"+base, base)
}

// htmlAssetExts are the asset types HTML files link as import-graph edges.
var htmlAssetExts = map[string]bool{
	".css": true, ".js": true, ".mjs": true, ".cjs": true,
}

func (r *resolver) resolveHTML(importer, raw string) (string, bool) {
	raw = strings.TrimSpace(stripQuery(raw))
	if raw == "" || strings.HasPrefix(raw, "#") {
		return "", false
	}
	low := strings.ToLower(raw)
	for _, prefix := range []string{"http:", "https:", "//", "data:", "mailto:", "tel:", "javascript:"} {
		if strings.HasPrefix(low, prefix) {
			return "", false
		}
	}
	if strings.HasPrefix(raw, "/") {
		target, ok := r.resolveRootRelative(importer, strings.TrimPrefix(raw, "/"), false)
		if !ok {
			return "", false
		}
		if !htmlAssetExts[strings.ToLower(path.Ext(strings.TrimPrefix(target, "file:")))] {
			return "", false
		}
		return target, true
	}
	base := path.Clean(path.Join(path.Dir(importer), raw))
	if base == "." || strings.HasPrefix(base, "../") {
		return "", false
	}
	if !htmlAssetExts[strings.ToLower(path.Ext(base))] {
		return "", false
	}
	if !r.files[base] {
		return "", false
	}
	return "file:" + base, true
}

// resolveRootRelative maps a leading-slash asset or module path (e.g.
// "/static/js/app.js") to an existing repo file by checking the repo root,
// ancestor directories of importer, and finally a unique suffix match.
// ponytail: linear scan on suffix fallback; index by suffix if repos exceed ~10k files.
func (r *resolver) resolveRootRelative(importer, trimmed string, allowJSExt bool) (string, bool) {
	trimmed = path.Clean(strings.TrimLeft(trimmed, "/"))
	if trimmed == "" || trimmed == "." || strings.HasPrefix(trimmed, "../") {
		return "", false
	}
	try := func(candidate string) (string, bool) {
		if allowJSExt {
			return r.fileOrIndex("file:"+candidate, candidate)
		}
		if r.files[candidate] {
			return "file:" + candidate, true
		}
		return "", false
	}
	if target, ok := try(trimmed); ok {
		return target, true
	}
	for dir := path.Dir(importer); dir != "" && dir != "."; dir = path.Dir(dir) {
		if target, ok := try(path.Join(dir, trimmed)); ok {
			return target, true
		}
	}
	suffix := "/" + trimmed
	match := ""
	for f := range r.files {
		if strings.HasSuffix(f, suffix) {
			if match != "" {
				return "", false // ambiguous
			}
			match = f
		}
	}
	if match != "" {
		return "file:" + match, true
	}
	return "", false
}

// fileOrIndex resolves a JS specifier, trying the exact path, common source
// extensions, and directory index files.
func (r *resolver) fileOrIndex(prefix, base string) (string, bool) {
	if r.files[base] {
		return prefix, true
	}
	for _, ext := range jsResolveExts {
		if r.files[base+ext] {
			return "file:" + base + ext, true
		}
	}
	for _, ext := range jsResolveExts {
		if r.files[base+"/index"+ext] {
			return "file:" + base + "/index" + ext, true
		}
	}
	return "", false
}

func stripQuery(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func (r *resolver) packageTarget(dir string) (string, bool) {
	dir = strings.Trim(path.Clean(dir), "/")
	if dir == "" || dir == "." {
		return "", false
	}
	if !r.modules[dir] || !r.files[dir+"/__init__.py"] {
		return "", false
	}
	return "module:" + dir, true
}
