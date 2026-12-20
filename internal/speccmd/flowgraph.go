package speccmd

import (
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
	pyFromImportRe  = regexp.MustCompile(`(?m)^\s*from\s+(\.{0,3}[a-zA-Z0-9_.]*)\s+import\s+([^\n#]+)`)
	pyImportRe      = regexp.MustCompile(`(?m)^\s*import\s+([a-zA-Z0-9_., ]+)`)
	pyURLPrefixRe   = regexp.MustCompile(`url_prefix\s*=\s*["'](/[^"']+)["']`)
	pyRouteDecRe    = regexp.MustCompile(`@\w+\.(?:route|get|post|put|patch|delete)\s*\(\s*["'](/[^"']*)["']`)
	pyPathRouteRe   = regexp.MustCompile(`(?:path|add_url_rule)\s*\(\s*["'](/api/[^"']*)["']`)
	jsImportRe      = regexp.MustCompile(`import\s+([^;\n]+?)\s+from\s+["']([^"'?]+)(?:\?[^"']*)?["']`)
	jsBareImportRe  = regexp.MustCompile(`import\s+["']([^"'?]+)(?:\?[^"']*)?["']`)
	apiFetchRe      = regexp.MustCompile("['\"\x60](/api/[^'\"\x60\n]{2,160})['\"\x60]")
	htmlScriptSrcRe = regexp.MustCompile(`src\s*=\s*["']([^"']+\.js)(?:\?[^"']*)?["']`)
	goImportLineRe  = regexp.MustCompile(`"([^"]+)"`)
	goRouteRe       = regexp.MustCompile(`(?:HandleFunc|Handle|Get|Post|Put|Patch|Delete)\s*\(\s*"(/api/[^"]*)"`)
	tplParamRe      = regexp.MustCompile(`\$\{[^}]+\}`)
	angleParamRe    = regexp.MustCompile(`<[^>]+>`)
	colonParamRe    = regexp.MustCompile(`:[a-zA-Z0-9_]+`)
	multiSlashRe    = regexp.MustCompile(`/+`)
)

// BuildFlowGraph scans srcFiles under repoRoot (capped at 256KB per file) to build
// deterministic import and frontend-fetch <-> backend-route edges.
func BuildFlowGraph(repoRoot string, srcFiles []string) FlowGraph {
	srcSet := make(map[string]bool, len(srcFiles))
	dirGoFile := make(map[string]string)
	for _, f := range srcFiles {
		f = filepath.ToSlash(f)
		srcSet[f] = true
		if strings.HasSuffix(f, ".go") && !isTestFile(f) {
			d := path.Dir(f)
			if cur, ok := dirGoFile[d]; !ok || f < cur {
				dirGoFile[d] = f
			}
		}
	}

	goModule := readGoModulePath(repoRoot)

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
	for _, rel := range srcFiles {
		rel = filepath.ToSlash(rel)
		ext := strings.ToLower(path.Ext(rel))
		switch ext {
		case ".py", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".html", ".htm", ".go":
		default:
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil || len(data) == 0 {
			continue
		}
		if len(data) > maxReadBytes {
			data = data[:maxReadBytes]
		}
		content := string(data)

		switch ext {
		case ".py":
			scanPythonFlow(rel, content, srcSet, addEdge, addSym, addRoute)
		case ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
			scanJSFlow(rel, content, srcSet, addEdge, addSym, addFetch)
		case ".html", ".htm":
			for _, m := range htmlScriptSrcRe.FindAllStringSubmatch(content, -1) {
				srcAttr := strings.TrimLeft(m[1], "/")
				cands := []string{
					path.Clean(path.Join(path.Dir(rel), srcAttr)),
					srcAttr,
				}
				if idx := strings.IndexByte(rel, '/'); idx > 0 {
					cands = append(cands, rel[:idx]+"/"+srcAttr)
				}
				for _, c := range cands {
					if srcSet[c] {
						addEdge(rel, c)
						break
					}
				}
			}
		case ".go":
			if goModule != "" {
				for _, m := range goImportLineRe.FindAllStringSubmatch(content, -1) {
					imp := m[1]
					if strings.HasPrefix(imp, goModule+"/") {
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
		return ""
	}

	for _, m := range pyFromImportRe.FindAllStringSubmatch(content, -1) {
		mod, names := m[1], m[2]
		tgt := resolvePy(mod)
		if tgt != "" {
			addEdge(rel, tgt)
		}
		names = strings.Trim(names, "() \t")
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

func scanJSFlow(rel, content string, srcSet map[string]bool, addEdge func(string, string), addSym func(string, string, string), addFetch func(string, string)) {
	baseDir := path.Dir(rel)
	resolveJS := func(spec string) string {
		if !strings.HasPrefix(spec, ".") && !strings.HasPrefix(spec, "/") {
			return ""
		}
		cand := strings.TrimLeft(spec, "/")
		if strings.HasPrefix(spec, ".") {
			cand = path.Clean(path.Join(baseDir, spec))
		}
		if srcSet[cand] {
			return cand
		}
		for _, ext := range []string{".js", ".ts", ".tsx", ".jsx", "/index.js", "/index.ts", "/index.tsx"} {
			if srcSet[cand+ext] {
				return cand + ext
			}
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
	for _, m := range apiFetchRe.FindAllStringSubmatch(content, -1) {
		addFetch(rel, m[1])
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
