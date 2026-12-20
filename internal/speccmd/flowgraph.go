package speccmd

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// FlowGraph stores lightweight deterministic local import and HTTP route/fetch edges.
type FlowGraph struct {
	Imports      map[string][]string          `json:"imports"`
	ImportedBy   map[string][]string          `json:"imported_by"`
	SymImports   map[string]map[string]string `json:"sym_imports"`    // file -> symbol -> targetFile
	FileRoutes   map[string][]string          `json:"file_routes"`    // backend file -> normalized routes
	RouteToFiles map[string][]string          `json:"route_to_files"` // normalized route -> backend files
	FileFetches  map[string][]string          `json:"file_fetches"`   // frontend file -> normalized fetch URLs
	FEToBE       map[string][]string          `json:"fe_to_be"`       // frontend file -> backend route files
	BEToFE       map[string][]string          `json:"be_to_fe"`       // backend route file -> frontend files
}

var (
	pyFromImportRe    = regexp.MustCompile(`(?m)^\s*from\s+(\.{0,3}[a-zA-Z0-9_.]*)\s+import\s+(?:\(([^)]*)\)|([^\n#]+))`)
	pyImportRe        = regexp.MustCompile(`(?m)^\s*import\s+([a-zA-Z0-9_., ]+)`)
	pyURLPrefixRe     = regexp.MustCompile(`(?:url_prefix|prefix)\s*=\s*["'](/[^"']+)["']`)
	pyRouteDecRe      = regexp.MustCompile(`@\w+\.(?:route|get|post|put|patch|delete)\s*\(\s*["'](/[^"']*)["']`)
	pyPathRouteRe     = regexp.MustCompile(`(?:path|add_url_rule)\s*\(\s*["'](/api/[^"']*)["']`)
	jsImportRe        = regexp.MustCompile(`import\s+([^;\n]+?)\s+from\s+["']([^"'?]+)(?:\?[^"']*)?["']`)
	jsBareImportRe    = regexp.MustCompile(`import\s+["']([^"'?]+)(?:\?[^"']*)?["']`)
	jsDynamicImportRe = regexp.MustCompile(`import\s*\(\s*["']([^"'?#]+)(?:[?#][^"']*)?["']\s*\)`)
	apiFetchRe        = regexp.MustCompile("['\"\x60](/api/[^'\"\x60\n]{2,160})['\"\x60]")
	quotedTemplateRe  = regexp.MustCompile(`["']([a-zA-Z0-9_./-]+\.(?:html?|jinja2?|tmpl))["']`)
	htmlAssetAttrRe   = regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["']([^"'?#\s]+\.(?:js|mjs|css))(?:\?[^"']*)?(?:#[^"']*)?["']`)
	urlForStaticRe    = regexp.MustCompile(`(?i)url_for\s*\(\s*["']static["']\s*,\s*filename\s*=\s*["']([^"'?#\s]+\.(?:js|mjs|css))(?:\?[^"']*)?["']`)
	staticPathRe      = regexp.MustCompile(`(?i)/static/([^"'?#\s<>]+\.(?:js|mjs|css))(?:\?[^"'\s<>]*)?`)
	goImportLineRe    = regexp.MustCompile(`"([^"]+)"`)
	goRouteRe         = regexp.MustCompile(`(?:HandleFunc|Handle|Get|Post|Put|Patch|Delete)\s*\(\s*"(/api/[^"]*)"`)
	javaPackageRe     = regexp.MustCompile(`(?m)^\s*package\s+([a-zA-Z_][\w.]*)\s*;`)
	javaImportRe      = regexp.MustCompile(`(?m)^\s*import\s+(?:static\s+)?([a-zA-Z_][\w.]*(?:\.\*)?)\s*;`)
	javaRouteRe       = regexp.MustCompile(`@(?:Get|Post|Put|Patch|Delete|Request)Mapping\s*\(\s*(?:value\s*=\s*)?["'](/[^"']*)["']`)
	tplParamRe        = regexp.MustCompile(`\$\{[^}]+\}`)
	angleParamRe      = regexp.MustCompile(`<[^>]+>`)
	colonParamRe      = regexp.MustCompile(`:[a-zA-Z0-9_]+`)
	multiSlashRe      = regexp.MustCompile(`/+`)
)

