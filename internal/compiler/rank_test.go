package compiler_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/compiler"
	"github.com/aminmortezaie/contextcompiler/internal/memory"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

func TestRankHasNoHardcodedHubIDs(t *testing.T) {
	// The ranker must work for a graph that does not use Day-0 IDs.
	ents := []state.Entity{
		{ID: "hub", Kind: state.KindProject, Title: "Hub", Text: "the hub project slipped"},
		{ID: "choice", Kind: state.KindDecision, Title: "Choice", Text: "approved the slip"},
		{ID: "stop", Kind: state.KindTicket, Title: "Stop", Text: "blocks the hub"},
	}
	g := memory.NewStaticGraph(ents, []memory.Edge{
		{FromID: "choice", ToID: "hub", Rel: memory.RelDecides, Fact: "choice decides hub"},
		{FromID: "stop", ToID: "hub", Rel: memory.RelBlocks, Fact: "stop blocks hub"},
	})
	res := compiler.Compile(ents, compiler.TaskContract{
		Question:      "Why did the hub project slip?",
		ProjectHints:  []string{"hub"},
		Keywords:      []string{"slip", "hub"},
		RequiredKinds: []string{"project", "decision", "ticket"},
	}, compiler.Options{TokenBudget: 400, Graph: g, Hops: 1})
	got := idSet(res.SelectedIDs)
	for _, id := range []string{"hub", "choice", "stop"} {
		if !got[id] {
			t.Fatalf("missing %s in %v", id, res.SelectedIDs)
		}
	}
}

func TestRankSourceFilesOmitMagicIDs(t *testing.T) {
	for _, name := range []string{"rank.go", "gather.go", "expand.go", "compile.go"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for _, magic := range []string{`"proj-x"`, `"dec-001"`, `"tkt-042"`} {
			if strings.Contains(s, magic) {
				t.Fatalf("%s still special-cases %s", name, magic)
			}
		}
		if strings.Contains(s, "ref-boost") {
			t.Fatalf("%s still has hardcoded ref-boost", name)
		}
	}
}

func TestRankCapsGraphBoostForHighDegreeHubs(t *testing.T) {
	hub := state.Entity{ID: "file:config.ini", Kind: state.KindDocument, Title: "config.ini", Text: "settings"}
	direct := state.Entity{ID: "file:backfill/worker.go", Kind: state.KindDocument, Title: "backfill/worker.go", Text: "backfill worker retry"}
	ents := []state.Entity{hub, direct}
	var edges []memory.Edge
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("file:pkg/f%02d.go", i)
		ents = append(ents, state.Entity{ID: id, Kind: state.KindDocument, Title: id, Text: "backfill"})
		edges = append(edges, memory.Edge{ID: fmt.Sprintf("e%d", i), FromID: id, ToID: hub.ID, Rel: "imports"})
	}
	g := memory.GraphFromEntities(ents, edges, nil)
	res := compiler.Compile(ents, compiler.TaskContract{
		Question:      "fix backfill worker retry",
		Keywords:      []string{"backfill", "worker", "retry"},
		RequiredKinds: []string{"document"},
	}, compiler.Options{Graph: g, Handle: memory.InlineHandle, TokenBudget: 2000})

	if len(res.RetrievedIDs) == 0 || res.RetrievedIDs[0] != direct.ID {
		t.Fatalf("direct keyword match should outrank high-degree hub; top=%v", res.RetrievedIDs[:min(3, len(res.RetrievedIDs))])
	}
}

func TestRankPersonalizedPageRankBoostsSymbolNeighbor(t *testing.T) {
	ents := []state.Entity{
		{ID: "file:web/chart.go", Kind: state.KindDocument, Title: "web/chart.go", Text: "chart board drawing"},
		{ID: "file:web/dom.go", Kind: state.KindDocument, Title: "web/dom.go", Text: "cell layout helper"},
		{ID: "file:web/mail.go", Kind: state.KindDocument, Title: "web/mail.go", Text: "message composer"},
	}
	symbols := []state.Symbol{
		{Name: "renderBoard", Kind: "Function", File: "web/chart.go", StartLine: 1, EndLine: 5},
		{Name: "updateCell", Kind: "Function", File: "web/dom.go", StartLine: 1, EndLine: 5},
		{Name: "sendMessage", Kind: "Function", File: "web/mail.go", StartLine: 1, EndLine: 5},
	}
	symEdges := []state.SymbolEdge{
		{Rel: "calls", FromFile: "web/chart.go", FromName: "renderBoard", ToFile: "web/dom.go", ToName: "updateCell"},
	}
	res := compiler.Compile(ents, compiler.TaskContract{
		Question:      "update renderBoard cell",
		Keywords:      []string{"chart", "board", "cell", "message"},
		RequiredKinds: []string{"document"},
	}, compiler.Options{
		TokenBudget: 2000,
		Graph:       memory.NewStaticGraph(ents, nil),
		Handle:      memory.InlineHandle,
		Symbols:     symbols,
		SymbolEdges: symEdges,
	})
	rank := make(map[string]int, len(res.RetrievedIDs))
	for i, id := range res.RetrievedIDs {
		rank[id] = i
	}
	domRank, domOK := rank["file:web/dom.go"]
	mailRank, mailOK := rank["file:web/mail.go"]
	if !domOK || !mailOK {
		t.Fatalf("expected both neighbor files ranked: %v", res.RetrievedIDs)
	}
	if domRank >= mailRank {
		t.Fatalf("symbol-call neighbor should outrank unrelated file: dom=%d mail=%d %v", domRank, mailRank, res.RetrievedIDs)
	}
}
