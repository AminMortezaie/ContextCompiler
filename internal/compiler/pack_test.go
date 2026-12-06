package compiler_test

import (
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/compiler"
	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func nodeTokens(e state.Entity) int {
	t := tokens.Estimate(e.PackText() + "\n\n")
	if t <= 0 {
		return 1
	}
	return t
}

func sourceFile(id, text string) state.Entity {
	return state.Entity{ID: id, Kind: state.KindDocument, Title: id, Text: text}
}

func TestPackReservesBudgetForTestAndFrontend(t *testing.T) {
	srcText := strings.Repeat("render source ", 20)
	resText := strings.Repeat("render filler ", 20)

	var ents []state.Entity
	for _, name := range []string{"alpha", "beta", "delta", "epsilon", "gamma"} {
		ents = append(ents, sourceFile("file:src/"+name+".py", srcText))
	}
	testEnt := sourceFile("file:tests/test_alpha.py", resText)
	frontEnt := sourceFile("file:src/main.js", resText)
	ents = append(ents, testEnt, frontEnt)

	srcTok := nodeTokens(ents[0])
	budget := 2*srcTok + nodeTokens(testEnt) + nodeTokens(frontEnt)

	contract := compiler.TaskContract{
		Keywords:      []string{"render", "source"},
		RequiredKinds: []string{"document"},
	}
	res := compiler.Compile(ents, contract, compiler.Options{TokenBudget: budget})

	got := make(map[string]bool, len(res.SelectedIDs))
	for _, id := range res.SelectedIDs {
		got[id] = true
	}
	if !got[testEnt.ID] {
		t.Fatalf("related test file %s not reserved; selected=%v", testEnt.ID, res.SelectedIDs)
	}
	if !got[frontEnt.ID] {
		t.Fatalf("frontend file %s not reserved; selected=%v", frontEnt.ID, res.SelectedIDs)
	}
	sources := 0
	for id := range got {
		if strings.HasPrefix(id, "file:src/") && strings.HasSuffix(id, ".py") {
			sources++
		}
	}
	if sources == 0 {
		t.Fatalf("expected a source file alongside the reserve; selected=%v", res.SelectedIDs)
	}
}

func TestDroppedTopTargetsMakeInsufficient(t *testing.T) {
	srcText := strings.Repeat("render source ", 20)
	var ents []state.Entity
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		ents = append(ents, sourceFile("file:src/"+name+".py", srcText))
	}
	budget := nodeTokens(ents[0]) + 5

	contract := compiler.TaskContract{
		Keywords:      []string{"render", "source"},
		RequiredKinds: []string{"document"},
	}
	res := compiler.Compile(ents, contract, compiler.Options{TokenBudget: budget})

	if res.Sufficiency.Sufficient {
		t.Fatalf("dropped top targets should make compile insufficient: %+v", res.Sufficiency)
	}
	if len(res.Sufficiency.DroppedTargets) == 0 {
		t.Fatalf("expected dropped target paths, got %+v", res.Sufficiency)
	}
	for _, p := range res.Sufficiency.DroppedTargets {
		if strings.HasPrefix(p, "file:") {
			t.Fatalf("dropped target should be a path, got %q", p)
		}
	}
	found := false
	for _, c := range res.Sufficiency.Checks {
		if c.Name == "top_targets_packed" && !c.OK {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing top_targets_packed check: %+v", res.Sufficiency.Checks)
	}
}