// BuildFlowGraph scans srcFiles under repoRoot (capped at 256KB per file) to build
// deterministic import and frontend-fetch <-> backend-route edges.
func BuildFlowGraph(repoRoot string, srcFiles []string) FlowGraph {
	srcSet := make(map[string]bool, len(srcFiles))
	byBase := make(map[string][]string, len(srcFiles))
	dirGoFile := make(map[string]string)
	for _, f := range srcFiles {
		f = filepath.ToSlash(f)
		srcSet[f] = true
		base := strings.ToLower(path.Base(f))
		byBase[base] = append(byBase[base], f)
		if strings.HasSuffix(f, ".go") && !isTestFile(f) {
			d := path.Dir(f)
			if cur, ok := dirGoFile[d]; !ok || f < cur {
				dirGoFile[d] = f
			}
		}
	}
	for base := range byBase {
		sort.Strings(byBase[base])
	}

	goModule := readGoModulePath(repoRoot)
	tsCfg := readTSConfigPaths(repoRoot)

	impSet := make(map[string]map[string]bool)
	impBySet := make(map[string]map[string]bool)
	symImports := make(map[string]map[string]string)
	routeSet := make(map[string]map[string]bool)
	r2fSet := make(map[string]map[string]bool)
	fetchSet := make(map[string]map[string]bool)

	addEdge := func(from, to string) {
		if from == "" || to == "" || from == to || !srcSet[to] {
			return
		}
		if impSet[from] == nil {
			impSet[from] = make(map[string]bool)
		}
		impSet[from][to] = true
		if impBySet[to] == nil {
			impBySet[to] = make(map[string]bool)
		}
		impBySet[to][from] = true
	}
	addSym := func(from, sym, to string) {
		sym = strings.TrimSpace(sym)
		if sym == "" || sym == "*" || to == "" || !srcSet[to] {
			return
		}
		if symImports[from] == nil {
			symImports[from] = make(map[string]string)
		}
		symImports[from][sym] = to
	}
	addRoute := func(file, raw string) {
		norm := normRoute(raw)
		if norm == "" {
			return
		}
		if routeSet[file] == nil {
			routeSet[file] = make(map[string]bool)
		}
		routeSet[file][norm] = true
		if r2fSet[norm] == nil {
			r2fSet[norm] = make(map[string]bool)
		}
		r2fSet[norm][file] = true
	}
	addFetch := func(file, raw string) {
		norm := normRoute(raw)
		if norm == "" {
			return
		}
		if fetchSet[file] == nil {
			fetchSet[file] = make(map[string]bool)
		}
		fetchSet[file][norm] = true
	}

	const maxReadBytes = 256 * 1024
	readSrc := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil || len(data) == 0 {
			return ""
		}
		if len(data) > maxReadBytes {
			data = data[:maxReadBytes]
		}
		return string(data)
	}

	javaByFQCN := make(map[string]string)
	javaByPkg := make(map[string][]string)
	for _, rel := range srcFiles {
		rel = filepath.ToSlash(rel)
		if !strings.HasSuffix(strings.ToLower(rel), ".java") {
			continue
		}
		content := readSrc(rel)
		if content == "" {
			continue
		}
		pkg := javaPackageOf(rel, content)
		cls := strings.TrimSuffix(path.Base(rel), ".java")
		fqcn := cls
		if pkg != "" {
			fqcn = pkg + "." + cls
		}
		javaByFQCN[fqcn] = rel
		javaByPkg[pkg] = append(javaByPkg[pkg], rel)
	}
	for pkg := range javaByPkg {
		sort.Strings(javaByPkg[pkg])
	}

	for _, rel := range srcFiles {
		rel = filepath.ToSlash(rel)
		ext := strings.ToLower(path.Ext(rel))
		switch ext {
		case ".py", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".html", ".htm", ".jinja", ".jinja2", ".tmpl", ".go", ".java":
		default:
			continue
		}
		content := readSrc(rel)
		if content == "" {
			continue
		}
		switch ext {
		case ".py":
			scanPythonFlow(rel, content, srcSet, addEdge, addSym, addRoute)
			scanTemplateRefs(rel, content, srcSet, byBase, addEdge)
		case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
			scanJSFlow(rel, content, srcSet, byBase, tsCfg, addEdge, addSym, addFetch)
			scanTemplateRefs(rel, content, srcSet, byBase, addEdge)
		case ".html", ".htm", ".jinja", ".jinja2", ".tmpl":
			scanHTMLAssets(rel, content, srcSet, byBase, addEdge)
		case ".go":
			if goModule != "" {
				for _, m := range goImportLineRe.FindAllStringSubmatch(content, -1) {
					imp := m[1]
					switch {
					case imp == goModule:
						if tgt, ok := dirGoFile["."]; ok {
							addEdge(rel, tgt)
						}
					case strings.HasPrefix(imp, goModule+"/"):
						sub := strings.TrimPrefix(imp, goModule+"/")
						if tgt, ok := dirGoFile[sub]; ok {
							addEdge(rel, tgt)
						}
					}
				}
			}
			for _, m := range goRouteRe.FindAllStringSubmatch(content, -1) {
				addRoute(rel, m[1])
			}
			scanTemplateRefs(rel, content, srcSet, byBase, addEdge)
		case ".java":
			scanJavaFlow(rel, content, srcSet, javaByFQCN, javaByPkg, addEdge, addSym, addRoute)
		}
	}

	fe2beSet := make(map[string]map[string]bool)
	be2feSet := make(map[string]map[string]bool)
	for fe, urls := range fetchSet {
		for u := range urls {
			for rNorm, beFiles := range r2fSet {
				if routesMatch(u, rNorm) {
					for bf := range beFiles {
						if fe2beSet[fe] == nil {
							fe2beSet[fe] = make(map[string]bool)
						}
						fe2beSet[fe][bf] = true
						if be2feSet[bf] == nil {
							be2feSet[bf] = make(map[string]bool)
						}
						be2feSet[bf][fe] = true
					}
				}
			}
		}
	}

	return FlowGraph{
		Imports:      flattenSetMap(impSet),
		ImportedBy:   flattenSetMap(impBySet),
		SymImports:   symImports,
		FileRoutes:   flattenSetMap(routeSet),
		RouteToFiles: flattenSetMap(r2fSet),
		FileFetches:  flattenSetMap(fetchSet),
		FEToBE:       flattenSetMap(fe2beSet),
		BEToFE:       flattenSetMap(be2feSet),
	}
}

