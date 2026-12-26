// Package rederive implements deterministic architectural blind-spot scanning,
// hypothesis-driven "why" question generation, and byte-stable fixed-prefix
// ADR compilation for ContextCompiler.
package rederive

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// BlindSpotKind classifies an undocumented architectural decision point.
type BlindSpotKind string

const (
	SpotUndocumentedHub    BlindSpotKind = "undocumented_hub"
	SpotCrossBoundary      BlindSpotKind = "cross_boundary_coupling"
	SpotParallelImpl       BlindSpotKind = "parallel_implementation"
	SpotResilienceBoundary BlindSpotKind = "resilience_boundary"
	SpotConfigSurface      BlindSpotKind = "config_env_surface"
	SpotHighChurnHotspot   BlindSpotKind = "high_churn_hotspot"
)

// BlindSpot is one concrete, symbol-anchored architectural decision point.
type BlindSpot struct {
	ID       string        `json:"id"`
	Kind     BlindSpotKind `json:"kind"`
	Score    int           `json:"score"`
	Title    string        `json:"title"`
	Files    []string      `json:"files"`
	Symbols  []string      `json:"symbols,omitempty"`
	Evidence string        `json:"evidence"`
}

// ModuleStat summarizes one package/directory or central module.
type ModuleStat struct {
	Path          string   `json:"path"`
	Language      string   `json:"language"`
	Files         int      `json:"files"`
	Lines         int      `json:"lines"`
	FanIn         int      `json:"fan_in"`
	FanOut        int      `json:"fan_out"`
	Churn         int      `json:"churn"`
	DocRatio      float64  `json:"doc_ratio"`
	ExportedSyms  int      `json:"exported_syms"`
	SampleSymbols []string `json:"sample_symbols,omitempty"`
}

// Dossier is the deterministic, zero-token structural & blind-spot scan of a repo.
type Dossier struct {
	RepoName       string         `json:"repo_name"`
	RepoRoot       string         `json:"repo_root"`
	HeadSHA        string         `json:"head_sha,omitempty"`
	ScanDurationMS int64          `json:"scan_duration_ms"`
	ProdFiles      int            `json:"prod_files"`
	TestFiles      int            `json:"test_files"`
	Languages      map[string]int `json:"languages"`
	EntryPoints    []string       `json:"entry_points"`
	ExistingDocs   []string       `json:"existing_docs,omitempty"`
	TopModules     []ModuleStat   `json:"top_modules"`
	ImportCycles   [][2]string    `json:"import_cycles,omitempty"`
	EnvVars        []string       `json:"env_vars,omitempty"`
	BlindSpots     []BlindSpot    `json:"blind_spots"`
	DossierTokens  int            `json:"dossier_tokens"`
}

// ScanOptions configures Scan.
type ScanOptions struct {
	MaxBlindSpots int
	MaxModules    int
	GitCommits    int
}

type fileInfo struct {
	relPath    string
	module     string
	lang       string
	lines      int
	isEntry    bool
	imports    []string
	symbols    []string
	docCount   int
	symCount   int
	envVars    []string
	resilience []string
	churn      int
}

