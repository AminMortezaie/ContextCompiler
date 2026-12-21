// Package speccmd implements the Layer-1 deterministic Spec Compiler (cc spec).
package speccmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/compiler"
	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/llm"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// DefaultBudget is the default token budget for cc spec.
const DefaultBudget = 4000

// Options configures a deterministic spec compilation pass.
type Options struct {
	Repo         string     // repo root (default ".")
	ContextPath  string     // explicit .cc/context.json path (optional)
	Task         string     // required task description
	Budget       int        // token budget (default DefaultBudget)
	Format       string     // openspec | speckit | kiro | json (default openspec)
	UseLLM       bool       // optional Layer-2 cheap-model prose synthesis (default false)
	Model        string     // optional model override when UseLLM is true
	LLMClient    llm.Client // optional injected LLM client (for tests)
	Verify       bool       // optional Layer-2 Hybrid M5 multi-channel verifier (default false)
	VerifyModel  string     // optional model override when Verify is true
	VerifyClient llm.Client // optional injected verifier LLM client (for tests)
	Warn         io.Writer  // optional warning writer for Layer-2 fallbacks
}

// SymbolAnchor identifies one relevant code symbol in a file.
type SymbolAnchor struct {
	Name      string `json:"name"`
	Kind      string `json:"kind,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// FileAnchor is a ranked file in scope with its matched symbol anchors.
type FileAnchor struct {
	Path    string         `json:"path"`
	Reason  string         `json:"reason,omitempty"`
	Symbols []SymbolAnchor `json:"symbols,omitempty"`
}

// NewFileTarget is a brand-new source file that the task requires creating.
type NewFileTarget struct {
	Path   string `json:"path"`
	Reason string `json:"reason,omitempty"`
}

// RuleExcerpt is a budget-capped excerpt of a repo rules/constitution file.
type RuleExcerpt struct {
	Source  string `json:"source"`
	Excerpt string `json:"excerpt"`
}

// AssetLink records a coupled web asset relationship (including ?v= cache-bust refs).
type AssetLink struct {
	From      string `json:"from"`
	To        string `json:"to"`
	CacheBust string `json:"cache_bust,omitempty"`
}

// VerifyCommand is an auto-discovered runnable verification check.
type VerifyCommand struct {
	Command string `json:"command"`
	Reason  string `json:"reason"`
}

// SpecPacket is the machine-readable Layer-1 deterministic spec output.
type SpecPacket struct {
	Task            string               `json:"task"`
	Kind            string               `json:"kind"` // feature | bugfix
	Proposal        string               `json:"proposal,omitempty"`
	SynthesizedBy   string               `json:"synthesized_by,omitempty"`
	RepoRoot        string               `json:"repo_root"`
	FilesToEdit     []FileAnchor         `json:"files_to_edit"`
	NewFiles        []NewFileTarget      `json:"new_files,omitempty"`
	ReadOnlyFiles   []FileAnchor         `json:"read_only_files,omitempty"`
	Tests           []string             `json:"tests,omitempty"`
	Guardrails      []string             `json:"guardrails"`
	RepoRules       []RuleExcerpt        `json:"repo_rules,omitempty"`
	CoupledAssets   []AssetLink          `json:"coupled_assets,omitempty"`
	Callers         []string             `json:"callers,omitempty"`
	Callees         []string             `json:"callees,omitempty"`
	SurgicalContext string               `json:"surgical_context"`
	Tasks           []string             `json:"tasks"`
	Verification    []VerifyCommand      `json:"verification"`
	Budget          compiler.BudgetUsage `json:"budget_usage"`
	SelectedIDs     []string             `json:"selected_ids,omitempty"`
}

// Build loads (or auto-initializes) .cc/context.json, runs compiler.Compile,
// and assembles a token-budgeted deterministic SpecPacket ($0, no LLM calls).
func Build(ctx context.Context, opts Options) (SpecPacket, error) {
	if strings.TrimSpace(opts.Task) == "" {
		return SpecPacket{}, errors.New("task is required")
	}
	repo := opts.Repo
	if repo == "" {
		repo = "."
	}
	budget := opts.Budget
	if budget <= 0 {
		budget = DefaultBudget
	}

	ctxPath := opts.ContextPath
	explicitCtx := ctxPath != ""
	if !explicitCtx {
		ctxPath = filepath.Join(repo, ".cc", "context.json")
	}

	if _, err := os.Stat(ctxPath); errors.Is(err, os.ErrNotExist) && !explicitCtx {
		if err := initproj.Run(ctx, repo, initproj.Options{
			Out:         filepath.Dir(ctxPath),
			NoSummarize: true,
		}); err != nil {
			return SpecPacket{}, fmt.Errorf("auto-init %s: %w", repo, err)
		}
	}

	cf, err := initproj.ReadContext(ctxPath)
	if err != nil {
		return SpecPacket{}, err
	}
	repoRoot := cf.Root
	if repoRoot == "" {
		if abs, aerr := filepath.Abs(repo); aerr == nil {
			repoRoot = abs
		} else {
			repoRoot = repo
		}
	}

	var symbols []state.Symbol
	var symEdges []state.SymbolEdge
	if sf, serr := initproj.ReadSymbols(filepath.Join(filepath.Dir(ctxPath), "symbols.json")); serr == nil {
		symbols = sf.Symbols
		symEdges = sf.Edges
	}

	// Cap repo constitution / standing rules at <=15% of total budget.
	rulesBudget := budget * 15 / 100
	if rulesBudget > 600 {
		rulesBudget = 600
	}
	rules := loadRepoRules(repoRoot, rulesBudget)
	rulesTokens := 0
	for _, r := range rules {
		rulesTokens += tokens.Estimate(r.Source) + tokens.Estimate(r.Excerpt)
	}

	// Reserve framing budget for metadata, anchors, asset chain, and verify contract.
	framingReserve := budget * 20 / 100
	if framingReserve < 180 {
		framingReserve = 180
	}
	if framingReserve > 700 {
		framingReserve = 700
	}
	compileBudget := budget - rulesTokens - framingReserve
	if compileBudget < budget/2 {
		compileBudget = budget / 2
	}
	if compileBudget < 80 {
		compileBudget = max(budget/2, 40)
	}

	contract := compiler.BuildContextContract(opts.Task)
	compRes := compiler.Compile(cf.Entities, contract, compiler.Options{
		TokenBudget: compileBudget,
		Graph:       memory.NewStaticGraph(cf.Entities, cf.Edges),
		Handle:      memory.InlineHandle,
		RepoRoot:    repoRoot,
		Symbols:     symbols,
		SymbolEdges: symEdges,
		Context:     ctx,
	})

	auditReason := make(map[string]string, len(compRes.Audit))
	auditScore := make(map[string]float64, len(compRes.Audit))
	for _, a := range compRes.Audit {
		if a.Action == "include" {
			if a.Reason != "" {
				auditReason[a.ID] = a.Reason
			}
			if a.Score > auditScore[a.ID] {
				auditScore[a.ID] = a.Score
			}
		}
	}

	symByFile := make(map[string][]state.Symbol)
	for _, s := range symbols {
		if s.File != "" && s.StartLine > 0 && s.EndLine >= s.StartLine {
			symByFile[s.File] = append(symByFile[s.File], s)
		}
	}

	allowDocs := taskMentionsDocsOrSkills(opts.Task)
	allowNonProd := taskMentionsNonProd(opts.Task)
	errorStringsByFile := collectErrorStrings(cf)
	errorMatches := make(map[string]float64)
	for rel, strs := range errorStringsByFile {
		if isTestFile(rel) || (!allowDocs && isNonCodeDocOrSkill(rel)) || (!allowNonProd && isNonProductionPath(rel)) {
			continue
		}
		if s := errorStringMatchScore(opts.Task, strs); s > 0 {
			errorMatches[rel] = s
		}
	}
	allSrcFiles := collectSourceFiles(cf, allowNonProd)
	allTestFiles := collectTestFiles(cf)
	graphFiles := append(append([]string{}, allSrcFiles...), allTestFiles...)
	manifest, flowGraph, coChangeGraph := LoadOrBuildRepoSignals(ctx, repoRoot, filepath.Dir(ctxPath), graphFiles)

	type rankedFile struct {
		rel   string
		id    string
		score float64
		order int
	}
	var srcRanked, testRanked []rankedFile
	rankedSeen := make(map[string]bool)
	for idx, id := range compRes.SelectedIDs {
		if !strings.HasPrefix(id, "file:") {
			continue
		}
		rel := filepath.ToSlash(strings.TrimPrefix(id, "file:"))
		if !allowDocs && isNonCodeDocOrSkill(rel) {
			continue
		}
		if !allowNonProd && isNonProductionPath(rel) {
			continue
		}
		score := auditScore[id]
		if !isTestFile(rel) && manifest.StatusFor(rel) == SurfaceLowActivity {
			score *= 0.5
		}
		if s := errorMatches[rel]; s > 0 {
			score += errorStringSeedBoost * s
		}
		rf := rankedFile{rel: rel, id: id, score: score, order: idx}
		rankedSeen[rel] = true
		if isTestFile(rel) {
			testRanked = append(testRanked, rf)
		} else {
			srcRanked = append(srcRanked, rf)
		}
	}
	for rel, s := range errorMatches {
		if rankedSeen[rel] {
			continue
		}
		id := "file:" + rel
		if auditReason[id] == "" {
			auditReason[id] = "error-string-match"
		}
		srcRanked = append(srcRanked, rankedFile{rel: rel, id: id, score: errorStringSeedBoost * s})
	}
	sortRanked := func(s []rankedFile) {
		sort.SliceStable(s, func(i, j int) bool {
			if s[i].score != s[j].score {
				return s[i].score > s[j].score
			}
			return s[i].order < s[j].order
		})
	}
	sortRanked(srcRanked)
	sortRanked(testRanked)

	const (
		maxEditTargets = 5
		maxReadOnly    = 5
	)
	editCut := len(srcRanked)
	if editCut > maxEditTargets {
		editCut = maxEditTargets
	}
	if len(testRanked) > 6 {
		testRanked = testRanked[:6]
	}

	filesToEdit := make([]FileAnchor, 0, editCut)
	editSet := make(map[string]bool, editCut)
	for _, rf := range srcRanked[:editCut] {
		editSet[rf.rel] = true
		filesToEdit = append(filesToEdit, FileAnchor{
			Path:    rf.rel,
			Reason:  auditReason[rf.id],
			Symbols: pickSymbolAnchors(symByFile[rf.rel], contract.Keywords, 4),
		})
	}

	readOnlyFiles := make([]FileAnchor, 0, maxReadOnly)
	roSet := make(map[string]bool, maxReadOnly)
	addRO := func(rel, reason string) {
		rel = filepath.ToSlash(rel)
		if rel == "" || editSet[rel] || roSet[rel] || len(readOnlyFiles) >= maxReadOnly {
			return
		}
		if !allowNonProd && isNonProductionPath(rel) {
			return
		}
		if manifest.StatusFor(rel) == SurfaceLowActivity {
			return
		}
		roSet[rel] = true
		readOnlyFiles = append(readOnlyFiles, FileAnchor{
			Path:    rel,
			Reason:  reason,
			Symbols: pickSymbolAnchors(symByFile[rel], contract.Keywords, 2),
		})
	}
	// Prefer 1-hop import and HTTP flow neighbors of Edit Targets, then next ranked files.
	for _, ef := range filesToEdit {
		for _, nb := range flowGraph.FEToBE[ef.Path] {
			addRO(nb, "http-flow")
		}
		for _, nb := range flowGraph.BEToFE[ef.Path] {
			addRO(nb, "http-flow")
		}
		for _, nb := range flowGraph.Imports[ef.Path] {
			addRO(nb, "1-hop-import")
		}
	}
	for _, rf := range srcRanked[editCut:] {
		addRO(rf.rel, auditReason[rf.id])
	}

	selectedTests := make([]string, 0, len(testRanked))
	for _, rf := range testRanked {
		selectedTests = append(selectedTests, rf.rel)
	}
	filesToEdit = filterDefaultCodeAnchors(filesToEdit, allowDocs, allowNonProd, 0)

	const maxVerifyFallbackEditTargets = 3
	var newFiles []NewFileTarget
	if opts.Verify {
		verifySrcFiles := allSrcFiles
		if !allowDocs || !allowNonProd {
			filtered := make([]string, 0, len(allSrcFiles))
			for _, f := range allSrcFiles {
				if !isForbiddenEditTargetForTask(f, allowDocs, allowNonProd) {
					filtered = append(filtered, f)
				}
			}
			verifySrcFiles = filtered
		}
		ccRankedPaths := make([]string, 0, len(srcRanked))
		for _, rf := range srcRanked {
			ccRankedPaths = append(ccRankedPaths, rf.rel)
		}
		if vres, ok := runHybridVerifyWithErrorStrings(ctx, repoRoot, opts.Task, verifySrcFiles, allTestFiles, ccRankedPaths, manifest, flowGraph, coChangeGraph, symByFile, errorStringsByFile, contract.Keywords, opts); ok {
			filesToEdit, readOnlyFiles = refineVerifiedEdits(vres.Edit, vres.ReadOnly, allowDocs, allowNonProd)
			newFiles = vres.NewFiles
			if len(filesToEdit) == 0 && len(newFiles) == 0 {
				filesToEdit = consensusFallbackAnchors(opts.Task, ccRankedPaths, verifySrcFiles, manifest, flowGraph, coChangeGraph, allowDocs, allowNonProd, maxVerifyFallbackEditTargets, auditReason, symByFile, contract.Keywords, errorMatches)
			}
		} else if fb := consensusFallbackAnchors(opts.Task, ccRankedPaths, verifySrcFiles, manifest, flowGraph, coChangeGraph, allowDocs, allowNonProd, maxVerifyFallbackEditTargets, auditReason, symByFile, contract.Keywords, errorMatches); len(fb) > 0 {
			filesToEdit = fb
		} else {
			filesToEdit = filterDefaultCodeAnchors(filesToEdit, allowDocs, allowNonProd, maxVerifyFallbackEditTargets)
		}
	}

	surgicalCtx, keptEdit, keptRO := packTieredContext(repoRoot, filesToEdit, readOnlyFiles, symByFile, contract.Keywords, compileBudget)
	if surgicalCtx != "" {
		filesToEdit = keptEdit
		readOnlyFiles = keptRO
	} else if len(newFiles) == 0 {
		surgicalCtx = strings.TrimSpace(compRes.Context)
	}

	editPaths := make([]string, 0, len(filesToEdit))
	for _, f := range filesToEdit {
		editPaths = append(editPaths, f.Path)
	}
	langTests := filterTestsByEditLang(editPaths, selectedTests)

	webScope := primaryWebScope(filesToEdit)
	coupled := traceCoupledAssets(repoRoot, webScope, cf)
	callers, callees := collectSymbolNeighbors(filesToEdit, symEdges)
	allTests := discoverTests(editPaths, langTests, cf, symEdges)
	verify := buildVerificationContract(repoRoot, editPaths, webScope, allTests)
	kind := inferTaskKind(opts.Task)
	guardrails := buildGuardrails(coupled)
	tasks := buildDeterministicTasks(filesToEdit, newFiles, coupled, verify)

	pkt := SpecPacket{
		Task:            strings.TrimSpace(opts.Task),
		Kind:            kind,
		RepoRoot:        repoRoot,
		FilesToEdit:     filesToEdit,
		NewFiles:        newFiles,
		ReadOnlyFiles:   readOnlyFiles,
		Tests:           allTests,
		Guardrails:      guardrails,
		RepoRules:       rules,
		CoupledAssets:   coupled,
		Callers:         callers,
		Callees:         callees,
		SurgicalContext: surgicalCtx,
		Tasks:           tasks,
		Verification:    verify,
		SelectedIDs:     compRes.SelectedIDs,
	}

	if opts.UseLLM {
		synthesizeLayer2(ctx, &pkt, opts)
	}
	enforceBudget(&pkt, budget)
	pkt.Budget = compiler.BudgetUsage{
		TokenBudget: budget,
		TokensUsed:  tokens.Estimate(renderOpenSpec(pkt)),
	}
	return pkt, nil
}

func inferTaskKind(task string) string {
	lower := strings.ToLower(task)
	for _, kw := range []string{
		"fix", "bug", "broken", "flash", "jump", "crash", "error", "regression",
		"stop ", "prevent", "wrong", "fail", "instead of", "missing",
		"also matches", "not cached", "overflow", "stuck", "duplicate", "incorrect",
	} {
		if strings.Contains(lower, kw) {
			return "bugfix"
		}
	}
	return "feature"
}

// primaryWebScope returns web-asset files that are genuinely primary to the task
// (in the top 4 ranked files, or when web assets are at least half of FilesToEdit).
// This prevents a low-ranked incidental .js/.html file on a backend task from
// emitting spurious node --check or ?v= cache-bust checklists.
func primaryWebScope(files []FileAnchor) []string {
	if len(files) == 0 {
		return nil
	}
	webCount := 0
	for _, f := range files {
		if isWebAsset(f.Path) {
			webCount++
		}
	}
	majorityWeb := webCount*2 >= len(files)
	limit := 4
	if majorityWeb || len(files) < limit {
		limit = len(files)
	}
	var out []string
	for i := 0; i < limit; i++ {
		if isWebAsset(files[i].Path) {
			out = append(out, files[i].Path)
		}
	}
	return out
}

func isTestFile(rel string) bool {
	slash := filepath.ToSlash(rel)
	lower := strings.ToLower(slash)
	origBase := path.Base(slash)
	base := strings.ToLower(origBase)
	if strings.HasSuffix(base, ".java") {
		if strings.Contains(lower, "/src/test/") || strings.HasPrefix(lower, "src/test/") ||
			strings.Contains(lower, "/tests/") || strings.HasPrefix(lower, "tests/") ||
			strings.Contains(lower, "/test/") || strings.HasPrefix(lower, "test/") {
			return true
		}
		return isJavaTestFilename(origBase)
	}
	if strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasSuffix(base, ".spec.ts") {
		return true
	}
	return strings.HasPrefix(lower, "tests/") || strings.Contains(lower, "/tests/") || strings.Contains(lower, "/__tests__/")
}

func isJavaTestFilename(base string) bool {
	for _, suf := range []string{"Test.java", "Tests.java", "TestCase.java", "IT.java", "ITCase.java", "Spec.java"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	if strings.HasPrefix(base, "Test") && strings.HasSuffix(base, ".java") {
		rest := strings.TrimSuffix(strings.TrimPrefix(base, "Test"), ".java")
		return rest != "" && rest[0] >= 'A' && rest[0] <= 'Z'
	}
	return false
}

func collectTestFiles(cf *initproj.ContextFile) []string {
	seen := make(map[string]bool)
	var out []string
	for _, fi := range cf.Files {
		p := filepath.ToSlash(fi.Path)
		if p != "" && isTestFile(p) && !isFixturePath(p) && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// pairTestToSource maps a test path onto its production source file when that
// file exists in srcSet (test_foo.py -> foo.py, foo_test.go -> foo.go,
// FooTest.java / src/test/java -> Foo.java under src/main/java).
func pairTestToSource(testRel string, srcSet map[string]bool) string {
	testRel = filepath.ToSlash(strings.TrimSpace(testRel))
	if testRel == "" || len(srcSet) == 0 {
		return ""
	}
	base := path.Base(testRel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	lowStem := strings.ToLower(stem)
	prodStem := ""
	switch {
	case strings.HasPrefix(lowStem, "test_"):
		prodStem = stem[len("test_"):]
	case strings.HasSuffix(lowStem, "_test"):
		prodStem = stem[:len(stem)-len("_test")]
	case strings.HasSuffix(lowStem, ".test"):
		prodStem = stem[:len(stem)-len(".test")]
	case strings.HasSuffix(lowStem, ".spec"):
		prodStem = stem[:len(stem)-len(".spec")]
	case strings.HasSuffix(stem, "Tests"):
		prodStem = strings.TrimSuffix(stem, "Tests")
	case strings.HasSuffix(stem, "Test"):
		prodStem = strings.TrimSuffix(stem, "Test")
	case strings.HasPrefix(stem, "Test") && len(stem) > 4 && stem[4] >= 'A' && stem[4] <= 'Z':
		prodStem = stem[4:]
	}
	if prodStem == "" {
		return ""
	}
	prodBase := prodStem + ext
	var cands []string
	add := func(p string) {
		p = filepath.ToSlash(p)
		if p != "" && srcSet[p] {
			cands = append(cands, p)
		}
	}
	add(path.Join(path.Dir(testRel), prodBase))
	rewritten := testRel
	rewritten = strings.Replace(rewritten, "/src/test/java/", "/src/main/java/", 1)
	if strings.HasPrefix(rewritten, "src/test/java/") {
		rewritten = "src/main/java/" + strings.TrimPrefix(rewritten, "src/test/java/")
	}
	if rewritten != testRel {
		add(path.Join(path.Dir(rewritten), prodBase))
	}
	if strings.Contains(testRel, "/tests/") || strings.HasPrefix(testRel, "tests/") {
		add(prodBase)
		trimmed := strings.Replace(testRel, "/tests/", "/", 1)
		if strings.HasPrefix(testRel, "tests/") {
			trimmed = strings.TrimPrefix(testRel, "tests/")
		}
		add(path.Join(path.Dir(trimmed), prodBase))
	}
	if len(cands) == 1 {
		return cands[0]
	}
	if len(cands) > 1 {
		sort.Strings(cands)
		return cands[0]
	}
	var matches []string
	want := strings.ToLower(prodBase)
	for p := range srcSet {
		if strings.ToLower(path.Base(p)) == want {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		testTop := testRel
		if i := strings.IndexByte(testRel, '/'); i > 0 {
			testTop = testRel[:i]
		}
		for _, m := range matches {
			if strings.HasPrefix(m, testTop+"/") {
				return m
			}
		}
		return matches[0]
	}
	return ""
}

func testsMentionedInTask(task string, testFiles []string) []string {
	if task == "" || len(testFiles) == 0 {
		return nil
	}
	lowTask := strings.ToLower(task)
	var out []string
	for _, t := range testFiles {
		base := path.Base(t)
		stem := strings.TrimSuffix(base, path.Ext(base))
		if strings.Contains(lowTask, strings.ToLower(base)) || (len(stem) >= 4 && strings.Contains(lowTask, strings.ToLower(stem))) {
			out = append(out, t)
		}
	}
	return out
}

func pickSymbolAnchors(fileSyms []state.Symbol, keywords []string, limit int) []SymbolAnchor {
	if len(fileSyms) == 0 || limit <= 0 {
		return nil
	}
	kws := make([]string, 0, len(keywords))
	for _, k := range keywords {
		k = strings.ToLower(strings.TrimSpace(k))
		if len(k) >= 2 {
			kws = append(kws, k)
		}
	}
	type scored struct {
		sym   state.Symbol
		score int
	}
	ranked := make([]scored, 0, len(fileSyms))
	for _, s := range fileSyms {
		name := strings.ToLower(s.Name)
		sc := 0
		for _, kw := range kws {
			if name == kw {
				sc += 4
			} else if strings.Contains(name, kw) {
				sc += 2
			}
		}
		ranked = append(ranked, scored{sym: s, score: sc})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].sym.StartLine < ranked[j].sym.StartLine
	})

	out := make([]SymbolAnchor, 0, limit)
	for _, r := range ranked {
		if len(out) >= limit {
			break
		}
		if r.score == 0 && len(out) >= 2 {
			break
		}
		out = append(out, SymbolAnchor{
			Name:      r.sym.Name,
			Kind:      r.sym.Kind,
			StartLine: r.sym.StartLine,
			EndLine:   r.sym.EndLine,
		})
	}
	return out
}

func loadRepoRules(repoRoot string, maxTokens int) []RuleExcerpt {
	if repoRoot == "" || maxTokens <= 0 {
		return nil
	}
	candidates := []string{"AGENTS.md", "CLAUDE.md", ".cursorrules", filepath.Join(".cc", "rules.md")}
	remaining := maxTokens
	var out []RuleExcerpt
	for _, rel := range candidates {
		if remaining < 30 {
			break
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			continue
		}
		text := compactWhitespace(string(data))
		if text == "" {
			continue
		}
		excerpt := truncateToTokens(text, remaining)
		if excerpt == "" {
			continue
		}
		out = append(out, RuleExcerpt{
			Source:  filepath.ToSlash(rel),
			Excerpt: excerpt,
		})
		remaining -= tokens.Estimate(excerpt)
	}
	return out
}

func compactWhitespace(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	var out []string
	blank := false
	for _, line := range lines {
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
				blank = true
			}
			continue
		}
		blank = false
		out = append(out, trimmed)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func truncateToTokens(s string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if tokens.Estimate(s) <= maxTokens {
		return s
	}
	lines := strings.Split(s, "\n")
	var b strings.Builder
	for _, line := range lines {
		candidate := line
		if b.Len() > 0 {
			candidate = "\n" + line
		}
		if tokens.Estimate(b.String()+candidate+"\n...") > maxTokens {
			break
		}
		b.WriteString(candidate)
	}
	if b.Len() == 0 {
		maxChars := maxTokens * tokens.CharsPerToken
		if maxChars > len(s) {
			maxChars = len(s)
		}
		return strings.TrimSpace(s[:maxChars])
	}
	return strings.TrimSpace(b.String()) + "\n..."
}

func isHTMLAsset(rel string) bool {
	ext := strings.ToLower(filepath.Ext(rel))
	return ext == ".html" || ext == ".htm"
}

func isWebAsset(rel string) bool {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".html", ".htm", ".css", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx":
		return true
	}
	return false
}

var htmlAssetRefRe = regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["']([^"'#]+)["']`)
var jsVersionRefRe = regexp.MustCompile(`["'](\.\.?/[^"'#]+\?v=[^"'#]+|/static/[^"'#]+\?v=[^"'#]+)["']`)

