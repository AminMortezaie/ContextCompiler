package compiler

import (
	"math"
	"path"
	"sort"
	"strings"

	"github.com/aminmortezaie/contextcompiler/internal/embed"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

// Keyword score weights. A path-token hit is a much stronger signal than an
// incidental hit in a long summary, and the body contribution is capped so a
// large module cannot accumulate score by repeating generic words.
const (
	keywordPathWeight = 8.0
	keywordBodyWeight = 3.0
	keywordPathCap    = 24.0
	keywordBodyCap    = 18.0
	keywordTotalCap   = 40.0
)

// maxBruteVector skips on-the-fly cosine when the allowed set is huge.
// Day-0 / scaled fixtures filter noise first, so N stays tiny.
const maxBruteVector = 2000

// minVectorCosine drops weak hash-bow hits so small N does not union the
// entire allowed set into "vector" candidates.
const minVectorCosine = 0.12

func gatherCandidates(allowed []state.Entity, contract TaskContract, opts Options) []candidate {
	byID := make(map[string]candidate, 32)

	add := func(e state.Entity, src string, hops int, vec float64) {
		if e.ID == "" {
			return
		}
		if c, ok := byID[e.ID]; ok {
			if c.source == "" {
				c.source = src
			}
			if hops < c.hops {
				c.hops = hops
			}
			if vec > c.vec {
				c.vec = vec
			}
			byID[e.ID] = c
			return
		}
		byID[e.ID] = candidate{e: e, source: src, hops: hops, vec: vec}
	}

	ents := skipNoise(allowed)
	entByID := make(map[string]state.Entity, len(ents))
	for _, e := range ents {
		entByID[e.ID] = e
	}

	// 1. Lexical: keyword + project-hint hits (and ID hint matches).
	kwWeights := keywordWeights(ents, contract.Keywords)
	for _, e := range ents {
		lex := lexicalScore(e, contract, kwWeights)
		if lex > 0 {
			add(e, SourceLexical, 0, 0)
		}
	}

	// 2. Vector: hash (or provided) cosine vs the question, top-k.
	if contract.Question != "" && len(ents) > 0 && len(ents) <= maxBruteVector {
		emb := opts.Embedder
		if emb == nil {
			emb = embed.NewHash()
		}
		ctx := opts.Context
		qvec, err := embed.EmbedDocument(ctx, emb, contract.Question, "")
		if err == nil {
			type vh struct {
				e     state.Entity
				score float64
			}
			hits := make([]vh, 0, len(ents))
			for _, e := range ents {
				vec, err := embed.EmbedDocument(ctx, emb, e.Title, e.Text)
				if err != nil {
					continue
				}
				s := embed.Cosine(qvec, vec)
				if s >= minVectorCosine {
					hits = append(hits, vh{e: e, score: s})
				}
			}
			// selection sort top-k (N is small)
			for i := 0; i < len(hits); i++ {
				best := i
				for j := i + 1; j < len(hits); j++ {
					if hits[j].score > hits[best].score {
						best = j
					}
				}
				hits[i], hits[best] = hits[best], hits[i]
			}
			k := opts.TopK
			if k > len(hits) {
				k = len(hits)
			}
			for i := 0; i < k; i++ {
				add(hits[i].e, SourceVector, 0, hits[i].score)
			}
		}
	}

	// 3. Graph seeds: GraphStore.Search (keywords + seed IDs from hints).
	if opts.Graph != nil {
		q := memory.Query{
			Text:     contract.Question,
			Kinds:    contract.RequiredKinds,
			Keywords: contract.Keywords,
			Seeds:    seedIDs(contract),
			Limit:    opts.TopK,
		}
		nb, err := opts.Graph.Search(opts.Context, opts.Handle, q)
		if err == nil {
			for _, n := range nb.Nodes {
				if e, ok := entByID[n.Entity.ID]; ok {
					add(e, SourceGraph, 0, 0)
				}
			}
		}
	}

	if len(byID) == 0 {
		// Safety: never return an empty set when org-state exists.
		for _, e := range ents {
			add(e, SourceLexical, 0, 0)
		}
	}

	out := make([]candidate, 0, len(byID))
	for _, c := range byID {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].e.ID < out[j].e.ID })
	return out
}

