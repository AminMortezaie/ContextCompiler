package mcp

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/rederive"
)

// ReadonlyTools are the ultra-lean on-demand discovery tools.
var ReadonlyTools = []ToolDef{
	{
		Name:        "cc_search",
		Description: "Search a repo with bounded ripgrep (or Go fallback); returns compact path:line:snippet lines. repo_dir defaults to cwd.",
		InputSchema: schema(map[string]any{
			"repo_dir":    prop("string", "optional repository root (defaults to cwd)"),
			"query":       prop("string", "regex or literal search query"),
			"glob":        prop("string", "optional glob filter"),
			"max_results": prop("integer", "max results (default 25, hard cap 50)"),
		}, "query"),
	},
	{
		Name:        "cc_outline",
		Description: "List package, types, funcs, and method signatures of a Go file or package directory with file:line (no bodies). repo_dir defaults to cwd.",
		InputSchema: schema(map[string]any{
			"repo_dir": prop("string", "optional repository root (defaults to cwd)"),
			"path":     prop("string", "relative path to a Go file or package directory"),
		}, "path"),
	},
	{
		Name:        "cc_impact",
		Description: "Find target packages, direct reverse importers, relevant tests, and the focused go test command. repo_dir defaults to cwd.",
		InputSchema: schema(map[string]any{
			"repo_dir": prop("string", "optional repository root (defaults to cwd)"),
			"paths": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "relative file or package directory paths to edit",
			},
		}, "paths"),
	},
	{
		Name:        "cc_adrs",
		Description: "Return the byte-stable fixed-prefix architectural decision cards (.contextcompiler/adrs/) for a repo so prompt caches stay warm. repo_dir defaults to cwd.",
		InputSchema: schema(map[string]any{
			"repo_dir": prop("string", "optional repository root (defaults to cwd)"),
			"budget":   prop("integer", "token budget for ADR prefix (default 1500)"),
		}),
	},
}

const (
	readonlyOutputMaxBytes  = 20 * 1024
	readonlyOutputHeadBytes = 9500
	readonlyOutputTailBytes = 9500
)

func isReadonlyTool(name string) bool {
	for _, t := range ReadonlyTools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func resolveRepoDir(args map[string]any) string {
	if dir := stringArg(args, "repo_dir"); dir != "" {
		return dir
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	return "."
}

func capReadonlyOutput(text string) string {
	if len(text) <= readonlyOutputMaxBytes {
		return text
	}
	head := readonlyOutputHeadBytes
	if head > len(text) {
		head = len(text)
	}
	tail := readonlyOutputTailBytes
	if head+tail > len(text) {
		tail = len(text) - head
	}
	fullPath := ""
	if f, err := os.CreateTemp("", "cc-mcp-*.txt"); err == nil {
		name := f.Name()
		_, werr := io.WriteString(f, text)
		chmodErr := f.Chmod(0o600)
		cerr := f.Close()
		if werr == nil && chmodErr == nil && cerr == nil {
			fullPath = name
		} else {
			_ = os.Remove(name)
		}
	}
	removed := len(text) - head - tail
	marker := fmt.Sprintf("\n... [truncated %d bytes] ...\n", removed)
	if fullPath != "" {
		marker = fmt.Sprintf("\n... [truncated %d bytes; full output at %s] ...\n", removed, fullPath)
	}
	return text[:head] + marker + text[len(text)-tail:]
}

func searchTool(args map[string]any, stdout, stderr io.Writer) int {
	repoDir := resolveRepoDir(args)
	query := stringArg(args, "query")
	if query == "" {
		fmt.Fprintln(stderr, "cc_search: query is required")
		return 2
	}
	if fi, err := os.Stat(repoDir); err != nil || !fi.IsDir() {
		fmt.Fprintf(stderr, "cc_search: repo_dir %q is not a directory\n", repoDir)
		return 2
	}
	maxResults := intArg(args, "max_results", 25)
	if maxResults <= 0 {
		maxResults = 25
	}
	if maxResults > 50 {
		maxResults = 50
	}
	glob := stringArg(args, "glob")

	results, searched := searchRipgrep(repoDir, query, glob, maxResults)
	if !searched {
		var err error
		results, err = searchGoFallback(repoDir, query, glob, maxResults)
		if err != nil {
			fmt.Fprintf(stderr, "cc_search: %v\n", err)
			return 1
		}
	}
	if len(results) > maxResults {
		results = results[:maxResults]
	}
	if len(results) == 0 {
		fmt.Fprintln(stdout, "no matches")
		return 0
	}
	var b bytes.Buffer
	for _, line := range results {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	_, _ = stdout.Write(b.Bytes())
	return 0
}

func searchRipgrep(repoDir, query, glob string, maxResults int) ([]string, bool) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		return nil, false
	}
	argv := []string{
		"--no-heading",
		"--line-number",
		"--max-count", "5",
		"--max-columns", "180",
		"--glob", "!.git/**",
		"--glob", "!vendor/**",
		"--glob", "!node_modules/**",
		"--glob", "!.cc/**",
	}
	if glob != "" {
		argv = append(argv, "--glob", glob)
	}
	argv = append(argv, "-e", query, ".")
	cmd := exec.Command(rg, argv...)
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return []string{}, true
		}
		return nil, false
	}
	var results []string
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		results = append(results, strings.TrimPrefix(line, "./"))
		if len(results) >= maxResults {
			break
		}
	}
	return results, true
}

