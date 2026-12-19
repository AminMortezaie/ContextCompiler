package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/state"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func TestExtractSymbolSlices(t *testing.T) {
	dir := t.TempDir()
	src := strings.Join([]string{
		"import os",
		"import sys",
		"",
		"def helper_one():",
		"    return 1",
		"",
		"def sync_role_detail(role_id):",
		"    detail = load_role_detail(role_id)",
		"    if not detail:",
		"        return None",
		"    return detail",
		"",
		"def unrelated_footer():",
		"    return 42",
	}, "\n")
	rel := "pkg/service.py"
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	syms := []state.Symbol{
		{Name: "helper_one", Kind: "Function", File: rel, StartLine: 4, EndLine: 5},
		{Name: "sync_role_detail", Kind: "Function", File: rel, StartLine: 7, EndLine: 11},
		{Name: "unrelated_footer", Kind: "Function", File: rel, StartLine: 13, EndLine: 14},
	}

	got := ExtractSymbolSlices(dir, rel, []string{"role", "detail"}, syms, 80)
	if !strings.Contains(got, "// Function sync_role_detail (L7-L11)") {
		t.Fatalf("expected matched symbol header, got:\n%s", got)
	}
	if !strings.Contains(got, "def sync_role_detail(role_id):") {
		t.Fatalf("expected matched function body, got:\n%s", got)
	}
	if tok := tokens.Estimate(got); tok > 80 {
		t.Fatalf("slice exceeded token budget: %d > 80", tok)
	}

	// Fallback when no keywords match: still returns a valid symbol slice.
	fb := ExtractSymbolSlices(dir, rel, []string{"nonexistent"}, syms, 40)
	if !strings.Contains(fb, "// Function helper_one") {
		t.Fatalf("expected fallback to first symbol, got:\n%s", fb)
	}

	// Missing file or zero budget returns empty cleanly.
	if empty := ExtractSymbolSlices(dir, "missing.py", []string{"role"}, syms, 40); empty != "" {
		t.Fatalf("expected empty for missing file, got %q", empty)
	}
}

func TestCompileEnrichesSymbolSlicesWithinBudget(t *testing.T) {
	dir := t.TempDir()
	rel := "app/handler.py"
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	code := "# top comment\n\ndef render_badge(date_obj):\n    return str(date_obj)\n"
	if err := os.WriteFile(full, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}

	entities := []state.Entity{
		{
			ID:    "file:" + rel,
			Kind:  state.KindDocument,
			Title: rel,
			Text:  "# top comment",
			Meta:  map[string]string{"words": "render badge date"},
		},
	}
	contract := BuildContextContract("fix badge date rendering")
	res := Compile(entities, contract, Options{
		TokenBudget: 500,
		RepoRoot:    dir,
		Symbols: []state.Symbol{
			{Name: "render_badge", Kind: "Function", File: rel, StartLine: 3, EndLine: 4},
		},
	})
	if !strings.Contains(res.Context, "// Function render_badge (L3-L4)") {
		t.Fatalf("expected enriched symbol slice in compiled context, got:\n%s", res.Context)
	}
	if res.Budget.TokensUsed > 500 {
		t.Fatalf("tokens used %d > budget 500", res.Budget.TokensUsed)
	}
}
