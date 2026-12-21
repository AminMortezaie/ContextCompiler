package orchestrate

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// PlanDAG is the deterministic Co-Coder partition for a task.
type PlanDAG struct {
	Version      string  `json:"version"`
	Task         string  `json:"task"`
	Repo         string  `json:"repo"`
	BaseSHA      string  `json:"base_sha"`
	PlanModel    string  `json:"planner_model,omitempty"`
	MaxParallel  int     `json:"max_parallel,omitempty"`
	SharedPrefix string  `json:"shared_prefix,omitempty"`
	Slices       []Slice `json:"slices"`
	Edges        []Dep   `json:"edges,omitempty"`
}

// Dep records that slice From depends on slice To.
type Dep struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Slice is one conflict-free unit of parallel work.
type Slice struct {
	ID        string      `json:"id"`
	Kind      string      `json:"kind"`
	Role      string      `json:"role,omitempty"`
	Stage     int         `json:"stage"`
	Files     []string    `json:"target_files"`
	ReadFiles []string    `json:"read_only,omitempty"`
	Deps      []string    `json:"deps,omitempty"`
	Symbols   []SymbolRef `json:"symbols,omitempty"`
	Brief     Brief       `json:"brief"`
	EstTokens int         `json:"est_tokens"`
	MaxUSD    float64     `json:"max_usd,omitempty"`
}

// SymbolRef points at a symbol used by a slice.
type SymbolRef struct {
	File string `json:"file"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind,omitempty"`
	Line int    `json:"line,omitempty"`
}

// Brief is the compact structured brief for a worker (no raw code hunks).
type Brief struct {
	Role         string      `json:"role,omitempty"`
	Goal         string      `json:"goal"`
	PackageHints []string    `json:"package_hints,omitempty"`
	Symbols      []SymbolRef `json:"symbols,omitempty"`
	Interfaces   []string    `json:"interfaces,omitempty"`
	TestCmd      string      `json:"test_cmd"`
	Constraints  []string    `json:"constraints,omitempty"`
}

// PlanOptions controls deterministic graph partitioning.
type PlanOptions struct {
	Task        string
	Repo        string
	BaseSHA     string
	Files       []string
	MaxParallel int
	MaxFiles    int
	ForceSplit  bool
}

const (
	planVersion           = "0.2"
	hubThreshold          = 3.0
	maxFilesPerSlice      = 64
	maxSymbolsSlice       = 12
	maxInterfaces         = 8
	lowModularityQ        = 0.25
	sparseCutRatio        = 0.20
	maxContractLines      = 40
	maxTestImpactLines    = 15
	maxTestImpactFiles    = 8
	maxTestImpactPackages = 4
	maxDirectImporters    = 3
)

const sharedOfflineRules = "Work strictly offline on the local repository. Do NOT use websearch, webfetch, curl, or fetch external URLs/GitHub PRs. Do NOT run git commit."

