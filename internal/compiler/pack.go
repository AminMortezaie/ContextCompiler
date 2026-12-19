package compiler

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

// reservedBudgetShare is the fraction of the token budget held back for test
// files related to retrieved sources and for frontend/template files, so dense
// recurrent source files cannot crowd them out.
const reservedBudgetShare = 0.40

// frontendSummaryTokens caps a related frontend file that no longer fits the
// remaining budget: it is packed as a short head/selector summary instead of
// being dropped.
const frontendSummaryTokens = 60

// frontendExts are non-Python/non-Go source types that belong in the reserve:
// CSS/HTML/JS/TS and template languages.
var frontendExts = map[string]bool{
	".css": true, ".html": true, ".htm": true,
	".js": true, ".mjs": true, ".cjs": true, ".jsx": true,
	".ts": true, ".tsx": true,
	".vue": true, ".svelte": true,
	".tmpl": true, ".tpl": true, ".hbs": true, ".handlebars": true,
	".ejs": true, ".erb": true, ".liquid": true, ".j2": true, ".jinja": true,
}

type packResult struct {
	text     string
	selected []string
	edges    []PackedEdge
	audit    []AuditEntry
}

type packCand struct {
	scoredEnt
	tok     int
	density float64
	kind    string // node | edge | snippet
	edge    memory.Edge
	ep      memory.Episode
	text    string
}

func (c packCand) auditID() string {
	switch c.kind {
	case "edge":
		return c.edge.ID
	case "snippet":
		return c.ep.ID
	default:
		return c.e.ID
	}
}

// budgetPack density-packs nodes, then incident edges (fact snippets), then
// episode provenance snippets, under the same token budget. A share of the
// budget is reserved for related test files and frontend/template files.
func budgetPack(ranked []scoredEnt, edges []memory.Edge, episodes []memory.Episode, tokenBudget int, rankOrderOnly bool) packResult {
	return budgetPackWithSlices(ranked, edges, episodes, tokenBudget, rankOrderOnly, sliceContext{})
}