func skipNoise(entities []state.Entity) []state.Entity {
	out := make([]state.Entity, 0, len(entities))
	for _, e := range entities {
		if e.Meta != nil && e.Meta["noise"] == "true" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func lexicalScore(e state.Entity, c TaskContract, kwWeights map[string]float64) float64 {
	score, _ := keywordScore(e, c, kwWeights)
	titleLower := strings.ToLower(e.Title)
	textLower := searchText(e)
	idLower := strings.ToLower(e.ID)
	for _, ph := range c.ProjectHints {
		if ph == "" {
			continue
		}
		if strings.Contains(titleLower, ph) || strings.Contains(textLower, ph) ||
			strings.Contains(idLower, strings.ReplaceAll(ph, " ", "-")) {
			score += 4
		}
	}
	return score
}

// keywordWeights returns an IDF-style weight per keyword over the given
// entity set: keywords that hit a large share of candidates count less than
// rare ones. The weight is kept in [1, 2] so ranking stays comparable.
func keywordWeights(ents []state.Entity, keywords []string) map[string]float64 {
	n := len(ents)
	df := make(map[string]int, len(keywords))
	for _, kw := range keywords {
		if kw == "" {
			continue
		}
		for _, e := range ents {
			if keywordHit(e, kw) {
				df[kw]++
			}
		}
	}
	out := make(map[string]float64, len(keywords))
	for _, kw := range keywords {
		if kw == "" {
			continue
		}
		w := 1.0
		if n > 0 && df[kw] > 0 {
			w += 0.5 * math.Log2(float64(n+1)/float64(df[kw]+1))
		}
		if w > 2 {
			w = 2
		}
		if w < 1 {
			w = 1
		}
		out[kw] = w
	}
	return out
}

func keywordHit(e state.Entity, kw string) bool {
	return strings.Contains(strings.ToLower(e.Title), kw) ||
		strings.Contains(searchText(e), kw)
}

// searchText is the text the ranker matches task keywords against. It includes
// the compact full-content word index for frontend files, which are otherwise
// represented only by their head excerpt.
func searchText(e state.Entity) string {
	if e.Meta != nil {
		if w := e.Meta["words"]; w != "" {
			return strings.ToLower(e.Text) + " " + w
		}
	}
	return strings.ToLower(e.Text)
}

// keywordScore scores keyword matches for one entity. A keyword that matches a
// path token scores keywordPathWeight; a title/body hit scores
// keywordBodyWeight. Path and body contributions are each capped per file, and
// the total is capped so repeated generic hits cannot dominate.
func keywordScore(e state.Entity, c TaskContract, kwWeights map[string]float64) (float64, int) {
	tokens := pathTokens(entityFilePath(e))
	titleLower := strings.ToLower(e.Title)
	textLower := searchText(e)
	var pathScore, bodyScore float64
	hits := 0
	for _, kw := range c.Keywords {
		if kw == "" {
			continue
		}
		w := kwWeights[kw]
		if w == 0 {
			w = 1
		}
		pathHit := false
		fuzzy := frontendFilePath(entityFilePath(e))
		for _, tok := range tokens {
			if tok == kw || (fuzzy && pathTokenMatch(tok, kw)) {
				pathHit = true
				break
			}
		}
		if pathHit {
			pathScore += keywordPathWeight * w
			hits++
			continue
		}
		if strings.Contains(titleLower, kw) || strings.Contains(textLower, kw) {
			bodyScore += keywordBodyWeight * w
			hits++
		}
	}
	if pathScore > keywordPathCap {
		pathScore = keywordPathCap
	}
	if bodyScore > keywordBodyCap {
		bodyScore = keywordBodyCap
	}
	score := pathScore + bodyScore
	if score > keywordTotalCap {
		score = keywordTotalCap
	}
	return score, hits
}

// frontendFilePath reports whether a path is a frontend/template source whose
// ranking relies on its path because its body is only summarized.
func frontendFilePath(p string) bool {
	if p == "" {
		return false
	}
	ext := strings.ToLower(path.Ext(p))
	return ext != ".py" && ext != ".go" && frontendExts[ext]
}

// pathTokenMatch reports whether a path token names the same concept as a task
// keyword. Exact matches win; otherwise a long shared prefix covers simple
// morphological variants such as "applied" and "applications".
func pathTokenMatch(tok, kw string) bool {
	if tok == kw {
		return true
	}
	if len(tok) < 5 || len(kw) < 5 {
		return false
	}
	n := 0
	for n < len(tok) && n < len(kw) && tok[n] == kw[n] {
		n++
	}
	return n >= 5
}

func seedIDs(c TaskContract) []string {
	var ids []string
	for _, ph := range c.ProjectHints {
		ph = strings.TrimSpace(ph)
		if ph == "" {
			continue
		}
		ids = append(ids, ph, strings.ReplaceAll(ph, " ", "-"))
	}
	return ids
}
