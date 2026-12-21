package speccmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aminmortezaie/contextcompiler/internal/llm"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// DefaultVerifyModel is the default cheap model for Layer-2 Hybrid M5 verification.
const DefaultVerifyModel = "opencode-go/deepseek-v4.1-flash"

const (
	maxVerifyPool      = 36
	verifyCallTimeout  = 90 * time.Second
	stage2SnippetLines = 36
	stage2SnippetChars = 1600
)

var (
	camelSplitRe   = regexp.MustCompile(`([a-z])([A-Z])`)
	tokenWordRe    = regexp.MustCompile(`[a-zA-Z0-9_]{3,}`)
	promptQuoteRe  = regexp.MustCompile(`"([^"]{3,40})"`)
	promptIdentRe  = regexp.MustCompile(`\b(?:[a-z]+[A-Z][a-zA-Z0-9]*|[a-z]+_[a-z0-9_]+)\b`)
	verifyStopword = map[string]bool{
		"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
		"from": true, "when": true, "into": true, "show": true, "shows": true, "showing": true,
		"make": true, "only": true, "each": true, "have": true, "has": true, "not": true,
		"but": true, "are": true, "was": true, "were": true, "can": true, "will": true,
		"should": true, "instead": true, "such": true, "other": true, "page": true, "file": true,
		"code": true, "data": true, "item": true, "list": true, "user": true, "using": true,
		"used": true, "also": true, "more": true, "some": true, "all": true, "any": true,
		"its": true, "their": true, "them": true, "they": true, "then": true, "than": true,
		"what": true, "which": true, "where": true, "while": true, "after": true, "before": true,
		"without": true,
	}
)

// openCodeClient invokes `opencode run --format json` passing the prompt via stdin
// (never CLI argv, avoiding E2BIG on large code-evidence dossiers).
type openCodeClient struct {
	bin   string
	model string
}

func (c *openCodeClient) Name() string { return "opencode:" + c.model }

