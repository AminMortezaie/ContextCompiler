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
const reservedBudgetShare = 0.30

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
	cands := make([]packCand, 0, len(ranked)+len(edges)+len(episodes))
	for _, r := range ranked {
		text := r.e.PackText() + "\n\n"
		tok := tokens.Estimate(text)
		if tok <= 0 {
			tok = 1
		}
		cands = append(cands, packCand{scoredEnt: r, tok: tok, density: r.score / float64(tok), kind: "node", text: text})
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
	var normal, reserved []packCand
	for _, c := range nodes {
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
	normalLimit := tokenBudget - reserveCap

	var b strings.Builder
	used := 0
	var selected []string
	var packedEdges []PackedEdge
	var fit []AuditEntry
	selectedSet := make(map[string]bool)

	keep := func(c packCand) {
		b.WriteString(c.text)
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
		avail := tokenBudget - used
		if avail < 1 {
			drop(c)
			continue
		}
		keep(truncateCand(c, min(mustShare, avail)))
	}
	for _, c := range reserved {
		if mustSet[c.e.ID] {
			continue
		}
		if used+c.tok > tokenBudget && used > 0 {
			drop(c)
			continue
		}
		keep(c)
	}
	// Phase 3: leftovers if the reserve was not fully consumed.
	for _, c := range overflow {
		if used+c.tok > tokenBudget && used > 0 {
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
		if used+c.tok > tokenBudget && used > 0 {
			drop(c)
			continue
		}
		keep(c)
	}

	return packResult{text: b.String(), selected: selected, edges: packedEdges, audit: fit}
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
func truncateCand(c packCand, maxTok int) packCand {
	if maxTok < 1 {
		maxTok = 1
	}
	if c.tok <= maxTok {
		return c
	}
	limit := maxTok * tokens.CharsPerToken
	if limit < len(c.text) {
		for limit > 0 && !utf8.RuneStart(c.text[limit]) {
			limit--
		}
		c.text = c.text[:limit]
	}
	c.tok = tokens.Estimate(c.text)
	if c.tok <= 0 {
		c.tok = 1
	}
	return c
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