func isFixturePath(rel string) bool {
	lower := strings.ToLower(filepath.ToSlash(rel))
	return strings.Contains(lower, "/testdata/") || strings.HasPrefix(lower, "testdata/") || strings.Contains(lower, "/fixtures/")
}

func traceCoupledAssets(repoRoot string, selectedFiles []string, cf *initproj.ContextFile) []AssetLink {
	seeds := make(map[string]bool)
	for _, f := range selectedFiles {
		if isWebAsset(f) && !isFixturePath(f) && !isTestFile(f) {
			seeds[filepath.ToSlash(f)] = true
		}
	}
	if len(seeds) == 0 {
		return nil
	}

	type edgePair struct{ from, to string }
	adj := make(map[string][]edgePair)
	for _, e := range cf.Edges {
		if !strings.HasPrefix(e.FromID, "file:") || !strings.HasPrefix(e.ToID, "file:") {
			continue
		}
		from := filepath.ToSlash(strings.TrimPrefix(e.FromID, "file:"))
		to := filepath.ToSlash(strings.TrimPrefix(e.ToID, "file:"))
		if !isWebAsset(from) || !isWebAsset(to) || isFixturePath(from) || isFixturePath(to) {
			continue
		}
		if isHTMLAsset(from) && isHTMLAsset(to) {
			continue
		}
		adj[from] = append(adj[from], edgePair{from, to})
		adj[to] = append(adj[to], edgePair{from, to})
	}

	visited := make(map[string]int, len(seeds))
	queue := make([]string, 0, len(seeds))
	for f := range seeds {
		visited[f] = 0
		queue = append(queue, f)
	}
	discoveredEdges := make(map[edgePair]bool)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		depth := visited[cur]
		if depth >= 2 {
			continue
		}
		for _, ep := range adj[cur] {
			discoveredEdges[ep] = true
			next := ep.to
			if next == cur {
				next = ep.from
			}
			if _, seen := visited[next]; !seen {
				visited[next] = depth + 1
				queue = append(queue, next)
			}
		}
	}

	htmlFiles := make(map[string]bool)
	for f := range visited {
		ext := strings.ToLower(filepath.Ext(f))
		if ext == ".html" || ext == ".htm" {
			htmlFiles[f] = true
		}
	}
	if len(htmlFiles) == 0 {
		for _, fi := range cf.Files {
			p := filepath.ToSlash(fi.Path)
			ext := strings.ToLower(filepath.Ext(p))
			if (ext == ".html" || ext == ".htm") && !isFixturePath(p) {
				htmlFiles[p] = true
			}
		}
	}

	cacheBustMap := make(map[edgePair]string)
	fileSet := make(map[string]bool, len(cf.Files))
	for _, fi := range cf.Files {
		fileSet[filepath.ToSlash(fi.Path)] = true
	}
	for htmlRel := range htmlFiles {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(htmlRel)))
		if err != nil {
			continue
		}
		htmlDir := filepath.Dir(htmlRel)
		for _, m := range htmlAssetRefRe.FindAllStringSubmatch(string(data), -1) {
			rawRef := strings.TrimSpace(m[1])
			if rawRef == "" || strings.HasPrefix(rawRef, "http://") || strings.HasPrefix(rawRef, "https://") || strings.HasPrefix(rawRef, "//") {
				continue
			}
			cleanPath, query, hasQ := strings.Cut(rawRef, "?")
			resolved := resolveHTMLAsset(htmlDir, cleanPath, fileSet)
			if resolved == "" {
				continue
			}
			if _, ok := visited[resolved]; !ok && !seeds[htmlRel] {
				continue
			}
			ep := edgePair{from: htmlRel, to: resolved}
			discoveredEdges[ep] = true
			if hasQ && strings.Contains(query, "v=") {
				cacheBustMap[ep] = rawRef
			}
		}
	}

	// Also scan visited JS/TS files for dynamic/static ?v= module imports.
	for rel := range visited {
		ext := strings.ToLower(filepath.Ext(rel))
		if ext != ".js" && ext != ".mjs" && ext != ".ts" && ext != ".tsx" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		dir := filepath.Dir(rel)
		for _, m := range jsVersionRefRe.FindAllStringSubmatch(string(data), -1) {
			rawRef := strings.TrimSpace(m[1])
			cleanPath, _, _ := strings.Cut(rawRef, "?")
			resolved := resolveHTMLAsset(dir, cleanPath, fileSet)
			if resolved == "" {
				continue
			}
			ep := edgePair{from: rel, to: resolved}
			discoveredEdges[ep] = true
			cacheBustMap[ep] = rawRef
		}
	}

	links := make([]AssetLink, 0, len(discoveredEdges))
	for ep := range discoveredEdges {
		if !seeds[ep.from] && !seeds[ep.to] {
			continue
		}
		links = append(links, AssetLink{
			From:      ep.from,
			To:        ep.to,
			CacheBust: cacheBustMap[ep],
		})
	}
	sort.Slice(links, func(i, j int) bool {
		bi := seeds[links[i].From] && seeds[links[i].To]
		bj := seeds[links[j].From] && seeds[links[j].To]
		if bi != bj {
			return bi
		}
		hi := links[i].CacheBust != ""
		hj := links[j].CacheBust != ""
		if hi != hj {
			return hi
		}
		if links[i].From != links[j].From {
			return links[i].From < links[j].From
		}
		return links[i].To < links[j].To
	})
	if len(links) > 16 {
		links = links[:16]
	}
	return links
}