func budgetPackWithSlices(ranked []scoredEnt, edges []memory.Edge, episodes []memory.Episode, tokenBudget int, rankOrderOnly bool, sliceCtx sliceContext) packResult {
	cands := make([]packCand, 0, len(ranked)+len(edges)+len(episodes))
	for _, r := range ranked {
		text := r.e.PackText() + "\n\n"
		tok := tokens.Estimate(text)
		if tok <= 0 {
			tok = 1
		}
		// Density uses the header-only size when that is smaller than the
		// stored excerpt, so a file is not ranked down merely because its
		// excerpt is long while it ends up packed as a short stub.
		cost := tok
		if h := headerTokens(r.e); frontendFilePath(entityFilePath(r.e)) && h < cost {
			cost = (3*h + cost) / 4
		}
		cands = append(cands, packCand{scoredEnt: r, tok: tok, density: r.score / float64(cost), kind: "node", text: text})
	}
	for _, e := range edges {
		text := e.PackText() + "\n"
		tok := tokens.Estimate(text)
		if tok <= 0 {
			tok = 1
		}
		cands = append(cands, packCand{
			scoredEnt: scoredEnt{score: 1.5, source: SourceExpand, reason: "typed-edge"},
			tok:       tok,
			density:   1.5 / float64(tok),
			kind:      "edge",
			edge:      e,
			text:      text,
		})
	}
	for _, ep := range episodes {
		text := ep.PackText() + "\n"
		tok := tokens.Estimate(text)
		if tok <= 0 {
			tok = 1
		}
		cands = append(cands, packCand{
			scoredEnt: scoredEnt{score: 1.2, source: SourceExpand, reason: "episode-snippet"},
			tok:       tok,
			density:   1.2 / float64(tok),
			kind:      "snippet",
			ep:        ep,
			text:      text,
		})
	}

	if !rankOrderOnly {
		sort.SliceStable(cands, func(i, j int) bool {
			pri := func(k string) int {
				switch k {
				case "node":
					return 0
				case "edge":
					return 1
				default:
					return 2
				}
			}
			if pri(cands[i].kind) != pri(cands[j].kind) {
				return pri(cands[i].kind) < pri(cands[j].kind)
			}
			if cands[i].density == cands[j].density {
				return cands[i].score > cands[j].score
			}
			return cands[i].density > cands[j].density
		})
	}

	var nodes, others []packCand
	for _, c := range cands {
		if c.kind == "node" {
			nodes = append(nodes, c)
		} else {
			others = append(others, c)
		}
	}

	sourceStems, sourceTokens := retrievedSourceIndex(nodes)
	var normal, reserved, paired []packCand
	for _, c := range nodes {
		if strings.HasPrefix(c.reason, "test-pair:") {
			paired = append(paired, c)
			continue
		}
		if isReserveNode(c, sourceStems, sourceTokens) {
			reserved = append(reserved, c)
		} else {
			normal = append(normal, c)
		}
	}

	reserveCap := 0
	if len(reserved) > 0 && tokenBudget > 0 {
		reserveCap = int(float64(tokenBudget) * reservedBudgetShare)
	}
	// Hold back a small slice so a related frontend file that no longer fits
	// its full body can still be represented as a short summary.
	packLimit := tokenBudget
	if len(reserved) > 0 && tokenBudget > frontendSummaryTokens {
		packLimit = tokenBudget - frontendSummaryTokens
	}
	normalLimit := packLimit - reserveCap
	if normalLimit < 0 {
		normalLimit = 0
	}

	var b strings.Builder
	used := 0
	var selected []string
	var packedEdges []PackedEdge
	var fit []AuditEntry
	var kept []packCand
	selectedSet := make(map[string]bool)

	keep := func(c packCand) {
		kept = append(kept, c)
		used += c.tok
		switch c.kind {
		case "node":
			selected = append(selected, c.e.ID)
			selectedSet[c.e.ID] = true
			includeReason := fmt.Sprintf("budget-fit keep density=%.4f score=%.2f", c.density, c.score)
			if rankOrderOnly {
				includeReason = fmt.Sprintf("rank-order keep score=%.2f", c.score)
			}
			fit = append(fit, AuditEntry{
				ID: c.e.ID, Action: "include", Reason: includeReason, Score: c.score, Source: c.source,
			})
		case "edge":
			packedEdges = append(packedEdges, PackedEdge{
				ID: c.edge.ID, FromID: c.edge.FromID, ToID: c.edge.ToID, Rel: c.edge.Rel, Fact: c.edge.Fact,
			})
			fit = append(fit, AuditEntry{
				ID: c.edge.ID, Action: "include", Reason: "budget-fit edge " + c.edge.Rel,
				Score: c.score, Source: SourceExpand, EdgeID: c.edge.ID,
			})
		case "snippet":
			fit = append(fit, AuditEntry{
				ID: c.ep.ID, Action: "include", Reason: "budget-fit snippet",
				Score: c.score, Source: SourceExpand, EpisodeID: c.ep.ID,
			})
		}
	}

	drop := func(c packCand) {
		reason := fmt.Sprintf("budget-fit drop density=%.4f", c.density)
		if rankOrderOnly {
			reason = "rank-order budget drop"
		}
		id := c.auditID()
		if id == "" {
			return
		}
		a := AuditEntry{ID: id, Action: "exclude", Reason: reason, Score: c.score, Source: c.source}
		if c.kind == "edge" {
			a.EdgeID = c.edge.ID
		}
		if c.kind == "snippet" {
			a.EpisodeID = c.ep.ID
		}
		fit = append(fit, a)
	}

	// keepRelatedFrontend packs a short head/selector summary in place of a
	// frontend reserve file that no longer fits, so the file is never dropped
	// wholesale when the budget is tight. It reports whether c was handled.
	keepRelatedFrontend := func(c packCand) bool {
		cl := reserveClassOf(c)
		if cl == "" || cl == "test" {
			return false
		}
		s := frontendSummary(c, frontendSummaryTokens)
		if need := s.tok - (tokenBudget - used); need > 0 {
			for i := len(kept) - 1; i >= 0 && need > 0; i-- {
				prev := kept[i]
				if prev.tok <= need {
					continue
				}
				smaller := truncateCand(prev, prev.tok-need)
				freed := prev.tok - smaller.tok
				kept[i] = smaller
				used -= freed
				need -= freed
			}
			if need > 0 {
				drop(c)
				return true
			}
		}
		keep(s)
		return true
	}

	// Phase 1: ordinary nodes may only use the non-reserved share.
	var overflow []packCand
	for _, c := range normal {
		if used+c.tok > normalLimit && used > 0 {
			overflow = append(overflow, c)
			continue
		}
		keep(c)
	}
	// Phase 2: select reserve files by rank score, not density. The top 3
	// keyword-hit files per class (at least the required top 2) are guaranteed
	// a place; their text is truncated so a large file is never dropped for size.
	const reservePerClass = 3
	const mustKeepBudgetDiv = 32
	mustKeep := selectReserveMustKeep(reserved, reservePerClass)
	mustSet := make(map[string]bool, len(mustKeep))
	mustShare := 1
	if len(mustKeep) > 0 {
		// The guaranteed files together take only a small slice of the budget,
		// leaving room for the density pass below.
		mustShare = tokenBudget / mustKeepBudgetDiv / len(mustKeep)
		if mustShare < 1 {
			mustShare = 1
		}
	}
	for _, c := range mustKeep {
		mustSet[c.e.ID] = true
		avail := packLimit - used
		if avail < 1 {
			if !keepRelatedFrontend(c) {
				drop(c)
			}
			continue
		}
		keep(truncateCand(c, min(mustShare, avail)))
	}
	// Related tests are compact and directly exercise a retrieved source, so
	// pack them before the remaining frontend reserve to keep a frontend file
	// from crowding them out.
	var relatedTests, frontendReserve []packCand
	for _, c := range reserved {
		if mustSet[c.e.ID] {
			continue
		}
		if reserveClassOf(c) == "test" {
			relatedTests = append(relatedTests, c)
		} else {
			frontendReserve = append(frontendReserve, c)
		}
	}
	for _, c := range append(relatedTests, frontendReserve...) {
		if used+c.tok > packLimit && used > 0 {
			if !keepRelatedFrontend(c) {
				drop(c)
			}
			continue
		}
		keep(c)
	}
	// Phase 3: leftovers if the reserve was not fully consumed.
	for _, c := range overflow {
		if used+c.tok > packLimit && used > 0 {
			drop(c)
			continue
		}
		keep(c)
	}
	// Phase 4: incident edges and episode snippets.
	for _, c := range others {
		if c.kind == "edge" && used > 0 && !selectedSet[c.edge.FromID] && !selectedSet[c.edge.ToID] {
			continue
		}
		if used+c.tok > packLimit && used > 0 {
			drop(c)
			continue
		}
		keep(c)
	}
	// Phase 5: paired tests are a bonus. Pack them last so they can never
	// displace a file the ranker already chose for the budget.
	for _, c := range paired {
		if used+c.tok > packLimit && used > 0 {
			drop(c)
			continue
		}
		keep(c)
	}

	if sliceCtx.enabled() && !rankOrderOnly && tokenBudget >= 400 {
		kept, selected, fit = enrichSymbolSlices(kept, selected, fit, used, tokenBudget, sliceCtx)
	}

	for _, c := range kept {
		b.WriteString(c.text)
	}
	return packResult{text: b.String(), selected: selected, edges: packedEdges, audit: fit}
}