var (
	skipDirs = map[string]bool{
		".git": true, "node_modules": true, "vendor": true, "dist": true,
		"build": true, ".next": true, "target": true, "__pycache__": true,
		".venv": true, "venv": true, ".cursor": true, ".artifacts": true,
		".cc": true, ".contextcompiler": true, ".rederive": true,
		"testdata": true, "third_party": true, ".pytest_cache": true,
		".mypy_cache": true, "coverage": true, "out": true, ".idea": true,
	}

	rePyImportFrom = regexp.MustCompile(`(?m)^\s*from\s+([a-zA-Z0-9_.]+)\s+import\b`)
	rePyImport     = regexp.MustCompile(`(?m)^\s*import\s+([a-zA-Z0-9_.]+)`)
	rePyDef        = regexp.MustCompile(`(?m)^(?:async\s+)?(?:def|class)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	rePyEnv        = regexp.MustCompile(`os\.(?:getenv|environ\.get|environ\[)\s*\(?["']([A-Z][A-Z0-9_]{2,})["']`)

	reTSImport = regexp.MustCompile(`(?m)(?:import\s+.*?from\s+|require\()["']([^"']+)["']`)
	reTSDef    = regexp.MustCompile(`(?m)^export\s+(?:default\s+)?(?:async\s+)?(?:function|class|const|interface|type)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reTSEnv    = regexp.MustCompile(`process\.env\.([A-Z][A-Z0-9_]{2,})`)

	reGoEnv = regexp.MustCompile(`os\.(?:Getenv|LookupEnv)\("([A-Z][A-Z0-9_]{2,})"\)`)

	reResilience = regexp.MustCompile(`(?i)\b(retry|backoff|fallback|circuit.?breaker|rate.?limit|ratelimit|throttl|idempoten|dead.?letter|singleflight|cache.?invalidat|prompt.?cach)\b`)
)

// Scan performs a fast, deterministic, zero-token architectural scan of repoRoot.
func Scan(repoRoot string, opts ScanOptions) (Dossier, error) {
	start := time.Now()
	if opts.MaxBlindSpots <= 0 {
		opts.MaxBlindSpots = 24
	}
	if opts.MaxModules <= 0 {
		opts.MaxModules = 18
	}
	if opts.GitCommits <= 0 {
		opts.GitCommits = 300
	}

	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return Dossier{}, err
	}
	st, err := os.Stat(absRoot)
	if err != nil {
		return Dossier{}, err
	}
	if !st.IsDir() {
		return Dossier{}, fmt.Errorf("%s is not a directory", absRoot)
	}
	goModPath := readGoModulePath(filepath.Join(absRoot, "go.mod"))

	d := Dossier{
		RepoName:  filepath.Base(absRoot),
		RepoRoot:  absRoot,
		Languages: make(map[string]int),
	}

	var files []*fileInfo
	fileByPath := make(map[string]*fileInfo)
	topDirs := make(map[string]bool)

	err = filepath.WalkDir(absRoot, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(absRoot, p)
		if err != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		name := entry.Name()
		if entry.IsDir() {
			if skipDirs[name] || (strings.HasPrefix(name, ".") && name != ".github") {
				return filepath.SkipDir
			}
			if _, gerr := os.Stat(filepath.Join(p, ".git")); gerr == nil {
				return filepath.SkipDir
			}
			if !strings.Contains(rel, "/") {
				topDirs[name] = true
			}
			return nil
		}

		lower := strings.ToLower(rel)
		if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".rst") {
			base := strings.ToLower(name)
			if strings.Contains(base, "readme") || strings.Contains(base, "agents") ||
				strings.Contains(base, "arch") || strings.Contains(base, "design") ||
				strings.Contains(base, "adr") || strings.Contains(lower, "/adr") ||
				strings.Contains(lower, "docs/design") {
				d.ExistingDocs = append(d.ExistingDocs, rel)
			}
			return nil
		}

		lang := detectLang(rel)
		if lang == "" {
			return nil
		}
		if isTestFile(rel, lang) {
			d.TestFiles++
			return nil
		}

		info, err := entry.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}

		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}

		fi := analyzeFile(rel, lang, raw, goModPath)
		files = append(files, fi)
		fileByPath[rel] = fi
		d.ProdFiles++
		d.Languages[lang]++
		if fi.isEntry {
			d.EntryPoints = append(d.EntryPoints, rel)
		}
		return nil
	})
	if err != nil {
		return Dossier{}, err
	}

	sort.Strings(d.ExistingDocs)
	sort.Strings(d.EntryPoints)
	if len(d.EntryPoints) > 25 {
		d.EntryPoints = d.EntryPoints[:25]
	}
	if len(d.ExistingDocs) > 20 {
		d.ExistingDocs = d.ExistingDocs[:20]
	}

	headSHA, churnByFile, cochangePairs := scanGit(absRoot, opts.GitCommits, fileByPath)
	d.HeadSHA = headSHA
	for rel, count := range churnByFile {
		if fi, ok := fileByPath[rel]; ok {
			fi.churn = count
		}
	}

	modMap := make(map[string]*ModuleStat)
	modFiles := make(map[string][]*fileInfo)
	modDoc := make(map[string][2]int)
	modImports := make(map[string]map[string]bool)
	allEnv := make(map[string]bool)

	for _, fi := range files {
		ms := modMap[fi.module]
		if ms == nil {
			ms = &ModuleStat{Path: fi.module, Language: fi.lang}
			modMap[fi.module] = ms
			modImports[fi.module] = make(map[string]bool)
		}
		ms.Files++
		ms.Lines += fi.lines
		ms.Churn += fi.churn
		ms.ExportedSyms += fi.symCount
		modFiles[fi.module] = append(modFiles[fi.module], fi)
		pair := modDoc[fi.module]
		pair[0] += fi.docCount
		pair[1] += fi.symCount
		modDoc[fi.module] = pair
		for _, sym := range fi.symbols {
			if len(ms.SampleSymbols) < 6 {
				ms.SampleSymbols = append(ms.SampleSymbols, sym)
			}
		}
		for _, ev := range fi.envVars {
			allEnv[ev] = true
		}
	}

	for _, fi := range files {
		for _, imp := range fi.imports {
			target := resolveInternalModule(imp, fi, modMap, topDirs)
			if target != "" && target != fi.module {
				modImports[fi.module][target] = true
			}
		}
	}

	for src, targets := range modImports {
		modMap[src].FanOut = len(targets)
		for tgt := range targets {
			if tm, ok := modMap[tgt]; ok {
				tm.FanIn++
			}
		}
	}

	seenCycle := make(map[string]bool)
	for a, targets := range modImports {
		for b := range targets {
			if modImports[b][a] && !strings.HasPrefix(a, b+"/") && !strings.HasPrefix(b, a+"/") {
				x, y := a, b
				if x > y {
					x, y = y, x
				}
				key := x + "|" + y
				if !seenCycle[key] {
					seenCycle[key] = true
					d.ImportCycles = append(d.ImportCycles, [2]string{x, y})
				}
			}
		}
	}
	sort.Slice(d.ImportCycles, func(i, j int) bool {
		if d.ImportCycles[i][0] != d.ImportCycles[j][0] {
			return d.ImportCycles[i][0] < d.ImportCycles[j][0]
		}
		return d.ImportCycles[i][1] < d.ImportCycles[j][1]
	})

	var modules []ModuleStat
	for path, ms := range modMap {
		pair := modDoc[path]
		if pair[1] > 0 {
			ms.DocRatio = float64(pair[0]) / float64(pair[1])
		}
		modules = append(modules, *ms)
	}
	sort.Slice(modules, func(i, j int) bool {
		si := modules[i].FanIn*3 + modules[i].FanOut + modules[i].Churn*2
		sj := modules[j].FanIn*3 + modules[j].FanOut + modules[j].Churn*2
		if si != sj {
			return si > sj
		}
		return modules[i].Path < modules[j].Path
	})
	if len(modules) > opts.MaxModules {
		d.TopModules = modules[:opts.MaxModules]
	} else {
		d.TopModules = modules
	}

	for ev := range allEnv {
		d.EnvVars = append(d.EnvVars, ev)
	}
	sort.Strings(d.EnvVars)
	if len(d.EnvVars) > 40 {
		d.EnvVars = d.EnvVars[:40]
	}

	d.BlindSpots = detectBlindSpots(files, modules, modFiles, d.ImportCycles, cochangePairs, opts.MaxBlindSpots)
	d.ScanDurationMS = time.Since(start).Milliseconds()
	d.DossierTokens = tokens.Estimate(d.FormatMarkdown())
	return d, nil
}

func detectBlindSpots(
	files []*fileInfo,
	modules []ModuleStat,
	modFiles map[string][]*fileInfo,
	cycles [][2]string,
	cochange []cochangePair,
	maxSpots int,
) []BlindSpot {
	var spots []BlindSpot

	for _, ms := range modules {
		if ms.ExportedSyms < 3 {
			continue
		}
		if (ms.FanIn >= 3 || ms.Churn >= 8) && ms.DocRatio < 0.25 {
			score := ms.FanIn*5 + ms.Churn*3 + ms.Lines/200
			var topFiles []string
			for _, f := range modFiles[ms.Path] {
				topFiles = append(topFiles, f.relPath)
			}
			sort.Strings(topFiles)
			if len(topFiles) > 3 {
				topFiles = topFiles[:3]
			}
			spots = append(spots, BlindSpot{
				Kind:    SpotUndocumentedHub,
				Score:   score,
				Title:   fmt.Sprintf("Undocumented hub module %q", ms.Path),
				Files:   topFiles,
				Symbols: ms.SampleSymbols,
				Evidence: fmt.Sprintf("fan_in=%d fan_out=%d churn=%d lines=%d doc_ratio=%.0f%% (%d exported symbols)",
					ms.FanIn, ms.FanOut, ms.Churn, ms.Lines, ms.DocRatio*100, ms.ExportedSyms),
			})
		}
	}

	for _, cyc := range cycles {
		spots = append(spots, BlindSpot{
			Kind:     SpotCrossBoundary,
			Score:    85,
			Title:    fmt.Sprintf("Bidirectional dependency cycle: %s <-> %s", cyc[0], cyc[1]),
			Files:    []string{cyc[0], cyc[1]},
			Evidence: "mutual import cycle across module boundary; boundary ownership and layering invariant are undocumented",
		})
	}

	for _, cp := range cochange {
		if cp.count < 3 {
			continue
		}
		spots = append(spots, BlindSpot{
			Kind:     SpotCrossBoundary,
			Score:    45 + cp.count*6,
			Title:    fmt.Sprintf("Cross-boundary co-change: %s + %s", cp.a, cp.b),
			Files:    []string{cp.a, cp.b},
			Evidence: fmt.Sprintf("changed together in %d commits across different top-level modules (implicit contract/coupling)", cp.count),
		})
	}

	// ponytail: heuristic stem/role grouping; covers v1/v2, dual stores, multiple runners/providers.
	roleBuckets := map[string][]string{}
	roleKeywords := []string{"store", "repo", "client", "runner", "engine", "provider", "adapter", "cache", "proxy", "server", "router", "worker", "advisor", "search"}
	for _, f := range files {
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(f.relPath), filepath.Ext(f.relPath)))
		for _, kw := range roleKeywords {
			if strings.Contains(base, kw) && f.lines >= 80 {
				key := filepath.Dir(f.relPath) + "::" + kw
				roleBuckets[key] = append(roleBuckets[key], f.relPath)
			}
		}
	}
	var roleKeys []string
	for k := range roleBuckets {
		roleKeys = append(roleKeys, k)
	}
	sort.Strings(roleKeys)
	for _, k := range roleKeys {
		group := roleBuckets[k]
		if len(group) >= 2 && len(group) <= 6 {
			sort.Strings(group)
			parts := strings.SplitN(k, "::", 2)
			spots = append(spots, BlindSpot{
				Kind:     SpotParallelImpl,
				Score:    40 + len(group)*8,
				Title:    fmt.Sprintf("Multiple parallel %s implementations in %s", parts[1], parts[0]),
				Files:    group,
				Evidence: fmt.Sprintf("%d sibling files implementing/coordinating %q logic; selection rule & deprecation plan undocumented", len(group), parts[1]),
			})
		}
	}

	for _, f := range files {
		if len(f.resilience) >= 2 && f.lines >= 100 {
			score := 35 + len(f.resilience)*10 + f.churn*2
			spots = append(spots, BlindSpot{
				Kind:     SpotResilienceBoundary,
				Score:    score,
				Title:    fmt.Sprintf("Resilience & fallback policy in %s", f.relPath),
				Files:    []string{f.relPath},
				Symbols:  firstN(f.symbols, 5),
				Evidence: fmt.Sprintf("mechanisms=[%s] lines=%d churn=%d; failure-mode tradeoffs not documented", strings.Join(f.resilience, ", "), f.lines, f.churn),
			})
		}
	}

	for _, f := range files {
		if len(f.envVars) >= 3 {
			score := 30 + len(f.envVars)*6 + f.churn
			spots = append(spots, BlindSpot{
				Kind:     SpotConfigSurface,
				Score:    score,
				Title:    fmt.Sprintf("High env/config surface in %s (%d vars)", f.relPath, len(f.envVars)),
				Files:    []string{f.relPath},
				Symbols:  firstN(f.envVars, 6),
				Evidence: fmt.Sprintf("reads env vars: %s", strings.Join(firstN(f.envVars, 8), ", ")),
			})
		}
	}

	for _, f := range files {
		if f.churn >= 6 && f.lines >= 250 {
			docPct := 0.0
			if f.symCount > 0 {
				docPct = float64(f.docCount) / float64(f.symCount) * 100
			}
			spots = append(spots, BlindSpot{
				Kind:     SpotHighChurnHotspot,
				Score:    f.churn*4 + f.lines/150,
				Title:    fmt.Sprintf("High-churn hotspot %s", f.relPath),
				Files:    []string{f.relPath},
				Symbols:  firstN(f.symbols, 5),
				Evidence: fmt.Sprintf("churn=%d commits, lines=%d, doc_ratio=%.0f%%", f.churn, f.lines, docPct),
			})
		}
	}

	sort.Slice(spots, func(i, j int) bool {
		if spots[i].Score != spots[j].Score {
			return spots[i].Score > spots[j].Score
		}
		if spots[i].Kind != spots[j].Kind {
			return spots[i].Kind < spots[j].Kind
		}
		return spots[i].Title < spots[j].Title
	})

	perKindCap := maxSpots / 3
	if perKindCap < 4 {
		perKindCap = 4
	}
	kindCounts := make(map[BlindSpotKind]int)
	var selected []BlindSpot
	for _, sp := range spots {
		if len(selected) >= maxSpots {
			break
		}
		if kindCounts[sp.Kind] >= perKindCap {
			continue
		}
		kindCounts[sp.Kind]++
		sp.ID = fmt.Sprintf("BS-%02d", len(selected)+1)
		selected = append(selected, sp)
	}
	return selected
}

// FormatMarkdown renders the dossier as a compact, deterministic Markdown block.
func (d Dossier) FormatMarkdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Structural & Blind-Spot Dossier: %s\n", d.RepoName)
	fmt.Fprintf(&b, "head=%s | prod_files=%d | test_files=%d | langs=%s\n\n",
		d.HeadSHA, d.ProdFiles, d.TestFiles, formatLangMap(d.Languages))

	if len(d.EntryPoints) > 0 {
		fmt.Fprintf(&b, "## Entry Points (%d)\n", len(d.EntryPoints))
		for _, ep := range firstN(d.EntryPoints, 12) {
			fmt.Fprintf(&b, "- %s\n", ep)
		}
		b.WriteString("\n")
	}

	if len(d.TopModules) > 0 {
		fmt.Fprintf(&b, "## Top Modules (by fan-in, fan-out, churn)\n")
		for _, m := range firstNMod(d.TopModules, 12) {
			syms := ""
			if len(m.SampleSymbols) > 0 {
				syms = " syms=[" + strings.Join(firstN(m.SampleSymbols, 4), ", ") + "]"
			}
			fmt.Fprintf(&b, "- %s (%s): files=%d lines=%d fan_in=%d fan_out=%d churn=%d doc=%.0f%%%s\n",
				m.Path, m.Language, m.Files, m.Lines, m.FanIn, m.FanOut, m.Churn, m.DocRatio*100, syms)
		}
		b.WriteString("\n")
	}

	if len(d.ImportCycles) > 0 {
		fmt.Fprintf(&b, "## Module Import Cycles\n")
		for i, c := range d.ImportCycles {
			if i >= 10 {
				fmt.Fprintf(&b, "- ... (%d more cycles)\n", len(d.ImportCycles)-10)
				break
			}
			fmt.Fprintf(&b, "- %s <-> %s\n", c[0], c[1])
		}
		b.WriteString("\n")
	}

	if len(d.BlindSpots) > 0 {
		fmt.Fprintf(&b, "## Detected Architectural Blind Spots (%d)\n", len(d.BlindSpots))
		for _, sp := range d.BlindSpots {
			fmt.Fprintf(&b, "- [%s] (%s, score=%d) %s | files=%s",
				sp.ID, sp.Kind, sp.Score, sp.Title, strings.Join(sp.Files, ", "))
			if len(sp.Symbols) > 0 {
				fmt.Fprintf(&b, " | syms=%s", strings.Join(sp.Symbols, ", "))
			}
			fmt.Fprintf(&b, " | %s\n", sp.Evidence)
		}
	}
	return b.String()
}

// FormatStaticGraphOnly renders Approach B's view (structure + churn, no blind-spot scoring).
func (d Dossier) FormatStaticGraphOnly() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Static Graph Dossier: %s\n", d.RepoName)
	fmt.Fprintf(&b, "head=%s | prod_files=%d | test_files=%d | langs=%s\n\n",
		d.HeadSHA, d.ProdFiles, d.TestFiles, formatLangMap(d.Languages))
	if len(d.EntryPoints) > 0 {
		fmt.Fprintf(&b, "## Entry Points\n")
		for _, ep := range firstN(d.EntryPoints, 12) {
			fmt.Fprintf(&b, "- %s\n", ep)
		}
		b.WriteString("\n")
	}
	if len(d.TopModules) > 0 {
		fmt.Fprintf(&b, "## Top Modules\n")
		for _, m := range d.TopModules {
			fmt.Fprintf(&b, "- %s (%s): files=%d lines=%d fan_in=%d fan_out=%d churn=%d\n",
				m.Path, m.Language, m.Files, m.Lines, m.FanIn, m.FanOut, m.Churn)
		}
		b.WriteString("\n")
	}
	if len(d.EnvVars) > 0 {
		fmt.Fprintf(&b, "## Env Vars\n- %s\n", strings.Join(firstN(d.EnvVars, 20), ", "))
	}
	return b.String()
}

func analyzeFile(rel, lang string, raw []byte, goModPath string) *fileInfo {
	fi := &fileInfo{
		relPath: rel,
		module:  moduleForFile(rel, lang),
		lang:    lang,
		lines:   bytes.Count(raw, []byte{'\n'}) + 1,
	}
	src := string(raw)

	switch lang {
	case "go":
		analyzeGo(fi, raw, goModPath)
	case "python":
		analyzePython(fi, src)
	case "ts", "js":
		analyzeTS(fi, src)
	}

	var resSrc strings.Builder
	for _, ln := range strings.Split(src, "\n") {
		if !strings.Contains(ln, "MustCompile") {
			resSrc.WriteString(ln)
			resSrc.WriteByte('\n')
		}
	}
	matches := reResilience.FindAllString(resSrc.String(), 30)
	if len(matches) > 0 {
		seen := make(map[string]bool)
		for _, m := range matches {
			k := strings.ToLower(m)
			if !seen[k] {
				seen[k] = true
				fi.resilience = append(fi.resilience, k)
			}
		}
		sort.Strings(fi.resilience)
	}
	sort.Strings(fi.envVars)
	return fi
}

func analyzeGo(fi *fileInfo, raw []byte, goModPath string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fi.relPath, raw, parser.ParseComments)
	if err != nil {
		return
	}
	if f.Name.Name == "main" {
		fi.isEntry = true
	}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, "\"")
		if goModPath != "" && strings.HasPrefix(p, goModPath+"/") {
			fi.imports = append(fi.imports, strings.TrimPrefix(p, goModPath+"/"))
		}
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name.IsExported() {
				fi.symCount++
				if d.Doc != nil && strings.TrimSpace(d.Doc.Text()) != "" {
					fi.docCount++
				}
				if len(fi.symbols) < 8 {
					fi.symbols = append(fi.symbols, d.Name.Name)
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.IsExported() {
					fi.symCount++
					if (ts.Doc != nil && strings.TrimSpace(ts.Doc.Text()) != "") ||
						(d.Doc != nil && strings.TrimSpace(d.Doc.Text()) != "") {
						fi.docCount++
					}
					if len(fi.symbols) < 8 {
						fi.symbols = append(fi.symbols, ts.Name.Name)
					}
				}
			}
		}
	}
	fi.envVars = uniqueMatches(reGoEnv, string(raw))
}

func analyzePython(fi *fileInfo, src string) {
	base := filepath.Base(fi.relPath)
	if base == "main.py" || base == "app.py" || base == "server.py" || base == "cli.py" || strings.Contains(src, `if __name__ == "__main__"`) {
		fi.isEntry = true
	}
	for _, m := range rePyImportFrom.FindAllStringSubmatch(src, 80) {
		fi.imports = append(fi.imports, strings.ReplaceAll(m[1], ".", "/"))
	}
	for _, m := range rePyImport.FindAllStringSubmatch(src, 40) {
		fi.imports = append(fi.imports, strings.ReplaceAll(m[1], ".", "/"))
	}
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		m := rePyDef.FindStringSubmatch(line)
		if m == nil || strings.HasPrefix(m[1], "_") {
			continue
		}
		fi.symCount++
		if len(fi.symbols) < 8 {
			fi.symbols = append(fi.symbols, m[1])
		}
		for j := i + 1; j < len(lines) && j <= i+2; j++ {
			t := strings.TrimSpace(lines[j])
			if strings.HasPrefix(t, "\"\"\"") || strings.HasPrefix(t, "'''") {
				fi.docCount++
				break
			}
		}
	}
	fi.envVars = uniqueMatches(rePyEnv, src)
}

func analyzeTS(fi *fileInfo, src string) {
	base := filepath.Base(fi.relPath)
	if base == "index.ts" || base == "index.tsx" || base == "main.ts" || base == "page.tsx" || base == "route.ts" || base == "layout.tsx" {
		fi.isEntry = true
	}
	for _, m := range reTSImport.FindAllStringSubmatch(src, 80) {
		fi.imports = append(fi.imports, m[1])
	}
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		m := reTSDef.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		fi.symCount++
		if len(fi.symbols) < 8 {
			fi.symbols = append(fi.symbols, m[1])
		}
		if i > 0 && (strings.Contains(lines[i-1], "*/") || strings.HasPrefix(strings.TrimSpace(lines[i-1]), "//")) {
			fi.docCount++
		}
	}
	fi.envVars = uniqueMatches(reTSEnv, src)
}

func resolveInternalModule(imp string, fi *fileInfo, modMap map[string]*ModuleStat, topDirs map[string]bool) string {
	imp = strings.TrimSpace(imp)
	if imp == "" {
		return ""
	}
	if _, ok := modMap[imp]; ok {
		return imp
	}
	if strings.HasPrefix(imp, ".") {
		joined := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(fi.relPath), imp)))
		if _, ok := modMap[joined]; ok {
			return joined
		}
		dir := filepath.ToSlash(filepath.Dir(joined))
		if _, ok := modMap[dir]; ok {
			return dir
		}
		return ""
	}
	if strings.HasPrefix(imp, "@/") {
		imp = strings.TrimPrefix(imp, "@/")
	}
	parts := strings.Split(imp, "/")
	if len(parts) > 0 && !topDirs[parts[0]] {
		if idx := strings.Index(fi.relPath, "/"); idx > 0 {
			cand := fi.relPath[:idx] + "/" + imp
			if _, ok := modMap[cand]; ok {
				return cand
			}
			candDir := filepath.ToSlash(filepath.Dir(cand))
			if _, ok := modMap[candDir]; ok {
				return candDir
			}
		}
		return ""
	}
	for n := len(parts); n >= 1; n-- {
		cand := strings.Join(parts[:n], "/")
		if _, ok := modMap[cand]; ok {
			return cand
		}
	}
	return ""
}

type cochangePair struct {
	a, b  string
	count int
}

func scanGit(repoRoot string, maxCommits int, fileByPath map[string]*fileInfo) (string, map[string]int, []cochangePair) {
	churn := make(map[string]int)
	shaOut, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", churn, nil
	}
	headSHA := strings.TrimSpace(string(shaOut))

	cmd := exec.Command("git", "-C", repoRoot, "log", "--no-merges", fmt.Sprintf("-n%d", maxCommits), "--format=@%h", "--name-only")
	out, err := cmd.Output()
	if err != nil {
		return headSHA, churn, nil
	}

	pairCount := make(map[string]int)
	var commitFiles []string
	flush := func() {
		if len(commitFiles) >= 2 && len(commitFiles) <= 15 {
			sort.Strings(commitFiles)
			for i := 0; i < len(commitFiles); i++ {
				topA := topSegment(commitFiles[i])
				for j := i + 1; j < len(commitFiles); j++ {
					topB := topSegment(commitFiles[j])
					if topA != topB {
						pairCount[commitFiles[i]+"|"+commitFiles[j]]++
					}
				}
			}
		}
		commitFiles = commitFiles[:0]
	}

	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "@") {
			flush()
			continue
		}
		if _, ok := fileByPath[line]; ok {
			churn[line]++
			commitFiles = append(commitFiles, line)
		}
	}
	flush()

	var pairs []cochangePair
	for k, c := range pairCount {
		if c >= 3 {
			parts := strings.SplitN(k, "|", 2)
			pairs = append(pairs, cochangePair{a: parts[0], b: parts[1], count: c})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].count != pairs[j].count {
			return pairs[i].count > pairs[j].count
		}
		return pairs[i].a < pairs[j].a
	})
	if len(pairs) > 10 {
		pairs = pairs[:10]
	}
	return headSHA, churn, pairs
}

func readGoModulePath(goModFile string) string {
	b, err := os.ReadFile(goModFile)
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	return ""
}

func detectLang(rel string) string {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts", ".tsx":
		return "ts"
	case ".js", ".jsx", ".mjs":
		return "js"
	default:
		return ""
	}
}

func isTestFile(rel, lang string) bool {
	lower := strings.ToLower(rel)
	base := filepath.Base(lower)
	if strings.Contains(lower, "/tests/") || strings.HasPrefix(lower, "tests/") ||
		strings.Contains(lower, "/__tests__/") || strings.Contains(lower, "/test/") {
		return true
	}
	switch lang {
	case "go":
		return strings.HasSuffix(base, "_test.go")
	case "python":
		return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || base == "conftest.py"
	case "ts", "js":
		return strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
	}
	return false
}

func moduleForFile(rel, lang string) string {
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." {
		return "."
	}
	return dir
}

func topSegment(rel string) string {
	if idx := strings.Index(rel, "/"); idx > 0 {
		return rel[:idx]
	}
	return "."
}

func uniqueMatches(re *regexp.Regexp, src string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, m := range re.FindAllStringSubmatch(src, 40) {
		if len(m) > 1 && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func formatLangMap(m map[string]int) string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, m[k]))
	}
	return strings.Join(parts, ",")
}

func firstN(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

func firstNMod(in []ModuleStat, n int) []ModuleStat {
	if len(in) <= n {
		return in
	}
	return in[:n]
}