func searchGoFallback(repoDir, query, glob string, maxResults int) ([]string, error) {
	re, err := regexp.Compile(query)
	if err != nil {
		re = regexp.MustCompile(regexp.QuoteMeta(query))
	}
	var results []string
	err = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != repoDir && skipDiscoveryDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if len(results) >= maxResults {
			return fs.SkipAll
		}
		rel, err := filepath.Rel(repoDir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if glob != "" && !matchGlob(glob, rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2<<20 {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		count := 0
		for i, line := range strings.Split(string(data), "\n") {
			if count >= 5 || len(results) >= maxResults {
				break
			}
			if re.MatchString(line) {
				results = append(results, fmt.Sprintf("%s:%d:%s", rel, i+1, line))
				count++
			}
		}
		return nil
	})
	return results, err
}

func skipDiscoveryDir(name string) bool {
	switch name {
	case ".git", "vendor", "node_modules", ".cc":
		return true
	}
	return false
}

func matchGlob(glob, rel string) bool {
	if ok, _ := filepath.Match(glob, rel); ok {
		return true
	}
	ok, _ := filepath.Match(glob, filepath.Base(rel))
	return ok
}

func outlineTool(args map[string]any, stdout, stderr io.Writer) int {
	repoDir := resolveRepoDir(args)
	rel := stringArg(args, "path")
	if rel == "" {
		fmt.Fprintln(stderr, "cc_outline: path is required")
		return 2
	}
	if fi, err := os.Stat(repoDir); err != nil || !fi.IsDir() {
		fmt.Fprintf(stderr, "cc_outline: repo_dir %q is not a directory\n", repoDir)
		return 2
	}
	safe, ok := safeRelPath(rel)
	if !ok {
		fmt.Fprintf(stderr, "cc_outline: path %q must be relative to repo_dir\n", rel)
		return 2
	}
	target := filepath.Join(repoDir, filepath.FromSlash(safe))
	fi, err := os.Stat(target)
	if err != nil {
		fmt.Fprintf(stderr, "cc_outline: %v\n", err)
		return 2
	}

	var out []string
	lastPkg := ""
	if fi.IsDir() {
		entries, err := os.ReadDir(target)
		if err != nil {
			fmt.Fprintf(stderr, "cc_outline: %v\n", err)
			return 1
		}
		var files []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") {
				files = append(files, filepath.Join(target, e.Name()))
			}
		}
		sort.Strings(files)
		if len(files) == 0 {
			fmt.Fprintf(stderr, "cc_outline: no Go files in %s\n", safe)
			return 2
		}
		for _, f := range files {
			outlineGoFile(repoDir, f, &out, &lastPkg)
		}
	} else if strings.HasSuffix(target, ".go") {
		outlineGoFile(repoDir, target, &out, &lastPkg)
	} else {
		outlinePlainFile(repoDir, target, &out)
	}
	_, _ = io.WriteString(stdout, strings.Join(out, "\n")+"\n")
	return 0
}

func outlineGoFile(repoDir, filename string, out *[]string, lastPkg *string) {
	rel, err := filepath.Rel(repoDir, filename)
	if err != nil {
		rel = filename
	}
	rel = filepath.ToSlash(rel)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		*out = append(*out, fmt.Sprintf("%s: parse error: %v", rel, err))
		return
	}
	if f.Name.Name != *lastPkg {
		*out = append(*out, "package "+f.Name.Name)
		*lastPkg = f.Name.Name
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				line := fset.Position(ts.Pos()).Line
				*out = append(*out, fmt.Sprintf("%s:%d: type %s %s", rel, line, ts.Name.Name, typeSummary(fset, ts.Type)))
			}
		case *ast.FuncDecl:
			line := fset.Position(d.Pos()).Line
			*out = append(*out, fmt.Sprintf("%s:%d: %s", rel, line, funcSignature(fset, d)))
		}
	}
}