// headerTokens is the token cost of an entity packed as its header line only.
func headerTokens(e state.Entity) int {
	h := tokens.Estimate("[" + string(e.Kind) + ":" + e.ID + "] " + e.Title + "\n")
	if h <= 0 {
		return 1
	}
	return h
}

// entityFilePath returns a repo-relative path for file-backed entities.
func entityFilePath(e state.Entity) string {
	if p, ok := strings.CutPrefix(e.ID, "file:"); ok {
		return p
	}
	t := e.Title
	if t != "" && !strings.ContainsAny(t, " \t") && path.Ext(t) != "" {
		return t
	}
	return ""
}

// retrievedSourceIndex gathers the stems and path tokens of retrieved,
// non-test file entities so related test files can be identified.
func retrievedSourceIndex(nodes []packCand) (map[string]bool, map[string]bool) {
	stems := make(map[string]bool)
	tokens := make(map[string]bool)
	for _, c := range nodes {
		p := entityFilePath(c.e)
		if p == "" || isTestPath(p) {
			continue
		}
		stems[sourceStem(p)] = true
		for _, t := range pathTokens(p) {
			tokens[t] = true
		}
	}
	return stems, tokens
}

func isReserveNode(c packCand, sourceStems, sourceTokens map[string]bool) bool {
	p := entityFilePath(c.e)
	if p == "" {
		return false
	}
	ext := strings.ToLower(path.Ext(p))
	if isTestPath(p) {
		if sourceStems[testStem(p)] {
			return true
		}
		for _, t := range pathTokens(p) {
			if sourceTokens[t] {
				return true
			}
		}
		return false
	}
	return ext != ".py" && ext != ".go" && frontendExts[ext]
}