func resolveHTMLAsset(htmlDir, rawPath string, fileSet map[string]bool) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	trimmed := strings.TrimPrefix(rawPath, "/")
	candidates := []string{
		filepath.ToSlash(filepath.Clean(filepath.Join(htmlDir, rawPath))),
		filepath.ToSlash(filepath.Clean(trimmed)),
	}
	if strings.HasPrefix(trimmed, "static/") {
		candidates = append(candidates, filepath.ToSlash(filepath.Clean(filepath.Join(htmlDir, strings.TrimPrefix(trimmed, "static/")))))
	}
	for _, c := range candidates {
		if fileSet[c] {
			return c
		}
	}
	base := filepath.Base(trimmed)
	if base != "" && base != "." {
		var match string
		for f := range fileSet {
			if filepath.Base(f) == base && (htmlDir == "." || strings.HasPrefix(f, htmlDir+"/")) {
				if match != "" {
					return ""
				}
				match = f
			}
		}
		return match
	}
	return ""
}

func collectSymbolNeighbors(files []FileAnchor, symEdges []state.SymbolEdge) (callers, callees []string) {
	if len(files) == 0 || len(symEdges) == 0 {
		return nil, nil
	}
	targetFile := make(map[string]bool, len(files))
	targetSym := make(map[string]bool)
	for _, f := range files {
		targetFile[f.Path] = true
		for _, s := range f.Symbols {
			targetSym[f.Path+"::"+s.Name] = true
		}
	}

	seenCallers := make(map[string]bool)
	seenCallees := make(map[string]bool)
	for _, e := range symEdges {
		if e.Rel != initproj.RelCalls || e.FromName == "" || e.ToName == "" {
			continue
		}
		toKey := e.ToFile + "::" + e.ToName
		fromKey := e.FromFile + "::" + e.FromName
		if (targetSym[toKey] || (len(targetSym) == 0 && targetFile[e.ToFile])) && !targetSym[fromKey] {
			label := fmt.Sprintf("%s:%s -> %s", e.FromFile, e.FromName, e.ToName)
			if !seenCallers[label] {
				seenCallers[label] = true
				callers = append(callers, label)
			}
		}
		if (targetSym[fromKey] || (len(targetSym) == 0 && targetFile[e.FromFile])) && !targetSym[toKey] {
			label := fmt.Sprintf("%s -> %s:%s", e.FromName, e.ToFile, e.ToName)
			if !seenCallees[label] {
				seenCallees[label] = true
				callees = append(callees, label)
			}
		}
	}
	sort.Strings(callers)
	sort.Strings(callees)
	if len(callers) > 8 {
		callers = callers[:8]
	}
	if len(callees) > 8 {
		callees = callees[:8]
	}
	return callers, callees
}

