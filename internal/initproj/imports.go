package initproj

import (
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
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

// ParserFor returns the parser for a scanned language.
func ParserFor(lang string) (Parser, bool) {
	switch lang {
	case "go":
		return GoParser{}, true
	case "python":
		return PythonParser{}, true
	}
	return nil, false
}

// ParseAll parses imports for every supported file in scan.
func ParseAll(root string, scan *ScanResult) (map[string][]string, error) {
	out := make(map[string][]string)
	for _, f := range scan.Files {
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