// reserveClassOf labels a reserve candidate by kind so each frontend flavour
// (css, html, template, js, ts) and tests get their own small quota.
func reserveClassOf(c packCand) string {
	p := entityFilePath(c.e)
	if p == "" {
		return ""
	}
	if isTestPath(p) {
		return "test"
	}
	ext := strings.ToLower(path.Ext(p))
	if ext != ".py" && ext != ".go" && frontendExts[ext] {
		switch ext {
		case ".html", ".htm":
			low := filepathSlash(p)
			if strings.Contains(low, "/templates/") || strings.Contains(low, "/template/") {
				return "template"
			}
			return "html"
		case ".css":
			return "css"
		case ".js", ".mjs", ".cjs", ".jsx":
			return "js"
		case ".ts", ".tsx":
			return "ts"
		default:
			return "template"
		}
	}
	return ""
}

// selectReserveMustKeep returns up to perClass highest-score candidates from
// each reserve class that have at least one keyword hit.
func selectReserveMustKeep(reserved []packCand, perClass int) []packCand {
	sorted := append([]packCand(nil), reserved...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].score == sorted[j].score {
			return sorted[i].density > sorted[j].density
		}
		return sorted[i].score > sorted[j].score
	})
	counts := make(map[string]int, 2)
	var out []packCand
	for _, c := range sorted {
		if c.kwHits <= 0 {
			continue
		}
		cl := reserveClassOf(c)
		if cl == "" || counts[cl] >= perClass {
			continue
		}
		counts[cl]++
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score == out[j].score {
			return out[i].density > out[j].density
		}
		return out[i].score > out[j].score
	})
	return out
}

// truncateCand shortens a candidate's packed text to at most maxTok tokens.
// It cuts on line boundaries and always keeps the first (header) line intact,
// so `[document:...]` labels are never sliced mid-word. A single very long
// line (e.g. minified JSON) falls back to a rune-safe prefix.
func truncateCand(c packCand, maxTok int) packCand {
	if maxTok < 1 {
		maxTok = 1
	}
	if c.tok <= maxTok {
		return c
	}
	finish := func(s string) packCand {
		c.text = s
		c.tok = tokens.Estimate(c.text)
		if c.tok <= 0 {
			c.tok = 1
		}
		return c
	}
	if nl := strings.IndexByte(c.text, '\n'); nl >= 0 {
		header := c.text[:nl+1]
		if tokens.Estimate(header) >= maxTok {
			// Keep the header line and its newline intact: trimming the
			// newline would concatenate the next block onto this header (and
			// repeated shrinks could slice the header itself).
			return finish(header)
		}
		rest := c.text[nl+1:]
		var b strings.Builder
		b.WriteString(header)
		for _, line := range strings.SplitAfter(rest, "\n") {
			if line == "" {
				continue
			}
			if tokens.Estimate(b.String()+line) <= maxTok {
				b.WriteString(line)
				continue
			}
			// No whole line fits: fill the remaining budget with a rune-safe
			// prefix of this line instead of dropping its content entirely.
			remaining := maxTok*tokens.CharsPerToken - b.Len()
			if remaining > 0 {
				cut := line
				if len(cut) > remaining {
					cut = cut[:remaining]
					for len(cut) > 0 && !utf8.ValidString(cut) {
						cut = cut[:len(cut)-1]
					}
				}
				b.WriteString(strings.TrimRight(cut, "\n"))
			}
			// Always terminate on a line boundary so the next item's header
			// starts its own line instead of being glued onto this text.
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			break
		}
		return finish(b.String())
	}
	limit := maxTok * tokens.CharsPerToken
	if limit < len(c.text) {
		for limit > 0 && !utf8.RuneStart(c.text[limit]) {
			limit--
		}
		c.text = c.text[:limit]
	}
	return finish(c.text)
}