func discoverTests(selectedFiles, selectedTests []string, cf *initproj.ContextFile, symEdges []state.SymbolEdge) []string {
	seen := make(map[string]bool)
	add := func(p string) {
		p = filepath.ToSlash(strings.TrimSpace(p))
		if p != "" && !seen[p] {
			seen[p] = true
		}
	}
	for _, t := range selectedTests {
		add(t)
	}

	selectedSet := make(map[string]bool, len(selectedFiles))
	for _, f := range selectedFiles {
		selectedSet[filepath.ToSlash(f)] = true
	}

	for _, e := range cf.Edges {
		if e.Rel != initproj.RelTests {
			continue
		}
		from := filepath.ToSlash(strings.TrimPrefix(e.FromID, "file:"))
		to := filepath.ToSlash(strings.TrimPrefix(e.ToID, "file:"))
		if selectedSet[to] && isTestFile(from) {
			add(from)
		} else if selectedSet[from] && isTestFile(to) {
			add(to)
		}
	}
	for _, e := range symEdges {
		if e.Rel != initproj.RelTests {
			continue
		}
		if selectedSet[e.ToFile] && isTestFile(e.FromFile) {
			add(e.FromFile)
		} else if selectedSet[e.FromFile] && isTestFile(e.ToFile) {
			add(e.ToFile)
		}
	}

	if len(seen) < 6 {
		stems := make(map[string]bool)
		goDirs := make(map[string]bool)
		for _, f := range selectedFiles {
			if isTestFile(f) {
				continue
			}
			ext := filepath.Ext(f)
			stem := strings.TrimSuffix(filepath.Base(f), ext)
			if len(stem) >= 3 {
				stems[strings.ToLower(stem)] = true
			}
			if ext == ".go" {
				goDirs[filepath.Dir(f)] = true
			}
		}
		for _, fi := range cf.Files {
			p := filepath.ToSlash(fi.Path)
			if !isTestFile(p) || seen[p] {
				continue
			}
			if strings.HasSuffix(p, "_test.go") && goDirs[filepath.Dir(p)] {
				add(p)
				continue
			}
			base := strings.ToLower(filepath.Base(p))
			for stem := range stems {
				if base == "test_"+stem+".py" || base == stem+"_test.py" ||
					base == stem+".test.js" || base == stem+".test.ts" ||
					base == stem+".spec.js" || base == stem+".spec.ts" ||
					base == stem+"test.java" || base == stem+"tests.java" ||
					base == "test"+stem+".java" {
					add(p)
				}
			}
		}
	}

	out := make([]string, 0, len(seen))
	emitted := make(map[string]bool, len(seen))
	for _, t := range selectedTests {
		p := filepath.ToSlash(strings.TrimSpace(t))
		if seen[p] && !emitted[p] {
			emitted[p] = true
			out = append(out, p)
		}
	}
	var rest []string
	for p := range seen {
		if !emitted[p] {
			rest = append(rest, p)
		}
	}
	sort.Strings(rest)
	out = append(out, rest...)
	if len(out) > 8 {
		out = out[:8]
	}
	return out
}