func scanPythonFlow(rel, content string, srcSet map[string]bool, addEdge func(string, string), addSym func(string, string, string), addRoute func(string, string)) {
	dir := path.Dir(rel)
	resolvePy := func(mod string) string {
		mod = strings.TrimSpace(mod)
		if mod == "" {
			return ""
		}
		var base string
		if strings.HasPrefix(mod, ".") {
			dots := 0
			for dots < len(mod) && mod[dots] == '.' {
				dots++
			}
			rest := strings.ReplaceAll(mod[dots:], ".", "/")
			cur := dir
			for i := 1; i < dots; i++ {
				cur = path.Dir(cur)
			}
			if rest != "" {
				base = path.Clean(path.Join(cur, rest))
			} else {
				base = cur
			}
		} else {
			base = strings.ReplaceAll(mod, ".", "/")
		}
		if srcSet[base+".py"] {
			return base + ".py"
		}
		if srcSet[base+"/__init__.py"] {
			return base + "/__init__.py"
		}
		if idx := strings.IndexByte(rel, '/'); idx > 0 {
			prefixed := rel[:idx] + "/" + base
			if srcSet[prefixed+".py"] {
				return prefixed + ".py"
			}
			if srcSet[prefixed+"/__init__.py"] {
				return prefixed + "/__init__.py"
			}
		}
		return ""
	}

	for _, m := range pyFromImportRe.FindAllStringSubmatch(content, -1) {
		mod, names := m[1], m[2]
		if names == "" {
			names = m[3]
		} else {
			// Strip inline comments inside parenthesized multi-line imports.
			var cleaned []string
			for _, ln := range strings.Split(names, "\n") {
				if i := strings.IndexByte(ln, '#'); i >= 0 {
					ln = ln[:i]
				}
				cleaned = append(cleaned, ln)
			}
			names = strings.Join(cleaned, " ")
		}
		tgt := resolvePy(mod)
		if tgt != "" {
			addEdge(rel, tgt)
		}
		names = strings.Trim(names, "() \t\r\n")
		for _, part := range strings.Split(names, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			fields := strings.Fields(part)
			if len(fields) == 0 {
				continue
			}
			sym := fields[0]
			if tgt != "" {
				addSym(rel, sym, tgt)
			}
			subMod := mod + "." + sym
			if strings.HasSuffix(mod, ".") {
				subMod = mod + sym
			}
			if subTgt := resolvePy(subMod); subTgt != "" {
				addEdge(rel, subTgt)
				addSym(rel, sym, subTgt)
			}
		}
	}

	for _, m := range pyImportRe.FindAllStringSubmatch(content, -1) {
		for _, part := range strings.Split(m[1], ",") {
			fields := strings.Fields(strings.TrimSpace(part))
			if len(fields) == 0 {
				continue
			}
			if tgt := resolvePy(fields[0]); tgt != "" {
				addEdge(rel, tgt)
			}
		}
	}

	var prefixes []string
	for _, m := range pyURLPrefixRe.FindAllStringSubmatch(content, -1) {
		prefixes = append(prefixes, strings.TrimRight(m[1], "/"))
	}
	for _, m := range pyRouteDecRe.FindAllStringSubmatch(content, -1) {
		r := m[1]
		if strings.HasPrefix(r, "/api/") {
			addRoute(rel, r)
		} else {
			for _, pfx := range prefixes {
				if strings.HasPrefix(pfx, "/api") {
					addRoute(rel, pfx+r)
				}
			}
		}
	}
	for _, m := range pyPathRouteRe.FindAllStringSubmatch(content, -1) {
		addRoute(rel, m[1])
	}
}