func typeSummary(fset *token.FileSet, expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StructType:
		var parts []string
		if t.Fields != nil {
			for i, f := range t.Fields.List {
				if i >= 6 {
					parts = append(parts, "...")
					break
				}
				typ := exprString(fset, f.Type)
				if len(f.Names) == 0 {
					parts = append(parts, typ)
					continue
				}
				for _, n := range f.Names {
					parts = append(parts, n.Name+" "+typ)
				}
			}
		}
		if len(parts) == 0 {
			return "struct{}"
		}
		return "struct{" + strings.Join(parts, "; ") + "}"
	case *ast.InterfaceType:
		var parts []string
		if t.Methods != nil {
			for i, f := range t.Methods.List {
				if i >= 6 {
					parts = append(parts, "...")
					break
				}
				if len(f.Names) == 0 {
					parts = append(parts, exprString(fset, f.Type))
					continue
				}
				tail := ""
				if ft, ok := f.Type.(*ast.FuncType); ok {
					tail = funcTypeTail(fset, ft)
				} else {
					tail = " " + exprString(fset, f.Type)
				}
				for _, n := range f.Names {
					parts = append(parts, n.Name+tail)
				}
			}
		}
		if len(parts) == 0 {
			return "interface{}"
		}
		return "interface{" + strings.Join(parts, "; ") + "}"
	default:
		s := exprString(fset, expr)
		if len(s) > 100 {
			s = s[:97] + "..."
		}
		return s
	}
}

func funcSignature(fset *token.FileSet, d *ast.FuncDecl) string {
	tail := funcTypeTail(fset, d.Type)
	if d.Recv != nil && len(d.Recv.List) > 0 {
		recv := exprString(fset, d.Recv.List[0].Type)
		if names := d.Recv.List[0].Names; len(names) > 0 {
			recv = names[0].Name + " " + recv
		}
		return fmt.Sprintf("func (%s) %s%s", recv, d.Name.Name, tail)
	}
	return fmt.Sprintf("func %s%s", d.Name.Name, tail)
}

func funcTypeTail(fset *token.FileSet, ft *ast.FuncType) string {
	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, ft); err != nil {
		return "(?)"
	}
	return strings.TrimPrefix(b.String(), "func")
}

func exprString(fset *token.FileSet, e ast.Expr) string {
	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, e); err != nil {
		return "?"
	}
	return strings.ReplaceAll(b.String(), "\n", " ")
}

func outlinePlainFile(repoDir, filename string, out *[]string) {
	rel, err := filepath.Rel(repoDir, filename)
	if err != nil {
		rel = filename
	}
	rel = filepath.ToSlash(rel)
	data, err := os.ReadFile(filename)
	if err != nil {
		*out = append(*out, fmt.Sprintf("%s: %v", rel, err))
		return
	}
	if len(data) == 0 {
		*out = append(*out, fmt.Sprintf("%s: 0 lines", rel))
		return
	}
	text := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(text, "\n")
	*out = append(*out, fmt.Sprintf("%s: %d lines", rel, len(lines)))
	for i, line := range lines {
		if i >= 30 {
			break
		}
		*out = append(*out, fmt.Sprintf("%d: %s", i+1, line))
	}
}

func impactTool(args map[string]any, stdout, stderr io.Writer) int {
	repoDir := resolveRepoDir(args)
	paths := stringsArg(args, "paths")
	if len(paths) == 0 {
		fmt.Fprintln(stderr, "cc_impact: paths is required")
		return 2
	}
	if fi, err := os.Stat(repoDir); err != nil || !fi.IsDir() {
		fmt.Fprintf(stderr, "cc_impact: repo_dir %q is not a directory\n", repoDir)
		return 2
	}
	module, err := readModulePath(repoDir)
	if err != nil {
		fmt.Fprintf(stderr, "cc_impact: %v\n", err)
		return 2
	}

	targetSet := map[string]bool{}
	for _, p := range paths {
		dir, err := resolveTargetDir(repoDir, p)
		if err != nil {
			fmt.Fprintf(stderr, "cc_impact: %v\n", err)
			return 2
		}
		targetSet[dir] = true
	}
	targets := sortedKeys(targetSet)

	rev := collectReverseImports(repoDir, module)
	importerSet := map[string]bool{}
	for _, t := range targets {
		for imp := range rev[t] {
			importerSet[imp] = true
		}
	}
	importers := sortedKeys(importerSet)
	if len(importers) > 8 {
		importers = importers[:8]
	}

	testSet := map[string]bool{}
	dirsForTests := append(append([]string{}, targets...), importers...)
	for _, dir := range dirsForTests {
		absDir := filepath.Join(repoDir, filepath.FromSlash(dir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			rel := e.Name()
			if dir != "." {
				rel = path.Join(dir, e.Name())
			}
			testSet[filepath.ToSlash(rel)] = true
		}
	}
	tests := sortedKeys(testSet)
	if len(tests) > 8 {
		tests = tests[:8]
	}

	display := make([]string, 0, len(targets))
	for _, t := range targets {
		display = append(display, pkgDisplay(t))
	}
	cmdPkgs := display
	if len(cmdPkgs) > 4 {
		cmdPkgs = cmdPkgs[:4]
	}

	var b strings.Builder
	b.WriteString("target packages:\n")
	for _, t := range display {
		b.WriteString("  " + t + "\n")
	}
	b.WriteString("reverse importers:\n")
	if len(importers) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, imp := range importers {
			b.WriteString("  " + pkgDisplay(imp) + "\n")
		}
	}
	b.WriteString("test files:\n")
	if len(tests) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, t := range tests {
			b.WriteString("  " + t + "\n")
		}
	}
	b.WriteString("test command:\n  go test -count=1 " + strings.Join(cmdPkgs, " ") + "\n")
	_, _ = io.WriteString(stdout, b.String())
	return 0
}