func buildVerificationContract(repoRoot string, selectedFiles, primaryWebFiles, matchedTests []string) []VerifyCommand {
	var cmds []VerifyCommand
	seen := make(map[string]bool)
	add := func(cmd, reason string) {
		if cmd == "" || seen[cmd] {
			return
		}
		seen[cmd] = true
		cmds = append(cmds, VerifyCommand{Command: cmd, Reason: reason})
	}

	var pyTests []string
	var jsFiles []string
	var javaTests []string
	goPkgs := make(map[string]bool)
	hasPy := false
	hasJava := false

	for _, t := range matchedTests {
		switch {
		case strings.HasSuffix(t, ".py"):
			pyTests = append(pyTests, t)
		case strings.HasSuffix(t, ".go"):
			goPkgs[goPkgPattern(t)] = true
		case strings.HasSuffix(t, ".java"):
			javaTests = append(javaTests, t)
		}
	}
	for _, f := range selectedFiles {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".py":
			hasPy = true
		case ".go":
			goPkgs[goPkgPattern(f)] = true
		case ".java":
			hasJava = true
		}
	}
	for _, f := range primaryWebFiles {
		switch strings.ToLower(filepath.Ext(f)) {
		case ".js", ".mjs", ".cjs":
			jsFiles = append(jsFiles, f)
		}
	}

	if len(pyTests) > 0 {
		if len(pyTests) > 6 {
			pyTests = pyTests[:6]
		}
		add("pytest -q "+strings.Join(pyTests, " "), "run matched Python tests")
	} else if hasPy && (fileExists(repoRoot, "pyproject.toml") || fileExists(repoRoot, "pytest.ini") || dirExists(repoRoot, "tests")) {
		add("pytest -q", "run Python test suite")
	}

	if len(jsFiles) > 0 {
		sort.Strings(jsFiles)
		if len(jsFiles) > 5 {
			jsFiles = jsFiles[:5]
		}
		parts := make([]string, len(jsFiles))
		for i, f := range jsFiles {
			parts[i] = "node --check " + f
		}
		add(strings.Join(parts, " && "), "syntax-check modified JavaScript files")
	}
	if hasPackageTestScript(repoRoot) && (len(jsFiles) > 0 || hasExt(primaryWebFiles, ".ts", ".tsx", ".jsx")) {
		add("npm test", "run package.json test script")
	}

	if len(goPkgs) > 0 {
		pkgs := make([]string, 0, len(goPkgs))
		for p := range goPkgs {
			pkgs = append(pkgs, p)
		}
		sort.Strings(pkgs)
		if len(pkgs) > 6 {
			add("go test ./...", "run Go test suite")
		} else {
			add("go test "+strings.Join(pkgs, " "), "run matched Go package tests")
		}
	}

	if hasJava || len(javaTests) > 0 {
		switch {
		case fileExists(repoRoot, "mvnw"):
			add("./mvnw -q test", "run Maven tests")
		case fileExists(repoRoot, "pom.xml"):
			add("mvn -q test", "run Maven tests")
		case fileExists(repoRoot, "gradlew"):
			add("./gradlew test", "run Gradle tests")
		case fileExists(repoRoot, "build.gradle") || fileExists(repoRoot, "build.gradle.kts"):
			add("gradle test", "run Gradle tests")
		}
	}

	if len(cmds) == 0 {
		if target := makefileTestTarget(repoRoot); target != "" {
			add("make "+target, "run Makefile "+target+" target")
		} else if fileExists(repoRoot, "go.mod") {
			add("go test ./...", "run Go test suite")
		} else if fileExists(repoRoot, "pyproject.toml") || fileExists(repoRoot, "pytest.ini") {
			add("pytest -q", "run Python test suite")
		} else if hasPackageTestScript(repoRoot) {
			add("npm test", "run package.json test script")
		} else if fileExists(repoRoot, "pom.xml") {
			add("mvn -q test", "run Maven tests")
		} else if fileExists(repoRoot, "gradlew") {
			add("./gradlew test", "run Gradle tests")
		}
	}
	return cmds
}

