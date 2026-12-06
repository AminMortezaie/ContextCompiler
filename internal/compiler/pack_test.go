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

func TestCompileKeepsDroppedFrontendAsSummary(t *testing.T) {
	src := sourceFile("file:src/alpha.py", strings.Repeat("render source ", 20))
	head := "render body { color: red; }"
	longTail := strings.Repeat(".card { padding: 1px; }\n", 200)
	ents := []state.Entity{src}
	for _, name := range []string{"a", "b", "c", "d"} {
		ents = append(ents, sourceFile("file:src/"+name+".css", head+"\n"+longTail))
	}
	budget := nodeTokens(src) + 200

	contract := compiler.TaskContract{
		Keywords:      []string{"render", "source"},
		RequiredKinds: []string{"document"},
	}
	res := compiler.Compile(ents, contract, compiler.Options{TokenBudget: budget})

	got := make(map[string]bool, len(res.SelectedIDs))
	for _, id := range res.SelectedIDs {
		got[id] = true
	}
	target := "file:src/d.css"
	if !got[target] {
		t.Fatalf("related frontend file %s was dropped; selected=%v", target, res.SelectedIDs)
	}
	if !strings.Contains(res.Context, head) {
		t.Fatalf("frontend summary missing head %q; context=%q", head, res.Context)
	}
	if strings.Contains(res.Context, longTail) {
		t.Fatalf("frontend file was packed in full instead of summarized")
	}
	if res.Budget.TokensUsed > budget {
		t.Fatalf("tokens used %d exceed budget %d", res.Budget.TokensUsed, budget)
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

func TestCompilePairsUnretrievedSourceTestCompact(t *testing.T) {
	src := sourceFile("file:src/alpha.py", strings.Repeat("render source ", 20))
	longTail := strings.Repeat("z", 2000)
	test := sourceFile("file:tests/test_alpha.py", "unrelated filler "+longTail)

	contract := compiler.TaskContract{
		Keywords:      []string{"render", "source"},
		RequiredKinds: []string{"document"},
	}
	res := compiler.Compile([]state.Entity{src, test}, contract, compiler.Options{TokenBudget: 400})

	for _, id := range res.RetrievedIDs {
		if id == test.ID {
			t.Fatalf("test file should not be retrieved on its own; retrieved=%v", res.RetrievedIDs)
		}
	}
	got := make(map[string]bool, len(res.SelectedIDs))
	for _, id := range res.SelectedIDs {
		got[id] = true
	}
	if !got[src.ID] {
		t.Fatalf("source file %s not selected; selected=%v", src.ID, res.SelectedIDs)
	}
	if !got[test.ID] {
		t.Fatalf("paired test file %s not selected; selected=%v", test.ID, res.SelectedIDs)
	}
	if strings.Contains(res.Context, longTail) {
		t.Fatalf("paired test should be signature-only, but full body was packed")
	}
}
