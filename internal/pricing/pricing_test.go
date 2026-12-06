package pricing

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/aminmortezaie/contextcompiler/configs"
)

func TestLoadRepoTable(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "pricing.json")
	tab, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, m := range tab.Models {
		if m.Source == "" || m.AsOf == "" {
			t.Errorf("%s: missing source/as_of", name)
		}
		if !m.Verified && m.Notes == "" {
			t.Errorf("%s: unverified without a note", name)
		}
	}
}

func TestDefaultPathHonorsEnvAndFallsBackEmbedded(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "custom-pricing.json")
	t.Setenv("CC_PRICING", custom)
	if got := DefaultPath(); got != custom {
		t.Fatalf("DefaultPath = %q, want %q", got, custom)
	}

	missing := filepath.Join(t.TempDir(), "missing.json")
	t.Setenv("CC_PRICING", missing)
	tab, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tab.Models["anthropic/claude-sonnet-5.5"]; !ok {
		t.Fatalf("embedded fallback missing baseline model: %v", tab.Models)
	}
}

func TestEmbeddedMatchesFile(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "configs", "pricing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, configs.PricingJSON) {
		t.Fatal("embedded pricing table differs from configs/pricing.json")
	}
}

func TestCostAndTime(t *testing.T) {
	tab, err := Load(filepath.Join("..", "..", "configs", "pricing.json"))
	if err != nil {
		t.Fatal(err)
	}
	usd, ok := tab.Cost("anthropic/claude-sonnet-5.5", 1_000_000, 1_000_000)
	if !ok || usd != 12 {
		t.Fatalf("cost=%v ok=%v, want 12", usd, ok)
	}
	sec, ok := tab.TimeForOutput("anthropic/claude-sonnet-5.5", 500)
	if !ok || sec != 10 {
		t.Fatalf("time=%v ok=%v, want 10", sec, ok)
	}
	if _, ok := tab.Cost("nope/model", 1, 1); ok {
		t.Fatal("unknown model should not price")
	}
	if usd, ok := tab.CostTokens("opencode/deepseek-v4.1-flash-free", 1_000_000); !ok || usd != 0 {
		t.Fatalf("free cost=%v ok=%v", usd, ok)
	}
}

func TestCostWithCachedAdditive(t *testing.T) {
	tab, err := Load(filepath.Join("..", "..", "configs", "pricing.json"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		in     = int64(1_000_000)
		out    = int64(1_000_000)
		cached = int64(2_000_000)
	)
	want := float64(in)/1e6*2.0 + float64(cached)/1e6*0.1 + float64(out)/1e6*10.0
	usd, ok := tab.CostWithCached("anthropic/claude-sonnet-5.5", in, out, cached)
	if !ok || usd != want {
		t.Fatalf("cached>in cost=%v ok=%v, want %v", usd, ok, want)
	}
}