func goPkgPattern(rel string) string {
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." || dir == "" {
		return "."
	}
	return "./" + dir
}

func hasExt(files []string, exts ...string) bool {
	for _, f := range files {
		e := strings.ToLower(filepath.Ext(f))
		for _, want := range exts {
			if e == want {
				return true
			}
		}
	}
	return false
}

func fileExists(root, rel string) bool {
	st, err := os.Stat(filepath.Join(root, rel))
	return err == nil && !st.IsDir()
}

func dirExists(root, rel string) bool {
	st, err := os.Stat(filepath.Join(root, rel))
	return err == nil && st.IsDir()
}

func hasPackageTestScript(root string) bool {
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return false
	}
	t := strings.TrimSpace(pkg.Scripts["test"])
	return t != "" && !strings.Contains(strings.ToLower(t), "no test specified")
}

func makefileTestTarget(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "test:") {
			return "test"
		}
		if strings.HasPrefix(line, "check:") {
			return "check"
		}
	}
	return ""
}

func buildGuardrails(coupled []AssetLink) []string {
	rules := []string{
		"Edit only the Edit Targets listed below unless a compiler or test failure requires touching a direct caller/callee.",
		"Keep changes minimal and preserve existing public interfaces and unrelated behavior.",
	}
	for _, c := range coupled {
		if c.CacheBust != "" {
			rules = append(rules, "Bump ?v= cache-bust query parameters in coupled HTML entrypoints whenever you edit static JS/CSS assets.")
			break
		}
	}
	return rules
}