// frontendSummary keeps a short head/selector excerpt of a frontend file so a
// related file is still represented when its full body cannot fit the budget.
func frontendSummary(c packCand, maxTok int) packCand {
	header, body, ok := strings.Cut(c.text, "\n")
	if !ok {
		header, body = c.text, ""
	}
	var head, selectors []string
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "/*") ||
			strings.HasPrefix(t, "*") || strings.HasPrefix(t, "-->") {
			continue
		}
		if len(head) < 3 {
			head = append(head, t)
		}
		if len(selectors) < 5 && (strings.Contains(t, "{") || strings.Contains(t, "<") ||
			strings.HasPrefix(t, "@import") || strings.HasPrefix(t, "import ")) {
			selectors = append(selectors, t)
		}
	}
	lines := append(head, selectors...)
	out := c
	out.text = header + "\n" + strings.Join(lines, "\n") + "\n\n"
	out.tok = tokens.Estimate(out.text)
	if out.tok <= 0 {
		out.tok = 1
	}
	return truncateCand(out, maxTok)
}

func isTestPath(p string) bool {
	low := strings.ToLower(filepathSlash(p))
	base := path.Base(low)
	dir := path.Dir(low)
	for _, seg := range strings.Split(dir, "/") {
		switch seg {
		case "test", "tests", "__tests__", "spec", "specs":
			return true
		}
	}
	if strings.HasPrefix(base, "test_") || strings.HasPrefix(base, "spec_") {
		return true
	}
	for _, marker := range []string{"_test.", ".test.", "_spec.", ".spec."} {
		if strings.Contains(base, marker) {
			return true
		}
	}
	return false
}

func sourceStem(p string) string {
	base := path.Base(strings.ToLower(filepathSlash(p)))
	if i := strings.LastIndex(base, "."); i > 0 {
		base = base[:i]
	}
	return base
}

func testStem(p string) string {
	stem := sourceStem(p)
	stem = strings.TrimPrefix(stem, "test_")
	stem = strings.TrimPrefix(stem, "spec_")
	stem = strings.TrimSuffix(stem, "_test")
	stem = strings.TrimSuffix(stem, "_spec")
	stem = strings.TrimSuffix(stem, ".test")
	stem = strings.TrimSuffix(stem, ".spec")
	return stem
}

func pathTokens(p string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(filepathSlash(p), func(r rune) bool {
		return r == '/' || r == '_' || r == '-' || r == '.'
	}) {
		for _, seg := range splitCamel(part) {
			seg = strings.ToLower(seg)
			if len(seg) < 3 {
				continue
			}
			switch seg {
			case "test", "tests", "spec", "specs", "src", "lib", "index", "main", "file", "files":
				continue
			}
			out = append(out, seg)
		}
	}
	return out
}

// splitCamel splits a path segment on camelCase boundaries (e.g. boardJS →
// board, JS; jobPosting → job, Posting).
func splitCamel(s string) []string {
	rs := []rune(s)
	var out []string
	start := 0
	for i := 1; i < len(rs); i++ {
		prev, cur := rs[i-1], rs[i]
		if unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			out = append(out, string(rs[start:i]))
			start = i
		}
	}
	out = append(out, string(rs[start:]))
	return out
}

func filepathSlash(p string) string {
	return strings.ReplaceAll(p, "\\", "/")
}