func scanJSFlow(rel, content string, srcSet map[string]bool, byBase map[string][]string, tsCfg tsPathConfig, addEdge func(string, string), addSym func(string, string, string), addFetch func(string, string)) {
	baseDir := path.Dir(rel)
	tryJS := func(cand string) string {
		cand = path.Clean(cand)
		if cand == "." || strings.HasPrefix(cand, "..") {
			return ""
		}
		if srcSet[cand] {
			return cand
		}
		for _, ext := range []string{".js", ".ts", ".tsx", ".jsx", ".mjs", "/index.js", "/index.ts", "/index.tsx"} {
			if srcSet[cand+ext] {
				return cand + ext
			}
		}
		return ""
	}
	resolveJS := func(spec string) string {
		if strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") {
			cand := strings.TrimLeft(spec, "/")
			if strings.HasPrefix(spec, ".") {
				cand = path.Clean(path.Join(baseDir, spec))
			}
			if tgt := tryJS(cand); tgt != "" {
				return tgt
			}
		}
		if tgt := resolveTSAlias(spec, tsCfg, tryJS); tgt != "" {
			return tgt
		}
		if strings.HasPrefix(spec, "@/") {
			rest := strings.TrimPrefix(spec, "@/")
			for _, root := range []string{"", "src/", "app/"} {
				if tgt := tryJS(root + rest); tgt != "" {
					return tgt
				}
			}
		}
		if strings.HasSuffix(strings.ToLower(spec), ".css") {
			return resolveRepoAsset(rel, strings.TrimPrefix(spec, "@/"), srcSet, byBase)
		}
		return ""
	}

	for _, m := range jsImportRe.FindAllStringSubmatch(content, -1) {
		clause, spec := m[1], m[2]
		tgt := resolveJS(spec)
		if tgt == "" {
			continue
		}
		addEdge(rel, tgt)
		cleaned := strings.NewReplacer("{", " ", "}", " ", ",", " ").Replace(clause)
		for _, tok := range strings.Fields(cleaned) {
			if tok == "as" || tok == "from" || tok == "default" || tok == "type" || tok == "*" {
				continue
			}
			addSym(rel, tok, tgt)
		}
	}
	for _, m := range jsBareImportRe.FindAllStringSubmatch(content, -1) {
		if tgt := resolveJS(m[1]); tgt != "" {
			addEdge(rel, tgt)
		}
	}
	for _, m := range jsDynamicImportRe.FindAllStringSubmatch(content, -1) {
		if tgt := resolveJS(m[1]); tgt != "" {
			addEdge(rel, tgt)
		}
	}
	for _, m := range apiFetchRe.FindAllStringSubmatch(content, -1) {
		addFetch(rel, m[1])
	}
}