func buildDeterministicTasks(files []FileAnchor, newFiles []NewFileTarget, coupled []AssetLink, verify []VerifyCommand) []string {
	var tasks []string
	if len(files) > 0 {
		var targets []string
		for _, f := range files {
			if len(targets) >= 6 {
				break
			}
			if len(f.Symbols) > 0 {
				targets = append(targets, f.Path)
			}
		}
		if len(targets) == 0 {
			for i, f := range files {
				if i >= 6 {
					break
				}
				targets = append(targets, f.Path)
			}
		}
		tasks = append(tasks, "Inspect and implement the required change in: "+strings.Join(targets, ", "))
	} else if len(newFiles) == 0 {
		tasks = append(tasks, "Implement the requested change in the relevant repository modules.")
	}
	if len(newFiles) > 0 {
		paths := make([]string, 0, len(newFiles))
		for i, nf := range newFiles {
			if i >= 6 {
				break
			}
			paths = append(paths, nf.Path)
		}
		tasks = append(tasks, "Create new source file(s): "+strings.Join(paths, ", "))
	}
	var htmlWithBust []string
	seenHTML := make(map[string]bool)
	for _, c := range coupled {
		if c.CacheBust != "" && !seenHTML[c.From] {
			seenHTML[c.From] = true
			htmlWithBust = append(htmlWithBust, c.From)
		}
	}
	if len(htmlWithBust) > 0 {
		tasks = append(tasks, "Verify coupled static assets and bump ?v= cache-bust version in: "+strings.Join(htmlWithBust, ", "))
	}
	if len(verify) > 0 {
		cmds := make([]string, len(verify))
		for i, v := range verify {
			cmds[i] = v.Command
		}
		tasks = append(tasks, "Run verification checks and ensure all pass: "+strings.Join(cmds, " ; "))
	}
	return tasks
}