func (c *openCodeClient) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	tmpDir, err := os.MkdirTemp("", "cc-verify-*")
	if err != nil {
		return llm.Response{}, err
	}
	defer os.RemoveAll(tmpDir)

	fullPrompt := "IMPORTANT: Do NOT call any tools, shell commands, or file readers. " +
		"You have NO workspace files. Answer ONLY from the information provided below.\n" +
		"Return ONLY a single valid JSON object (no markdown fences, no commentary outside JSON).\n\n"
	if req.System != "" {
		fullPrompt += req.System + "\n\n"
	}
	fullPrompt += req.Prompt

	gctx, cancel := context.WithTimeout(ctx, verifyCallTimeout)
	defer cancel()

	cmd := exec.CommandContext(gctx, c.bin, "run", "--format", "json", "-m", c.model, "--dir", tmpDir)
	cmd.Stdin = strings.NewReader(fullPrompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(gctx.Err(), context.DeadlineExceeded) {
			return llm.Response{}, fmt.Errorf("opencode run timed out after %s: %w (%s)", verifyCallTimeout, context.DeadlineExceeded, strings.TrimSpace(stderr.String()))
		}
		return llm.Response{}, fmt.Errorf("opencode run failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	var text strings.Builder
	scanner := bufio.NewScanner(&stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev struct {
			Type string `json:"type"`
			Part struct {
				Text string `json:"text"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "text" && ev.Part.Text != "" {
			text.WriteString(ev.Part.Text)
		}
	}
	out := strings.TrimSpace(text.String())
	if out == "" {
		return llm.Response{}, fmt.Errorf("opencode returned empty text output")
	}
	return llm.Response{Text: out}, nil
}

func findOpenCodeBin() string {
	if p, err := exec.LookPath("opencode"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, ".opencode", "bin", "opencode")
		if st, serr := os.Stat(cand); serr == nil && !st.IsDir() {
			return cand
		}
	}
	return ""
}

func resolveVerifyClient(modelOverride string) (llm.Client, bool) {
	model := strings.TrimSpace(modelOverride)
	if model == "" {
		model = DefaultVerifyModel
	}
	if bin := findOpenCodeBin(); bin != "" {
		return &openCodeClient{bin: bin, model: model}, true
	}
	return resolveLLMClient(modelOverride)
}

type stage1Plan struct {
	GrepTerms     []string `json:"grep_terms"`
	TargetModules []string `json:"target_modules"`
}

type stage2EditItem struct {
	Path   string `json:"path"`
	Index  int    `json:"i"`
	Symbol string `json:"symbol"`
	Reason string `json:"reason"`
}

// VerifyResult holds the structured output of Stage-2 verification.
type VerifyResult struct {
	Edit     []FileAnchor    `json:"edit"`
	ReadOnly []FileAnchor    `json:"read_only,omitempty"`
	NewFiles []NewFileTarget `json:"new_files,omitempty"`
}

type stage2Result struct {
	Edit     []stage2EditItem
	ReadOnly []string
	NewFiles []NewFileTarget
}

type grepHit struct {
	Line int
	Term string
	Text string
}

// runHybridVerify runs the validated M5 2-stage pipeline:
// Stage 1: 6-channel conflict-free recall union including git co-change (cap 36).
// Stage 2: Evidence-grounded code-snippet verifier returning strict edit/read_only/new_files anchors.
// On any LLM/parse failure it logs a warning and returns ok=false for Layer-1 fallback.
func runHybridVerify(
	ctx context.Context,
	repoRoot string,
	task string,
	allSrcFiles []string,
	testFiles []string,
	ccRanked []string,
	manifest SurfaceManifest,
	graph FlowGraph,
	cochange CoChangeGraph,
	symByFile map[string][]state.Symbol,
	keywords []string,
	opts Options,
) (VerifyResult, bool) {
	return runHybridVerifyWithErrorStrings(ctx, repoRoot, task, allSrcFiles, testFiles, ccRanked, manifest, graph, cochange, symByFile, nil, keywords, opts)
}

func runHybridVerifyWithErrorStrings(
	ctx context.Context,
	repoRoot string,
	task string,
	allSrcFiles []string,
	testFiles []string,
	ccRanked []string,
	manifest SurfaceManifest,
	graph FlowGraph,
	cochange CoChangeGraph,
	symByFile map[string][]state.Symbol,
	errorStringsByFile map[string][]string,
	keywords []string,
	opts Options,
) (VerifyResult, bool) {
	client := opts.VerifyClient
	if client == nil {
		var ok bool
		client, ok = resolveVerifyClient(opts.VerifyModel)
		if !ok {
			warnf(opts.Warn, "cc spec: -verify requested but neither opencode nor OPENAI_API_KEY/GROQ_API_KEY is available; falling back to Layer-1 deterministic spec\n")
			return VerifyResult{}, false
		}
	}

	srcSet := make(map[string]bool, len(allSrcFiles))
	for _, f := range allSrcFiles {
		srcSet[filepath.ToSlash(f)] = true
	}

	errMatched := errorMatchedSourceFiles(task, errorStringsByFile, srcSet)

	// Ch-A: cc deterministic BM25+PPR top active source files, with error-string
	// matched production files boosted into the top seeds.
	var chA []string
	chASeen := make(map[string]bool, 12)
	addChA := func(f string) {
		if f == "" || !srcSet[f] || chASeen[f] || len(chA) >= 12 {
			return
		}
		chASeen[f] = true
		chA = append(chA, f)
	}
	for _, f := range errMatched {
		addChA(f)
	}
	for _, f := range ccRanked {
		if len(chA) >= 12 {
			break
		}
		if !srcSet[f] || chASeen[f] {
			continue
		}
		if manifest.StatusFor(f) == SurfaceLowActivity && len(chA) >= 2 {
			continue
		}
		addChA(f)
	}

	// Build compact module directory list for Stage-1 routing.
	modGroups := groupByModuleDir(allSrcFiles)
	var modNames []string
	for m := range modGroups {
		modNames = append(modNames, m)
	}
	sort.Strings(modNames)
	var modLines []string
	for _, m := range modNames {
		flist := modGroups[m]
		st := manifest.StatusFor(flist[0])
		sample := flist
		if len(sample) > 4 {
			sample = sample[:4]
		}
		baseNames := make([]string, len(sample))
		for i, f := range sample {
			baseNames[i] = path.Base(f)
		}
		modLines = append(modLines, fmt.Sprintf("- %s [%s] (%d files: %s)", m, st, len(flist), strings.Join(baseNames, ", ")))
	}

	var errCandidateLines []string
	for _, f := range errMatched {
		if hint := matchedErrorHint(task, errorStringsByFile[f]); hint != "" {
			errCandidateLines = append(errCandidateLines, "- "+f+hint)
		}
	}
	errCandidateSection := ""
	if len(errCandidateLines) > 0 {
		errCandidateSection = "\n\nError-Matched Candidate Files:\n" + strings.Join(errCandidateLines, "\n")
	}

	s1Prompt := fmt.Sprintf(
		"Issue Description:\n%s\n\n%s\n\nRepository Modules:\n%s%s\n\n"+
			"You are Stage 1 (HIGH-RECALL search planner) of a code localization system.\n"+
			"Propose:\n"+
			"1. grep_terms: 6-10 concrete literal strings to grep in the codebase: exact UI text/labels, API route fragments (e.g. '/api/...'), JSON keys/fields, domain identifiers, or function concepts.\n"+
			"2. target_modules: 3-5 module directories from the list above most likely involved across ALL layers (UI/JS, web routes, backend service, repo/types). Prefer [ACTIVE-PRIMARY] modules unless the issue explicitly asks for a secondary app.\n\n"+
			`Return JSON ONLY: {"grep_terms": [...], "target_modules": [...]}`,
		task, manifest.Summary, strings.Join(modLines, "\n"), errCandidateSection,
	)

	s1Resp, err := client.Generate(ctx, llm.Request{Prompt: s1Prompt})
	if err != nil {
		warnf(opts.Warn, "cc spec: -verify Stage 1 failed (%v); falling back to Layer-1 deterministic spec\n", err)
		return VerifyResult{}, false
	}
	plan, _ := parseStage1Plan(s1Resp.Text)

	grepTerms := collectGrepTerms(plan.GrepTerms, task)
	var targetMods []string
	for _, m := range plan.TargetModules {
		m = strings.TrimRight(strings.TrimSpace(m), "/")
		if _, ok := modGroups[m]; ok {
			targetMods = append(targetMods, m)
			if len(targetMods) >= 5 {
				break
			}
		}
	}

	// Ch-B: IDF-weighted literal grep across active source files.
	grepScores, grepHits := grepActiveFiles(ctx, repoRoot, grepTerms, allSrcFiles, srcSet, manifest)
	chB := topScoredKeys(grepScores, 12)

	taskTokens := tokenizeText(task)
	allQueryTokens := tokenizeText(task)
	for _, gt := range grepTerms {
		for tok := range tokenizeText(gt) {
			allQueryTokens[tok] = true
		}
	}

	// Ch-C: Module router scoring (with 5x filename/stem lexical boost).
	chCScores := make(map[string]float64)
	for rankM, m := range targetMods {
		modW := 1.0 / (1.0 + 0.25*float64(rankM))
		for _, f := range modGroups[m] {
			skel := readCompactSkeleton(repoRoot, f, 20)
			ov := tokenOverlap(tokenizeText(f+" "+skel), allQueryTokens)
			gBoost := 0.0
			if _, ok := grepScores[f]; ok {
				gBoost = 2.0
			}
			chCScores[f] += modW * (1.0 + float64(ov) + gBoost + filenameStemBoost(f, taskTokens))
		}
	}
	chC := topScoredKeys(chCScores, 12)

	// Ch-E: Dedicated HTTP route/fetch cross-layer expansion.
	chEScores := make(map[string]float64)
	flowSeeds := uniqueStrings(append(append(sliceHead(chB, 5), sliceHead(chA, 4)...), sliceHead(chC, 4)...))
	for rankS, f := range flowSeeds {
		sw := 1.0 / (1.0 + 0.2*float64(rankS))
		for _, beRoute := range graph.FEToBE[f] {
			routesTxt := strings.Join(graph.FileRoutes[beRoute], " ")
			ovR := tokenOverlap(tokenizeText(beRoute+" "+routesTxt), allQueryTokens)
			chEScores[beRoute] += sw * (5.0 + 1.5*float64(ovR))
			for _, svc := range graph.Imports[beRoute] {
				if manifest.StatusFor(svc) != SurfaceLowActivity && !strings.HasSuffix(svc, "/__init__.py") {
					skel := readCompactSkeleton(repoRoot, svc, 20)
					ovS := tokenOverlap(tokenizeText(svc+" "+skel), allQueryTokens)
					if ovS >= 2 {
						chEScores[svc] += sw * (2.5 + float64(ovS))
					}
				}
			}
		}
		for _, fe := range graph.BEToFE[f] {
			if manifest.StatusFor(fe) != SurfaceLowActivity {
				ovF := tokenOverlap(tokenizeText(fe), allQueryTokens)
				chEScores[fe] += sw * (4.0 + float64(ovF))
			}
		}
	}
	chE := topScoredKeys(chEScores, 10)

	// Ch-D: Deterministic 1-hop import/callee/caller expansion (with called-symbol tracking near grep hits).
	chDScores := make(map[string]float64)
	calledSyms := make(map[string]map[string]bool)
	seeds1Hop := uniqueStrings(append(append(sliceHead(chB, 8), sliceHead(chA, 6)...), sliceHead(chC, 6)...))
	for _, f := range seeds1Hop {
		fDir := path.Dir(f)
		symMap := graph.SymImports[f]
		if hits := grepHits[f]; len(hits) > 0 && len(symMap) > 0 {
			if lines := readFileLines(repoRoot, f); len(lines) > 0 {
				var win strings.Builder
				for _, h := range hits {
					lo := max(0, h.Line-10)
					hi := min(len(lines), h.Line+10)
					for i := lo; i < hi; i++ {
						win.WriteString(lines[i])
						win.WriteByte('\n')
					}
				}
				winText := win.String()
				for sym, tgt := range symMap {
					if len(sym) >= 3 && strings.Contains(winText, sym) {
						chDScores[tgt] += 10.0
						if calledSyms[tgt] == nil {
							calledSyms[tgt] = make(map[string]bool)
						}
						calledSyms[tgt][sym] = true
					}
				}
			}
		}
		for _, tgt := range graph.Imports[f] {
			if srcSet[tgt] && manifest.StatusFor(tgt) != SurfaceLowActivity {
				skel := readCompactSkeleton(repoRoot, tgt, 18)
				ov := tokenOverlap(tokenizeText(tgt+" "+skel), allQueryTokens)
				samePkg := 0.0
				if path.Dir(tgt) == fDir {
					samePkg = 2.5
				}
				chDScores[tgt] += 2.0 + samePkg + 0.8*float64(ov) + 0.5*filenameStemBoost(tgt, taskTokens)
			}
		}
		callers := graph.ImportedBy[f]
		if len(callers) > 8 {
			callers = callers[:8]
		}
		for _, caller := range callers {
			if srcSet[caller] && manifest.StatusFor(caller) != SurfaceLowActivity {
				ov := tokenOverlap(tokenizeText(caller), allQueryTokens)
				samePkg := 0.0
				if path.Dir(caller) == fDir {
					samePkg = 1.5
				}
				chDScores[caller] += 1.2 + samePkg + 0.6*float64(ov) + 0.5*filenameStemBoost(caller, taskTokens)
			}
		}
	}
	seedSet := make(map[string]bool, len(seeds1Hop))
	for _, f := range seeds1Hop {
		seedSet[f] = true
	}
	hop1Files := topScoredKeys(chDScores, 12)
	twoHopScores := make(map[string]float64)
	for _, hop1 := range hop1Files {
		hopDir := path.Dir(hop1)
		neighbors := append(append([]string{}, graph.Imports[hop1]...), graph.ImportedBy[hop1]...)
		for _, tgt := range neighbors {
			if !srcSet[tgt] || seedSet[tgt] || chDScores[tgt] > 0 || manifest.StatusFor(tgt) == SurfaceLowActivity {
				continue
			}
			skel := readCompactSkeleton(repoRoot, tgt, 18)
			ov := tokenOverlap(tokenizeText(tgt+" "+skel), allQueryTokens)
			samePkg := 0.0
			if path.Dir(tgt) == hopDir {
				samePkg = 2.5
			}
			score := 0.5 * (2.0 + samePkg + 0.8*float64(ov) + 0.5*filenameStemBoost(tgt, taskTokens))
			if score > twoHopScores[tgt] {
				twoHopScores[tgt] = score
			}
		}
	}
	for _, tgt := range topScoredKeys(twoHopScores, 4) {
		chDScores[tgt] += twoHopScores[tgt]
	}
	chD := topScoredKeys(chDScores, 12)

	// Ch-F: Pure-Go git co-change neighbor expansion from top Stage-1 seeds.
	coSeeds := uniqueStrings(append(append(sliceHead(chB, 4), sliceHead(chA, 3)...), sliceHead(chC, 3)...))
	if len(coSeeds) > 8 {
		coSeeds = coSeeds[:8]
	}
	activeAllowed := make(map[string]bool, len(srcSet))
	for f := range srcSet {
		if manifest.StatusFor(f) != SurfaceLowActivity {
			activeAllowed[f] = true
		}
	}
	chF := cochange.Expand(coSeeds, activeAllowed, coChangeMaxCandidates)

	// Ch-G: High-signal filename/stem lexical match channel across active source files.
	chG := rankFilenameStemMatches(allSrcFiles, manifest, taskTokens, 6)

	channels := map[string][]string{
		"ChA_cc":        chA,
		"ChB_grep":      chB,
		"ChC_mod":       chC,
		"ChD_1hop":      chD,
		"ChE_http_flow": chE,
		"ChF_cochange":  chF,
		"ChG_stem":      chG,
		"ChH_error":     errMatched,
	}
	pool := mergeRecallPool(channels, maxVerifyPool)
	pool = injectPairedSources(opts.Task, pool, testFiles, srcSet, maxVerifyPool)
	pool = injectErrorMatchedSources(errMatched, pool, maxVerifyPool)
	if len(pool) == 0 {
		return VerifyResult{}, false
	}

	// Stage 2: Build evidence-grounded code-snippet dossier for pool candidates.
	poolSet := make(map[string]bool, len(pool))
	for _, f := range pool {
		poolSet[f] = true
	}

	errorHints := make(map[string]string, len(errMatched))
	for _, f := range errMatched {
		if hint := matchedErrorHint(task, errorStringsByFile[f]); hint != "" {
			errorHints[f] = hint
		}
	}

	dossiers := buildStage2Dossiers(repoRoot, pool, poolSet, manifest, graph, grepHits, calledSyms, allQueryTokens, stage2SnippetLines, stage2SnippetChars, errorHints)
	s2Prompt := buildStage2Prompt(task, manifest.Summary, dossiers)

	s2Resp, err := client.Generate(ctx, llm.Request{Prompt: s2Prompt})
	if err != nil && isRetryableStage2Err(err) {
		warnf(opts.Warn, "cc spec: -verify Stage 2 timed out/empty (%v); retrying once with half-length snippets\n", err)
		compactDossiers := buildStage2Dossiers(repoRoot, pool, poolSet, manifest, graph, grepHits, calledSyms, allQueryTokens, stage2SnippetLines/2, stage2SnippetChars/2, errorHints)
		s2Resp, err = client.Generate(ctx, llm.Request{Prompt: buildStage2Prompt(task, manifest.Summary, compactDossiers)})
	}
	if err != nil {
		warnf(opts.Warn, "cc spec: -verify Stage 2 failed (%v); falling back to Layer-1 deterministic spec\n", err)
		return VerifyResult{}, false
	}
	parsed, err := parseStage2Result(s2Resp.Text, srcSet, pool)
	if err != nil || (len(parsed.Edit) == 0 && len(parsed.NewFiles) == 0) {
		warnf(opts.Warn, "cc spec: -verify Stage 2 returned invalid/empty edit set (%v); falling back to Layer-1 deterministic spec\n", err)
		return VerifyResult{}, false
	}
	parsed = remapParsedTests(parsed, srcSet)

	editAnchors := make([]FileAnchor, 0, len(parsed.Edit))
	editSeen := make(map[string]bool, len(parsed.Edit))
	for _, item := range parsed.Edit {
		if editSeen[item.Path] {
			continue
		}
		editSeen[item.Path] = true
		syms := resolveVerifiedSymbols(symByFile[item.Path], item.Symbol, keywords)
		reason := clipReason(item.Reason)
		if reason == "" {
			reason = "verified"
		}
		editAnchors = append(editAnchors, FileAnchor{
			Path:    item.Path,
			Reason:  reason,
			Symbols: syms,
		})
	}

	var roAnchors []FileAnchor
	roSeen := make(map[string]bool)
	for _, p := range parsed.ReadOnly {
		if editSeen[p] || roSeen[p] {
			continue
		}
		roSeen[p] = true
		roAnchors = append(roAnchors, FileAnchor{
			Path:    p,
			Reason:  "verified-read-only",
			Symbols: pickSymbolAnchors(symByFile[p], keywords, 2),
		})
		if len(roAnchors) >= 5 {
			break
		}
	}
	return VerifyResult{
		Edit:     editAnchors,
		ReadOnly: roAnchors,
		NewFiles: parsed.NewFiles,
	}, true
}

// mergeRecallPool performs a monotonic multi-channel union with reserved per-channel quotas
// followed by RRF backfill up to capN, ensuring no channel crowds out another.
func mergeRecallPool(channels map[string][]string, capN int) []string {
	quotas := []struct {
		name  string
		quota int
	}{
		{"ChG_stem", 4},
		{"ChB_grep", 7},
		{"ChD_1hop", 7},
		{"ChE_http_flow", 6},
		{"ChF_cochange", 6},
		{"ChC_mod", 5},
		{"ChA_cc", 5},
	}
	var pool []string
	seen := make(map[string]bool, capN)
	for _, q := range quotas {
		list := channels[q.name]
		for i := 0; i < len(list) && i < q.quota && len(pool) < capN; i++ {
			f := list[i]
			if !seen[f] {
				seen[f] = true
				pool = append(pool, f)
			}
		}
	}
	rrf := make(map[string]float64)
	for _, list := range channels {
		for idx, f := range list {
			rrf[f] += 1.0 / (10.0 + float64(idx))
		}
	}
	for _, f := range topScoredKeys(rrf, capN*2) {
		if len(pool) >= capN {
			break
		}
		if !seen[f] {
			seen[f] = true
			pool = append(pool, f)
		}
	}
	return pool
}

func parseStage1Plan(raw string) (stage1Plan, error) {
	s := extractJSONObject(raw)
	var out stage1Plan
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return stage1Plan{}, err
	}
	return out, nil
}

func parseStage2Result(raw string, srcSet map[string]bool, pool []string) (stage2Result, error) {
	s := extractJSONObject(raw)
	var envelope struct {
		Edit     []json.RawMessage `json:"edit"`
		ReadOnly []json.RawMessage `json:"read_only"`
		NewFiles []json.RawMessage `json:"new_files"`
	}
	if err := json.Unmarshal([]byte(s), &envelope); err != nil {
		return stage2Result{}, err
	}
	var res stage2Result
	for _, item := range envelope.Edit {
		var obj stage2EditItem
		if json.Unmarshal(item, &obj) == nil && (obj.Path != "" || obj.Index > 0) {
			p := resolveStage2Ref(obj.Path, obj.Index, pool, srcSet)
			if p != "" {
				obj.Path = p
				obj.Reason = clipReason(obj.Reason)
				res.Edit = append(res.Edit, obj)
			}
			continue
		}
		var idx int
		if json.Unmarshal(item, &idx) == nil && idx > 0 {
			if p := resolveStage2Ref("", idx, pool, srcSet); p != "" {
				res.Edit = append(res.Edit, stage2EditItem{Path: p})
			}
			continue
		}
		var str string
		if json.Unmarshal(item, &str) == nil && str != "" {
			if p := resolveStage2Ref(str, 0, pool, srcSet); p != "" {
				res.Edit = append(res.Edit, stage2EditItem{Path: p})
			}
		}
	}
	for _, item := range envelope.ReadOnly {
		var str string
		if json.Unmarshal(item, &str) == nil && str != "" {
			if p := resolveStage2Ref(str, 0, pool, srcSet); p != "" {
				res.ReadOnly = append(res.ReadOnly, p)
			}
			continue
		}
		var idx int
		if json.Unmarshal(item, &idx) == nil && idx > 0 {
			if p := resolveStage2Ref("", idx, pool, srcSet); p != "" {
				res.ReadOnly = append(res.ReadOnly, p)
			}
		}
	}
	newSeen := make(map[string]bool)
	for _, item := range envelope.NewFiles {
		var obj NewFileTarget
		if json.Unmarshal(item, &obj) == nil && obj.Path != "" {
			if p := sanitizeNewFilePath(obj.Path, srcSet); p != "" && !newSeen[p] {
				newSeen[p] = true
				res.NewFiles = append(res.NewFiles, NewFileTarget{Path: p, Reason: strings.TrimSpace(obj.Reason)})
			}
			continue
		}
		var str string
		if json.Unmarshal(item, &str) == nil && str != "" {
			if p := sanitizeNewFilePath(str, srcSet); p != "" && !newSeen[p] {
				newSeen[p] = true
				res.NewFiles = append(res.NewFiles, NewFileTarget{Path: p})
			}
		}
	}
	return res, nil
}

func sanitizeNewFilePath(p string, srcSet map[string]bool) string {
	p = strings.TrimSpace(strings.Trim(p, "`'\""))
	p = strings.TrimPrefix(filepath.ToSlash(p), "./")
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "..") || strings.HasSuffix(p, "/") {
		return ""
	}
	if srcSet[p] {
		return ""
	}
	return path.Clean(p)
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func sanitizeRepoPath(p string, srcSet map[string]bool) string {
	p = strings.TrimSpace(strings.Trim(p, "`'\""))
	p = strings.TrimPrefix(filepath.ToSlash(p), "./")
	if srcSet[p] {
		return p
	}
	return ""
}

func resolveStage2Ref(rawPath string, index int, pool []string, srcSet map[string]bool) string {
	p := strings.TrimSpace(rawPath)
	if p == "" && index > 0 && index <= len(pool) {
		p = pool[index-1]
	}
	if p == "" {
		return ""
	}
	if isTestFile(p) {
		if src := pairTestToSource(p, srcSet); src != "" {
			p = src
		}
	}
	return sanitizeRepoPath(p, srcSet)
}

func clipReason(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, ".\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if len(s) > 80 {
		s = strings.TrimSpace(s[:80])
	}
	return s
}

func injectPairedSources(task string, pool, testFiles []string, srcSet map[string]bool, capN int) []string {
	var paired []string
	seen := make(map[string]bool)
	add := func(src string) {
		if src == "" || seen[src] || !srcSet[src] {
			return
		}
		seen[src] = true
		paired = append(paired, src)
	}
	for _, t := range testsMentionedInTask(task, testFiles) {
		add(pairTestToSource(t, srcSet))
	}
	for _, f := range pool {
		if isTestFile(f) {
			add(pairTestToSource(f, srcSet))
		}
	}
	if len(paired) == 0 {
		return pool
	}
	out := uniqueStrings(append(paired, pool...))
	if capN > 0 && len(out) > capN {
		out = out[:capN]
	}
	return out
}

func remapParsedTests(parsed stage2Result, srcSet map[string]bool) stage2Result {
	remap := func(p string) string {
		if isTestFile(p) {
			if src := pairTestToSource(p, srcSet); src != "" {
				return src
			}
			return ""
		}
		return p
	}
	var edit []stage2EditItem
	seen := make(map[string]bool)
	for _, item := range parsed.Edit {
		p := remap(item.Path)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		item.Path = p
		edit = append(edit, item)
	}
	parsed.Edit = edit
	var ro []string
	roSeen := make(map[string]bool)
	for _, p := range parsed.ReadOnly {
		p = remap(p)
		if p == "" || seen[p] || roSeen[p] {
			continue
		}
		roSeen[p] = true
		ro = append(ro, p)
	}
	parsed.ReadOnly = ro
	return parsed
}

func resolveVerifiedSymbols(fileSyms []state.Symbol, verifiedName string, keywords []string) []SymbolAnchor {
	var out []SymbolAnchor
	name := strings.TrimSpace(verifiedName)
	if name != "" {
		// Strip trailing () or module prefix if the model included it.
		name = strings.TrimSuffix(name, "()")
		if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
			name = name[dot+1:]
		}
		for _, s := range fileSyms {
			if strings.EqualFold(s.Name, name) {
				out = append(out, SymbolAnchor{Name: s.Name, Kind: s.Kind, StartLine: s.StartLine, EndLine: s.EndLine})
				break
			}
		}
	}
	for _, s := range pickSymbolAnchors(fileSyms, keywords, 3) {
		dup := false
		for _, existing := range out {
			if existing.Name == s.Name && existing.StartLine == s.StartLine {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, s)
		}
		if len(out) >= 4 {
			break
		}
	}
	return out
}

func grepActiveFiles(
	ctx context.Context,
	repoRoot string,
	terms []string,
	allSrcFiles []string,
	srcSet map[string]bool,
	manifest SurfaceManifest,
) (map[string]float64, map[string][]grepHit) {
	scores := make(map[string]float64)
	hits := make(map[string][]grepHit)
	N := float64(max(len(allSrcFiles), 1))
	useGit := dirExists(repoRoot, ".git")

	for _, term := range terms {
		term = strings.TrimSpace(term)
		if len(term) < 3 {
			continue
		}
		perFile := make(map[string][]grepHit)
		if useGit {
			gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			cmd := exec.CommandContext(gctx, "git", "-C", repoRoot, "grep", "-I", "-F", "-i", "-n", term)
			out, _ := cmd.Output()
			cancel()
			for _, line := range strings.Split(string(out), "\n") {
				parts := strings.SplitN(line, ":", 3)
				if len(parts) != 3 {
					continue
				}
				f := filepath.ToSlash(parts[0])
				if !srcSet[f] {
					continue
				}
				lno, err := strconv.Atoi(parts[1])
				if err != nil {
					continue
				}
				if len(perFile[f]) < 3 {
					perFile[f] = append(perFile[f], grepHit{Line: lno, Term: term, Text: strings.TrimSpace(parts[2])})
				}
			}
		} else {
			lowTerm := strings.ToLower(term)
			for _, f := range allSrcFiles {
				lines := readFileLines(repoRoot, f)
				for idx, ln := range lines {
					if strings.Contains(strings.ToLower(ln), lowTerm) {
						perFile[f] = append(perFile[f], grepHit{Line: idx + 1, Term: term, Text: strings.TrimSpace(ln)})
						if len(perFile[f]) >= 3 {
							break
						}
					}
				}
			}
		}
		df := float64(len(perFile))
		if df == 0 {
			continue
		}
		idf := math.Log((N + 1.0) / (df + 1.0))
		for f, fhits := range perFile {
			w := 1.0
			switch manifest.StatusFor(f) {
			case SurfaceLowActivity:
				w = 0.25
			case SurfaceSecondary:
				w = 0.7
			}
			scores[f] += idf * w * (1.0 + 0.15*float64(len(fhits)-1))
			hits[f] = append(hits[f], fhits...)
		}
	}
	return scores, hits
}

func extractEvidenceSnippet(
	repoRoot, rel string,
	hits []grepHit,
	calledSyms map[string]bool,
	queryTokens map[string]bool,
	maxLines, maxChars int,
) string {
	lines := readFileLines(repoRoot, rel)
	if len(lines) == 0 {
		return ""
	}
	if maxLines <= 0 {
		maxLines = stage2SnippetLines
	}
	if maxChars <= 0 {
		maxChars = stage2SnippetChars
	}

	grepAt := make(map[int]bool, len(hits))
	for _, h := range hits {
		grepAt[h.Line] = true
	}

	type scoredLine struct {
		line, score int
	}
	var centers []scoredLine
	for idx, ln := range lines {
		n := idx + 1
		trimmed := strings.TrimSpace(ln)
		score := tokenOverlap(tokenizeText(ln), queryTokens) * 3
		if grepAt[n] {
			score += 8
		}
		if len(calledSyms) > 0 {
			for sym := range calledSyms {
				if strings.Contains(ln, "def "+sym) || strings.Contains(ln, "function "+sym) ||
					strings.Contains(ln, "func "+sym) || strings.Contains(ln, "const "+sym) ||
					(strings.Contains(ln, sym+"(") && (strings.Contains(ln, "public ") || strings.Contains(ln, "private ") || strings.Contains(ln, "protected ") || strings.Contains(ln, "void ") || strings.Contains(ln, "static "))) {
					score += 10
					break
				}
			}
		}
		if isImportBoilerplate(trimmed) {
			score -= 6
		}
		if score > 0 {
			centers = append(centers, scoredLine{n, score})
		}
	}
	sort.Slice(centers, func(i, j int) bool {
		if centers[i].score != centers[j].score {
			return centers[i].score > centers[j].score
		}
		return centers[i].line < centers[j].line
	})

	selected := make(map[int]bool)
	addWindow := func(center, radius int) {
		lo := max(1, center-radius)
		hi := min(len(lines), center+radius)
		for i := lo; i <= hi && len(selected) < maxLines; i++ {
			selected[i] = true
		}
	}
	for _, c := range centers {
		if len(selected) >= maxLines {
			break
		}
		addWindow(c.line, 4)
	}

	sigBudget := maxChars / 3
	if sigBudget < 180 {
		sigBudget = min(180, maxChars)
	}
	skel := extractCompactSkeleton(strings.Join(lines, "\n"), 8)
	head := ""
	if skel != "" {
		head = "signatures:\n" + skel
		if len(head) > sigBudget {
			head = head[:sigBudget]
		}
	}

	if len(selected) == 0 {
		for idx, ln := range lines {
			if len(selected) >= maxLines {
				break
			}
			if isSkeletonLine(strings.TrimSpace(ln)) {
				selected[idx+1] = true
			}
		}
	}
	if len(selected) == 0 {
		for i := 1; i <= len(lines) && i <= maxLines; i++ {
			selected[i] = true
		}
	}

	var lineNums []int
	for n := range selected {
		lineNums = append(lineNums, n)
	}
	sort.Ints(lineNums)
	remain := maxChars - len(head)
	if head != "" {
		remain--
	}
	if remain < 0 {
		remain = 0
	}
	var b strings.Builder
	for _, n := range lineNums {
		row := fmt.Sprintf("%4d: %s\n", n, lines[n-1])
		if b.Len()+len(row) > remain {
			break
		}
		b.WriteString(row)
	}
	evidence := strings.TrimRight(b.String(), "\n")
	switch {
	case head == "":
		return evidence
	case evidence == "":
		return head
	default:
		return head + "\n" + evidence
	}
}

func isImportBoilerplate(trimmed string) bool {
	return strings.HasPrefix(trimmed, "import ") ||
		strings.HasPrefix(trimmed, "from ") ||
		strings.HasPrefix(trimmed, "package ") ||
		strings.HasPrefix(trimmed, "#include") ||
		strings.HasPrefix(trimmed, "using ") ||
		strings.HasPrefix(trimmed, "require(")
}

func groupByModuleDir(files []string) map[string][]string {
	groups := make(map[string][]string)
	for _, f := range files {
		f = filepath.ToSlash(f)
		parts := strings.Split(f, "/")
		mod := "."
		switch {
		case len(parts) >= 3:
			mod = parts[0] + "/" + parts[1]
		case len(parts) == 2:
			mod = parts[0]
		}
		groups[mod] = append(groups[mod], f)
	}
	return groups
}

func collectGrepTerms(llmTerms []string, task string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(t string) {
		t = strings.TrimSpace(t)
		if len(t) < 3 {
			return
		}
		low := strings.ToLower(t)
		if seen[low] {
			return
		}
		seen[low] = true
		out = append(out, t)
	}
	for _, t := range llmTerms {
		add(t)
		if len(out) >= 10 {
			break
		}
	}
	for _, m := range promptQuoteRe.FindAllStringSubmatch(task, -1) {
		add(m[1])
	}
	for _, m := range promptIdentRe.FindAllString(task, -1) {
		add(m)
	}
	return out
}

func tokenizeText(s string) map[string]bool {
	s = camelSplitRe.ReplaceAllString(s, "$1 $2")
	out := make(map[string]bool)
	for _, tok := range tokenWordRe.FindAllString(strings.ToLower(s), -1) {
		for _, part := range strings.Split(tok, "_") {
			if len(part) >= 3 && !verifyStopword[part] {
				out[part] = true
			}
		}
		if len(tok) >= 3 && !verifyStopword[tok] {
			out[tok] = true
		}
	}
	return out
}

func tokenOverlap(a, b map[string]bool) int {
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func topScoredKeys(m map[string]float64, limit int) []string {
	type kv struct {
		k string
		v float64
	}
	arr := make([]kv, 0, len(m))
	for k, v := range m {
		arr = append(arr, kv{k, v})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].v != arr[j].v {
			return arr[i].v > arr[j].v
		}
		return arr[i].k < arr[j].k
	})
	if len(arr) > limit {
		arr = arr[:limit]
	}
	out := make([]string, len(arr))
	for i, x := range arr {
		out[i] = x.k
	}
	return out
}

func readFileLines(repoRoot, rel string) []string {
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil || len(data) == 0 {
		return nil
	}
	if len(data) > 256*1024 {
		data = data[:256*1024]
	}
	return strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
}

func readCompactSkeleton(repoRoot, rel string, maxLines int) string {
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil || len(data) == 0 {
		return ""
	}
	if len(data) > 64*1024 {
		data = data[:64*1024]
	}
	return extractCompactSkeleton(string(data), maxLines)
}

func sliceHead(s []string, n int) []string {
	if len(s) <= n {
		return append([]string(nil), s...)
	}
	return append([]string(nil), s[:n]...)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func filterInSet(in []string, set map[string]bool, limit int) []string {
	var out []string
	for _, s := range in {
		if set[s] {
			out = append(out, s)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func sortedKeys(m map[string]bool, limit int) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func warnf(w io.Writer, format string, args ...any) {
	if w != nil {
		fmt.Fprintf(w, format, args...)
	}
}

func matchedErrorHint(task string, errorStrings []string) string {
	var matched []string
	seen := make(map[string]bool, len(errorStrings))
	for _, raw := range errorStrings {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			continue
		}
		if errorStringMatchScore(task, []string{raw}) <= 0 {
			continue
		}
		seen[raw] = true
		runes := []rune(raw)
		if len(runes) > 60 {
			raw = strings.TrimSpace(string(runes[:57])) + "..."
		}
		matched = append(matched, strconv.Quote(raw))
		if len(matched) >= 2 {
			break
		}
	}
	if len(matched) == 0 {
		return ""
	}
	return " [matched errors: " + strings.Join(matched, ", ") + "]"
}

func buildStage2Dossiers(
	repoRoot string,
	pool []string,
	poolSet map[string]bool,
	manifest SurfaceManifest,
	graph FlowGraph,
	grepHits map[string][]grepHit,
	calledSyms map[string]map[string]bool,
	allQueryTokens map[string]bool,
	maxLines, maxChars int,
	errorHints ...map[string]string,
) []string {
	dossiers := make([]string, len(pool))
	var wg sync.WaitGroup
	for idx, f := range pool {
		wg.Add(1)
		go func(idx int, f string) {
			defer wg.Done()
			st := manifest.StatusFor(f)
			hint := ""
			if len(errorHints) > 0 {
				hint = errorHints[0][f]
			}
			var edgeParts []string
			if imp := filterInSet(graph.Imports[f], poolSet, 5); len(imp) > 0 {
				edgeParts = append(edgeParts, "imports: "+strings.Join(imp, ", "))
			}
			if by := filterInSet(graph.ImportedBy[f], poolSet, 5); len(by) > 0 {
				edgeParts = append(edgeParts, "imported_by: "+strings.Join(by, ", "))
			}
			if fb := filterInSet(graph.FEToBE[f], poolSet, 4); len(fb) > 0 {
				edgeParts = append(edgeParts, "fetches_routes_in: "+strings.Join(fb, ", "))
			}
			if bf := filterInSet(graph.BEToFE[f], poolSet, 4); len(bf) > 0 {
				edgeParts = append(edgeParts, "fetched_by: "+strings.Join(bf, ", "))
			}
			if cs := sortedKeys(calledSyms[f], 5); len(cs) > 0 {
				edgeParts = append(edgeParts, "called_syms_near_hit: "+strings.Join(cs, ", "))
			}
			edgeStr := ""
			if len(edgeParts) > 0 {
				edgeStr = " | " + strings.Join(edgeParts, " ; ")
			}
			snip := extractEvidenceSnippet(repoRoot, f, grepHits[f], calledSyms[f], allQueryTokens, maxLines, maxChars)
			dossiers[idx] = fmt.Sprintf("=== [%d] %s%s [%s]%s ===\n%s", idx+1, f, hint, st, edgeStr, snip)
		}(idx, f)
	}
	wg.Wait()
	return dossiers
}

func buildStage2Prompt(task, surfaceSummary string, dossiers []string) string {
	return fmt.Sprintf(
		"Issue:\n%s\n\n%s\n\n"+
			"Stage 2 verifier. Candidates below are the only files you may select. Use the [n] index.\n"+
			"Rules:\n"+
			"1. edit ONLY files whose code MUST be modified to complete the task. Each reason must name the specific function/class/route/logic change. reason: <=8 words.\n"+
			"2. SHARED-HELPER ROOT-CAUSE PRIORITY: When a bug involves formatting, parsing, data conversion, validation, or shared business logic and BOTH a caller and the shared helper file appear in the candidate pool, the shared helper file MUST be placed in edit — NEVER relegate the shared helper to read_only while patching around it in a caller.\n"+
			"3. read_only: files that only define shared types/schemas, call/consume the target, provide config constants, or are read-only references. Do NOT put those in edit.\n"+
			"4. Prefer 1-3 high-confidence edit files. Never pad up to 5. Never add speculative siblings or co-change/flow neighbors without snippet evidence they must change.\n"+
			"5. CROSS-LAYER: promote a companion into edit ONLY when its snippet shows it must be co-edited. Weak neighbors stay read_only. Trace imports and fetches_routes_in.\n"+
			"6. new_files only for paths that do not exist yet.\n"+
			"7. Never edit [LOW-ACTIVITY/UNWIRED] files when an [ACTIVE-PRIMARY] file implements the live feature.\n"+
			"8. Tests, docs, markdown, and blog HTML stay out of edit. Drop unrelated files.\n\n"+
			"%s\n\n"+
			`Return JSON ONLY: {"edit":[{"i":1,"reason":"short"}],"read_only":[2],"new_files":[{"path":"...","reason":"short"}]}`,
		task, surfaceSummary, strings.Join(dossiers, "\n\n"),
	)
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "deadline exceeded") || strings.Contains(low, "timed out") || strings.Contains(low, "timeout")
}

func isRetryableStage2Err(err error) bool {
	if err == nil {
		return false
	}
	if isTimeoutErr(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "empty text output")
}

// filenameStemBoost returns a BM25F-style lexical boost when prompt tokens directly
// match a file's basename stem (and parent directory, e.g. mcp/types.py, jobs/service.py,
// web/routes/job_pages.py, static/css/job-posting.css).
func filenameStemBoost(rel string, taskTokens map[string]bool) float64 {
	if len(taskTokens) == 0 {
		return 0
	}
	base := path.Base(filepath.ToSlash(rel))
	stem := strings.TrimSuffix(base, path.Ext(base))
	lowStem := strings.ToLower(stem)
	if lowStem == "" || lowStem == "__init__" {
		return 0
	}
	stemTokens := tokenizeText(stem)
	matched := tokenOverlap(stemTokens, taskTokens)
	if matched == 0 {
		return 0
	}
	boost := 5.0 * float64(matched)
	if len(stemTokens) > 0 && matched == len(stemTokens) {
		boost += 5.0
	}
	if len(lowStem) >= 3 && taskTokens[lowStem] {
		boost += 3.0
	}
	parentDir := path.Base(path.Dir(filepath.ToSlash(rel)))
	if parentDir != "" && parentDir != "." && parentDir != "/" {
		if dirMatched := tokenOverlap(tokenizeText(parentDir), taskTokens); dirMatched > 0 {
			boost += 4.0 * float64(dirMatched)
		}
	}
	return boost
}

// rankFilenameStemMatches returns active source files with strong exact/full stem matches
// to prompt tokens so high-signal files are not crowded out during channel merge.
func rankFilenameStemMatches(allSrcFiles []string, manifest SurfaceManifest, taskTokens map[string]bool, limit int) []string {
	if len(taskTokens) == 0 || limit <= 0 {
		return nil
	}
	scores := make(map[string]float64)
	for _, f := range allSrcFiles {
		if manifest.StatusFor(f) == SurfaceLowActivity {
			continue
		}
		if b := filenameStemBoost(f, taskTokens); b >= 8.0 {
			scores[f] = b
		}
	}
	return topScoredKeys(scores, limit)
}
