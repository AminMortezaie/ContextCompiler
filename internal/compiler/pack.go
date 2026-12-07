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

// frontendSummaryTokens caps a related frontend file that no longer fits the
// remaining budget: it is packed as a short head/selector summary instead of
// being dropped.
const frontendSummaryTokens = 60

// Packing-quality bounds. They apply to file-backed entities (repo sources),
// not to narrative org-state entities, so small facts stay packable.
const (
	// minFileItemTokens skips a file whose packed slice would be too small to
	// be useful (the near-empty micro files that used to steal budget).
	minFileItemTokens = 32
	// maxPackedItems hard-caps kept blocks so budget is not spread over dozens
	// of near-empty items.
	maxPackedItems = 25
	// topFileFloorDiv gives the highest-ranked file a real floor (budget/12 at
	// 2000 -> 166 tokens, comfortably above the required 150).
	topFileFloorDiv = 12
	// maxFileItemDiv caps one file so a single huge source cannot eat the pack.
	maxFileItemDiv = 2
)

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

// budgetPack is the test-facing wrapper around budgetPackWithText.
func budgetPack(ranked []scoredEnt, edges []memory.Edge, episodes []memory.Episode, tokenBudget int, rankOrderOnly bool) packResult {
	return budgetPackWithText(ranked, edges, episodes, tokenBudget, rankOrderOnly, nil)
}

// budgetPackWithText packs nodes, then incident edges (fact snippets), then
// episode provenance snippets, under the same token budget. A share of the
// budget is reserved for related test files and frontend/template files.
// loadFullText optionally supplies real file content for a node ID, so the
// packer does not have to rely on the short head excerpt stored in context.json.
func budgetPackWithText(ranked []scoredEnt, edges []memory.Edge, episodes []memory.Episode, tokenBudget int, rankOrderOnly bool, loadFullText func(string) (string, bool)) packResult {
	cands := make([]packCand, 0, len(ranked)+len(edges)+len(episodes))
	for _, r := range ranked {
		e := r.e
		if loadFullText != nil {
			if full, ok := loadFullText(e.ID); ok && full != "" {
				e.Text = full
			}
		}
		text := e.PackText() + "\n\n"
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
			// Rank by score first: a dense near-empty file must not outrank a
			// genuinely relevant file just because it is tiny.
			if cands[i].score != cands[j].score {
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

	topID := ""
	if len(ranked) > 0 {
		topID = ranked[0].e.ID
	}
	sourceStems, sourceTokens := retrievedSourceIndex(nodes)
	var normal, reserved, paired []packCand
	for _, c := range nodes {
		// The top-ranked node is packed first even when its extension would
		// otherwise make it a reserve file, so a keyword-less frontend source
		// cannot be demoted to a summary (or dropped) below the reserve quota.
		if c.e.ID == topID {
			normal = append(normal, c)
			continue
		}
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

	const reservePerClass = 3
	mustKeep := selectReserveMustKeep(reserved, reservePerClass)
	mustSet := make(map[string]bool, len(mustKeep))
	for _, c := range mustKeep {
		mustSet[c.e.ID] = true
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

	topFloor := tokenBudget / topFileFloorDiv
	if topFloor < minFileItemTokens {
		topFloor = minFileItemTokens
	}
	maxFileItem := tokenBudget / maxFileItemDiv
	if maxFileItem > tokenBudget {
		maxFileItem = tokenBudget
	}
	if maxFileItem < topFloor {
		maxFileItem = topFloor
	}

	isFileNode := func(c packCand) bool {
		if c.kind != "node" {
			return false
		}
		// Modules carry a useful file list too, so give them the same floor
		// rather than letting them shrink to a bare header.
		return entityFilePath(c.e) != "" || strings.HasPrefix(c.e.ID, "module:")
	}
	floorFor := func(c packCand) int {
		if !isFileNode(c) {
			return 0
		}
		if c.e.ID == topID {
			return topFloor
		}
		return minFileItemTokens
	}
	floors := make(map[string]int)
	var tooSmall []packCand
	enforceFloor := true
	trim := func(c packCand) packCand {
		if isFileNode(c) && c.tok > maxFileItem {
			c = truncateCand(c, maxFileItem)
		}
		return c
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

	keep := func(c packCand) {
		c = trim(c)
		if len(kept) >= maxPackedItems {
			drop(c)
			return
		}
		// Skip items too small to be useful while substantial content fills
		// the budget. They are held aside and only packed as a sparse-pack
		// fallback (see phase 6); guaranteed reserve files bypass this.
		if floor := floorFor(c); enforceFloor && !mustSet[c.auditID()] && c.tok < floor {
			tooSmall = append(tooSmall, c)
			return
		}
		kept = append(kept, c)
		used += c.tok
		floors[c.auditID()] = floorFor(c)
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
				target := prev.tok - need
				if floor := floors[prev.auditID()]; target < floor {
					target = floor
				}
				if target >= prev.tok {
					continue
				}
				smaller := truncateCand(prev, target)
				freed := prev.tok - smaller.tok
				if freed <= 0 {
					continue
				}
				kept[i] = smaller
				floors[smaller.auditID()] = floors[prev.auditID()]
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

	// Phase 1: ordinary nodes may only use the non-reserved share. Leave room
	// for the guaranteed reserve files so they are never crowded out by count.
	normalItemCap := maxPackedItems - len(mustKeep)
	if normalItemCap < 1 {
		normalItemCap = 1
	}
	var overflow []packCand
	normalKept := 0
	for _, c := range normal {
		effTok := c.tok
		if isFileNode(c) && effTok > maxFileItem {
			effTok = maxFileItem
		}
		if normalKept >= normalItemCap || (used+effTok > normalLimit && used > 0) {
			overflow = append(overflow, c)
			continue
		}
		before := len(kept)
		keep(c)
		if len(kept) > before {
			normalKept++
		}
	}
	// Phase 2: select reserve files by rank score, not density. The top 3
	// keyword-hit files per class (at least the required top 2) are guaranteed
	// a place; their text is truncated so a large file is never dropped for
	// size. The top-ranked file is packed in phase 1 instead.
	const mustKeepBudgetDiv = 32
	mustShare := 1
	if len(mustKeep) > 0 {
		// Baseline share; the floor below keeps each guaranteed file useful
		// rather than the old 4-7 token stubs.
		mustShare = tokenBudget / mustKeepBudgetDiv / len(mustKeep)
		if mustShare < 1 {
			mustShare = 1
		}
	}
	for _, c := range mustKeep {
		avail := packLimit - used
		if avail < 1 {
			if !keepRelatedFrontend(c) {
				drop(c)
			}
			continue
		}
		allow := mustShare
		if allow < minFileItemTokens {
			allow = minFileItemTokens
		}
		if allow > avail {
			allow = avail
		}
		keep(truncateCand(c, allow))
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
	// Phase 6: sparse-pack fallback. If substantial content did not fill the
	// pack (e.g. a repo whose only matching sources are tiny files), the
	// sub-minimum items set aside above are better than empty budget.
	if len(kept) < maxPackedItems/2 {
		enforceFloor = false
		for _, c := range tooSmall {
			if used+c.tok > packLimit && used > 0 {
				drop(c)
				continue
			}
			keep(c)
		}
	} else {
		for _, c := range tooSmall {
			drop(c)
		}
	}

	for _, c := range kept {
		b.WriteString(c.text)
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
