package compiler

import (
	"math"
	"path"
	"strings"
	"unicode"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

const (
	pprDamping  = 0.85
	pprMaxIter  = 30
	pprEpsilon  = 1e-8
	pprMaxBoost = 8.0
	pprHubFloor = 10
)

type pprEdge struct {
	to     int
	weight float64
}

var pprRelWeights = map[string]float64{
	"calls": 2.0, "tests": 1.6, "depends_on": 1.2,
	"imports": 1.0, "references": 1.0, "references_file": 1.0,
	"co_change": 0.8, "co_changes": 0.8, "file_changes_with": 0.8,
}

// pagerankScores builds an Aider-style file/entity multigraph from context and
// symbol edges, personalizes teleportation from task seeds, and returns
// sublinearly normalized Personalized PageRank scores in [0, 1].
func pagerankScores(cands []candidate, contract TaskContract, lexSeeds []float64, edges []memory.Edge, symbols []state.Symbol, symEdges []state.SymbolEdge) map[string]float64 {
	if len(cands) == 0 {
		return nil
	}
	q := newQueryTerms(contract)

	nodeIdx := make(map[string]int, len(cands)+len(edges))
	fileNode := make(map[string]int, len(cands))
	var adj [][]pprEdge
	var seedW []float64
	addNode := func(id string) int {
		if i, ok := nodeIdx[id]; ok {
			return i
		}
		i := len(adj)
		nodeIdx[id] = i
		adj = append(adj, nil)
		seedW = append(seedW, 0)
		if p, ok := strings.CutPrefix(id, "file:"); ok {
			fileNode[p] = i
		}
		return i
	}
	addEdge := func(from, to int, w float64) {
		if from >= 0 && to >= 0 && from != to && w > 0 {
			adj[from] = append(adj[from], pprEdge{to: to, weight: w})
		}
	}

	candNode := make([]int, len(cands))
	for i, c := range cands {
		ci := addNode(c.e.ID)
		candNode[i] = ci
		seed := 0.0
		if i < len(lexSeeds) {
			seed = lexSeeds[i]
		}
		if p := entityFilePath(c.e); p != "" {
			low := strings.ToLower(p)
			for tok := range q.tokens {
				if strings.Contains(low, tok) {
					seed += 2.0
				}
			}
		} else if q.mentions(c.e.ID) {
			seed += 2.0
		}
		if seed == 0 && (c.source == SourceGraph || c.source == SourceVector) {
			seed = 0.5
		}
		seedW[ci] += seed
	}

	for _, e := range edges {
		i, j := addNode(e.FromID), addNode(e.ToID)
		w := pprRel(e.Rel)
		if q.mentions(fileBase(e.FromID)) || q.mentions(fileBase(e.ToID)) {
			w *= 2.0
		}
		addEdge(i, j, w)
		addEdge(j, i, w)
	}

	if len(symbols) > 0 || len(symEdges) > 0 {
		type symFile struct{ name, file string }
		defFiles := make(map[string]int, len(symbols)/2)
		seenDef := make(map[symFile]struct{}, len(symbols))
		for _, s := range symbols {
			if s.Name == "" || s.File == "" {
				continue
			}
			k := symFile{s.Name, s.File}
			if _, ok := seenDef[k]; !ok {
				seenDef[k] = struct{}{}
				defFiles[s.Name]++
			}
		}
		symSeedMax := make(map[int]float64)
		for _, s := range symbols {
			if ni, ok := fileNode[s.File]; ok && s.Name != "" {
				if sw := symbolSeed(s.Name, q, defFiles); sw > symSeedMax[ni] {
					symSeedMax[ni] = sw
				}
			}
		}
		for ni, sw := range symSeedMax {
			seedW[ni] += min(sw, 12.0)
		}

		type pair struct{ from, to int }
		type agg struct {
			sumW  float64
			count int
		}
		pairAgg := make(map[pair]agg)
		for _, se := range symEdges {
			from, okF := fileNode[se.FromFile]
			to, okT := fileNode[se.ToFile]
			if !okF || !okT || from == to {
				continue
			}
			w := pprRel(se.Rel) * max(identEdgeFactor(se.ToName, q, defFiles), identEdgeFactor(se.FromName, q, defFiles))
			p := pair{from, to}
			a := pairAgg[p]
			a.sumW += w
			a.count++
			pairAgg[p] = a
		}
		for p, a := range pairAgg {
			w := (a.sumW / float64(a.count)) * math.Sqrt(float64(a.count))
			addEdge(p.from, p.to, w)
			addEdge(p.to, p.from, w)
		}
	}

	n := len(adj)
	outSum := make([]float64, n)
	inDeg := make([]int, n)
	for i, es := range adj {
		for _, e := range es {
			outSum[i] += e.weight
			inDeg[e.to]++
		}
	}

	teleport := make([]float64, n)
	seedSum := 0.0
	for i, s := range seedW {
		if s > 0 {
			teleport[i] = s
			seedSum += s
		}
	}
	if seedSum <= 0 {
		return nil
	}
	for i := range teleport {
		teleport[i] /= seedSum
	}

	raw := runPPR(adj, outSum, teleport, pprDamping, pprMaxIter)
	for i := range raw {
		if inDeg[i] > pprHubFloor {
			raw[i] /= math.Sqrt(float64(inDeg[i]) / pprHubFloor)
		}
	}

	out := make(map[string]float64, len(cands))
	maxScore := 0.0
	for i, c := range cands {
		if s := raw[candNode[i]]; s > 0 {
			out[c.e.ID] = s
			maxScore = max(maxScore, s)
		}
	}
	if maxScore <= 0 {
		return nil
	}
	for id, s := range out {
		out[id] = math.Sqrt(s / maxScore)
	}
	return out
}

func runPPR(adj [][]pprEdge, outSum, teleport []float64, damping float64, maxIter int) []float64 {
	rank := append([]float64(nil), teleport...)
	next := make([]float64, len(rank))
	for range maxIter {
		clear(next)
		dangling := 0.0
		for from, r := range rank {
			if r == 0 {
				continue
			}
			if outSum[from] <= 0 {
				dangling += r
				continue
			}
			inv := r / outSum[from]
			for _, e := range adj[from] {
				next[e.to] += inv * e.weight
			}
		}
		diff := 0.0
		for i := range next {
			v := (1-damping)*teleport[i] + damping*(next[i]+dangling*teleport[i])
			diff += math.Abs(v - rank[i])
			next[i] = v
		}
		rank, next = next, rank
		if diff < pprEpsilon {
			break
		}
	}
	return rank
}

func pprRel(rel string) float64 {
	if w, ok := pprRelWeights[rel]; ok {
		return w
	}
	if w, ok := relWeight[rel]; ok {
		return w
	}
	return 0.5
}

func fileBase(id string) string {
	if p, ok := strings.CutPrefix(id, "file:"); ok {
		return strings.TrimSuffix(path.Base(p), path.Ext(p))
	}
	return id
}

func identEdgeFactor(name string, q queryTerms, defFiles map[string]int) float64 {
	if name == "" {
		return 1
	}
	w := 1.0
	if len(name) >= 8 {
		w *= 10
	}
	if strings.HasPrefix(name, "_") {
		w *= 0.1
	}
	if defFiles[name] > 5 {
		w *= 0.1
	}
	if q.mentions(name) {
		w *= 10
	}
	return w
}

func symbolSeed(name string, q queryTerms, defFiles map[string]int) float64 {
	mentioned := q.mentions(name)
	if !mentioned {
		matched := false
		for _, tok := range identParts(name) {
			if len(tok) >= 3 && q.tokens[tok] {
				matched = true
				break
			}
		}
		if !matched {
			return 0
		}
	}
	score := identEdgeFactor(name, q, defFiles)
	if mentioned {
		score += 4.0
	}
	return score
}

type queryTerms struct {
	text   string
	tokens map[string]bool
}

func newQueryTerms(c TaskContract) queryTerms {
	raw := c.Question + " " + strings.Join(c.Keywords, " ") + " " + strings.Join(c.ProjectHints, " ")
	q := queryTerms{text: strings.ToLower(raw), tokens: make(map[string]bool)}
	for _, tok := range identParts(raw) {
		if len(tok) >= 3 && !contextStopwords[tok] {
			q.tokens[tok] = true
		}
	}
	return q
}

func (q queryTerms) mentions(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if len(low) < 3 {
		return false
	}
	if q.tokens[low] || strings.Contains(q.text, low) {
		return true
	}
	if low == name && !strings.ContainsAny(low, "_-. /\\") {
		return false
	}
	ok := false
	for _, p := range identParts(low) {
		if len(p) < 3 {
			continue
		}
		if !q.tokens[p] {
			return false
		}
		ok = true
	}
	return ok
}

func identParts(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	}) {
		for _, seg := range splitCamel(part) {
			if len(seg) >= 2 {
				out = append(out, strings.ToLower(seg))
			}
		}
	}
	return out
}
