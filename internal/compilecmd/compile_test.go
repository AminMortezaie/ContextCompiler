package compilecmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/tokens"
)

func TestCompileFromFileSmallerThanNaiveWholeFiles(t *testing.T) {
	t.Setenv("OPENCODE_BASE_URL", "")
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_API_KEY_3", "")

	repo := filepath.Join("..", "..")
	out := t.TempDir()
	opts := initproj.Options{
		Out:         out,
		Log:         filepath.Join(out, "fieldlog.jsonl"),
		NoSummarize: true,
	}
	if err := initproj.Run(context.Background(), repo, opts); err != nil {
		t.Fatal(err)
	}

	contextPath := filepath.Join(out, "context.json")
	cf, err := initproj.ReadContext(contextPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cf.Files) == 0 {
		t.Fatal("fixture repo scanned zero files")
	}

	var naive strings.Builder
	for _, f := range cf.Files {
		data, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		naive.Write(data)
	}

	const budget = 2000
	result, err := CompileFromFile(contextPath, "fix cc log export truncation", budget)
	if err != nil {
		t.Fatal(err)
	}

	naiveTokens := tokens.Estimate(naive.String())
	var modules []string
	for _, id := range result.SelectedIDs {
		if strings.HasPrefix(id, "module:") {
			modules = append(modules, id)
		}
	}
	t.Logf("naive whole-file tokens=%d compiled tokens=%d budget=%d selected modules=%v",
		naiveTokens, result.Budget.TokensUsed, budget, modules)

	if naiveTokens <= result.Budget.TokensUsed {
		t.Fatalf("compiled output not smaller: naive=%d compiled=%d", naiveTokens, result.Budget.TokensUsed)
	}
	if result.Budget.TokensUsed > budget+50 {
		t.Fatalf("compiled tokens=%d exceeds budget %d+50", result.Budget.TokensUsed, budget)
	}
	if result.Budget.TokensUsed < 100 {
		t.Fatalf("compiled context too trivial: %d tokens, context=%q", result.Budget.TokensUsed, result.Context)
	}
	if !strings.Contains(result.Context, "internal/fieldlog") {
		t.Fatalf("task about cc log did not select internal/fieldlog; modules=%v context=%q", modules, result.Context)
	}
}