func enforceBudget(pkt *SpecPacket, budget int) {
	if budget <= 0 {
		return
	}
	rendered := renderOpenSpec(*pkt)
	over := tokens.Estimate(rendered) - budget
	if over <= 0 || pkt.SurgicalContext == "" {
		return
	}
	curCtxTokens := tokens.Estimate(pkt.SurgicalContext)
	target := curCtxTokens - over - 8
	if target < 40 {
		target = 40
	}
	pkt.SurgicalContext = truncateToTokens(pkt.SurgicalContext, target)
}

func collectSourceFiles(cf *initproj.ContextFile, allowNonProd bool) []string {
	seen := make(map[string]bool)
	var out []string
	isSource := func(p string) bool {
		return p != "" && !isTestFile(p) &&
			(allowNonProd || (!isFixturePath(p) && !isNonProductionPath(p))) &&
			!seen[p]
	}
	for _, fi := range cf.Files {
		p := filepath.ToSlash(fi.Path)
		if isSource(p) {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		for _, e := range cf.Entities {
			if !strings.HasPrefix(e.ID, "file:") {
				continue
			}
			p := filepath.ToSlash(strings.TrimPrefix(e.ID, "file:"))
			if isSource(p) {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

func consensusFallbackAnchors(
	task string,
	ccRanked, allSrc []string,
	manifest SurfaceManifest,
	graph FlowGraph,
	cochange CoChangeGraph,
	allowDocs, allowNonProd bool,
	maxKeep int,
	auditReason map[string]string,
	symByFile map[string][]state.Symbol,
	keywords []string,
	errorMatches ...map[string]float64,
) []FileAnchor {
	paths := rankConsensusCodeFiles(task, ccRanked, allSrc, manifest, graph, cochange, allowDocs, allowNonProd, maxKeep, errorMatches...)
	out := make([]FileAnchor, 0, len(paths))
	for _, p := range paths {
		reason := auditReason["file:"+p]
		if reason == "" {
			reason = "consensus-fallback"
		}
		out = append(out, FileAnchor{
			Path:    p,
			Reason:  reason,
			Symbols: pickSymbolAnchors(symByFile[p], keywords, 4),
		})
	}
	return out
}

func rankConsensusCodeFiles(
	task string,
	ccRanked, allSrc []string,
	manifest SurfaceManifest,
	graph FlowGraph,
	cochange CoChangeGraph,
	allowDocs, allowNonProd bool,
	maxKeep int,
	errorMatches ...map[string]float64,
) []string {
	var errorBoost map[string]float64
	if len(errorMatches) > 0 {
		errorBoost = errorMatches[0]
	}
	taskTokens := tokenizeText(task)
	bm25Rank := make(map[string]int, len(ccRanked))
	for i, f := range ccRanked {
		bm25Rank[f] = i
	}
	stemHits := make(map[string]bool)
	for _, f := range rankFilenameStemMatches(allSrc, manifest, taskTokens, 12) {
		stemHits[f] = true
	}
	seeds := uniqueStrings(append(sliceHead(ccRanked, 5), rankFilenameStemMatches(allSrc, manifest, taskTokens, 4)...))
	flowN := make(map[string]bool)
	coN := make(map[string]bool)
	for _, s := range seeds {
		for _, nb := range graph.Imports[s] {
			flowN[nb] = true
		}
		for _, nb := range graph.ImportedBy[s] {
			flowN[nb] = true
		}
		for _, nb := range graph.FEToBE[s] {
			flowN[nb] = true
		}
		for _, nb := range graph.BEToFE[s] {
			flowN[nb] = true
		}
		for _, e := range cochange.Neighbors[s] {
			coN[e.Path] = true
		}
	}

	cands := uniqueStrings(append(append([]string{}, ccRanked...), allSrc...))
	scores := make(map[string]float64, len(cands))
	for _, f := range cands {
		if isTestFile(f) || isForbiddenEditTargetForTask(f, allowDocs, allowNonProd) {
			continue
		}
		ch := 0
		if r, ok := bm25Rank[f]; ok && r < 12 {
			ch++
		}
		if stemHits[f] || filenameStemBoost(f, taskTokens) >= 8 {
			ch++
		}
		if flowN[f] {
			ch++
		}
		if coN[f] {
			ch++
		}
		if manifest.StatusFor(f) != SurfaceLowActivity {
			ch++
		}
		rankScore := 0.0
		if r, ok := bm25Rank[f]; ok {
			rankScore = 1.0 / (1.0 + float64(r))
		}
		errS := 0.0
		if errorBoost != nil {
			errS = errorBoost[f]
		}
		if ch == 0 && rankScore == 0 && errS == 0 {
			continue
		}
		scores[f] = float64(ch)*10 + rankScore + 0.05*filenameStemBoost(f, taskTokens) + errorStringSeedBoost*errS
	}
	if maxKeep <= 0 {
		maxKeep = 3
	}
	return topScoredKeys(scores, maxKeep)
}

func refineVerifiedEdits(edit, readOnly []FileAnchor, allowDocs, allowNonProd bool) ([]FileAnchor, []FileAnchor) {
	var kept []FileAnchor
	seen := make(map[string]bool)
	for _, a := range edit {
		if a.Path == "" || seen[a.Path] || isTestFile(a.Path) || isForbiddenEditTargetForTask(a.Path, allowDocs, allowNonProd) {
			continue
		}
		seen[a.Path] = true
		kept = append(kept, a)
	}

	roSeen := make(map[string]bool)
	editSeen := make(map[string]bool, len(kept))
	for _, a := range kept {
		editSeen[a.Path] = true
	}
	var ro []FileAnchor
	addRO := func(a FileAnchor) {
		if a.Path == "" || editSeen[a.Path] || roSeen[a.Path] || isTestFile(a.Path) {
			return
		}
		if !allowDocs && isNonCodeDocOrSkill(a.Path) {
			return
		}
		if !allowNonProd && isNonProductionPath(a.Path) {
			return
		}
		roSeen[a.Path] = true
		if a.Reason == "" {
			a.Reason = "verified-read-only"
		}
		ro = append(ro, a)
	}
	for _, a := range readOnly {
		addRO(a)
	}
	if len(ro) > 5 {
		ro = ro[:5]
	}
	return kept, ro
}