func resolveTargetDir(repoDir, p string) (string, error) {
	safe, ok := safeRelPath(p)
	if !ok {
		return "", fmt.Errorf("path %q must be relative to repo_dir", p)
	}
	abs := filepath.Join(repoDir, filepath.FromSlash(safe))
	fi, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		if safe == "." {
			return ".", nil
		}
		return strings.TrimPrefix(safe, "./"), nil
	}
	dir := path.Dir(safe)
	if dir == "" {
		dir = "."
	}
	return strings.TrimPrefix(dir, "./"), nil
}

func readModulePath(repoDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(repoDir, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "module ") {
			continue
		}
		mod := strings.TrimSpace(strings.TrimPrefix(line, "module "))
		if i := strings.Index(mod, "//"); i >= 0 {
			mod = strings.TrimSpace(mod[:i])
		}
		mod = strings.Trim(mod, `"`)
		if mod != "" {
			return mod, nil
		}
	}
	return "", fmt.Errorf("go.mod: module path not found")
}

func collectReverseImports(repoDir, module string) map[string]map[string]bool {
	rev := map[string]map[string]bool{}
	_ = filepath.WalkDir(repoDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != repoDir && (skipDiscoveryDir(name) || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		relDir, err := filepath.Rel(repoDir, filepath.Dir(p))
		if err != nil {
			return nil
		}
		relDir = filepath.ToSlash(relDir)
		for _, imp := range f.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if importPath != module && !strings.HasPrefix(importPath, module+"/") {
				continue
			}
			imported := "."
			if importPath != module {
				imported = strings.TrimPrefix(importPath, module+"/")
			}
			if imported == relDir {
				continue
			}
			if rev[imported] == nil {
				rev[imported] = map[string]bool{}
			}
			rev[imported][relDir] = true
		}
		return nil
	})
	return rev
}

func pkgDisplay(rel string) string {
	if rel == "." || rel == "" {
		return "."
	}
	return "./" + strings.TrimPrefix(rel, "./")
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func safeRelPath(p string) (string, bool) {
	p = filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
	if p == ".." || strings.HasPrefix(p, "../") || filepath.IsAbs(filepath.FromSlash(p)) || strings.HasPrefix(p, "/") {
		return "", false
	}
	return p, true
}

func intArg(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		if i, err := strconv.Atoi(n); err == nil {
			return i
		}
	}
	return def
}

func stringsArg(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch a := v.(type) {
	case []string:
		return a
	case []any:
		out := make([]string, 0, len(a))
		for _, x := range a {
			if x == nil {
				continue
			}
			if s, ok := x.(string); ok {
				out = append(out, s)
			} else {
				out = append(out, fmt.Sprint(x))
			}
		}
		return out
	case string:
		if a == "" {
			return nil
		}
		return []string{a}
	}
	return nil
}


func adrsTool(args map[string]any, stdout, stderr io.Writer) int {
	repoDir := resolveRepoDir(args)
	budget := intArg(args, "budget", 1500)
	cp, err := rederive.CompilePrefix(repoDir, budget)
	if err != nil {
		fmt.Fprintf(stderr, "cc_adrs: %v\n", err)
		return 1
	}
	if cp.Prefix == "" {
		_, _ = io.WriteString(stdout, "(no ADRs found in .contextcompiler/adrs/)\n")
		return 0
	}
	_, _ = io.WriteString(stdout, cp.Prefix)
	return 0
}