func javaPackageOf(rel, content string) string {
	if m := javaPackageRe.FindStringSubmatch(content); len(m) == 2 {
		return m[1]
	}
	for _, marker := range []string{"/src/main/java/", "/src/test/java/"} {
		if i := strings.Index(rel, marker); i >= 0 {
			dir := path.Dir(rel[i+len(marker):])
			if dir == "." || dir == "" {
				return ""
			}
			return strings.ReplaceAll(dir, "/", ".")
		}
	}
	if strings.HasPrefix(rel, "src/main/java/") {
		dir := path.Dir(strings.TrimPrefix(rel, "src/main/java/"))
		if dir == "." || dir == "" {
			return ""
		}
		return strings.ReplaceAll(dir, "/", ".")
	}
	if strings.HasPrefix(rel, "src/test/java/") {
		dir := path.Dir(strings.TrimPrefix(rel, "src/test/java/"))
		if dir == "." || dir == "" {
			return ""
		}
		return strings.ReplaceAll(dir, "/", ".")
	}
	return ""
}

func resolveJavaImport(imp string, javaByFQCN map[string]string, javaByPkg map[string][]string) []string {
	imp = strings.TrimSpace(imp)
	if imp == "" {
		return nil
	}
	if strings.HasSuffix(imp, ".*") {
		pkg := strings.TrimSuffix(imp, ".*")
		files := javaByPkg[pkg]
		if len(files) > 12 {
			files = files[:12]
		}
		return append([]string(nil), files...)
	}
	if tgt := javaByFQCN[imp]; tgt != "" {
		return []string{tgt}
	}
	if i := strings.LastIndexByte(imp, '.'); i > 0 {
		if tgt := javaByFQCN[imp[:i]]; tgt != "" {
			return []string{tgt}
		}
	}
	return nil
}

func scanJavaFlow(rel, content string, srcSet map[string]bool, javaByFQCN map[string]string, javaByPkg map[string][]string, addEdge func(string, string), addSym func(string, string, string), addRoute func(string, string)) {
	for _, m := range javaImportRe.FindAllStringSubmatch(content, -1) {
		for _, tgt := range resolveJavaImport(m[1], javaByFQCN, javaByPkg) {
			addEdge(rel, tgt)
			cls := strings.TrimSuffix(path.Base(tgt), ".java")
			addSym(rel, cls, tgt)
		}
	}
	for _, m := range javaRouteRe.FindAllStringSubmatch(content, -1) {
		addRoute(rel, m[1])
	}
	if isTestFile(rel) {
		if src := pairTestToSource(rel, srcSet); src != "" {
			addEdge(rel, src)
		}
	}
}

