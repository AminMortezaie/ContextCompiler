package fieldreport

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/fieldlog"
	"github.com/aminmortezaie/contextcompiler/internal/pricing"
)

func almost(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestAnalyzeMixedVersions(t *testing.T) {
	tab, err := pricing.Load(filepath.Join("..", "..", "configs", "pricing.json"))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Analyze(filepath.Join("testdata", "mixed-runs.jsonl"), tab, fieldlog.DefaultBaselineModel)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Entries != 4 || rep.Runs != 4 {
		t.Fatalf("entries=%d runs=%d", rep.Entries, rep.Runs)
	}
	// v1 zero tokens/cost are treated as unknown, not real zeroes.
	if rep.TokensIn.Known != 2 || rep.TokensIn.Unknown != 2 || rep.TokensIn.Sum != 1000 {
		t.Fatalf("tokens_in=%+v", rep.TokensIn)
	}
	if rep.ActualCost.Known != 2 || rep.ActualCost.Unknown != 2 || !almost(rep.ActualCost.Sum, 0.001) {
		t.Fatalf("actual cost=%+v", rep.ActualCost)
	}
	if rep.WallMin.Known != 3 || rep.WallMin.Unknown != 1 || !almost(rep.WallMin.Sum, 7) {
		t.Fatalf("wall=%+v", rep.WallMin)
	}
	if rep.BaselineCost.Known != 2 || !almost(rep.BaselineCost.Sum, 0.507) {
		t.Fatalf("baseline cost=%+v", rep.BaselineCost)
	}
	if rep.BaselineTime.Known != 2 || !almost(rep.BaselineTime.Sum, 22) {
		t.Fatalf("baseline time=%+v", rep.BaselineTime)
	}
	if rep.Savings.Known != 2 || !almost(rep.Savings.Sum, 0.506) {
		t.Fatalf("savings=%+v", rep.Savings)
	}
	if rep.Accept.Known != 3 || rep.Accept.Accepted != 2 || !almost(*rep.Accept.Rate, 2.0/3.0) {
		t.Fatalf("accept=%+v", rep.Accept)
	}
	if rep.Rework.Known != 3 || rep.Rework.Accepted != 1 || !almost(*rep.Rework.Rate, 1.0/3.0) {
		t.Fatalf("rework=%+v", rep.Rework)
	}
	if len(rep.ByModel) != 4 {
		t.Fatalf("by model=%v", rep.ByModel)
	}
	if rep.ByTier["flash"] == nil || rep.ByTier["mid"] == nil || rep.ByTier["free"] == nil {
		t.Fatalf("by tier=%v", rep.ByTier)
	}
	if rep.ByTier["mid"].Runs != 1 {
		t.Fatalf("mid runs=%d", rep.ByTier["mid"].Runs)
	}
}

func TestAnalyzeMissingFile(t *testing.T) {
	if _, err := Analyze(filepath.Join(t.TempDir(), "nope.jsonl"), nil, ""); err == nil {
		t.Fatal("expected error")
	}
}