// enrichSymbolSlices upgrades the highest-scored selected file candidates from
// 1-line stubs / head excerpts to surgical symbol slices (or file excerpts when
// no CBM symbols exist for that file type, e.g. CSS/HTML). When the budget is
// already full, it trades only the lowest-scored tail stubs (strictly weaker
// than the file being enriched, up to 20% of tokenBudget) so top-ranked files
// carry real code without losing high-scoring candidates.
func enrichSymbolSlices(kept []packCand, selected []string, fit []AuditEntry, used, tokenBudget int, sc sliceContext) ([]packCand, []string, []AuditEntry) {
	if !sc.enabled() || len(kept) == 0 {
		return kept, selected, fit
	}
	idxs := make([]int, 0, len(kept))
	for i, c := range kept {
		if c.kind == "node" && entityFilePath(c.e) != "" {
			idxs = append(idxs, i)
		}
	}
	if len(idxs) == 0 {
		return kept, selected, fit
	}
	sort.SliceStable(idxs, func(a, b int) bool {
		return kept[idxs[a]].score > kept[idxs[b]].score
	})

	// Order candidates for tail eviction by lowest score first.
	evictOrder := make([]int, len(idxs))
	copy(evictOrder, idxs)
	for i, j := 0, len(evictOrder)-1; i < j; i, j = i+1, j-1 {
		evictOrder[i], evictOrder[j] = evictOrder[j], evictOrder[i]
	}

	dropped := make(map[int]bool)
	evictPos := 0
	maxTradeBudget := tokenBudget * 20 / 100
	traded := 0

	const maxSlicePerFile = 42
	const minSlicePerFile = 14
	const maxEnrichedFiles = 14

	enriched := 0
	for _, idx := range idxs {
		if enriched >= maxEnrichedFiles || dropped[idx] {
			break
		}
		c := kept[idx]
		rel := entityFilePath(c.e)
		header, _, _ := strings.Cut(c.text, "\n")
		body := ""
		if syms := sc.byFile[rel]; len(syms) > 0 {
			body = ExtractSymbolSlices(sc.repoRoot, rel, sc.keywords, syms, maxSlicePerFile)
		} else if c.e.Text != "" {
			body = strings.TrimSpace(c.e.Text)
		}
		if body == "" {
			continue
		}
		cand := c
		cand.text = header + "\n" + body + "\n\n"
		cand.tok = tokens.Estimate(cand.text)
		maxTotal := tokens.Estimate(header+"\n") + maxSlicePerFile
		if cand.tok > maxTotal {
			cand = truncateCand(cand, maxTotal)
		}
		if cand.tok-tokens.Estimate(header+"\n") < minSlicePerFile {
			continue
		}

		need := used + (cand.tok - c.tok) - tokenBudget
		if need > 0 {
			if traded+need > maxTradeBudget {
				continue
			}
			// Collect lowest-scored tail nodes to trade for this slice.
			var toDrop []int
			freed := 0
			for p := evictPos; p < len(evictOrder) && freed < need; p++ {
				ei := evictOrder[p]
				if ei == idx || dropped[ei] {
					continue
				}
				if kept[ei].score >= c.score*0.60 {
					break
				}
				toDrop = append(toDrop, ei)
				freed += kept[ei].tok
			}
			if freed < need {
				continue
			}
			for _, ei := range toDrop {
				dropped[ei] = true
				used -= kept[ei].tok
			}
			for evictPos < len(evictOrder) && dropped[evictOrder[evictPos]] {
				evictPos++
			}
			traded += need
		}

		used += cand.tok - c.tok
		kept[idx] = cand
		enriched++
	}

	if len(dropped) == 0 {
		return kept, selected, fit
	}

	droppedIDs := make(map[string]bool, len(dropped))
	newKept := make([]packCand, 0, len(kept)-len(dropped))
	for i, c := range kept {
		if dropped[i] {
			droppedIDs[c.e.ID] = true
			continue
		}
		newKept = append(newKept, c)
	}
	newSelected := make([]string, 0, len(selected))
	for _, id := range selected {
		if !droppedIDs[id] {
			newSelected = append(newSelected, id)
		}
	}
	newFit := make([]AuditEntry, 0, len(fit))
	for _, a := range fit {
		if droppedIDs[a.ID] && a.Action == "include" {
			a.Action = "exclude"
			a.Reason = "budget-fit traded for symbol slice"
		}
		newFit = append(newFit, a)
	}
	return newKept, newSelected, newFit
}