func readGoModulePath(repoRoot string) string {
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	return ""
}

type tsPathConfig struct {
	baseURL string
	aliases [][2]string // prefix -> replacement dir, e.g. "@/" -> "src/"
}

func readTSConfigPaths(repoRoot string) tsPathConfig {
	data, err := os.ReadFile(filepath.Join(repoRoot, "tsconfig.json"))
	if err != nil {
		return tsPathConfig{}
	}
	var raw struct {
		CompilerOptions struct {
			BaseURL string              `json:"baseUrl"`
			Paths   map[string][]string `json:"paths"`
		} `json:"compilerOptions"`
	}
	if json.Unmarshal(stripJSONLineComments(data), &raw) != nil {
		return tsPathConfig{}
	}
	cfg := tsPathConfig{baseURL: strings.Trim(filepath.ToSlash(raw.CompilerOptions.BaseURL), "/")}
	if cfg.baseURL == "." {
		cfg.baseURL = ""
	}
	for alias, targets := range raw.CompilerOptions.Paths {
		if len(targets) == 0 {
			continue
		}
		from := strings.TrimSuffix(alias, "*")
		to := strings.TrimSuffix(filepath.ToSlash(targets[0]), "*")
		to = strings.TrimPrefix(to, "./")
		if cfg.baseURL != "" && !strings.HasPrefix(to, cfg.baseURL+"/") && to != cfg.baseURL {
			to = path.Join(cfg.baseURL, to)
		}
		if from != "" && to != "" {
			cfg.aliases = append(cfg.aliases, [2]string{from, to})
		}
	}
	sort.Slice(cfg.aliases, func(i, j int) bool {
		return len(cfg.aliases[i][0]) > len(cfg.aliases[j][0])
	})
	return cfg
}

func resolveTSAlias(spec string, cfg tsPathConfig, tryJS func(string) string) string {
	for _, a := range cfg.aliases {
		if strings.HasPrefix(spec, a[0]) {
			if tgt := tryJS(a[1] + strings.TrimPrefix(spec, a[0])); tgt != "" {
				return tgt
			}
		}
	}
	return ""
}