// BuildPlanDAG partitions candidate files into disjoint slices, isolates
// structural hub files at stage 0, and emits a dependency DAG.
func BuildPlanDAG(cf *initproj.ContextFile, sf *initproj.SymbolsFile, opts PlanOptions) (*PlanDAG, error) {
	if cf == nil {
		return nil, fmt.Errorf("missing context.json")
	}
	if opts.MaxParallel < 1 {
		opts.MaxParallel = 4
	}
	rawTask := strings.TrimSpace(opts.Task)
	task := oneLine(opts.Task)
	if task == "" {
		task = "Implement the requested change"
	}
	singleGoal := rawTask
	if singleGoal == "" {
		singleGoal = task
	}
	repo := opts.Repo
	if repo == "" {
		repo = cf.Root
	}

	var candidates []string
	var relevantScores []packageScore
	var hints []string
	siblingPlan := false
	var sibling siblingSubsystem
	switch {
	case len(opts.Files) > 0:
		candidates = filterCandidatePaths(opts.Files)
		relevantScores = packageScoresForCandidateDirs(cf, sf, opts.Task, candidates)
		hints = packageHintsFromScores(relevantScores, maxSinglePkgHints)
	case opts.ForceSplit:
		candidates = candidateFiles(cf, nil)
		hints = topPackageHintsFromFiles(candidates, maxSinglePkgHints)
	default:
		relevantScores = localizeTaskPackages(cf, sf, opts.Task)
		if len(relevantScores) > 0 {
			if sub, ok := detectSiblingSubsystem(cf, sf, relevantScores, rawTask); ok {
				siblingPlan = true
				sibling = sub
				candidates = append([]string(nil), sub.Files...)
				hints = packageHintsFromScores(relevantScores, maxSinglePkgHints)
			} else {
				maxFiles := opts.MaxFiles
				if maxFiles < 1 {
					maxFiles = defaultTaskMaxFiles
				}
				candidates = filesFromPackageScores(relevantScores, maxFiles)
				candidates = expandOneHopCandidates(cf, sf, candidates, maxFiles)
				hints = packageHintsFromScores(relevantScores, maxSinglePkgHints)
			}
		} else {
			candidates = candidateFiles(cf, nil)
			hints = topPackageHintsFromFiles(candidates, maxSinglePkgHints)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no candidate files")
	}
	if len(hints) == 0 {
		hints = topPackageHintsFromFiles(candidates, maxSinglePkgHints)
	}
	fileSet := make(map[string]bool, len(candidates))
	tokens := make(map[string]int, len(candidates))
	allCodeSet := map[string]bool{}
	allCodeByDir := map[string][]string{}
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if !isCodeFile(p) {
			continue
		}
		allCodeSet[p] = true
		allCodeByDir[dirOf(p)] = append(allCodeByDir[dirOf(p)], p)
		tokens[p] = f.Tokens
	}
	for _, f := range candidates {
		fileSet[f] = true
	}

	adj := make(map[string]map[string]int, len(candidates))
	dirDeps := make(map[string]map[string]bool, len(candidates))
	for _, f := range candidates {
		adj[f] = map[string]int{}
		dirDeps[f] = map[string]bool{}
	}
	addEdge := func(from, to, rel string) {
		if !fileSet[from] || !fileSet[to] || from == to {
			return
		}
		w := relationWeight(rel)
		adj[from][to] += w
		adj[to][from] += w
		if rel != initproj.RelCoChange {
			dirDeps[from][to] = true
		}
	}
	moduleFiles := make(map[string][]string, len(cf.Modules))
	for _, f := range candidates {
		id := "module:" + dirOf(f)
		moduleFiles[id] = append(moduleFiles[id], f)
	}
	for _, e := range cf.Edges {
		from, ok := entityFile(e.FromID, fileSet)
		if !ok {
			continue
		}
		if to, ok := entityFile(e.ToID, fileSet); ok {
			addEdge(from, to, e.Rel)
			continue
		}
		for _, to := range moduleFiles[e.ToID] {
			addEdge(from, to, e.Rel)
		}
	}
	symbolsByFile := map[string][]state.Symbol{}
	if sf != nil {
		for _, s := range sf.Symbols {
			f := cleanRepoPath(s.File)
			if fileSet[f] || allCodeSet[f] {
				symbolsByFile[f] = append(symbolsByFile[f], s)
			}
		}
		for _, e := range sf.Edges {
			from, to := cleanRepoPath(e.FromFile), cleanRepoPath(e.ToFile)
			if fileSet[from] && fileSet[to] {
				addEdge(from, to, e.Rel)
			}
		}
	}
	for f := range symbolsByFile {
		sort.Slice(symbolsByFile[f], func(i, j int) bool {
			a, b := symbolsByFile[f][i], symbolsByFile[f][j]
			if a.StartLine != b.StartLine {
				return a.StartLine < b.StartLine
			}
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			return a.EndLine < b.EndLine
		})
	}

	rawHubs := findHubs(candidates, adj)
	if !opts.ForceSplit && !siblingPlan {
		if len(relevantScores) < 2 || tightlyCoupled(candidates, adj, rawHubs) {
			return buildSingleSlicePlan(singleGoal, repo, opts, cf, sf, candidates, symbolsByFile, tokens, hints), nil
		}
	}

	for d := range allCodeByDir {
		allCodeByDir[d] = sortedStrings(allCodeByDir[d])
	}
	var inHubs, outHubs []string
	if siblingPlan {
		if sibling.ParentIncluded {
			var parentFiles []string
			for _, f := range candidates {
				if dirOf(f) == sibling.ParentDir {
					parentFiles = append(parentFiles, f)
				}
			}
			if sibling.ParentOutHub {
				outHubs = sortedStrings(parentFiles)
			} else {
				inHubs = sortedStrings(parentFiles)
			}
		}
	} else {
		inHubs, outHubs = classifyHubs(rawHubs, candidates, adj, dirDeps, opts.ForceSplit)
	}
	inHubs = expandFilesToPackageDirs(inHubs, allCodeByDir)
	outHubs = expandFilesToPackageDirs(outHubs, allCodeByDir)
	outHubs = removeFilesInDirs(outHubs, dirSet(inHubs))
	excluded := make(map[string]bool, len(inHubs)+len(outHubs))
	for _, h := range inHubs {
		excluded[h] = true
	}
	for _, h := range outHubs {
		excluded[h] = true
	}
	var nonHubs []string
	for _, f := range candidates {
		if !excluded[f] {
			nonHubs = append(nonHubs, f)
		}
	}

	type group struct {
		files  []string
		hub    bool
		outHub bool
	}
	var groups []group
	hubGroup := -1
	if len(inHubs) > 0 {
		hubGroup = len(groups)
		groups = append(groups, group{files: sortedStrings(inHubs), hub: true})
	}
	parallelGroups := mergeGroupsByDir(partitionCommunities(nonHubs, adj))
	if !opts.ForceSplit {
		parallelGroups = capParallelGroups(parallelGroups, adj, opts.MaxParallel)
	}
	for _, files := range parallelGroups {
		groups = append(groups, group{files: files})
	}
	outHubGroup := -1
	if len(outHubs) > 0 {
		outHubGroup = len(groups)
		groups = append(groups, group{files: sortedStrings(outHubs), outHub: true})
	}

	fileGroup := make(map[string]int, len(candidates))
	for gi, g := range groups {
		for _, f := range g.files {
			fileGroup[f] = gi
		}
	}
	groupDeps := make([][]int, len(groups))
	addGroupDep := func(from, to int) {
		if from == to || from < 0 || to < 0 || from >= len(groups) || to >= len(groups) {
			return
		}
		for _, d := range groupDeps[from] {
			if d == to {
				return
			}
		}
		groupDeps[from] = append(groupDeps[from], to)
	}
	for _, from := range candidates {
		gf := fileGroup[from]
		if groups[gf].hub {
			continue
		}
		for to := range dirDeps[from] {
			gt := fileGroup[to]
			if gf != gt {
				addGroupDep(gf, gt)
			}
		}
	}
	if hubGroup >= 0 {
		for gi := range groups {
			if gi != hubGroup {
				addGroupDep(gi, hubGroup)
			}
		}
	}
	if outHubGroup >= 0 {
		for gi := range groups {
			if gi != outHubGroup && !groups[gi].hub {
				addGroupDep(outHubGroup, gi)
			}
		}
	}
	for gi := range groupDeps {
		sort.Ints(groupDeps[gi])
	}

	compOf := stronglyConnected(len(groups), groupDeps)
	compCount := 0
	for _, c := range compOf {
		if c+1 > compCount {
			compCount = c + 1
		}
	}
	mergedFiles := make([][]string, compCount)
	mergedHub := make([]bool, compCount)
	mergedOut := make([]bool, compCount)
	for gi, g := range groups {
		c := compOf[gi]
		mergedFiles[c] = append(mergedFiles[c], g.files...)
		mergedHub[c] = mergedHub[c] || g.hub
		mergedOut[c] = mergedOut[c] || g.outHub
	}
	for c := range mergedFiles {
		mergedFiles[c] = sortedStrings(mergedFiles[c])
	}

	type finalSlice struct {
		files  []string
		hub    bool
		outHub bool
	}
	var final []finalSlice
	compFinal := make([]int, compCount)
	hubComp := -1
	outHubComp := -1
	var parallelComps []int
	for c := range mergedFiles {
		if mergedHub[c] {
			hubComp = c
		} else if mergedOut[c] {
			outHubComp = c
		} else {
			parallelComps = append(parallelComps, c)
		}
	}
	sort.Slice(parallelComps, func(i, j int) bool {
		a, b := mergedFiles[parallelComps[i]], mergedFiles[parallelComps[j]]
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		return strings.Join(a, ",") < strings.Join(b, ",")
	})
	if hubComp >= 0 {
		compFinal[hubComp] = 0
		final = append(final, finalSlice{files: mergedFiles[hubComp], hub: true})
	}
	for _, c := range parallelComps {
		compFinal[c] = len(final)
		final = append(final, finalSlice{files: mergedFiles[c]})
	}
	if outHubComp >= 0 {
		compFinal[outHubComp] = len(final)
		final = append(final, finalSlice{files: mergedFiles[outHubComp], outHub: true})
	}
	for i := range final {
		final[i].files = expandFilesToPackageDirs(final[i].files, allCodeByDir)
	}

	ids := make([]string, len(final))
	next := 1
	for i, s := range final {
		if s.hub {
			ids[i] = "hub"
		} else if s.outHub {
			ids[i] = "out"
		} else {
			ids[i] = fmt.Sprintf("s%d", next)
			next++
		}
	}

	// Final dependency sets from merged components.
	finalDeps := make([]map[int]bool, len(final))
	for i := range finalDeps {
		finalDeps[i] = map[int]bool{}
	}
	for gi, deps := range groupDeps {
		fi := compFinal[compOf[gi]]
		for _, gt := range deps {
			ft := compFinal[compOf[gt]]
			if fi != ft {
				finalDeps[fi][ft] = true
			}
		}
	}
	if hubComp >= 0 {
		hubFinal := compFinal[hubComp]
		for i := range final {
			if !final[i].hub {
				finalDeps[i][hubFinal] = true
			}
		}
	}
	if outHubComp >= 0 {
		outFinal := compFinal[outHubComp]
		for i := range final {
			if i != outFinal && !final[i].hub && !final[i].outHub {
				finalDeps[outFinal][i] = true
			}
		}
	}

	stages := stageLevels(len(final), finalDeps, opts.MaxParallel)
	fileFinal := make(map[string]int, len(candidates))
	for fi, s := range final {
		for _, f := range s.files {
			fileFinal[f] = fi
		}
	}

	slices := make([]Slice, 0, len(final))
	for fi, s := range final {
		role := "parallel"
		if s.hub {
			role = "hub"
		} else if s.outHub {
			role = "out-hub"
		}
		deps := make([]string, 0, len(finalDeps[fi]))
		for d := range finalDeps[fi] {
			deps = append(deps, ids[d])
		}
		sort.Strings(deps)

		syms := symbolsFor(s.files, symbolsByFile)
		iface := interfacesFor(fi, s.files, dirDeps, finalDeps, fileFinal, ids)
		tokensTotal := 0
		for _, f := range s.files {
			tokensTotal += tokens[f]
		}
		if tokensTotal == 0 {
			tokensTotal = 200 * len(s.files)
		}
		ownedDirs := dirsOfFiles(s.files)
		goal := fmt.Sprintf("Implement the task in slice %s: %s", ids[fi], task)
		if s.hub {
			goal = fmt.Sprintf("Isolate shared foundation files in hub slice: %s", task)
		} else if s.outHub {
			goal = fmt.Sprintf("Wire Stage 0 sibling changes into parent package %s: update only router/command-registration and interface glue in the parent package; do not re-implement Stage 0 sibling package work.", strings.Join(ownedDirs, ", "))
		}
		constraints := []string{
			"edit ONLY files under owned package directories: " + strings.Join(ownedDirs, ", "),
			"do not modify files outside owned package directories",
		}
		if s.hub {
			constraints = append(constraints, "hub slice is serialized at stage 0 before parallel slices")
		}
		if s.outHub {
			constraints = append(constraints,
				"out-hub slice runs in the final stage after Stage 0 sibling slices have merged",
				"only wire router/command registration/imports in the parent package; never re-implement Stage 0 sibling package work",
				"reuse the exported APIs of the already-merged sibling packages; do not duplicate their logic",
			)
		}
		testCmd := inferTestCmd(s.files)
		slices = append(slices, Slice{
			ID:        ids[fi],
			Kind:      role,
			Role:      role,
			Stage:     stages[fi],
			Files:     s.files,
			Deps:      deps,
			Symbols:   syms,
			EstTokens: tokensTotal,
			Brief: Brief{
				Role:        role,
				Goal:        goal,
				Symbols:     syms,
				Interfaces:  iface,
				TestCmd:     testCmd,
				Constraints: constraints,
			},
		})
	}

	edges := make([]Dep, 0)
	for fi := range final {
		for d := range finalDeps[fi] {
			edges = append(edges, Dep{From: ids[fi], To: ids[d]})
		}
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	sort.Slice(slices, func(i, j int) bool {
		if slices[i].Stage != slices[j].Stage {
			return slices[i].Stage < slices[j].Stage
		}
		return slices[i].ID < slices[j].ID
	})

	if !opts.ForceSplit && !passesFlatD1Gate(slices) {
		return buildSingleSlicePlan(singleGoal, repo, opts, cf, sf, candidates, symbolsByFile, tokens, hints), nil
	}

	var allSliceFiles []string
	for _, s := range slices {
		allSliceFiles = append(allSliceFiles, s.Files...)
	}
	sharedDirs := dirsOfFiles(allSliceFiles)
	sharedPrefix := buildMultiSharedPrefix(task, repo, sharedDirs, cf, sf)

	return &PlanDAG{
		Version:      planVersion,
		Task:         task,
		Repo:         repo,
		BaseSHA:      opts.BaseSHA,
		PlanModel:    "deterministic-graph",
		MaxParallel:  opts.MaxParallel,
		SharedPrefix: sharedPrefix,
		Slices:       slices,
		Edges:        edges,
	}, nil
}

func buildSingleSlicePlan(task, repo string, opts PlanOptions, cf *initproj.ContextFile, sf *initproj.SymbolsFile, candidates []string, symbolsByFile map[string][]state.Symbol, tokens map[string]int, hints []string) *PlanDAG {
	files := sortedStrings(candidates)
	if len(hints) == 0 {
		hints = topPackageHintsFromFiles(files, maxSinglePkgHints)
	}
	if len(hints) > maxSinglePkgHints {
		hints = hints[:maxSinglePkgHints]
	}
	tokensTotal := 0
	for _, f := range files {
		tokensTotal += tokens[f]
	}
	if tokensTotal == 0 {
		tokensTotal = 200 * len(files)
	}
	slice := Slice{
		ID:        "single",
		Kind:      "single",
		Role:      "single",
		Stage:     0,
		Files:     files,
		EstTokens: tokensTotal,
		Brief: Brief{
			Role:         "single",
			Goal:         task,
			PackageHints: hints,
		},
	}
	sharedPrefix := buildSingleSharedPrefix(task, hints, files, cf, sf)
	return &PlanDAG{
		Version:      planVersion,
		Task:         task,
		Repo:         repo,
		BaseSHA:      opts.BaseSHA,
		PlanModel:    "deterministic-graph",
		MaxParallel:  opts.MaxParallel,
		SharedPrefix: sharedPrefix,
		Slices:       []Slice{slice},
		Edges:        []Dep{},
	}
}

func buildMultiSharedPrefix(task, repo string, dirs []string, cf *initproj.ContextFile, sf *initproj.SymbolsFile) string {
	var b strings.Builder
	b.WriteString("## Offline working rules\n")
	b.WriteString(sharedOfflineRules)
	b.WriteString("\n\n## Task\n")
	b.WriteString(task)
	b.WriteString("\n")
	contractDirs := expandContractDirs(dirs, cf)
	if contract := goExportContract(repo, contractDirs, cf); len(contract) > 0 {
		b.WriteString("\n## Cross-slice contract (AST-derived exported API)\n")
		b.WriteString(strings.Join(contract, "\n"))
		b.WriteString("\n")
	}
	if tdad := testImpactMap(cf, sf, dirs, maxTestImpactLines); len(tdad) > 0 {
		b.WriteString("\n## Test-impact map (TDAD)\n")
		b.WriteString(strings.Join(tdad, "\n"))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func buildSingleSharedPrefix(task string, hints, files []string, cf *initproj.ContextFile, sf *initproj.SymbolsFile) string {
	if len(hints) == 0 {
		hints = topPackageHintsFromFiles(files, maxSinglePkgHints)
	}
	if len(hints) > maxSinglePkgHints {
		hints = hints[:maxSinglePkgHints]
	}
	var b strings.Builder
	b.WriteString("## Offline working rules\n")
	b.WriteString(sharedOfflineRules)
	b.WriteString("\n\n## Task\n")
	b.WriteString(task)
	b.WriteString("\n")
	if len(hints) > 0 {
		b.WriteString("\nPackage paths: ")
		b.WriteString(strings.Join(hints, ", "))
		b.WriteString("\n")
	}
	tdadDirs := dirsOfFiles(files)
	if len(hints) > 0 {
		var hintDirs []string
		seenHint := map[string]bool{}
		for _, h := range hints {
			h = cleanRepoPath(h)
			if h != "" && !seenHint[h] {
				seenHint[h] = true
				hintDirs = append(hintDirs, h)
			}
		}
		if len(hintDirs) > 0 {
			tdadDirs = hintDirs
		}
	}
	if tdad := testImpactMap(cf, sf, tdadDirs, maxTestImpactLines); len(tdad) > 0 {
		b.WriteString("\n## Test-impact map (TDAD)\n")
		b.WriteString(strings.Join(tdad, "\n"))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func expandContractDirs(dirs []string, cf *initproj.ContextFile) []string {
	goDirs := map[string]bool{}
	if cf != nil {
		for _, f := range cf.Files {
			p := cleanRepoPath(f.Path)
			if strings.HasSuffix(p, ".go") {
				goDirs[dirOf(p)] = true
			}
		}
	}
	all := map[string]bool{}
	for _, d := range dirs {
		d = cleanRepoPath(d)
		if d == "" {
			continue
		}
		all[d] = true
		parent := dirOf(d)
		if parent != "." && parent != "" && (len(goDirs) == 0 || goDirs[parent]) {
			all[parent] = true
		}
	}
	out := make([]string, 0, len(all))
	for d := range all {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func goExportContract(repoRoot string, dirs []string, cf *initproj.ContextFile) []string {
	if len(dirs) == 0 {
		return nil
	}
	knownFiles := map[string]bool{}
	if cf != nil {
		for _, f := range cf.Files {
			knownFiles[cleanRepoPath(f.Path)] = true
		}
	}
	dirSet := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		dirSet[d] = true
	}
	byDir := map[string]map[string]bool{}
	addFile := func(d, p string) {
		p = cleanRepoPath(p)
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") || isNoisePath(p) {
			return
		}
		if byDir[d] == nil {
			byDir[d] = map[string]bool{}
		}
		byDir[d][p] = true
	}
	for f := range knownFiles {
		if strings.HasSuffix(f, ".go") && dirSet[dirOf(f)] {
			addFile(dirOf(f), f)
		}
	}
	if repoRoot != "" {
		if info, err := os.Stat(repoRoot); err == nil && info.IsDir() {
			for _, d := range dirs {
				entries, err := os.ReadDir(filepath.Join(repoRoot, filepath.FromSlash(d)))
				if err != nil {
					continue
				}
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					addFile(d, d+"/"+e.Name())
				}
			}
		}
	}
	var out []string
	for _, d := range dirs {
		files := make([]string, 0, len(byDir[d]))
		for f := range byDir[d] {
			files = append(files, f)
		}
		sort.Strings(files)
		for _, f := range files {
			full := f
			if repoRoot != "" {
				full = filepath.Join(repoRoot, filepath.FromSlash(f))
			}
			src, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, f, src, 0)
			if err != nil {
				continue
			}
			for _, decl := range file.Decls {
				for _, line := range exportedDeclLines(fset, decl) {
					out = append(out, d+": "+line)
					if len(out) >= maxContractLines {
						return out
					}
				}
			}
		}
	}
	return out
}

func exportedDeclLines(fset *token.FileSet, decl ast.Decl) []string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Name == nil || !ast.IsExported(d.Name.Name) {
			return nil
		}
		clone := *d
		clone.Doc = nil
		clone.Body = nil
		var buf bytes.Buffer
		if err := printer.Fprint(&buf, fset, &clone); err != nil {
			return nil
		}
		return []string{compactContractLine(buf.String())}
	case *ast.GenDecl:
		if d.Tok != token.TYPE {
			return nil
		}
		var out []string
		for _, spec := range d.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name == nil || !ast.IsExported(ts.Name.Name) {
				continue
			}
			clone := *ts
			clone.Doc = nil
			clone.Comment = nil
			gd := &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{&clone}}
			var buf bytes.Buffer
			if err := printer.Fprint(&buf, fset, gd); err != nil {
				continue
			}
			line := compactContractLine(buf.String())
			if line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	return nil
}

func compactContractLine(s string) string {
	s = oneLine(s)
	const maxLen = 200
	if len(s) > maxLen {
		s = s[:maxLen-3] + "..."
	}
	return s
}

func testImpactMap(cf *initproj.ContextFile, sf *initproj.SymbolsFile, targetDirs []string, maxLines int) []string {
	if cf == nil || maxLines < 1 {
		return nil
	}
	targetSet := map[string]bool{}
	var targetList []string
	for _, d := range targetDirs {
		d = cleanRepoPath(d)
		if d != "" && !targetSet[d] {
			targetSet[d] = true
			targetList = append(targetList, d)
		}
	}
	if len(targetList) == 0 {
		return nil
	}
	sort.Strings(targetList)
	importerSet := map[string]bool{}
	tagImporter := func(fromDir, toDir string) {
		if fromDir == "" || toDir == "" || fromDir == toDir {
			return
		}
		if targetSet[toDir] && !targetSet[fromDir] {
			importerSet[fromDir] = true
		}
	}
	importRel := func(rel string) bool {
		rel = strings.ToLower(strings.TrimSpace(rel))
		return rel == "imports" || rel == "import" || rel == "tests"
	}
	for _, e := range cf.Edges {
		if !importRel(e.Rel) {
			continue
		}
		tagImporter(edgeEntityDir(e.FromID), edgeEntityDir(e.ToID))
	}
	if sf != nil {
		for _, e := range sf.Edges {
			if !importRel(e.Rel) {
				continue
			}
			tagImporter(dirOf(cleanRepoPath(e.FromFile)), dirOf(cleanRepoPath(e.ToFile)))
		}
	}

	goDirSet := map[string]bool{}
	testsByDir := map[string][]string{}
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if !strings.HasSuffix(p, ".go") || isNoisePath(p) {
			continue
		}
		d := dirOf(p)
		goDirSet[d] = true
		if strings.HasSuffix(p, "_test.go") {
			testsByDir[d] = append(testsByDir[d], p)
		}
	}
	for d := range testsByDir {
		sort.Strings(testsByDir[d])
	}
	sort.SliceStable(targetList, func(i, j int) bool {
		hi := len(testsByDir[targetList[i]]) > 0
		hj := len(testsByDir[targetList[j]]) > 0
		if hi != hj {
			return hi
		}
		return targetList[i] < targetList[j]
	})

	var importers []string
	for d := range importerSet {
		importers = append(importers, d)
	}
	sort.Slice(importers, func(i, j int) bool {
		di, pi := dirCloseness(importers[i], targetList)
		dj, pj := dirCloseness(importers[j], targetList)
		if di != dj {
			return di < dj
		}
		if pi != pj {
			return pi > pj
		}
		return importers[i] < importers[j]
	})
	if len(importers) > maxDirectImporters {
		importers = importers[:maxDirectImporters]
	}

	var orderedDirs []string
	seenDir := map[string]bool{}
	for _, d := range targetList {
		if !seenDir[d] {
			seenDir[d] = true
			orderedDirs = append(orderedDirs, d)
		}
	}
	for _, d := range importers {
		if !seenDir[d] {
			seenDir[d] = true
			orderedDirs = append(orderedDirs, d)
		}
	}

	var testFiles []string
	seenTest := map[string]bool{}
	for _, d := range orderedDirs {
		for _, f := range testsByDir[d] {
			if seenTest[f] {
				continue
			}
			seenTest[f] = true
			testFiles = append(testFiles, f)
			if len(testFiles) >= maxTestImpactFiles {
				break
			}
		}
		if len(testFiles) >= maxTestImpactFiles {
			break
		}
	}

	var pkgDirs []string
	seenPkg := map[string]bool{}
	for _, d := range orderedDirs {
		if len(pkgDirs) >= maxTestImpactPackages {
			break
		}
		if seenPkg[d] {
			continue
		}
		if goDirSet[d] || len(testsByDir[d]) > 0 {
			seenPkg[d] = true
			pkgDirs = append(pkgDirs, d)
		}
	}

	var lines []string
	if len(testFiles) > 0 {
		lines = append(lines, "test files: "+strings.Join(testFiles, ", "))
	} else {
		lines = append(lines, "test files: (none found for localized packages)")
	}
	lines = append(lines, "test packages: "+joinGoTestPkgs(pkgDirs))
	if len(importers) > 0 {
		lines = append(lines, "direct importers: "+joinGoTestPkgs(importers))
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return lines
}

func dirCloseness(dir string, targets []string) (int, int) {
	bestDist := math.MaxInt
	bestShared := 0
	for _, target := range targets {
		dist, shared := dirTreeDistance(dir, target)
		if dist < bestDist || (dist == bestDist && shared > bestShared) {
			bestDist = dist
			bestShared = shared
		}
	}
	if bestDist == math.MaxInt {
		return math.MaxInt, 0
	}
	return bestDist, bestShared
}

func dirTreeDistance(a, b string) (int, int) {
	as := pathSegments(a)
	bs := pathSegments(b)
	common := 0
	for common < len(as) && common < len(bs) && as[common] == bs[common] {
		common++
	}
	dist := len(as) + len(bs) - 2*common
	return dist, common
}

func pathSegments(dir string) []string {
	dir = strings.Trim(cleanRepoPath(dir), "/")
	if dir == "" {
		return nil
	}
	return strings.Split(dir, "/")
}

func passesFlatD1Gate(slices []Slice) bool {
	if len(slices) < 2 {
		return true
	}
	parallelIDs := map[string]bool{}
	stage0Parallel := 0
	for _, s := range slices {
		if s.Stage > 1 {
			return false
		}
		switch s.Role {
		case "hub":
			return false
		case "parallel":
			if s.Stage != 0 {
				return false
			}
			parallelIDs[s.ID] = true
			stage0Parallel++
		case "out-hub":
			if s.Stage != 1 {
				return false
			}
		}
	}
	if stage0Parallel < 2 {
		return false
	}
	for _, s := range slices {
		if s.Role != "parallel" {
			continue
		}
		for _, dep := range s.Deps {
			if parallelIDs[dep] {
				return false
			}
		}
	}
	return true
}

func hasDirOf(files []string, dir string) bool {
	for _, f := range files {
		if dirOf(f) == dir {
			return true
		}
	}
	return false
}

func joinGoTestPkgs(dirs []string) string {
	if len(dirs) == 0 {
		return "(none)"
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "." {
			out = append(out, ".")
		} else {
			out = append(out, "./"+d)
		}
	}
	return strings.Join(out, " ")
}

func edgeEntityDir(id string) string {
	id = strings.TrimSpace(id)
	switch {
	case strings.HasPrefix(id, "module:"):
		return cleanRepoPath(strings.TrimPrefix(id, "module:"))
	case strings.HasPrefix(id, "file:"):
		return dirOf(cleanRepoPath(strings.TrimPrefix(id, "file:")))
	default:
		p := cleanRepoPath(id)
		if p == "" {
			return ""
		}
		if strings.HasSuffix(p, ".go") || isCodeFile(p) {
			return dirOf(p)
		}
		return p
	}
}

func tightlyCoupled(files []string, adj map[string]map[string]int, rawHubs []string) bool {
	pkgs := map[string]bool{}
	for _, f := range files {
		pkgs[dirOf(f)] = true
	}
	if len(pkgs) <= 1 {
		return true
	}
	totalW, crossW := 0, 0
	internalW := map[string]int{}
	for _, f := range files {
		for n, w := range adj[f] {
			if f >= n {
				continue
			}
			totalW += w
			if dirOf(f) == dirOf(n) {
				internalW[dirOf(f)] += w
			} else {
				crossW += w
			}
		}
	}
	if len(pkgs) == 2 {
		if totalW == 0 || crossW == 0 {
			return false
		}
		if float64(crossW)/float64(totalW) <= sparseCutRatio {
			bothInternallyCoupled := true
			for p := range pkgs {
				if internalW[p] == 0 {
					bothInternallyCoupled = false
				}
			}
			if bothInternallyCoupled {
				return false
			}
		}
		return true
	}
	if totalW == 0 {
		return false
	}
	hubSet := map[string]bool{}
	for _, h := range rawHubs {
		hubSet[h] = true
	}
	var nonHubs []string
	for _, f := range files {
		if !hubSet[f] {
			nonHubs = append(nonHubs, f)
		}
	}
	qFiles := files
	if len(nonHubs) >= 2 && hasAnyEdge(nonHubs, adj) {
		qFiles = nonHubs
	}
	if modularityByPackage(qFiles, adj) >= lowModularityQ {
		return false
	}
	return !hasSparseBridgeCut(files, adj)
}

func hasAnyEdge(files []string, adj map[string]map[string]int) bool {
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	for _, f := range files {
		for n := range adj[f] {
			if set[n] {
				return true
			}
		}
	}
	return false
}

func modularityByPackage(files []string, adj map[string]map[string]int) float64 {
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	deg := make(map[string]float64, len(files))
	for _, f := range files {
		for n, w := range adj[f] {
			if set[n] {
				deg[f] += float64(w)
			}
		}
	}
	var total float64
	for _, d := range deg {
		total += d
	}
	if total == 0 {
		return 0
	}
	m := total / 2
	commDeg := map[string]float64{}
	commIn := map[string]float64{}
	for _, f := range files {
		p := dirOf(f)
		commDeg[p] += deg[f]
		for n, w := range adj[f] {
			if f < n && set[n] && dirOf(n) == p {
				commIn[p] += float64(w)
			}
		}
	}
	var q float64
	for p, d := range commDeg {
		q += commIn[p]/m - (d/(2*m))*(d/(2*m))
	}
	return q
}

func hasSparseBridgeCut(files []string, adj map[string]map[string]int) bool {
	if len(files) == 0 {
		return true
	}
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	seen := map[string]bool{}
	components := 0
	for _, start := range files {
		if seen[start] {
			continue
		}
		components++
		stack := []string{start}
		seen[start] = true
		for len(stack) > 0 {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for n := range adj[f] {
				if set[n] && !seen[n] {
					seen[n] = true
					stack = append(stack, n)
				}
			}
		}
	}
	if components > 1 {
		return true
	}
	disc := map[string]int{}
	low := map[string]int{}
	visited := map[string]bool{}
	timer := 0
	bridge := false
	var dfs func(string, string)
	dfs = func(u, parent string) {
		if bridge {
			return
		}
		visited[u] = true
		timer++
		disc[u] = timer
		low[u] = timer
		var nbrs []string
		for n := range adj[u] {
			if set[n] {
				nbrs = append(nbrs, n)
			}
		}
		sort.Strings(nbrs)
		for _, v := range nbrs {
			if !visited[v] {
				dfs(v, u)
				if low[v] < low[u] {
					low[u] = low[v]
				}
				if low[v] > disc[u] {
					bridge = true
					return
				}
			} else if v != parent && disc[v] < low[u] {
				low[u] = disc[v]
			}
		}
	}
	dfs(files[0], "")
	return bridge
}

func classifyHubs(hubs, files []string, adj map[string]map[string]int, dirDeps map[string]map[string]bool, force bool) ([]string, []string) {
	if force {
		return sortedStrings(hubs), nil
	}
	var inHubs, outHubs []string
	for _, h := range hubs {
		nbrPkgs := map[string]bool{}
		for n := range adj[h] {
			if dirOf(n) != dirOf(h) {
				nbrPkgs[dirOf(n)] = true
			}
		}
		inPkgs := map[string]bool{}
		for _, f := range files {
			if f == h {
				continue
			}
			if dirDeps[f][h] && dirOf(f) != dirOf(h) {
				inPkgs[dirOf(f)] = true
			}
		}
		if isEntrypoint(h) && len(inPkgs) < 2 && len(adj[h]) > 0 {
			outHubs = append(outHubs, h)
			continue
		}
		if len(nbrPkgs) >= 2 || len(inPkgs) >= 2 {
			inHubs = append(inHubs, h)
		}
	}
	return sortedStrings(inHubs), sortedStrings(outHubs)
}

func isEntrypoint(p string) bool {
	base := filepath.Base(p)
	switch base {
	case "main.go", "main.py", "main.ts", "main.js", "index.ts", "index.js":
		return true
	}
	return strings.HasPrefix(p, "cmd/") || strings.Contains(p, "/cmd/")
}

func capParallelGroups(groups [][]string, adj map[string]map[string]int, max int) [][]string {
	if max < 1 {
		max = 1
	}
	out := make([][]string, len(groups))
	for i, g := range groups {
		out[i] = append([]string(nil), g...)
	}
	for len(out) > max {
		victim := 0
		for i := 1; i < len(out); i++ {
			if groupLess(out[i], out[victim]) {
				victim = i
			}
		}
		partner := -1
		bestW := -1
		for j := range out {
			if j == victim {
				continue
			}
			w := crossWeight(out[victim], out[j], adj)
			if partner == -1 || w > bestW || (w == bestW && groupLess(out[j], out[partner])) {
				partner = j
				bestW = w
			}
		}
		if partner == -1 {
			break
		}
		merged := sortedStrings(append(append([]string(nil), out[partner]...), out[victim]...))
		out[partner] = merged
		out = append(out[:victim], out[victim+1:]...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return strings.Join(out[i], ",") < strings.Join(out[j], ",")
	})
	return out
}

func crossWeight(a, b []string, adj map[string]map[string]int) int {
	set := make(map[string]bool, len(b))
	for _, f := range b {
		set[f] = true
	}
	total := 0
	for _, f := range a {
		for n, w := range adj[f] {
			if set[n] {
				total += w
			}
		}
	}
	return total
}

func groupLess(a, b []string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	ja, jb := strings.Join(a, ","), strings.Join(b, ",")
	return ja < jb
}

func filterCandidatePaths(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range paths {
		p := cleanRepoPath(raw)
		if p == "" || seen[p] || isNoisePath(p) || !isCodeFile(p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func candidateFiles(cf *initproj.ContextFile, explicit []string) []string {
	if len(explicit) > 0 {
		return filterCandidatePaths(explicit)
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if p == "" || seen[p] || isNoisePath(p) || !isCodeFile(p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		for _, e := range cf.Entities {
			if strings.HasPrefix(e.ID, "file:") {
				p := cleanRepoPath(strings.TrimPrefix(e.ID, "file:"))
				if p != "" && !seen[p] && !isNoisePath(p) && isCodeFile(p) {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func expandOneHopCandidates(cf *initproj.ContextFile, sf *initproj.SymbolsFile, candidates []string, maxFiles int) []string {
	if cf == nil || len(candidates) == 0 {
		return candidates
	}
	if maxFiles < 1 {
		maxFiles = defaultTaskMaxFiles
	}
	orig := make(map[string]bool, len(candidates))
	emitted := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		p := cleanRepoPath(raw)
		if p == "" || emitted[p] {
			continue
		}
		orig[p] = true
		emitted[p] = true
		out = append(out, p)
	}
	if len(out) >= maxFiles {
		return sortedStrings(out)
	}
	allByDir := map[string][]string{}
	for _, f := range cf.Files {
		p := cleanRepoPath(f.Path)
		if isCodeFile(p) {
			allByDir[dirOf(p)] = append(allByDir[dirOf(p)], p)
		}
	}
	add := func(p string) {
		p = cleanRepoPath(p)
		if p == "" || emitted[p] || !isCodeFile(p) || len(out) >= maxFiles {
			return
		}
		emitted[p] = true
		out = append(out, p)
	}
	idPath := func(id string) string {
		if strings.HasPrefix(id, "file:") {
			return strings.TrimPrefix(id, "file:")
		}
		return id
	}
	handleEdge := func(fromID, toID string) {
		_, fromOrig := entityFile(fromID, orig)
		_, toOrig := entityFile(toID, orig)
		if fromOrig && !toOrig {
			if strings.HasPrefix(toID, "module:") {
				dir := strings.TrimPrefix(toID, "module:")
				for _, p := range allByDir[dir] {
					add(p)
				}
			} else if !strings.HasPrefix(toID, "module:") {
				add(idPath(toID))
			}
		} else if toOrig && !fromOrig {
			add(idPath(fromID))
		}
	}
	for _, e := range cf.Edges {
		handleEdge(e.FromID, e.ToID)
	}
	if sf != nil {
		for _, e := range sf.Edges {
			from, to := cleanRepoPath(e.FromFile), cleanRepoPath(e.ToFile)
			if orig[from] && !orig[to] {
				add(to)
			} else if orig[to] && !orig[from] {
				add(from)
			}
		}
	}
	return sortedStrings(out)
}

// taskScopedCandidates ranks task-relevant Go packages, excludes noise files,
// and returns full package-directory file sets for the relevant packages.
func taskScopedCandidates(cf *initproj.ContextFile, sf *initproj.SymbolsFile, task string, maxFiles int) []string {
	if maxFiles < 1 {
		maxFiles = defaultTaskMaxFiles
	}
	scores := localizeTaskPackages(cf, sf, task)
	if len(scores) > 0 {
		return filesFromPackageScores(scores, maxFiles)
	}
	all := candidateFiles(cf, nil)
	if len(all) > maxFiles {
		all = all[:maxFiles]
	}
	return all
}

func cleanRepoPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
	p = strings.TrimPrefix(p, "./")
	if p == "." {
		return ""
	}
	return p
}

func entityFile(id string, files map[string]bool) (string, bool) {
	if strings.HasPrefix(id, "file:") {
		p := cleanRepoPath(strings.TrimPrefix(id, "file:"))
		if files[p] {
			return p, true
		}
		return "", false
	}
	p := cleanRepoPath(id)
	if p != "" && files[p] {
		return p, true
	}
	return "", false
}

func relationWeight(rel string) int {
	switch rel {
	case "imports", "calls":
		return 2
	default:
		return 1
	}
}

func findHubs(files []string, adj map[string]map[string]int) []string {
	if len(files) == 0 {
		return nil
	}
	deg := make(map[string]float64, len(files))
	var sum float64
	for _, f := range files {
		for _, w := range adj[f] {
			deg[f] += float64(w)
		}
		sum += deg[f]
	}
	mean := sum / float64(len(files))
	var variance float64
	for _, f := range files {
		d := deg[f] - mean
		variance += d * d
	}
	threshold := mean + math.Sqrt(variance/float64(len(files)))
	if threshold < hubThreshold {
		threshold = hubThreshold
	}
	order := append([]string(nil), files...)
	sort.Slice(order, func(i, j int) bool {
		if deg[order[i]] != deg[order[j]] {
			return deg[order[i]] > deg[order[j]]
		}
		return order[i] < order[j]
	})
	maxHubs := len(files) / 3
	if maxHubs < 1 {
		maxHubs = 1
	}
	var hubs []string
	for _, f := range order {
		if len(hubs) >= maxHubs || deg[f] < threshold {
			break
		}
		hubs = append(hubs, f)
	}
	return hubs
}

// partitionCommunities groups non-hub files into deterministic low-coupling
// communities: isolated files by package, then connected components split by
// package directory, capped by maxFilesPerSlice.
func partitionCommunities(files []string, adj map[string]map[string]int) [][]string {
	if len(files) == 0 {
		return nil
	}
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	nonHubDeg := func(f string) int {
		d := 0
		for n := range adj[f] {
			if set[n] {
				d++
			}
		}
		return d
	}
	var groups [][]string
	isoByDir := map[string][]string{}
	for _, f := range files {
		if nonHubDeg(f) == 0 {
			d := dirOf(f)
			isoByDir[d] = append(isoByDir[d], f)
		}
	}
	var dirs []string
	for d := range isoByDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		groups = append(groups, sortedStrings(isoByDir[d]))
	}

	seen := map[string]bool{}
	for _, start := range files {
		if seen[start] || nonHubDeg(start) == 0 {
			continue
		}
		stack := []string{start}
		seen[start] = true
		var comp []string
		for len(stack) > 0 {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			comp = append(comp, f)
			var nbrs []string
			for n := range adj[f] {
				if set[n] && !seen[n] {
					nbrs = append(nbrs, n)
				}
			}
			sort.Strings(nbrs)
			for _, n := range nbrs {
				seen[n] = true
				stack = append(stack, n)
			}
		}
		byDir := map[string][]string{}
		for _, f := range comp {
			d := dirOf(f)
			byDir[d] = append(byDir[d], f)
		}
		dirs := make([]string, 0, len(byDir))
		for d := range byDir {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		for _, d := range dirs {
			groups = append(groups, sortedStrings(byDir[d]))
		}
	}

	var out [][]string
	for _, g := range groups {
		for len(g) > maxFilesPerSlice {
			out = append(out, append([]string(nil), g[:maxFilesPerSlice]...))
			g = g[maxFilesPerSlice:]
		}
		if len(g) > 0 {
			out = append(out, append([]string(nil), g...))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return strings.Join(out[i], ",") < strings.Join(out[j], ",")
	})
	return out
}

// stronglyConnected labels nodes with deterministic SCC ids (Kosaraju).
func stronglyConnected(n int, edges [][]int) []int {
	comp := make([]int, n)
	for i := range comp {
		comp[i] = -1
	}
	rev := make([][]int, n)
	for u, list := range edges {
		for _, v := range list {
			rev[v] = append(rev[v], u)
		}
	}
	seen := make([]bool, n)
	var order []int
	var dfs1 func(int)
	dfs1 = func(u int) {
		seen[u] = true
		for _, v := range edges[u] {
			if !seen[v] {
				dfs1(v)
			}
		}
		order = append(order, u)
	}
	for i := 0; i < n; i++ {
		if !seen[i] {
			dfs1(i)
		}
	}
	id := 0
	var dfs2 func(int)
	dfs2 = func(u int) {
		comp[u] = id
		for _, v := range rev[u] {
			if comp[v] < 0 {
				dfs2(v)
			}
		}
	}
	for i := n - 1; i >= 0; i-- {
		u := order[i]
		if comp[u] < 0 {
			dfs2(u)
			id++
		}
	}
	return comp
}

func stageLevels(n int, deps []map[int]bool, maxParallel int) []int {
	level := make([]int, n)
	state := make([]int, n)
	var visit func(int) int
	visit = func(i int) int {
		if state[i] == 2 {
			return level[i]
		}
		if state[i] == 1 {
			return level[i]
		}
		state[i] = 1
		max := -1
		list := make([]int, 0, len(deps[i]))
		for d := range deps[i] {
			list = append(list, d)
		}
		sort.Ints(list)
		for _, d := range list {
			if s := visit(d); s > max {
				max = s
			}
		}
		if max < 0 {
			level[i] = 0
		} else {
			level[i] = max + 1
		}
		state[i] = 2
		return level[i]
	}
	for i := 0; i < n; i++ {
		visit(i)
	}

	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if level[a] != level[b] {
			return level[a] < level[b]
		}
		return a < b
	})
	stage := make([]int, n)
	used := map[int]int{}
	for _, i := range order {
		base := 0
		for d := range deps[i] {
			if s := stage[d] + 1; s > base {
				base = s
			}
		}
		if level[i] > base {
			base = level[i]
		}
		st := base
		for used[st] >= maxParallel {
			st++
		}
		stage[i] = st
		used[st]++
	}
	return stage
}

func symbolsFor(files []string, byFile map[string][]state.Symbol) []SymbolRef {
	var out []SymbolRef
	for _, f := range files {
		for _, s := range byFile[f] {
			out = append(out, SymbolRef{File: f, Name: s.Name, Kind: s.Kind, Line: s.StartLine})
			if len(out) >= maxSymbolsSlice {
				return out
			}
		}
	}
	return out
}

func interfacesFor(fi int, files []string, dirDeps map[string]map[string]bool, finalDeps []map[int]bool, fileFinal map[string]int, ids []string) []string {
	targetsByDep := map[int]map[string]bool{}
	for _, from := range files {
		for to := range dirDeps[from] {
			tf, ok := fileFinal[to]
			if !ok || tf == fi || !finalDeps[fi][tf] {
				continue
			}
			if targetsByDep[tf] == nil {
				targetsByDep[tf] = map[string]bool{}
			}
			targetsByDep[tf][to] = true
		}
	}
	var depIdx []int
	for tf := range finalDeps[fi] {
		depIdx = append(depIdx, tf)
	}
	sort.Slice(depIdx, func(i, j int) bool { return ids[depIdx[i]] < ids[depIdx[j]] })
	var out []string
	for _, tf := range depIdx {
		targets := sortedStrings(mapKeys(targetsByDep[tf]))
		if len(targets) == 0 {
			out = append(out, fmt.Sprintf("depends on %s", ids[tf]))
			continue
		}
		for _, target := range targets {
			out = append(out, fmt.Sprintf("depends on %s: %s", ids[tf], target))
		}
	}
	if len(out) > maxInterfaces {
		out = out[:maxInterfaces]
	}
	return out
}

func mapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func dirSet(files []string) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		out[dirOf(f)] = true
	}
	return out
}

func removeFilesInDirs(files []string, dirs map[string]bool) []string {
	if len(dirs) == 0 {
		return files
	}
	var out []string
	for _, f := range files {
		if dirs[dirOf(f)] {
			continue
		}
		out = append(out, f)
	}
	return sortedStrings(out)
}

func dirsOfFiles(files []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		d := dirOf(f)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

func expandFilesToPackageDirs(files []string, byDir map[string][]string) []string {
	if len(files) == 0 {
		return nil
	}
	seenFull := map[string]bool{}
	var out []string
	for _, f := range files {
		d := dirOf(f)
		if full := byDir[d]; len(full) > 0 {
			if !seenFull[d] {
				seenFull[d] = true
				out = append(out, full...)
			}
			continue
		}
		out = append(out, f)
	}
	return sortedStrings(out)
}

// mergeGroupsByDir makes package directories atomic: groups that touch the
// same package directory are merged so a package is never split across slices.
func mergeGroupsByDir(groups [][]string) [][]string {
	if len(groups) <= 1 {
		return groups
	}
	parent := make([]int, len(groups))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			if ra < rb {
				parent[rb] = ra
			} else {
				parent[ra] = rb
			}
		}
	}
	owner := map[string]int{}
	for i, g := range groups {
		for _, f := range g {
			d := dirOf(f)
			if prev, ok := owner[d]; ok {
				union(prev, i)
			} else {
				owner[d] = i
			}
		}
	}
	merged := map[int][]string{}
	for i, g := range groups {
		r := find(i)
		merged[r] = append(merged[r], g...)
	}
	out := make([][]string, 0, len(merged))
	for _, g := range merged {
		out = append(out, sortedStrings(g))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return strings.Join(out[i], ",") < strings.Join(out[j], ",")
	})
	return out
}

func inferTestCmd(files []string) string {
	dirSeen := map[string]bool{}
	var dirs []string
	for _, f := range files {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		d := dirOf(f)
		if !dirSeen[d] {
			dirSeen[d] = true
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return ""
	}
	paths := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "." {
			paths = append(paths, ".")
		} else {
			paths = append(paths, "./"+d)
		}
	}
	sort.Strings(paths)
	return "go test -count=1 " + strings.Join(paths, " ")
}

func dirOf(p string) string {
	d := filepath.ToSlash(filepath.Dir(p))
	if d == "." || d == "" {
		return "."
	}
	return d
}

func sortedStrings(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	uniq := out[:0]
	for _, s := range out {
		if len(uniq) == 0 || uniq[len(uniq)-1] != s {
			uniq = append(uniq, s)
		}
	}
	return uniq
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func splitFileList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = cleanRepoPath(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func hasLegacyPlanFlag(args []string) bool {
	legacy := map[string]bool{
		"draft": true, "dry-run": true, "task-file": true, "context": true,
		"pricing": true, "planner-model": true, "worker-model": true,
		"agent-overhead-tokens": true, "opencode-bin": true,
		"log": true, "agent": true, "project": true,
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name := strings.TrimLeft(a, "-")
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		if legacy[name] {
			return true
		}
	}
	return false
}

// CommandPlanGraph implements the deterministic `cc plan` graph partitioner.
func CommandPlanGraph(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cc plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	task := fs.String("task", "", "task text (or pass as positional argument)")
	dir := fs.String("dir", ".", "repository directory")
	out := fs.String("out", "", "write PlanDAG JSON here (default <dir>/.cc/plan.json)")
	jsonOut := fs.Bool("json", false, "print PlanDAG JSON to stdout")
	maxParallel := fs.Int("max-parallel", 4, "maximum parallel slices per stage")
	files := fs.String("files", "", "comma-separated candidate files (repo-relative)")
	all := fs.Bool("all", false, "partition the entire repository instead of task-scoped candidates")
	forceSplit := fs.Bool("force-split", false, "disable coupling gate/parallel cap and partition the entire repository")
	maxFiles := fs.Int("max-files", 20, "maximum task-scoped candidate files")
	if err := fs.Parse(reorderPlanArgs(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *maxParallel < 1 {
		fmt.Fprintln(stderr, "cc plan: --max-parallel must be >= 1")
		return 2
	}
	if *maxFiles < 1 {
		fmt.Fprintln(stderr, "cc plan: --max-files must be >= 1")
		return 2
	}
	taskText := strings.TrimSpace(*task)
	if taskText == "" {
		taskText = strings.TrimSpace(strings.Join(fs.Args(), " "))
	}
	if taskText == "" {
		taskText = "Implement the requested change"
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	cf, err := initproj.ReadContext(filepath.Join(absDir, ".cc", "context.json"))
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: read context (run cc init first): %v\n", err)
		return 1
	}
	var sf *initproj.SymbolsFile
	if s, serr := initproj.ReadSymbols(filepath.Join(absDir, ".cc", "symbols.json")); serr == nil {
		sf = s
	}
	fullRepo := *all || *forceSplit
	candidates := splitFileList(*files)
	plan, err := BuildPlanDAG(cf, sf, PlanOptions{
		Task:        taskText,
		Repo:        absDir,
		BaseSHA:     gitBaseSHA(absDir),
		Files:       candidates,
		MaxParallel: *maxParallel,
		MaxFiles:    *maxFiles,
		ForceSplit:  fullRepo,
	})
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	data = append(data, '\n')

	outPath := *out
	if outPath == "" {
		outPath = filepath.Join(absDir, ".cc", "plan.json")
	}
	if outPath == "-" {
		if _, err := stdout.Write(data); err != nil {
			return 1
		}
		return 0
	}
	if dirPath := filepath.Dir(outPath); dirPath != "." {
		if err := os.MkdirAll(dirPath, 0o755); err != nil {
			fmt.Fprintf(stderr, "cc plan: %v\n", err)
			return 1
		}
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		fmt.Fprintf(stderr, "cc plan: %v\n", err)
		return 1
	}
	if *jsonOut {
		if _, err := stdout.Write(data); err != nil {
			return 1
		}
		return 0
	}
	stages, hubs := 0, 0
	for _, s := range plan.Slices {
		if s.Stage+1 > stages {
			stages = s.Stage + 1
		}
		if s.Role == "hub" {
			hubs++
		}
	}
	fmt.Fprintf(stdout, "cc plan: %d slices, %d stages, %d hubs -> %s\n", len(plan.Slices), stages, hubs, outPath)
	return 0
}

func reorderPlanArgs(args []string) []string {
	valueFlags := map[string]bool{
		"-task": true, "--task": true, "-dir": true, "--dir": true,
		"-out": true, "--out": true, "-files": true, "--files": true,
		"-max-parallel": true, "--max-parallel": true,
		"-max-files": true, "--max-files": true,
	}
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := a
			if j := strings.IndexByte(name, '='); j >= 0 {
				name = name[:j]
			} else if valueFlags[name] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}

func gitBaseSHA(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
