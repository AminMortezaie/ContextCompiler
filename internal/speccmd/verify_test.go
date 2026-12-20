package speccmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aminmortezaie/contextcompiler/internal/initproj"
	"github.com/aminmortezaie/contextcompiler/internal/llm"
	"github.com/aminmortezaie/contextcompiler/internal/state"
)

type seqStubLLM struct {
	responses []string
	err       error
	calls     int
}

func (s *seqStubLLM) Name() string { return "stub-verify" }

func (s *seqStubLLM) Generate(_ context.Context, _ llm.Request) (llm.Response, error) {
	s.calls++
	if s.err != nil {
		return llm.Response{}, s.err
	}
	idx := s.calls - 1
	if idx >= len(s.responses) {
		idx = len(s.responses) - 1
	}
	return llm.Response{Text: s.responses[idx]}, nil
}

func TestMergeRecallPoolMonotonicQuotas(t *testing.T) {
	mk := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := 0; i < n; i++ {
			out[i] = fmt.Sprintf("%s_%d.py", prefix, i)
		}
		return out
	}
	channels := map[string][]string{
		"ChA_cc":        mk("a", 12),
		"ChB_grep":      mk("b", 12),
		"ChC_mod":       mk("c", 12),
		"ChD_1hop":      mk("d", 12),
		"ChE_http_flow": mk("e", 10),
	}
	pool := mergeRecallPool(channels, maxVerifyPool)
	if len(pool) != maxVerifyPool {
		t.Fatalf("pool len=%d, want %d", len(pool), maxVerifyPool)
	}
	inPool := make(map[string]bool, len(pool))
	for _, f := range pool {
		inPool[f] = true
	}
	// Every channel must retain its top unique files without crowding.
	for _, want := range []string{"a_0.py", "a_6.py", "b_0.py", "b_7.py", "c_0.py", "c_5.py", "d_0.py", "d_7.py", "e_0.py", "e_6.py"} {
		if !inPool[want] {
			t.Fatalf("expected %s in 36-file recall union, missing", want)
		}
	}
}

func TestParseStage2ResultSanitizesPaths(t *testing.T) {
	srcSet := map[string]bool{"app/roles.py": true, "app/routes.py": true}
	raw := "```json\n{\"edit\": [{\"path\": \"./app/roles.py\", \"symbol\": \"load_roles()\", \"reason\": \"filters wrong country\"}, {\"path\": \"hallucinated/ghost.py\", \"symbol\": \"x\", \"reason\": \"fake\"}], \"read_only\": [\"app/routes.py\", \"nope.py\"]}\n```"
	res, err := parseStage2Result(raw, srcSet)
	if err != nil {
		t.Fatalf("parseStage2Result error: %v", err)
	}
	if len(res.Edit) != 1 || res.Edit[0].Path != "app/roles.py" {
		t.Fatalf("unexpected Edit: %+v", res.Edit)
	}
	if len(res.ReadOnly) != 1 || res.ReadOnly[0] != "app/routes.py" {
		t.Fatalf("unexpected ReadOnly: %+v", res.ReadOnly)
	}
}

func TestHybridVerifyEndToEndAndGracefulFallback(t *testing.T) {
	root := t.TempDir()
	mustWrite := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("pyproject.toml", "[tool.pytest.ini_options]\ntestpaths = [\"tests\"]\n")
	mustWrite("app/company_roles.py", "def load_board_company_roles(slug, country=None):\n    # VERIFIED_BODY_MARKER\n    return []\n")
	mustWrite("app/routes.py", "from app.company_roles import load_board_company_roles\ndef get_company(slug):\n    return load_board_company_roles(slug)\n")
	mustWrite("static/noise.js", "export function noise() { return 1; }\n")
	mustWrite("tests/test_company_roles.py", "from app.company_roles import load_board_company_roles\ndef test_ok(): assert load_board_company_roles(\"x\") == []\n")

	outDir := filepath.Join(root, ".cc")
	if err := initproj.Run(context.Background(), root, initproj.Options{Out: outDir, NoSummarize: true, NoCBM: true}); err != nil {
		t.Fatal(err)
	}
	if err := initproj.WriteSymbols(outDir, []state.Symbol{
		{Name: "load_board_company_roles", Kind: "Function", File: "app/company_roles.py", StartLine: 1, EndLine: 3},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Happy path: Stage 1 + Stage 2 isolate app/company_roles.py as Edit Target, app/routes.py as Read-Only.
	mock := &seqStubLLM{responses: []string{
		`{"grep_terms": ["load_board_company_roles"], "target_modules": ["app"]}`,
		`{"edit": [{"path": "app/company_roles.py", "symbol": "load_board_company_roles", "reason": "country filter drops open roles"}], "read_only": ["app/routes.py"]}`,
	}}
	var warn bytes.Buffer
	pkt, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Company page shows 0 open roles when filtered by country",
		Budget:       4000,
		Verify:       true,
		VerifyClient: mock,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build(-verify) failed: %v", err)
	}
	if mock.calls != 2 {
		t.Fatalf("expected 2 LLM calls (Stage 1 + Stage 2), got %d", mock.calls)
	}
	if len(pkt.FilesToEdit) != 1 || pkt.FilesToEdit[0].Path != "app/company_roles.py" {
		t.Fatalf("expected verified Edit Target app/company_roles.py only, got %+v", pkt.FilesToEdit)
	}
	if len(pkt.ReadOnlyFiles) != 1 || pkt.ReadOnlyFiles[0].Path != "app/routes.py" {
		t.Fatalf("expected verified ReadOnly app/routes.py, got %+v", pkt.ReadOnlyFiles)
	}
	if !strings.Contains(pkt.SurgicalContext, "VERIFIED_BODY_MARKER") {
		t.Fatalf("expected full body of verified Edit Target in SurgicalContext")
	}
	for _, v := range pkt.Verification {
		if strings.Contains(v.Command, "node --check") {
			t.Fatalf("unexpected JS verification on Python-only verified Edit Target: %+v", pkt.Verification)
		}
	}

	// Failure path: LLM errors must warn cleanly and fall back to Layer-1 deterministic spec.
	warn.Reset()
	failMock := &seqStubLLM{err: errors.New("backend unavailable")}
	pktFallback, err := Build(context.Background(), Options{
		Repo:         root,
		Task:         "Company page shows 0 open roles when filtered by country",
		Budget:       4000,
		Verify:       true,
		VerifyClient: failMock,
		Warn:         &warn,
	})
	if err != nil {
		t.Fatalf("Build fallback failed: %v", err)
	}
	if len(pktFallback.FilesToEdit) == 0 {
		t.Fatalf("expected Layer-1 fallback Edit Targets, got empty")
	}
	if !strings.Contains(warn.String(), "falling back to Layer-1") {
		t.Fatalf("expected fallback warning on stderr, got %q", warn.String())
	}
}