func stripJSONLineComments(data []byte) []byte {
	lines := strings.Split(string(data), "\n")
	for i, ln := range lines {
		trim := strings.TrimSpace(ln)
		if strings.HasPrefix(trim, "//") {
			lines[i] = ""
			continue
		}
		if idx := strings.Index(ln, "//"); idx >= 0 && !strings.Contains(ln[:idx], "://") {
			lines[i] = ln[:idx]
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func normRoute(r string) string {
	if i := strings.IndexByte(r, '?'); i >= 0 {
		r = r[:i]
	}
	r = strings.TrimSpace(r)
	if !strings.HasPrefix(r, "/") {
		return ""
	}
	r = tplParamRe.ReplaceAllString(r, "*")
	r = angleParamRe.ReplaceAllString(r, "*")
	r = colonParamRe.ReplaceAllString(r, "*")
	r = multiSlashRe.ReplaceAllString(r, "/")
	r = strings.TrimRight(r, "/")
	return r
}

func routesMatch(feURL, beRoute string) bool {
	if feURL == beRoute {
		return true
	}
	fp := strings.Split(feURL, "/")
	bp := strings.Split(beRoute, "/")
	if len(fp) == len(bp) && len(fp) >= 3 {
		ok := true
		for i := range fp {
			if fp[i] != bp[i] && fp[i] != "*" && bp[i] != "*" {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	if len(fp) >= 3 && len(bp) >= 3 && fp[1] == "api" && fp[1] == bp[1] && fp[2] == bp[2] {
		if len(fp) >= 4 && len(bp) >= 4 && fp[3] != "*" && bp[3] != "*" {
			return fp[3] == bp[3]
		}
		return true
	}
	return false
}

func flattenSetMap(m map[string]map[string]bool) map[string][]string {
	out := make(map[string][]string, len(m))
	for k, set := range m {
		list := make([]string, 0, len(set))
		for v := range set {
			list = append(list, v)
		}
		sort.Strings(list)
		out[k] = list
	}
	return out
}

func scanTemplateRefs(rel, content string, srcSet map[string]bool, byBase map[string][]string, addEdge func(string, string)) {
	for _, m := range quotedTemplateRe.FindAllStringSubmatch(content, -1) {
		if tgt := resolveRepoAsset(rel, m[1], srcSet, byBase); tgt != "" {
			addEdge(rel, tgt)
		}
	}
}

func scanHTMLAssets(rel, content string, srcSet map[string]bool, byBase map[string][]string, addEdge func(string, string)) {
	for _, re := range []*regexp.Regexp{htmlAssetAttrRe, urlForStaticRe, staticPathRe} {
		for _, m := range re.FindAllStringSubmatch(content, -1) {
			if tgt := resolveRepoAsset(rel, m[1], srcSet, byBase); tgt != "" {
				addEdge(rel, tgt)
			}
		}
	}
}

func isMinifiedOrVendor(p string) bool {
	low := strings.ToLower(p)
	if strings.HasSuffix(low, ".min.js") || strings.HasSuffix(low, ".min.css") {
		return true
	}
	for _, seg := range []string{"/vendor/", "/dist/", "/node_modules/", "/target/", "/build/", "/.gradle/", "/.venv/"} {
		if strings.Contains("/"+low, seg) {
			return true
		}
	}
	return false
}

func resolveRepoAsset(fromRel, rawRef string, srcSet map[string]bool, byBase map[string][]string) string {
	ref := strings.TrimSpace(rawRef)
	if ref == "" || strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "//") || strings.HasPrefix(ref, "data:") {
		return ""
	}
	if i := strings.IndexAny(ref, "?#"); i >= 0 {
		ref = ref[:i]
	}
	ref = strings.TrimLeft(path.Clean(ref), "/")
	if ref == "" || ref == "." || strings.HasPrefix(ref, "..") {
		return ""
	}

	// Prefer non-minified source if a .min.js / .min.css asset is referenced.
	tryRefs := []string{ref}
	lowRef := strings.ToLower(ref)
	if strings.HasSuffix(lowRef, ".min.js") {
		tryRefs = []string{ref[:len(ref)-len(".min.js")] + ".js", ref}
	} else if strings.HasSuffix(lowRef, ".min.css") {
		tryRefs = []string{ref[:len(ref)-len(".min.css")] + ".css", ref}
	}

	fromTop := ""
	if idx := strings.IndexByte(fromRel, '/'); idx > 0 {
		fromTop = fromRel[:idx] + "/"
	}

	for _, r := range tryRefs {
		// 1. Direct relative or repo-root match.
		for _, direct := range []string{
			path.Clean(path.Join(path.Dir(fromRel), r)),
			r,
			fromTop + r,
			fromTop + "templates/" + r,
			fromTop + "static/" + r,
		} {
			if srcSet[direct] && !isMinifiedOrVendor(direct) {
				return direct
			}
		}

		// 2. Basename index suffix match (O(k) over same-basename files).
		cands := byBase[strings.ToLower(path.Base(r))]
		if len(cands) == 0 {
			continue
		}
		best := ""
		bestScore := -1
		for _, c := range cands {
			if c == fromRel {
				continue
			}
			score := 0
			if c == r || strings.HasSuffix(c, "/"+r) {
				score += 10
			} else if strings.HasSuffix(c, "/templates/"+r) || strings.HasSuffix(c, "/static/"+r) {
				score += 9
			} else if !strings.Contains(r, "/") {
				score += 3
			} else {
				continue
			}
			if fromTop != "" && strings.HasPrefix(c, fromTop) {
				score += 4
			}
			if isMinifiedOrVendor(c) {
				score -= 8
			}
			if score > bestScore {
				bestScore = score
				best = c
			}
		}
		if best != "" && bestScore > 0 {
			return best
		}
	}
	return ""
}
