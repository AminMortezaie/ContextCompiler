package compiler

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func pprCands(ents ...state.Entity) []candidate {
	out := make([]candidate, 0, len(ents))
	for i, e := range ents {
		src := SourceExpand
		if i == 0 {
			src = SourceLexical
		}
		out = append(out, candidate{e: e, source: src})
	}
	return out
}

func pprSeedScores(ents []state.Entity, contract TaskContract) []float64 {
	kw := keywordWeights(ents, contract.Keywords)
	out := make([]float64, len(ents))
	for i, e := range ents {
		out[i], _ = keywordScore(e, contract, kw)
	}
	return out
}

func TestPPRFileSeedBoostsNeighbors(t *testing.T) {
	ents := []state.Entity{
		{ID: "file:src/parser.go", Title: "src/parser.go", Text: "parser tokens"},
		{ID: "file:src/lexer.go", Title: "src/lexer.go", Text: "reader internals"},
		{ID: "file:src/billing.go", Title: "src/billing.go", Text: "invoice totals"},
	}
	cands := []candidate{
		{e: ents[0], source: SourceLexical},
		{e: ents[1], source: SourceExpand},
		{e: ents[2], source: SourceExpand},
	}
	contract := TaskContract{Question: "fix parser", Keywords: []string{"parser"}}
	edges := []memory.Edge{
		{ID: "e1", FromID: "file:src/parser.go", ToID: "file:src/lexer.go", Rel: "imports"},
	}
	got := pagerankScores(cands, contract, pprSeedScores(ents, contract), edges, nil, nil)
	if got["file:src/lexer.go"] <= 0 {
		t.Fatalf("seeded parser should boost imported neighbor: %v", got)
	}
	if got["file:src/lexer.go"] >= got["file:src/parser.go"] {
		t.Fatalf("neighbor %v should not beat seed %v", got["file:src/lexer.go"], got["file:src/parser.go"])
	}
	if got["file:src/billing.go"] != 0 {
		t.Fatalf("disconnected unseeded file should have no score: %v", got["file:src/billing.go"])
	}
}

func TestPPRSymbolSeedBoostsCalleeFile(t *testing.T) {
	ents := []state.Entity{
		{ID: "file:src/parser.go", Title: "src/parser.go", Text: "stream"},
		{ID: "file:src/lexer.go", Title: "src/lexer.go", Text: "reader"},
		{ID: "file:src/billing.go", Title: "src/billing.go", Text: "invoice"},
	}
	cands := []candidate{
		{e: ents[0], source: SourceExpand},
		{e: ents[1], source: SourceExpand},
		{e: ents[2], source: SourceExpand},
	}
	symbols := []state.Symbol{
		{Name: "parseConfig", Kind: "Function", File: "src/parser.go"},
		{Name: "readTokens", Kind: "Function", File: "src/lexer.go"},
		{Name: "billUser", Kind: "Function", File: "src/billing.go"},
	}
	symEdges := []state.SymbolEdge{
		{Rel: "calls", FromFile: "src/parser.go", FromName: "parseConfig", ToFile: "src/lexer.go", ToName: "readTokens"},
	}
	contract := TaskContract{Question: "fix parseConfig"}
	got := pagerankScores(cands, contract, pprSeedScores(ents, contract), nil, symbols, symEdges)
	if got["file:src/parser.go"] <= 0 || got["file:src/lexer.go"] <= 0 {
		t.Fatalf("mentioned symbol should boost definition and callee files: %v", got)
	}
	if got["file:src/billing.go"] != 0 {
		t.Fatalf("unrelated file should stay at zero: %v", got["file:src/billing.go"])
	}
}

func TestPPRDampensHighFanInHub(t *testing.T) {
	worker := state.Entity{ID: "file:src/worker.go", Title: "src/worker.go", Text: "backfill retry"}
	hub := state.Entity{ID: "file:config.ini", Title: "config.ini", Text: "settings"}
	ents := []state.Entity{worker, hub}
	for i := 0; i < 40; i++ {
		ents = append(ents, state.Entity{
			ID:    fmt.Sprintf("file:pkg/f%02d.go", i),
			Title: fmt.Sprintf("pkg/f%02d.go", i),
			Text:  "unrelated",
		})
	}
	cands := pprCands(ents...)
	var edges []memory.Edge
	for i := 1; i < len(ents); i++ {
		edges = append(edges, memory.Edge{
			ID:     "imp" + ents[i].ID,
			FromID: ents[i].ID,
			ToID:   hub.ID,
			Rel:    "imports",
		})
	}
	contract := TaskContract{Question: "fix backfill retry", Keywords: []string{"backfill", "retry"}}
	got := pagerankScores(cands, contract, pprSeedScores(ents, contract), edges, nil, nil)
	if got[worker.ID] <= got[hub.ID] {
		t.Fatalf("high-fan-in hub %v should be damped below seeded caller %v: %v", got[hub.ID], got[worker.ID], got)
	}
}

func TestPPRDampensPrivateAndUbiquitousSymbols(t *testing.T) {
	q := newQueryTerms(TaskContract{Question: "update profile"})
	if identEdgeFactor("_job", q, nil) >= identEdgeFactor("job", q, nil) {
		t.Fatalf("private symbol should be damped")
	}
	plain := identEdgeFactor("profile", q, nil)
	if identEdgeFactor("profile", q, map[string]int{"profile": 6}) >= plain {
		t.Fatalf("ubiquitous symbol should be damped")
	}
}

func TestPPRDeterministicConvergenceAndEmptyGraphs(t *testing.T) {
	if got := pagerankScores(nil, TaskContract{}, nil, nil, nil, nil); len(got) != 0 {
		t.Fatalf("empty graph should return no scores: %v", got)
	}

	ents := []state.Entity{
		{ID: "file:a.go", Title: "a.go", Text: "needle"},
		{ID: "file:b.go", Title: "b.go", Text: "other"},
		{ID: "file:c.go", Title: "c.go", Text: "hay"},
	}
	cands := []candidate{
		{e: ents[0], source: SourceLexical},
		{e: ents[1], source: SourceExpand},
		{e: ents[2], source: SourceExpand},
	}
	contract := TaskContract{Question: "find needle", Keywords: []string{"needle"}}
	edges := []memory.Edge{
		{ID: "e1", FromID: "file:a.go", ToID: "file:b.go", Rel: "imports"},
		{ID: "e2", FromID: "file:b.go", ToID: "file:a.go", Rel: "imports"},
	}
	kw := pprSeedScores(ents, contract)
	first := pagerankScores(cands, contract, kw, edges, nil, nil)
	second := pagerankScores(cands, contract, kw, edges, nil, nil)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("pageRank must be deterministic: %v != %v", first, second)
	}
	if first["file:b.go"] <= 0 {
		t.Fatalf("connected neighbor should receive mass: %v", first)
	}
	if first["file:c.go"] != 0 {
		t.Fatalf("disconnected component should stay at zero: %v", first["file:c.go"])
	}

	noSeeds := pagerankScores(
		[]candidate{{e: ents[2], source: SourceExpand}},
		TaskContract{Question: "find needle", Keywords: []string{"needle"}},
		[]float64{0},
		nil, nil, nil,
	)
	if len(noSeeds) != 0 {
		t.Fatalf("graph without seeds should return no scores: %v", noSeeds)
	}
}
